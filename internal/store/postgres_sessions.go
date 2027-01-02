package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/consize-oss/consize/internal/audit"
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
	session, err := p.rotateSession(ctx, p.pool, r)
	return session, identityFailure("rotate session", err)
}

func (p *Postgres) rotateSession(ctx context.Context, q identityQuerier, r SessionRotation) (Session, error) {
	if err := validateTokenHash(r.OldTokenHash); err != nil {
		return Session{}, err
	}
	if err := validateTokenHash(r.NewTokenHash); err != nil {
		return Session{}, err
	}
	if r.MFAState != MFANotRequired && r.MFAState != MFAPending && r.MFAState != MFAVerified && r.MFAState != MFARecovered {
		return Session{}, fmt.Errorf("%w: unknown MFA state", ErrInvalidIdentityInput)
	}
	now := p.identityNow()
	idle, absolute := r.IdleExpiresAt.UTC().Truncate(time.Microsecond), r.AbsoluteExpiresAt.UTC().Truncate(time.Microsecond)
	if !idle.After(now) || idle.After(absolute) {
		return Session{}, fmt.Errorf("%w: session expiry must be in the future and the idle expiry no later than the absolute expiry", ErrInvalidIdentityInput)
	}
	session, err := scanSession(q.QueryRow(ctx, `UPDATE auth_sessions SET token_hash = $3, mfa_state = $4,
            last_strong_auth_at = CASE WHEN $5 THEN $6 ELSE last_strong_auth_at END,
            last_seen_at = $6, idle_expires_at = $7, absolute_expires_at = $8
        WHERE id = $1 AND token_hash = $2 AND revoked_at IS NULL AND idle_expires_at > $6 AND absolute_expires_at > $6
        RETURNING `+sessionColumns,
		r.ID, r.OldTokenHash, r.NewTokenHash, r.MFAState, r.StrongAuth, now, idle, absolute))
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, ErrSessionInactive
	}
	return session, err
}

// RevokeOtherSessions ends every session of a person except the one kept.
func (p *Postgres) RevokeOtherSessions(ctx context.Context, userID, keepID, reason string) (int, error) {
	if err := validateRevocationReason(reason); err != nil {
		return 0, err
	}
	n, err := p.revokeOtherSessions(ctx, p.pool, userID, keepID, reason)
	return n, identityFailure("revoke other sessions", err)
}

func (p *Postgres) revokeOtherSessions(ctx context.Context, q identityQuerier, userID, keepID, reason string) (int, error) {
	tag, err := q.Exec(ctx, `UPDATE auth_sessions SET revoked_at = $3, revoked_reason = $4
        WHERE user_id = $1 AND id <> $2 AND revoked_at IS NULL`, userID, keepID, p.identityNow(), reason)
	return int(tag.RowsAffected()), err
}

// PasswordChange replaces a password from a signed-in session.
type PasswordChange struct {
	UserID string
	Hash   string
	// CheckedAt is the change time of the password the person proved.
	CheckedAt time.Time
	// Session keeps the current session, under a new token.
	Session SessionRotation
}

// ChangePassword stores the new password, ends the person's other sessions,
// cancels their reset links and replaces the current token, or does none of
// it. ErrCredentialChanged means another request changed the password first.
func (p *Postgres) ChangePassword(ctx context.Context, c PasswordChange) error {
	if err := validatePasswordHash(c.Hash); err != nil {
		return err
	}
	return p.identityTx(ctx, "change password", func(tx pgx.Tx) error {
		now := p.identityNow()
		// The time always moves forward, so a check against the old one fails.
		tag, err := tx.Exec(ctx, `UPDATE password_credentials SET hash = $2, changed_at = GREATEST($3, changed_at + interval '1 microsecond')
            WHERE user_id = $1 AND changed_at = $4`, c.UserID, c.Hash, now, c.CheckedAt)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrCredentialChanged
		}
		if _, err = p.rotateSession(ctx, tx, c.Session); err != nil {
			return err
		}
		if _, err = p.revokeOtherSessions(ctx, tx, c.UserID, c.Session.ID, "password_changed"); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE one_time_tokens SET revoked_at = $2
            WHERE user_id = $1 AND purpose = $3 AND used_at IS NULL AND revoked_at IS NULL`, c.UserID, now, PurposeReset)
		if err != nil {
			return err
		}
		return queueNotice(ctx, tx, c.UserID, audit.EventPassChanged)
	})
}

func (p *Postgres) UpgradePasswordHash(ctx context.Context, userID, old, hash string) error {
	if err := validatePasswordHash(hash); err != nil {
		return err
	}
	_, err := p.pool.Exec(ctx, `UPDATE password_credentials SET hash = $3 WHERE user_id = $1 AND hash = $2`, userID, old, hash)
	return identityFailure("upgrade password hash", err)
}
