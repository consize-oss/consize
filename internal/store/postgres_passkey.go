package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/consize-oss/consize/internal/audit"
)

// What a passkey challenge is for. An answer to one is refused for another.
const (
	PasskeyRegister = "register"
	PasskeySignIn   = "sign_in"
	PasskeyConfirm  = "confirm"
)

const defaultPasskeyLabel = "Passkey"

// PasskeyChallenge is a challenge that a browser has been asked to answer.
type PasskeyChallenge struct {
	// ID is given when the challenge is stored.
	ID           string
	SessionID    string
	Purpose      string
	Challenge    string
	RelyingParty string
	ExpiresAt    time.Time
}

// NewPasskey is a passkey whose registration has been verified.
type NewPasskey struct {
	UserID         string
	Label          string
	CredentialID   []byte
	PublicKey      []byte
	SignCount      uint32
	Transports     []string
	BackupEligible bool
	BackedUp       bool
	RelyingParty   string
	// RecoveryCodes and KeepSessionID are as in ConfirmTOTP.
	RecoveryCodes []RecoveryCodeHash
	KeepSessionID string
}

// PasskeyUse is a signature that has been verified.
type PasskeyUse struct {
	UserID       string
	FactorID     string
	RelyingParty string
	SignCount    uint32
	BackedUp     bool
}

// PasskeysElsewhere counts passkeys registered for another host name.
type PasskeysElsewhere struct {
	Passkeys int
	People   int
	// WithoutAnother are the people who have no other working factor. Only a
	// recovery code lets them in.
	WithoutAnother int
	Hosts          []string
}

// SetPasskeyHost names the host passkeys work on, so that a passkey for another
// host does not count as a working factor. Call it before the store is shared.
func (p *Postgres) SetPasskeyHost(host string) { p.passkeyHost = host }

// Works reports whether a confirmed factor can be used while passkeys work on
// the given host.
func (f MFAFactor) Works(passkeyHost string) bool {
	return f.ConfirmedAt != nil && (f.Type != FactorPasskey || passkeyHost != "" && f.RelyingParty == passkeyHost)
}

func (p *Postgres) StartPasskeyChallenge(ctx context.Context, c PasskeyChallenge) (string, error) {
	id, err := newUUID()
	if err != nil {
		return "", &IdentityError{Op: "start passkey challenge"}
	}
	_, err = p.pool.Exec(ctx, `INSERT INTO passkey_challenges (session_id, purpose, id, challenge, relying_party, expires_at) VALUES ($1, $2, $3, $4, $5, $6)
        ON CONFLICT (session_id, purpose) DO UPDATE SET id = EXCLUDED.id, challenge = EXCLUDED.challenge, relying_party = EXCLUDED.relying_party, expires_at = EXCLUDED.expires_at`,
		c.SessionID, c.Purpose, id, c.Challenge, c.RelyingParty, c.ExpiresAt)
	return id, identityFailure("start passkey challenge", err)
}

// TakePasskeyChallenge removes and returns a session's challenge. With an ID it
// takes only that one. Of any number of simultaneous calls one gets it.
func (p *Postgres) TakePasskeyChallenge(ctx context.Context, sessionID, purpose, id string) (PasskeyChallenge, error) {
	c := PasskeyChallenge{SessionID: sessionID, Purpose: purpose}
	err := p.pool.QueryRow(ctx, `DELETE FROM passkey_challenges WHERE session_id = $1 AND purpose = $2 AND ($3 = '' OR id::text = $3)
        RETURNING id::text, challenge, relying_party, expires_at`, sessionID, purpose, id).Scan(&c.ID, &c.Challenge, &c.RelyingParty, &c.ExpiresAt)
	if err == nil && !p.identityNow().Before(c.ExpiresAt) {
		return PasskeyChallenge{}, ErrIdentityNotFound
	}
	return c, identityFailure("take passkey challenge", err)
}

func (p *Postgres) RegisterPasskey(ctx context.Context, n NewPasskey) (MFAFactor, bool, error) {
	if len(n.CredentialID) == 0 || len(n.PublicKey) == 0 || n.RelyingParty == "" {
		return MFAFactor{}, false, fmt.Errorf("%w: a passkey needs a credential id, a public key and a host name", ErrInvalidIdentityInput)
	}
	label, err := cleanFactorLabel(n.Label, defaultPasskeyLabel)
	if err != nil {
		return MFAFactor{}, false, err
	}
	id, err := newUUID()
	if err != nil {
		return MFAFactor{}, false, &IdentityError{Op: "register passkey"}
	}
	if n.Transports == nil {
		n.Transports = []string{}
	}
	var out MFAFactor
	var first bool
	err = p.identityTx(ctx, "register passkey", func(tx pgx.Tx) error {
		if _, err := lockActiveUser(ctx, tx, n.UserID); err != nil {
			return err
		}
		if first, err = roomForFactor(ctx, tx, n.UserID); err != nil {
			return err
		}
		now := p.identityNow()
		out, err = scanFactor(tx.QueryRow(ctx, `INSERT INTO mfa_factors (id, user_id, type, label, credential_id, public_key, sign_count, transports, backup_eligible, backed_up, relying_party, confirmed_at, last_used_at, created_at)
            VALUES ($1, $2, 'passkey', $3, $4, $5, $6, $7, $8, $9, $10, $11, $11, $11) RETURNING `+factorColumns,
			id, n.UserID, label, n.CredentialID, n.PublicKey, int64(n.SignCount), n.Transports, n.BackupEligible, n.BackedUp, n.RelyingParty, now))
		if err != nil {
			return err
		}
		return p.factorActivated(ctx, tx, out, first, n.RecoveryCodes, n.KeepSessionID)
	})
	if err != nil {
		return MFAFactor{}, false, err
	}
	return out, first, nil
}

// UsePasskey records a verified signature. The counter is compared in the same
// statement, so of two simultaneous uses with one counter value only one passes.
func (p *Postgres) UsePasskey(ctx context.Context, u PasskeyUse) (MFAFactor, error) {
	factor, err := scanFactor(p.pool.QueryRow(ctx, `UPDATE mfa_factors SET last_used_at = $4, sign_count = $5, backed_up = $6
        WHERE id = $1 AND user_id = $2 AND type = 'passkey' AND relying_party = $3 AND confirmed_at IS NOT NULL AND ($5 > sign_count OR ($5 = 0 AND sign_count = 0))
        RETURNING `+factorColumns, u.FactorID, u.UserID, u.RelyingParty, p.identityNow(), int64(u.SignCount), u.BackedUp))
	if errors.Is(err, pgx.ErrNoRows) {
		return MFAFactor{}, ErrPasskeyCounter
	}
	return factor, identityFailure("use passkey", err)
}

// PasskeysElsewhere counts the passkeys of active people that do not work on host.
func (p *Postgres) PasskeysElsewhere(ctx context.Context, host string) (PasskeysElsewhere, error) {
	var out PasskeysElsewhere
	err := p.pool.QueryRow(ctx, `WITH stale AS (
            SELECT f.user_id, f.relying_party FROM mfa_factors f JOIN users u ON u.id = f.user_id
            WHERE u.status = 'active' AND f.type = 'passkey' AND f.confirmed_at IS NOT NULL AND f.relying_party <> $1)
        SELECT count(*), count(DISTINCT user_id),
            count(DISTINCT user_id) FILTER (WHERE NOT EXISTS (SELECT 1 FROM mfa_factors o WHERE o.user_id = stale.user_id AND o.confirmed_at IS NOT NULL AND (o.type <> 'passkey' OR o.relying_party = $1))),
            COALESCE(array_agg(DISTINCT relying_party) FILTER (WHERE relying_party <> ''), '{}')
        FROM stale`, host).Scan(&out.Passkeys, &out.People, &out.WithoutAnother, &out.Hosts)
	return out, identityFailure("count passkeys", err)
}

// roomForFactor refuses another factor at the limit, and reports whether the
// next one is the person's first. Call it with the person locked.
func roomForFactor(ctx context.Context, tx pgx.Tx, userID string) (first bool, err error) {
	var confirmed int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM mfa_factors WHERE user_id = $1 AND confirmed_at IS NOT NULL`, userID).Scan(&confirmed); err != nil {
		return false, err
	}
	if confirmed >= MaxConfirmedFactors {
		return false, ErrTooManyFactors
	}
	return confirmed == 0, nil
}

// factorActivated records a new factor. With a person's first one it stores
// their recovery codes and ends sessions that began without a factor.
func (p *Postgres) factorActivated(ctx context.Context, tx pgx.Tx, factor MFAFactor, first bool, codes []RecoveryCodeHash, keepSessionID string) error {
	if first {
		if err := validateRecoveryCodes(codes); err != nil {
			return err
		}
	}
	if err := p.recordIdentity(ctx, tx, audit.EventMFAFactorAdded, "", map[string]any{"target_user_id": factor.UserID, "factor_type": factor.Type}); err != nil || !first {
		return err
	}
	if _, err := p.storeRecoveryCodes(ctx, tx, factor.UserID, codes); err != nil {
		return err
	}
	_, err := p.revokeOtherSessions(ctx, tx, factor.UserID, uuidOrNil(keepSessionID), "mfa_enrolled")
	return err
}
