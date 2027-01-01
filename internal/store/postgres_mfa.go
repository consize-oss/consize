package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/mfa"
)

// Limits on second-factor enrolment and guessing. They are floors that hold
// whatever the request layer does.
const (
	// EnrolmentLifetime is how long a started enrolment can be confirmed.
	EnrolmentLifetime = 15 * time.Minute
	// MaxConfirmedFactors is the most factors one person can hold.
	MaxConfirmedFactors = 10
	// MaxSessionMFAAttempts is how many codes one sign-in can try before it ends.
	MaxSessionMFAAttempts = 5
	// MaxUserMFAAttempts is how many codes one person can try, over all of
	// their sign-ins, in one MFAAttemptWindow.
	MaxUserMFAAttempts = 10
	MFAAttemptWindow   = 15 * time.Minute

	maxFactorLabel     = 128
	defaultFactorLabel = "Authenticator app"
)

// ConfirmTOTP activates a factor that was started with StartTOTPEnrolment.
type ConfirmTOTP struct {
	UserID   string
	FactorID string
	Code     string
	Label    string
	// RecoveryCodes are stored when this is the person's first factor; they are
	// required then and ignored otherwise.
	RecoveryCodes []RecoveryCodeHash
	// KeepSessionID is the session that confirms. Other sessions of the person
	// end when this is their first factor, because they began without one.
	KeepSessionID string
}

// TOTPVerify is a code to check against a person's factors.
type TOTPVerify struct {
	Code string
}

// uuidOrNil is the id of the session to keep, or one that matches none.
func uuidOrNil(id string) string {
	if id == "" {
		return "00000000-0000-0000-0000-000000000000"
	}
	return id
}

func userNeedsMFA(role string, canApprove bool) bool { return role == RoleAdmin || canApprove }

func cleanFactorLabel(label string) (string, error) {
	label = strings.TrimSpace(label)
	if label == "" {
		return defaultFactorLabel, nil
	}
	if utf8.RuneCountInString(label) > maxFactorLabel || strings.ContainsAny(label, "\x00\r\n\t") {
		return "", fmt.Errorf("%w: a factor name is up to %d characters on one line", ErrInvalidIdentityInput, maxFactorLabel)
	}
	for _, r := range label {
		if r < ' ' || r == 0x7f {
			return "", fmt.Errorf("%w: a factor name is up to %d characters on one line", ErrInvalidIdentityInput, maxFactorLabel)
		}
	}
	return label, nil
}

// lockActiveUser takes the row lock that orders every change to a person's
// factors, and returns what decides whether they must use MFA. Removing a
// factor and adding or confirming one therefore never run at the same time for
// one person.
func lockActiveUser(ctx context.Context, tx pgx.Tx, userID string) (needs bool, err error) {
	var role, status string
	var canApprove bool
	if err = tx.QueryRow(ctx, `SELECT role, can_approve, status FROM users WHERE id = $1 FOR UPDATE`, userID).Scan(&role, &canApprove, &status); err != nil {
		return false, err
	}
	if status != "active" {
		return false, ErrIdentityNotFound
	}
	return userNeedsMFA(role, canApprove), nil
}

func (p *Postgres) StartTOTPEnrolment(ctx context.Context, userID string, secret []byte) (MFAFactor, error) {
	if p.keyring == nil {
		return MFAFactor{}, ErrKeyMissing
	}
	if len(secret) != mfa.SecretBytes {
		return MFAFactor{}, fmt.Errorf("%w: a TOTP secret is %d bytes", ErrInvalidIdentityInput, mfa.SecretBytes)
	}
	id, err := newUUID()
	if err != nil {
		return MFAFactor{}, &IdentityError{Op: "start totp enrolment"}
	}
	keyID, sealed, err := p.keyring.Seal(secret, factorAdditionalData(id, userID))
	if err != nil {
		return MFAFactor{}, identityFailure("start totp enrolment", err)
	}
	var factor MFAFactor
	err = p.identityTx(ctx, "start totp enrolment", func(tx pgx.Tx) error {
		if _, err := lockActiveUser(ctx, tx, userID); err != nil {
			return err
		}
		var confirmed int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM mfa_factors WHERE user_id = $1 AND confirmed_at IS NOT NULL`, userID).Scan(&confirmed); err != nil {
			return err
		}
		if confirmed >= MaxConfirmedFactors {
			return ErrTooManyFactors
		}
		// One open enrolment at a time: starting another discards the first, so
		// an abandoned secret does not linger.
		if _, err := tx.Exec(ctx, `DELETE FROM mfa_factors WHERE user_id = $1 AND confirmed_at IS NULL`, userID); err != nil {
			return err
		}
		factor, err = scanFactor(tx.QueryRow(ctx, `INSERT INTO mfa_factors (id, user_id, type, label, sealed_secret, secret_key_id, created_at)
            VALUES ($1, $2, 'totp', '', $3, $4, $5) RETURNING `+factorColumns, id, userID, sealed, keyID, p.identityNow()))
		return err
	})
	return factor, err
}

func (p *Postgres) ConfirmTOTPEnrolment(ctx context.Context, c ConfirmTOTP) (MFAFactor, bool, error) {
	if p.keyring == nil {
		return MFAFactor{}, false, ErrKeyMissing
	}
	label, err := cleanFactorLabel(c.Label)
	if err != nil {
		return MFAFactor{}, false, err
	}
	var out MFAFactor
	var first bool
	err = p.identityTx(ctx, "confirm totp enrolment", func(tx pgx.Tx) error {
		if _, err := lockActiveUser(ctx, tx, c.UserID); err != nil {
			return err
		}
		// The factor must be this person's own, still unconfirmed and recent. Any
		// other case looks like no such enrolment.
		var created time.Time
		var keyID string
		var sealed []byte
		err := tx.QueryRow(ctx, `SELECT created_at, secret_key_id, sealed_secret FROM mfa_factors
            WHERE id = $1 AND user_id = $2 AND type = 'totp' AND confirmed_at IS NULL FOR UPDATE`, c.FactorID, c.UserID).Scan(&created, &keyID, &sealed)
		if err != nil {
			return err
		}
		now := p.identityNow()
		if !created.Add(EnrolmentLifetime).After(now) {
			return ErrIdentityNotFound
		}
		secret, err := p.keyring.Open(keyID, sealed, factorAdditionalData(c.FactorID, c.UserID))
		if err != nil {
			return err
		}
		step, ok := mfa.Verify(secret, c.Code, now, -1)
		if !ok {
			return ErrCodeRejected
		}
		var confirmed int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM mfa_factors WHERE user_id = $1 AND confirmed_at IS NOT NULL`, c.UserID).Scan(&confirmed); err != nil {
			return err
		}
		if confirmed >= MaxConfirmedFactors {
			return ErrTooManyFactors
		}
		first = confirmed == 0
		if first {
			if err := validateRecoveryCodes(c.RecoveryCodes); err != nil {
				return err
			}
		}
		out, err = scanFactor(tx.QueryRow(ctx, `UPDATE mfa_factors SET label = $2, confirmed_at = $3, last_used_at = $3, last_totp_step = $4
            WHERE id = $1 RETURNING `+factorColumns, c.FactorID, label, now, step))
		if err != nil {
			return err
		}
		if err := p.recordIdentity(ctx, tx, audit.EventMFAFactorAdded, "", map[string]any{"target_user_id": c.UserID, "factor_type": "totp"}); err != nil {
			return err
		}
		if first {
			if _, err = p.storeRecoveryCodes(ctx, tx, c.UserID, c.RecoveryCodes); err != nil {
				return err
			}
			_, err = p.revokeOtherSessions(ctx, tx, c.UserID, uuidOrNil(c.KeepSessionID), "mfa_enrolled")
		}
		return err
	})
	if err != nil {
		return MFAFactor{}, false, err
	}
	return out, first, nil
}

func (p *Postgres) UseTOTP(ctx context.Context, userID string, v TOTPVerify) (MFAFactor, error) {
	if p.keyring == nil {
		return MFAFactor{}, ErrKeyMissing
	}
	if !mfa.ValidFormat(v.Code) {
		return MFAFactor{}, ErrCodeRejected
	}
	type candidate struct {
		id, keyID string
		sealed    []byte
		last      int64
	}
	rows, err := p.pool.Query(ctx, `SELECT id::text, secret_key_id, sealed_secret, COALESCE(last_totp_step, -1) FROM mfa_factors
        WHERE user_id = $1 AND type = 'totp' AND confirmed_at IS NOT NULL ORDER BY created_at, id`, userID)
	if err != nil {
		return MFAFactor{}, identityFailure("use totp", err)
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.keyID, &c.sealed, &c.last); err != nil {
			rows.Close()
			return MFAFactor{}, identityFailure("use totp", err)
		}
		candidates = append(candidates, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return MFAFactor{}, identityFailure("use totp", err)
	}
	now := p.identityNow()
	for _, c := range candidates {
		secret, err := p.keyring.Open(c.keyID, c.sealed, factorAdditionalData(c.id, userID))
		if err != nil {
			return MFAFactor{}, identityFailure("use totp", err)
		}
		step, ok := mfa.Verify(secret, v.Code, now, c.last)
		if !ok {
			continue
		}
		// The step is recorded in the same statement that accepts the code, so
		// of any number of simultaneous uses of one code exactly one succeeds.
		factor, err := scanFactor(p.pool.QueryRow(ctx, `UPDATE mfa_factors SET last_totp_step = $2, last_used_at = $3
            WHERE id = $1 AND confirmed_at IS NOT NULL AND (last_totp_step IS NULL OR last_totp_step < $2)
            RETURNING `+factorColumns, c.id, step, now))
		if errors.Is(err, pgx.ErrNoRows) {
			return MFAFactor{}, ErrCodeRejected
		}
		return factor, identityFailure("use totp", err)
	}
	return MFAFactor{}, ErrCodeRejected
}

func (p *Postgres) RemoveMFAFactor(ctx context.Context, userID, factorID, keepSessionID string) error {
	return p.identityTx(ctx, "remove mfa factor", func(tx pgx.Tx) error {
		needs, err := lockActiveUser(ctx, tx, userID)
		if err != nil {
			return err
		}
		var kind string
		var confirmed bool
		if err := tx.QueryRow(ctx, `SELECT type, confirmed_at IS NOT NULL FROM mfa_factors WHERE id = $1 AND user_id = $2 FOR UPDATE`, factorID, userID).Scan(&kind, &confirmed); err != nil {
			return err
		}
		var others int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM mfa_factors WHERE user_id = $1 AND id <> $2 AND confirmed_at IS NOT NULL`, userID, factorID).Scan(&others); err != nil {
			return err
		}
		if confirmed && others == 0 && needs {
			return ErrLastFactor
		}
		if _, err := tx.Exec(ctx, `DELETE FROM mfa_factors WHERE id = $1`, factorID); err != nil {
			return err
		}
		if !confirmed {
			return nil
		}
		if others == 0 {
			// Recovery codes only stand in for a factor; with none left they are
			// worth nothing and are not kept.
			if _, err := tx.Exec(ctx, `UPDATE recovery_codes SET revoked_at = $2 WHERE user_id = $1 AND used_at IS NULL AND revoked_at IS NULL`, userID, p.identityNow()); err != nil {
				return err
			}
		}
		// Whoever held the removed factor must not keep a session that it opened.
		if _, err := p.revokeOtherSessions(ctx, tx, userID, uuidOrNil(keepSessionID), "mfa_factor_removed"); err != nil {
			return err
		}
		return p.recordIdentity(ctx, tx, audit.EventMFAFactorRemoved, "", map[string]any{"target_user_id": userID, "factor_type": kind})
	})
}

func (p *Postgres) RenameMFAFactor(ctx context.Context, userID, factorID, label string) (MFAFactor, error) {
	label, err := cleanFactorLabel(label)
	if err != nil {
		return MFAFactor{}, err
	}
	factor, err := scanFactor(p.pool.QueryRow(ctx, `UPDATE mfa_factors SET label = $3 WHERE id = $1 AND user_id = $2 AND confirmed_at IS NOT NULL RETURNING `+factorColumns, factorID, userID, label))
	return factor, identityFailure("rename mfa factor", err)
}

// ReserveMFAAttempt counts an attempt before the code is looked at, so requests
// sent at the same moment cannot each see room for one more. The count stays
// even when the caller is refused. A session that has used its attempts is
// ended. The returned wait is set when the person as a whole is limited.
func (p *Postgres) ReserveMFAAttempt(ctx context.Context, userID, sessionID string) (time.Duration, error) {
	var refusal error
	var wait time.Duration
	err := p.identityTx(ctx, "reserve mfa attempt", func(tx pgx.Tx) error {
		now := p.identityNow()
		var attempts int
		err := tx.QueryRow(ctx, `UPDATE auth_sessions SET mfa_attempts = mfa_attempts + 1
            WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL RETURNING mfa_attempts`, sessionID, userID).Scan(&attempts)
		if err != nil {
			return err
		}
		if attempts > MaxSessionMFAAttempts {
			if _, err := tx.Exec(ctx, `UPDATE auth_sessions SET revoked_at = $2, revoked_reason = 'mfa_attempts' WHERE id = $1 AND revoked_at IS NULL`, sessionID, now); err != nil {
				return err
			}
			refusal = ErrMFAAttemptsExhausted
		}
		if _, err := tx.Exec(ctx, `INSERT INTO mfa_attempts (user_id, attempts, window_started_at) VALUES ($1, 0, $2) ON CONFLICT (user_id) DO NOTHING`, userID, now); err != nil {
			return err
		}
		var used int
		var started time.Time
		if err := tx.QueryRow(ctx, `SELECT attempts, window_started_at FROM mfa_attempts WHERE user_id = $1 FOR UPDATE`, userID).Scan(&used, &started); err != nil {
			return err
		}
		if !started.Add(MFAAttemptWindow).After(now) {
			used, started = 0, now
		}
		if used >= MaxUserMFAAttempts {
			if refusal == nil {
				refusal = ErrMFAThrottled
			}
			wait = started.Add(MFAAttemptWindow).Sub(now)
			return nil
		}
		if refusal != nil {
			return nil
		}
		_, err = tx.Exec(ctx, `UPDATE mfa_attempts SET attempts = $2, window_started_at = $3 WHERE user_id = $1`, userID, used+1, started)
		return err
	})
	if err != nil {
		return 0, err
	}
	return wait, refusal
}

func (p *Postgres) SettleMFAAttempt(ctx context.Context, userID string) error {
	_, err := p.pool.Exec(ctx, `UPDATE mfa_attempts SET attempts = GREATEST(attempts - 1, 0) WHERE user_id = $1`, userID)
	return identityFailure("settle mfa attempt", err)
}
