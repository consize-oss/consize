package store

import (
	"context"
	"errors"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/jackc/pgx/v5"
)

// lockLinkUser locks the account, so links for it are issued and used one at a
// time and its address and status cannot change meanwhile.
func lockLinkUser(ctx context.Context, tx pgx.Tx, id string) (User, error) {
	return scanUser(tx.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE id = $1 FOR NO KEY UPDATE`, id))
}

func (p *Postgres) IssueEmailLink(ctx context.Context, purpose, userID string, hash []byte, lifetime time.Duration) (User, OneTimeToken, error) {
	if purpose != PurposeEmailVerification && purpose != PurposeReset {
		return User{}, OneTimeToken{}, ErrInvalidIdentityInput
	}
	var user User
	var token OneTimeToken
	ctx = withCorrelation(ctx)
	err := p.identityTx(ctx, "issue email link", func(tx pgx.Tx) error {
		var err error
		if user, err = lockLinkUser(ctx, tx, userID); err != nil {
			return err
		}
		if user.Status != UserActive || user.Email == "" || (user.EmailVerifiedAt != nil) != (purpose == PurposeReset) {
			return ErrIdentityNotFound
		}
		if purpose == PurposeReset {
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM password_credentials WHERE user_id = $1)`, userID).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return ErrIdentityNotFound
			}
		}
		now := p.identityNow()
		if _, err := tx.Exec(ctx, `UPDATE one_time_tokens SET revoked_at = $3
			WHERE user_id = $1 AND purpose = $2 AND used_at IS NULL AND revoked_at IS NULL`, userID, purpose, now); err != nil {
			return err
		}
		if token, err = insertToken(ctx, tx, NewOneTimeToken{Purpose: purpose, Hash: hash, UserID: userID, ExpiresAt: now.Add(lifetime)}, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE one_time_tokens SET email_normalized = (SELECT email_normalized FROM users WHERE id = $2) WHERE id = $1`, token.ID, userID); err != nil {
			return err
		}
		if purpose == PurposeReset {
			return p.recordIdentity(ctx, tx, audit.EventPassResetAsked, "", map[string]any{"target_user_id": userID})
		}
		return nil
	})
	return user, token, err
}

// linkState says why a token cannot be used, or returns whose it is.
func linkState(ctx context.Context, q identityQuerier, purpose string, hash []byte, now time.Time) (string, error) {
	if validateTokenHash(hash) != nil {
		return "", ErrLinkInvalid
	}
	var userID string
	var expires time.Time
	var used, revoked *time.Time
	var sameAddress bool
	err := q.QueryRow(ctx, `SELECT t.user_id::text, t.expires_at, t.used_at, t.revoked_at,
		COALESCE(t.email_normalized = u.email_normalized AND u.status = 'active', false)
		FROM one_time_tokens t JOIN users u ON u.id = t.user_id WHERE t.token_hash = $1 AND t.purpose = $2`,
		hash, purpose).Scan(&userID, &expires, &used, &revoked, &sameAddress)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", ErrLinkInvalid
	case err != nil:
		return "", err
	case used != nil:
		return "", ErrLinkUsed
	case revoked != nil || !sameAddress:
		return "", ErrLinkInvalid
	case !expires.After(now):
		return "", ErrLinkExpired
	}
	return userID, nil
}

func (p *Postgres) CheckEmailLink(ctx context.Context, purpose string, hash []byte) (User, error) {
	id, err := linkState(ctx, p.pool, purpose, hash, p.identityNow())
	if err != nil {
		return User{}, err
	}
	return p.GetUser(ctx, id)
}

// useLink locks the account, checks the link again under that lock and marks it
// used. Of simultaneous calls, one succeeds.
func (p *Postgres) useLink(ctx context.Context, tx pgx.Tx, purpose string, hash []byte) (User, error) {
	id, err := linkState(ctx, tx, purpose, hash, p.identityNow())
	if err != nil {
		return User{}, err
	}
	user, err := lockLinkUser(ctx, tx, id)
	if err != nil {
		return User{}, err
	}
	// Another request may have finished while this one waited for the lock.
	if _, err := linkState(ctx, tx, purpose, hash, p.identityNow()); err != nil {
		return User{}, err
	}
	return user, nil
}

func (p *Postgres) VerifyEmailWithLink(ctx context.Context, hash []byte) error {
	ctx = withCorrelation(ctx)
	return p.identityTx(ctx, "verify email", func(tx pgx.Tx) error {
		user, err := p.useLink(ctx, tx, PurposeEmailVerification, hash)
		if err != nil {
			return err
		}
		now := p.identityNow()
		if _, err := consumeToken(ctx, tx, PurposeEmailVerification, hash, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET email_verified_at = COALESCE(email_verified_at, $2), updated_at = $2 WHERE id = $1`, user.ID, now); err != nil {
			return err
		}
		return p.recordIdentity(actedBy(ctx, user.ID), tx, audit.EventEmailVerified, "", map[string]any{"target_user_id": user.ID})
	})
}

func (p *Postgres) ResetPasswordWithLink(ctx context.Context, hash []byte, passwordHash string) (User, error) {
	if err := validatePasswordHash(passwordHash); err != nil {
		return User{}, err
	}
	var user User
	ctx = withCorrelation(ctx)
	err := p.identityTx(ctx, "reset password", func(tx pgx.Tx) error {
		var err error
		if user, err = p.useLink(ctx, tx, PurposeReset, hash); err != nil {
			return err
		}
		now := p.identityNow()
		// Credential, sessions, tokens: the order a password change takes them.
		// The time moves forward, so a sign-in checked against the old password
		// cannot start. A person without a password gains none here.
		tag, err := tx.Exec(ctx, `UPDATE password_credentials SET hash = $2, changed_at = GREATEST($3, changed_at + interval '1 microsecond') WHERE user_id = $1`, user.ID, passwordHash, now)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrLinkInvalid
		}
		if _, err := tx.Exec(ctx, `UPDATE auth_sessions SET revoked_at = $2, revoked_reason = 'password_reset' WHERE user_id = $1 AND revoked_at IS NULL`, user.ID, now); err != nil {
			return err
		}
		if _, err := consumeToken(ctx, tx, PurposeReset, hash, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE one_time_tokens SET revoked_at = $2 WHERE user_id = $1 AND purpose = $3 AND used_at IS NULL AND revoked_at IS NULL`, user.ID, now, PurposeReset); err != nil {
			return err
		}
		return p.recordIdentity(actedBy(ctx, user.ID), tx, audit.EventPassResetDone, "", map[string]any{"target_user_id": user.ID})
	})
	return user, err
}
