package store

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/limit"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// errAttemptRefused rolls back a reservation that lost a race.
var errAttemptRefused = &identityFault{"attempt refused"}

const limitColumns = `attempts, last_at, blocked_until, known_until, reported`

func scanLimit(row pgx.Row) (limit.State, error) {
	var s limit.State
	var last, blocked, known *time.Time
	err := row.Scan(&s.Attempts, &last, &blocked, &known, &s.Reported)
	for _, field := range []struct {
		from *time.Time
		to   *time.Time
	}{{last, &s.LastAt}, {blocked, &s.BlockedUntil}, {known, &s.KnownUntil}} {
		if field.from != nil {
			*field.to = *field.from
		}
	}
	return s, err
}

// limitHash hides what a counter is about. The key is in the same database, so
// this protects a leaked log or a partial export, not a full copy.
func (p *Postgres) limitHash(ctx context.Context) (func(kind, value string) []byte, error) {
	key := p.limitKey.Load()
	if key == nil {
		var loaded []byte
		if err := p.pool.QueryRow(ctx, `SELECT hash_key FROM attempt_limit_key`).Scan(&loaded); err != nil {
			return nil, identityFailure("read limit key", err)
		}
		key = &loaded
		p.limitKey.Store(key)
	}
	return func(kind, value string) []byte {
		mac := hmac.New(sha256.New, *key)
		mac.Write([]byte(kind + "\x00" + value))
		return mac.Sum(nil)
	}, nil
}

func (p *Postgres) ReserveAttempt(ctx context.Context, rules []limit.Rule) (limit.Decision, error) {
	hash, err := p.limitHash(ctx)
	if err != nil {
		return limit.Decision{}, err
	}
	// Look first without locking, so a flood of refused requests stays cheap.
	states := map[limit.Key]limit.State{}
	for _, rule := range rules {
		state, err := scanLimit(p.pool.QueryRow(ctx, `SELECT `+limitColumns+` FROM attempt_limits WHERE scope = $1 AND subject_hash = $2`, rule.Scope, hash(rule.Scope, rule.Subject)))
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return limit.Decision{}, identityFailure("read limits", err)
		}
		states[rule.Key()] = state
	}
	decision := limit.Check(rules, states, p.identityNow())
	if decision.Allowed {
		err = p.identityTx(ctx, "count attempt", func(tx pgx.Tx) error {
			now := p.identityNow()
			for _, rule := range lockOrder(rules) {
				state, err := lockLimit(ctx, tx, rule, hash, now)
				if err != nil {
					return err
				}
				states[rule.Key()] = state
			}
			// Waiting for the locks can take a moment.
			now = p.identityNow()
			if decision = limit.Reserve(rules, states, now); !decision.Allowed {
				return errAttemptRefused
			}
			for _, rule := range decision.Counted {
				if err := saveLimit(ctx, tx, rule, hash, states[rule.Key()]); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil && !errors.Is(err, errAttemptRefused) {
			return limit.Decision{}, err
		}
	}
	if !decision.Allowed && !states[decision.By.Key()].Reported {
		if err := p.reportLimit(ctx, decision.By, hash); err != nil {
			return limit.Decision{}, err
		}
	}
	return decision, nil
}

func (p *Postgres) SettleAttempt(ctx context.Context, counted []limit.Rule, succeeded bool) error {
	hash, err := p.limitHash(ctx)
	if err != nil {
		return err
	}
	return p.identityTx(ctx, "settle attempt", func(tx pgx.Tx) error {
		for _, rule := range lockOrder(counted) {
			now := p.identityNow()
			state, err := lockLimit(ctx, tx, rule, hash, now)
			if err != nil {
				return err
			}
			if err := saveLimit(ctx, tx, rule, hash, rule.Settle(state, succeeded, now)); err != nil {
				return err
			}
		}
		return nil
	})
}

// lockOrder is the same for every request, so two cannot wait for each other.
func lockOrder(rules []limit.Rule) []limit.Rule {
	ordered := slices.Clone(rules)
	slices.SortFunc(ordered, func(a, b limit.Rule) int {
		return strings.Compare(a.Scope+"\x00"+a.Subject, b.Scope+"\x00"+b.Subject)
	})
	return ordered
}

func lockLimit(ctx context.Context, tx pgx.Tx, rule limit.Rule, hash func(kind, value string) []byte, now time.Time) (limit.State, error) {
	return scanLimit(tx.QueryRow(ctx, `INSERT INTO attempt_limits (scope, subject_hash, owner_hash, keep_until) VALUES ($1, $2, $3, $4)
		ON CONFLICT (scope, subject_hash) DO UPDATE SET scope = EXCLUDED.scope RETURNING `+limitColumns,
		rule.Scope, hash(rule.Scope, rule.Subject), hash("owner", rule.Owner), now.Add(rule.Window)))
}

func saveLimit(ctx context.Context, tx pgx.Tx, rule limit.Rule, hash func(kind, value string) []byte, s limit.State) error {
	when := func(t time.Time) *time.Time {
		if t.IsZero() {
			return nil
		}
		return &t
	}
	_, err := tx.Exec(ctx, `UPDATE attempt_limits SET attempts = $3, last_at = $4, blocked_until = $5, known_until = $6, reported = $7, keep_until = $8
		WHERE scope = $1 AND subject_hash = $2`, rule.Scope, hash(rule.Scope, rule.Subject),
		s.Attempts, when(s.LastAt), when(s.BlockedUntil), when(s.KnownUntil), s.Reported, rule.KeepUntil(s))
	return err
}

// reportLimit writes one event for each limited period, however many requests
// are refused during it.
func (p *Postgres) reportLimit(ctx context.Context, rule limit.Rule, hash func(kind, value string) []byte) error {
	return p.identityTx(ctx, "report limit", func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE attempt_limits SET reported = true WHERE scope = $1 AND subject_hash = $2 AND NOT reported`, rule.Scope, hash(rule.Scope, rule.Subject))
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		actor, ok := audit.ActorFromContext(ctx)
		if !ok {
			actor = audit.Actor{Type: "anonymous", ID: "anonymous"}
		}
		return insertAuditEvent(ctx, tx, limitEvent(ctx, "sign_in.rate_limited", "rate_limited", "Too many attempts; further ones are refused for a while",
			audit.ResultDenied, audit.SeverityWarning, actor, map[string]any{"limit": rule.Scope}, p.identityNow()))
	})
}

func limitEvent(ctx context.Context, kind, reason, summary string, result audit.Result, severity audit.Severity, actor audit.Actor, details map[string]any, now time.Time) audit.Event {
	event := setupEvent(ctx, kind, reason, summary, actor, now)
	event.IdempotencyKey = uuid.NewString()
	event.Result, event.Severity, event.Details = result, severity, details
	return event
}

// ClearAttempts lets a real person try again. It keeps what is known about the
// addresses they have signed in from.
func (p *Postgres) ClearAttempts(ctx context.Context, target string) (int, error) {
	owners, kind := []string{AttemptIdentifier(target)}, "person"
	if address, err := netip.ParseAddr(strings.TrimSpace(target)); err == nil {
		owners, kind = []string{limit.Source(address)}, "address"
	}
	details := map[string]any{"kind": kind}
	if kind == "person" {
		user, err := p.FindUser(ctx, target)
		if err == nil {
			owners = []string{user.UsernameNormalized, user.EmailNormalized, user.ID}
			details["target"] = user.ID
		} else if !errors.Is(err, ErrIdentityNotFound) {
			return 0, err
		}
	}
	hash, err := p.limitHash(ctx)
	if err != nil {
		return 0, err
	}
	hashes := make([][]byte, len(owners))
	for i, owner := range owners {
		hashes[i] = hash("owner", owner)
	}
	cleared := 0
	err = p.identityTx(ctx, "clear limits", func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE attempt_limits SET attempts = 0, blocked_until = NULL, reported = false WHERE owner_hash = ANY($1) AND attempts > 0`, hashes)
		if err != nil {
			return err
		}
		if cleared = int(tag.RowsAffected()); cleared == 0 {
			return nil
		}
		actor, ok := audit.ActorFromContext(ctx)
		if !ok {
			actor = audit.Actor{Type: "service", ID: "consize"}
		}
		return insertAuditEvent(ctx, tx, limitEvent(ctx, "sign_in.limit_cleared", "limit_cleared", "Attempt limits cleared",
			audit.ResultSucceeded, audit.SeverityInfo, actor, details, p.identityNow()))
	})
	return cleared, err
}
