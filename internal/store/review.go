package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/pkg/resource"
	"github.com/jackc/pgx/v5"
)

const (
	ReviewAccepted = "accepted"
	ReviewRejected = "rejected"

	// MaxReviewNote bounds the operator's free-text note, in characters.
	MaxReviewNote = 1000
)

// RejectionReasons are the accepted codes for a rejection.
var RejectionReasons = []string{"not_needed", "too_risky", "incorrect_data", "handled_elsewhere", "other"}

var (
	ErrReviewConflict  = errors.New("recommendation changed since it was read")
	ErrNotReviewable   = errors.New("recommendation can no longer be reviewed")
	ErrReviewStale     = errors.New("recommendation is out of date")
	ErrReviewInvalid   = errors.New("invalid review")
	ErrReviewNotStored = errors.New("review could not be stored")
)

// RecommendationReview is the latest decision a person made about a proposal.
// Accepting does not apply anything; execution is a separate step.
type RecommendationReview struct {
	Decision   string    `json:"decision"`
	Actor      string    `json:"actor"`
	Reason     string    `json:"reason,omitempty"`
	Note       string    `json:"note,omitempty"`
	ReviewedAt time.Time `json:"reviewed_at"`
}

type ReviewInput struct {
	Decision string
	Actor    string
	Reason   string
	Note     string
	// ExpectedRevision refuses the review if the record changed. Empty skips the
	// check and is only for callers that just created the record.
	ExpectedRevision string
	// MaxAge expires records stored without an expiry.
	MaxAge time.Duration
}

// RecommendationRevision identifies the state a reviewer saw.
func RecommendationRevision(rec Recommendation) string {
	decision := ""
	if rec.Review != nil {
		decision = rec.Review.Decision
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{strconv.FormatInt(rec.ID, 10), string(rec.Status), strconv.FormatInt(rec.UpdatedAt.UnixMicro(), 10), decision}, "\x00")))
	return hex.EncodeToString(sum[:16])
}

// Accepted reports whether a person accepted the proposal.
func (r Recommendation) Accepted() bool {
	return r.Review != nil && r.Review.Decision == ReviewAccepted
}

func (in ReviewInput) validate() error {
	switch {
	case in.Actor == "" || len(in.Actor) > 256:
		return fmt.Errorf("%w: an actor is required", ErrReviewInvalid)
	case !utf8.ValidString(in.Note) || utf8.RuneCountInString(in.Note) > MaxReviewNote || strings.ContainsRune(in.Note, 0):
		return fmt.Errorf("%w: note must be at most %d characters", ErrReviewInvalid, MaxReviewNote)
	case in.Decision == ReviewAccepted:
		return nil
	case in.Decision != ReviewRejected:
		return fmt.Errorf("%w: unknown decision", ErrReviewInvalid)
	}
	for _, reason := range RejectionReasons {
		if in.Reason == reason {
			return nil
		}
	}
	return fmt.Errorf("%w: reason must be one of %s", ErrReviewInvalid, strings.Join(RejectionReasons, ", "))
}

// applyReview changes rec as the review says. changed is false when the same
// decision is already recorded, so a retried request succeeds without a second
// audit event.
func applyReview(rec *Recommendation, res resource.Resource, in ReviewInput, now time.Time) (changed bool, err error) {
	if err := in.validate(); err != nil {
		return false, err
	}
	if rec.Review != nil && rec.Review.Decision == in.Decision {
		return false, nil
	}
	if in.ExpectedRevision != "" && in.ExpectedRevision != RecommendationRevision(*rec) {
		return false, ErrReviewConflict
	}
	if rec.Status != RecommendationPending && rec.Status != RecommendationPlanned {
		return false, fmt.Errorf("%w: status is %s", ErrNotReviewable, rec.Status)
	}
	// An out-of-date proposal can still be rejected.
	if in.Decision == ReviewAccepted {
		if reason := StaleReason(*rec, res, in.MaxAge, now); reason != "" {
			return false, fmt.Errorf("%w: %s", ErrReviewStale, reason)
		}
		in.Reason = ""
	}
	rec.Review = &RecommendationReview{Decision: in.Decision, Actor: in.Actor, Reason: in.Reason, Note: in.Note, ReviewedAt: now}
	rec.UpdatedAt = now
	if in.Decision == ReviewRejected {
		rec.Status, rec.StatusReason = RecommendationRejected, "review_"+in.Reason
	}
	return true, nil
}

func reviewAudit(ctx context.Context, rec Recommendation, previous RecommendationStatus, now time.Time) audit.Event {
	if rec.Review.Decision == ReviewRejected {
		event := recommendationAudit(ctx, rec, previous, "review_"+rec.Review.Reason, now)
		event.Actor = audit.Actor{Type: "user", ID: rec.Review.Actor}
		return event
	}
	// Acceptance keeps the status: "approved" means an action job exists.
	event := recommendationAudit(ctx, rec, "", "review_accepted", now)
	event.ID = fmt.Sprintf("recommendation-%d-review-accepted-%d", rec.ID, now.UnixNano())
	event.IdempotencyKey = event.ID
	event.Type, event.Summary = "recommendation.review_accepted", "Recommendation accepted by reviewer"
	event.Kind, event.Result, event.Visibility = audit.KindDecision, audit.ResultAllowed, audit.VisibilitySummary
	event.Actor = audit.Actor{Type: "user", ID: rec.Review.Actor}
	return event
}

func (m *Memory) ReviewRecommendation(ctx context.Context, id int64, in ReviewInput) (Recommendation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.poison != nil {
		return Recommendation{}, m.poison
	}
	if err := ctx.Err(); err != nil {
		return Recommendation{}, err
	}
	prior, ok := m.recs[id]
	if !ok {
		return Recommendation{}, ErrNotFound
	}
	rec, now := clone(prior), m.now().UTC()
	changed, err := applyReview(&rec, m.resources[rec.ResourceID], in, now)
	if err != nil || !changed {
		return clone(prior), err
	}
	event := reviewAudit(ctx, rec, prior.Status, now)
	m.recs[id] = rec
	m.recordRecommendationLocked(event)
	if err := m.persistLocked(); err != nil {
		m.recs[id] = prior
		m.forgetAuditLocked([]audit.Event{event})
		return Recommendation{}, fmt.Errorf("%w: %w", ErrReviewNotStored, err)
	}
	return clone(rec), nil
}

// ReviewRecommendation decides under the row lock, so two reviewers cannot both
// win and an expiry or job cannot be overwritten.
func (p *Postgres) ReviewRecommendation(ctx context.Context, id int64, in ReviewInput) (Recommendation, error) {
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Recommendation{}, err
	}
	defer tx.Rollback(ctx)
	rec, err := getJSONTx[Recommendation](ctx, tx, nil, `SELECT payload FROM recommendations WHERE id=$1 FOR UPDATE`, id)
	if err != nil {
		return Recommendation{}, err
	}
	res, err := getJSONTx[resource.Resource](ctx, tx, nil, `SELECT payload FROM resources WHERE id=$1`, rec.ResourceID)
	if err != nil {
		return Recommendation{}, err
	}
	previous, prior, now := rec.Status, rec, p.now().UTC()
	changed, err := applyReview(&rec, res, in, now)
	if err != nil || !changed {
		return prior, err
	}
	payload, err := marshal(rec)
	if err != nil {
		return Recommendation{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE recommendations SET status=$2,payload=$3,updated_at=$4 WHERE id=$1`, id, rec.Status, payload, now); err != nil {
		return Recommendation{}, fmt.Errorf("%w: %w", ErrReviewNotStored, err)
	}
	if err := insertAuditEvent(ctx, tx, reviewAudit(ctx, rec, previous, now)); err != nil {
		return Recommendation{}, fmt.Errorf("%w: %w", ErrReviewNotStored, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Recommendation{}, fmt.Errorf("%w: %w", ErrReviewNotStored, err)
	}
	return rec, nil
}
