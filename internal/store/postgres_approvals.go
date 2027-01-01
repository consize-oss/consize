package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/consize-oss/consize/internal/audit"
)

func writeApproval(ctx context.Context, tx pgx.Tx, a Approval, event audit.Event) error {
	raw, err := marshal(a)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO approvals(id,recommendation_id,status,created_at,payload) VALUES($1,$2,$3,$4,$5)
		ON CONFLICT (id) DO UPDATE SET status=excluded.status, payload=excluded.payload`, a.ID, a.RecommendationID, a.Status, a.CreatedAt, raw); err != nil {
		return err
	}
	return insertAuditEvent(ctx, tx, event)
}

func (p *Postgres) CreateApproval(ctx context.Context, a Approval) (Approval, error) {
	now := p.now().UTC()
	a, err := prepareApproval(a, now)
	if err != nil {
		return Approval{}, err
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return Approval{}, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1, 97)`, int32(a.RecommendationID)); err != nil {
		return Approval{}, err
	}
	open, err := getJSONTx[Approval](ctx, tx, nil, `SELECT payload FROM approvals WHERE recommendation_id=$1 AND status='pending' FOR UPDATE`, a.RecommendationID)
	switch {
	case err == nil:
		reuse, expired, err := reuseApproval(open, a, now)
		if err != nil {
			return Approval{}, err
		}
		if reuse {
			return open, nil
		}
		if err = writeApproval(ctx, tx, *expired, approvalEvent(*expired, a.Requester, ApprovalPending, now, false)); err != nil {
			return Approval{}, err
		}
	case !errors.Is(err, ErrNotFound):
		return Approval{}, err
	}
	if err = writeApproval(ctx, tx, a, approvalEvent(a, a.Requester, "", now, false)); err != nil {
		return Approval{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Approval{}, err
	}
	return a, nil
}

func (p *Postgres) GetApproval(ctx context.Context, id string) (Approval, error) {
	a, err := getJSON[Approval](ctx, p.pool, `SELECT payload FROM approvals WHERE id=$1`, id)
	if err != nil {
		return Approval{}, err
	}
	return a.at(p.now().UTC()), nil
}

func (p *Postgres) ListApprovals(ctx context.Context, limit int) ([]Approval, error) {
	rows, err := p.pool.Query(ctx, `SELECT payload FROM approvals ORDER BY created_at DESC, id LIMIT $1`, collectionLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Approval{}
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}
		a, err := decode[Approval](payload)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return newestApprovals(out, limit, p.now().UTC()), nil
}

// changeApproval locks the row, so concurrent decisions produce one winner.
// Each guard runs in the same transaction: lock before the row is locked, and
// permit against the locked request.
func (p *Postgres) changeApproval(ctx context.Context, id, actor string, change func(Approval, time.Time) (Approval, error), guards ...approvalGuard) (Approval, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return Approval{}, err
	}
	defer tx.Rollback(ctx)
	for _, guard := range guards {
		if err = guard.lock(ctx, tx); err != nil {
			return Approval{}, err
		}
	}
	stored, err := getJSONTx[Approval](ctx, tx, nil, `SELECT payload FROM approvals WHERE id=$1 FOR UPDATE`, id)
	if err != nil {
		return Approval{}, err
	}
	for _, guard := range guards {
		if err = guard.permit(ctx, tx, stored); err != nil {
			return Approval{}, err
		}
	}
	now := p.now().UTC()
	next, changeErr := change(stored, now)
	switch {
	case errors.Is(changeErr, ErrSelfApproval):
		// The refusal itself is recorded; the request is unchanged.
		if err = insertAuditEvent(ctx, tx, approvalEvent(stored, actor, stored.Status, now, true)); err != nil {
			return Approval{}, errors.Join(changeErr, err)
		}
	case changeErr != nil:
		return Approval{}, changeErr
	default:
		if err = writeApproval(ctx, tx, next, approvalEvent(next, actor, stored.Status, now, false)); err != nil {
			return Approval{}, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return Approval{}, errors.Join(changeErr, err)
	}
	if changeErr != nil {
		return Approval{}, changeErr
	}
	return next, nil
}

func (p *Postgres) DecideApproval(ctx context.Context, id string, v ApprovalVerdict) (Approval, error) {
	return p.changeApproval(ctx, id, v.By, func(a Approval, now time.Time) (Approval, error) { return decideApproval(a, v, now) }, p.deciderGuard(v))
}

type approvalGuard struct {
	lock   func(context.Context, pgx.Tx) error
	permit func(context.Context, pgx.Tx, Approval) error
}

// deciderGuard refuses a decision by a disabled account, and an approval of a
// request made by the administrator who just reset the decider's password. A
// subject that is not an account, such as a service credential, passes.
func (p *Postgres) deciderGuard(v ApprovalVerdict) approvalGuard {
	return approvalGuard{
		// Disabling locks the account and then its approvals; so does this.
		lock: func(ctx context.Context, tx pgx.Tx) error {
			var status string
			err := tx.QueryRow(ctx, `SELECT status FROM users WHERE id::text = lower($1) FOR SHARE`, v.By).Scan(&status)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err == nil && status != UserActive {
				return ErrUserDisabled
			}
			return err
		},
		permit: func(ctx context.Context, tx pgx.Tx, a Approval) error {
			if !v.Approve {
				return nil
			}
			var reset bool
			err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM credential_resets
                WHERE user_id::text = lower($1) AND lower(reset_by) = lower($2) AND reset_at > $3)`,
				v.By, a.Requester, p.identityNow().Add(-ResetApprovalCooldown)).Scan(&reset)
			if err == nil && reset {
				return ErrApprovalCooldown
			}
			return err
		},
	}
}

func (p *Postgres) CancelApproval(ctx context.Context, id, by string) (Approval, error) {
	return p.changeApproval(ctx, id, by, func(a Approval, now time.Time) (Approval, error) { return cancelApproval(a, by, now) })
}

func (p *Postgres) InvalidateApproval(ctx context.Context, id, by string) (Approval, error) {
	return p.changeApproval(ctx, id, by, func(a Approval, now time.Time) (Approval, error) { return invalidateApproval(a, by, now) })
}
