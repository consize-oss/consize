package api

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/limit"
)

// attempt is one counted guess. It stays counted unless settled, so a request
// that is cut short cannot be used to guess for free.
type attempt struct {
	s       *Server
	ctx     context.Context
	counted []limit.Rule
	// last is set when a rule allows no further attempt straight after this one.
	last bool
}

// beginAttempt counts a guess before it is checked, or answers the request. If
// the counters cannot be read it refuses, for every operation: they are in the
// same database as the accounts, so nobody could sign in anyway.
func (s *Server) beginAttempt(w http.ResponseWriter, r *http.Request, rules []limit.Rule) (*attempt, bool) {
	decision, err := s.identities.ReserveAttempt(audit.WithOrigin(r.Context(), s.requestOrigin(r)), rules)
	if err != nil {
		slog.Error("attempt limits unavailable", "error", err)
		refuseUnavailable.write(w)
		return nil, false
	}
	if !decision.Allowed {
		writeLimited(w, decision.Wait)
		return nil, false
	}
	return &attempt{s: s, ctx: r.Context(), counted: decision.Counted, last: decision.Last}, true
}

// succeeded clears the person's own count.
func (a *attempt) succeeded() { a.settle(true) }

// dropped takes the attempt back, because nothing was guessed wrong.
// A request the caller abandoned stays counted.
func (a *attempt) dropped() { a.settle(false) }

func (a *attempt) settle(succeeded bool) {
	if !succeeded && a.ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(a.ctx), 5*time.Second)
	defer cancel()
	if err := a.s.identities.SettleAttempt(ctx, a.counted, succeeded); err != nil {
		slog.Error("attempt not settled", "error", err)
	}
}

func (s *Server) source(r *http.Request) string {
	return limit.Source(s.transport.Describe(r).Client)
}

func writeLimited(w http.ResponseWriter, wait time.Duration) {
	seconds := max(1, int(math.Ceil(wait.Seconds())))
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	writeJSON(w, http.StatusTooManyRequests, struct {
		Error      string `json:"error"`
		Code       string `json:"code"`
		RetryAfter int    `json:"retry_after_seconds"`
	}{"too many attempts, try again later", "rate_limited", seconds})
}
