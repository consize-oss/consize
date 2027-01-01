package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// SessionRotation replaces a session's token and, with it, what the session
// may do.
type SessionRotation struct {
	ID                string
	OldTokenHash      []byte
	NewTokenHash      []byte
	MFAState          string
	StrongAuth        bool
	IdleExpiresAt     time.Time
	AbsoluteExpiresAt time.Time
}

// RotateSession swaps the token in one statement, so the old token stops
// working at the moment the new one starts. Of any number of simultaneous
// calls with the same old token, exactly one succeeds; the others report
// ErrSessionInactive.
func (p *Postgres) RotateSession(ctx context.Context, r SessionRotation) (Session, error) {
	if err := validateTokenHash(r.OldTokenHash); err != nil {
		return Session{}, err
	}
	if err := validateTokenHash(r.NewTokenHash); err != nil {
		return Session{}, err
	}
	if r.MFAState != MFANotRequired && r.MFAState != MFAPending && r.MFAState != MFAVerified {
		return Session{}, fmt.Errorf("%w: unknown MFA state", ErrInvalidIdentityInput)
	}
	now := p.identityNow()
	idle, absolute := r.IdleExpiresAt.UTC().Truncate(time.Microsecond), r.AbsoluteExpiresAt.UTC().Truncate(time.Microsecond)
	if !idle.After(now) || idle.After(absolute) {
		return Session{}, fmt.Errorf("%w: session expiry must be in the future and the idle expiry no later than the absolute expiry", ErrInvalidIdentityInput)
	}
	session, err := scanSession(p.pool.QueryRow(ctx, `UPDATE auth_sessions SET token_hash = $3, mfa_state = $4,
            last_strong_auth_at = CASE WHEN $5 THEN $6 ELSE last_strong_auth_at END,
            last_seen_at = $6, idle_expires_at = $7, absolute_expires_at = $8
        WHERE id = $1 AND token_hash = $2 AND revoked_at IS NULL AND idle_expires_at > $6 AND absolute_expires_at > $6
        RETURNING `+sessionColumns,
		r.ID, r.OldTokenHash, r.NewTokenHash, r.MFAState, r.StrongAuth, now, idle, absolute))
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, ErrSessionInactive
	}
	return session, identityFailure("rotate session", err)
}

// RevokeOtherSessions ends every session of a person except the one kept.
func (p *Postgres) RevokeOtherSessions(ctx context.Context, userID, keepID, reason string) (int, error) {
	if err := validateRevocationReason(reason); err != nil {
		return 0, err
	}
	tag, err := p.pool.Exec(ctx, `UPDATE auth_sessions SET revoked_at = $3, revoked_reason = $4
        WHERE user_id = $1 AND id <> $2 AND revoked_at IS NULL`, userID, keepID, p.identityNow(), reason)
	return int(tag.RowsAffected()), identityFailure("revoke other sessions", err)
}
