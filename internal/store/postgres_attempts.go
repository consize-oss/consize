package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"time"
)

func (p *Postgres) RecordVerificationAttempt(ctx context.Context, candidate Job, a VerificationAttempt) (Job, error) {
	return p.updateWorkerJobWith(ctx, candidate.ID, func(existing Job, now time.Time) (Job, string, error) {
		if candidate.State != existing.State {
			return Job{}, "", errors.New("recording an attempt cannot change the job state")
		}
		if candidate.ID != existing.ID || candidate.ActionID != existing.ActionID || candidate.RecommendationID != existing.RecommendationID || candidate.Resource.ID != existing.Resource.ID {
			return Job{}, "", errors.New("immutable job identity cannot be changed")
		}
		if err := validateJobWrite(existing, candidate, now); err != nil {
			return Job{}, "", err
		}
		if err := validateAttemptFor(candidate, a); err != nil {
			return Job{}, "", err
		}
		next := candidate
		preserveWorkerFields(&next, existing)
		next.Version = existing.Version + 1
		next.UpdatedAt = now
		return next, "", nil
	}, func(tx pgx.Tx, job Job, now time.Time) error {
		// The job row is locked, so this count cannot race another insert.
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM verification_attempts WHERE job_id=$1`, job.ID).Scan(&count); err != nil {
			return err
		}
		if count >= MaxVerificationAttempts {
			return ErrAttemptLimit
		}
		a.RecordedAt = now
		payload, err := marshal(a)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO verification_attempts(job_id,run_attempt,slot,collected_at,recorded_at,outcome,payload) VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (job_id,run_attempt,slot) DO NOTHING`,
			a.JobID, a.RunAttempt, a.Slot, a.CollectedAt, now, string(a.Outcome), payload)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrAttemptExists
		}
		return nil
	})
}

func (p *Postgres) ListVerificationAttempts(ctx context.Context, q VerificationAttemptQuery) ([]VerificationAttempt, error) {
	var exists bool
	if err := p.pool.QueryRow(ctx, `SELECT true FROM jobs WHERE id=$1`, q.JobID).Scan(&exists); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	after := AttemptKey{}
	if q.After != nil {
		after = *q.After
	}
	rows, err := p.pool.Query(ctx, `SELECT payload FROM verification_attempts
		WHERE job_id=$1 AND ($2::int = 0 OR run_attempt = $2)
		AND ($3::bool = false OR (run_attempt, slot) > ($4::int, $5::bigint))
		ORDER BY run_attempt, slot LIMIT $6`, q.JobID, q.RunAttempt, q.After != nil, after.RunAttempt, after.Slot, attemptPageLimit(q.Limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []VerificationAttempt{}
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}
		a, err := decode[VerificationAttempt](payload)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
