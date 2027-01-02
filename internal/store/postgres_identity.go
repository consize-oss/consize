package store

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var _ IdentityStore = (*Postgres)(nil)

type identityQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

const (
	userColumns      = `id::text, username, username_normalized, email, email_normalized, email_verified_at, display_name, role, can_approve, status, created_at, updated_at, disabled_at`
	factorColumns    = `id::text, user_id::text, type, label, credential_id, public_key, sign_count, confirmed_at, last_used_at, created_at, relying_party, transports, backup_eligible, backed_up`
	sessionColumns   = `id::text, user_id::text, auth_method, mfa_state, created_at, last_seen_at, idle_expires_at, absolute_expires_at, last_strong_auth_at, revoked_at, COALESCE(revoked_reason, '')`
	singleUseColumns = `id::text, purpose, COALESCE(user_id::text, ''), created_at, expires_at, used_at, revoked_at`
	inviteColumns    = `id::text, email, role, can_approve, invited_by::text, status, COALESCE(token_id::text, ''), created_at, accepted_at, COALESCE(accepted_user_id::text, ''), revoked_at`
)

// SetIdentityKeyring sets the keys that seal TOTP secrets. Call it once at
// startup, before the store is used. Without a keyring, TOTP operations fail
// with ErrKeyMissing rather than storing anything unsealed.
func (p *Postgres) SetIdentityKeyring(keyring *Keyring) { p.keyring = keyring }

func (p *Postgres) identityNow() time.Time { return p.now().UTC().Truncate(time.Microsecond) }

// identityFailure turns a database error into one that is safe to log and to
// return. The driver's own message can carry row values, so it is replaced by
// a fixed message and the SQLSTATE.
func identityFailure(op string, err error) error {
	if err == nil {
		return nil
	}
	var fault *identityFault
	if errors.As(err, &fault) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrIdentityNotFound
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return &IdentityError{Op: op}
	}
	switch pgErr.Code {
	case "CN001":
		return ErrLastAdministrator
	case "CN002":
		return ErrSetupCompleted
	case "CN005":
		return ErrAccessManagedByGroups
	case "22P02", "23503":
		return ErrIdentityNotFound
	case "23505":
		switch pgErr.ConstraintName {
		case "user_identifiers_pkey":
			return ErrIdentifierTaken
		case "external_identities_pkey":
			return ErrExternalIdentityLinked
		case "external_identities_user_issuer":
			return ErrAccountHasLink
		case "sso_group_mappings_group":
			return ErrGroupMapped
		case "mfa_factors_credential":
			return ErrPasskeyRegistered
		}
	case "23514":
		if pgErr.ConstraintName == "identity_local_sign_in_needs_sso" {
			return ErrSignInGuard
		}
		return ErrInvalidIdentityInput
	}
	return &IdentityError{Op: op, Code: pgErr.Code}
}

func (p *Postgres) identityTx(ctx context.Context, op string, fn func(tx pgx.Tx) error) error {
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return identityFailure(op, err)
	}
	defer tx.Rollback(ctx)
	if err := fn(tx); err != nil {
		return identityFailure(op, err)
	}
	return identityFailure(op, tx.Commit(ctx))
}

func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func scanUser(row pgx.Row) (User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Username, &u.UsernameNormalized, &u.Email, &u.EmailNormalized, &u.EmailVerifiedAt, &u.DisplayName, &u.Role, &u.CanApprove, &u.Status, &u.CreatedAt, &u.UpdatedAt, &u.DisabledAt)
	return u, err
}

func scanFactor(row pgx.Row) (MFAFactor, error) {
	var f MFAFactor
	var count int64
	err := row.Scan(&f.ID, &f.UserID, &f.Type, &f.Label, &f.CredentialID, &f.PublicKey, &count, &f.ConfirmedAt, &f.LastUsedAt, &f.CreatedAt, &f.RelyingParty, &f.Transports, &f.BackupEligible, &f.BackedUp)
	f.SignCount = uint32(count)
	return f, err
}

func scanSession(row pgx.Row) (Session, error) {
	var s Session
	err := row.Scan(&s.ID, &s.UserID, &s.AuthMethod, &s.MFAState, &s.CreatedAt, &s.LastSeenAt, &s.IdleExpiresAt, &s.AbsoluteExpiresAt, &s.LastStrongAuthAt, &s.RevokedAt, &s.RevokedReason)
	return s, err
}

func scanToken(row pgx.Row) (OneTimeToken, error) {
	var t OneTimeToken
	err := row.Scan(&t.ID, &t.Purpose, &t.UserID, &t.CreatedAt, &t.ExpiresAt, &t.UsedAt, &t.RevokedAt)
	return t, err
}

func scanInvitation(row pgx.Row) (Invitation, error) {
	var i Invitation
	err := row.Scan(&i.ID, &i.Email, &i.Role, &i.CanApprove, &i.InvitedBy, &i.Status, &i.TokenID, &i.CreatedAt, &i.AcceptedAt, &i.AcceptedUserID, &i.RevokedAt)
	return i, err
}

func insertUser(ctx context.Context, q identityQuerier, input NewUser, now time.Time) (User, error) {
	if err := validateRole(input.Role); err != nil {
		return User{}, err
	}
	username, usernameNormalized, err := NormalizeUsername(input.Username)
	if err != nil {
		return User{}, err
	}
	email, emailNormalized, err := NormalizeEmail(input.Email)
	if err != nil {
		return User{}, err
	}
	displayName := strings.TrimSpace(input.DisplayName)
	if len(displayName) > 128 {
		return User{}, fmt.Errorf("%w: display name is longer than 128 bytes", ErrInvalidIdentityInput)
	}
	var verified *time.Time
	if input.EmailVerified {
		verified = &now
	}
	return scanUser(q.QueryRow(ctx, `INSERT INTO users (username, username_normalized, email, email_normalized, email_verified_at, display_name, role, can_approve, status, created_at, updated_at)
        VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'active', $9, $9) RETURNING `+userColumns,
		username, usernameNormalized, email, emailNormalized, verified, displayName, input.Role, input.CanApprove, now))
}

func setPasswordHash(ctx context.Context, q identityQuerier, userID, hash string, now time.Time) error {
	if err := validatePasswordHash(hash); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `INSERT INTO password_credentials (user_id, hash, changed_at) VALUES ($1, $2, $3)
        ON CONFLICT (user_id) DO UPDATE SET hash = EXCLUDED.hash, changed_at = EXCLUDED.changed_at`, userID, hash, now)
	return err
}

func consumeToken(ctx context.Context, q identityQuerier, purpose string, hash []byte, now time.Time) (OneTimeToken, error) {
	if err := validateTokenHash(hash); err != nil {
		return OneTimeToken{}, ErrSingleUseInvalid
	}
	// One conditional UPDATE: of any number of simultaneous calls, exactly one
	// finds the row still unused and changes it.
	token, err := scanToken(q.QueryRow(ctx, `UPDATE one_time_tokens SET used_at = $3
        WHERE token_hash = $1 AND purpose = $2 AND used_at IS NULL AND revoked_at IS NULL AND expires_at > $3
        RETURNING `+singleUseColumns, hash, purpose, now))
	if errors.Is(err, pgx.ErrNoRows) {
		return OneTimeToken{}, ErrSingleUseInvalid
	}
	return token, err
}

func insertToken(ctx context.Context, q identityQuerier, input NewOneTimeToken, now time.Time) (OneTimeToken, error) {
	switch input.Purpose {
	case PurposeSetup, PurposeInvitation:
		if input.UserID != "" {
			return OneTimeToken{}, fmt.Errorf("%w: %s tokens do not belong to a user", ErrInvalidIdentityInput, input.Purpose)
		}
	case PurposeEmailVerification, PurposeReset:
		if input.UserID == "" {
			return OneTimeToken{}, fmt.Errorf("%w: %s tokens need a user", ErrInvalidIdentityInput, input.Purpose)
		}
	default:
		return OneTimeToken{}, fmt.Errorf("%w: unknown token purpose", ErrInvalidIdentityInput)
	}
	if err := validateTokenHash(input.Hash); err != nil {
		return OneTimeToken{}, err
	}
	if !input.ExpiresAt.After(now) {
		return OneTimeToken{}, fmt.Errorf("%w: token expiry must be in the future", ErrInvalidIdentityInput)
	}
	var user any
	if input.UserID != "" {
		user = input.UserID
	}
	return scanToken(q.QueryRow(ctx, `INSERT INTO one_time_tokens (purpose, token_hash, user_id, created_at, expires_at)
        VALUES ($1, $2, $3, $4, $5) RETURNING `+singleUseColumns, input.Purpose, input.Hash, user, now, input.ExpiresAt.UTC().Truncate(time.Microsecond)))
}

// ---- users ----

func (p *Postgres) CreateUser(ctx context.Context, input NewUser) (User, error) {
	var out User
	err := p.identityTx(ctx, "create user", func(tx pgx.Tx) (err error) {
		out, err = insertUser(ctx, tx, input, p.identityNow())
		return err
	})
	return out, err
}

func (p *Postgres) GetUser(ctx context.Context, id string) (User, error) {
	user, err := scanUser(p.pool.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE id = $1`, id))
	return user, identityFailure("get user", err)
}

func (p *Postgres) FindUser(ctx context.Context, identifier string) (User, error) {
	var normalized string
	var err error
	if strings.Contains(identifier, "@") {
		_, normalized, err = NormalizeEmail(identifier)
	} else {
		_, normalized, err = NormalizeUsername(identifier)
	}
	if err != nil {
		return User{}, ErrIdentityNotFound
	}
	user, err := scanUser(p.pool.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE id = (SELECT user_id FROM user_identifiers WHERE normalized = $1)`, normalized))
	return user, identityFailure("find user", err)
}

func (p *Postgres) UpdateUserAccess(ctx context.Context, id, role string, canApprove bool) (User, error) {
	if err := validateRole(role); err != nil {
		return User{}, err
	}
	var out User
	ctx = withCorrelation(ctx)
	err := p.identityTx(ctx, "update user access", func(tx pgx.Tx) error {
		before, err := scanUser(tx.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE id = $1 FOR UPDATE`, id))
		if err != nil {
			return err
		}
		if err := takeManualAccess(ctx, tx, id); err != nil {
			return err
		}
		out, err = p.applyAccess(ctx, tx, before, role, canApprove)
		return err
	})
	return out, err
}

// applyAccess gives a locked person a role and the approval permission, and
// records what changed.
func (p *Postgres) applyAccess(ctx context.Context, tx pgx.Tx, before User, role string, canApprove bool) (User, error) {
	user, err := scanUser(tx.QueryRow(ctx, `UPDATE users SET role = $2, can_approve = $3, updated_at = $4 WHERE id = $1 RETURNING `+userColumns,
		before.ID, role, canApprove, p.identityNow()))
	if err != nil {
		return User{}, err
	}
	if before.Role != role {
		if err := p.recordIdentity(ctx, tx, audit.EventUserRoleChanged, "", map[string]any{"target_user_id": before.ID, "previous_role": before.Role, "role": role}); err != nil {
			return User{}, err
		}
	}
	// Only an Instance administrator creates and rotates service
	// credentials, so losing that role takes theirs with it.
	if role != RoleAdmin {
		if err := p.revokeServiceCredentialsOf(ctx, tx, before.ID, "owner_lost_access"); err != nil {
			return User{}, err
		}
	}
	if before.CanApprove != canApprove {
		if err := p.recordIdentity(ctx, tx, audit.EventUserApprovalChanged, "", map[string]any{"target_user_id": before.ID, "previous_can_approve": before.CanApprove, "can_approve": canApprove}); err != nil {
			return User{}, err
		}
	}
	return user, nil
}

func (p *Postgres) DisableUser(ctx context.Context, id string) (User, error) {
	var out User
	ctx = withCorrelation(ctx)
	err := p.identityTx(ctx, "disable user", func(tx pgx.Tx) (err error) {
		now := p.identityNow()
		var wasDisabled bool
		if err = tx.QueryRow(ctx, `SELECT status = 'disabled' FROM users WHERE id = $1 FOR UPDATE`, id).Scan(&wasDisabled); err != nil {
			return err
		}
		out, err = scanUser(tx.QueryRow(ctx, `UPDATE users SET status = 'disabled', disabled_at = COALESCE(disabled_at, $2), updated_at = $2 WHERE id = $1 RETURNING `+userColumns, id, now))
		if err != nil {
			return err
		}
		revoked, err := tx.Exec(ctx, `UPDATE auth_sessions SET revoked_at = $2, revoked_reason = 'user_disabled' WHERE user_id = $1 AND revoked_at IS NULL`, id, now)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE one_time_tokens SET revoked_at = $2 WHERE user_id = $1 AND used_at IS NULL AND revoked_at IS NULL`, id, now); err != nil {
			return err
		}
		if err = p.revokeServiceCredentialsOf(ctx, tx, id, "owner_disabled"); err != nil {
			return err
		}
		if wasDisabled {
			return nil
		}
		if err = p.recordIdentity(ctx, tx, audit.EventUserDisabled, "", map[string]any{"target_user_id": id}); err != nil {
			return err
		}
		if revoked.RowsAffected() > 0 {
			return p.recordIdentity(ctx, tx, audit.EventSessionRevoked, "user_disabled", map[string]any{"target_user_id": id, "reason": "user_disabled", "count": int(revoked.RowsAffected())})
		}
		return nil
	})
	return out, err
}

func (p *Postgres) MarkEmailVerified(ctx context.Context, id string) (User, error) {
	var out User
	err := p.identityTx(ctx, "mark email verified", func(tx pgx.Tx) error {
		now := p.identityNow()
		var verified bool
		if err := tx.QueryRow(ctx, `SELECT email_verified_at IS NOT NULL FROM users WHERE id = $1 FOR UPDATE`, id).Scan(&verified); err != nil {
			return err
		}
		user, err := scanUser(tx.QueryRow(ctx, `UPDATE users SET email_verified_at = COALESCE(email_verified_at, $2), updated_at = $2 WHERE id = $1 RETURNING `+userColumns, id, now))
		if err != nil {
			return err
		}
		out = user
		if verified {
			return nil
		}
		return p.recordIdentity(ctx, tx, audit.EventEmailVerified, "", map[string]any{"target_user_id": id})
	})
	return out, err
}

// ---- password credentials ----

func (p *Postgres) SetPasswordHash(ctx context.Context, userID, hash string) error {
	return p.identityTx(ctx, "set password", func(tx pgx.Tx) error {
		if err := setPasswordHash(ctx, tx, userID, hash, p.identityNow()); err != nil {
			return err
		}
		return p.recordIdentity(ctx, tx, audit.EventPassChanged, "", map[string]any{"target_user_id": userID})
	})
}

func (p *Postgres) GetPasswordCredential(ctx context.Context, userID string) (PasswordCredential, error) {
	var c PasswordCredential
	err := p.pool.QueryRow(ctx, `SELECT user_id::text, hash, changed_at FROM password_credentials WHERE user_id = $1`, userID).Scan(&c.UserID, &c.Hash, &c.ChangedAt)
	return c, identityFailure("get password credential", err)
}

// ---- MFA factors ----

func (p *Postgres) AddTOTPFactor(ctx context.Context, userID, label string, secret []byte) (MFAFactor, error) {
	if p.keyring == nil {
		return MFAFactor{}, ErrKeyMissing
	}
	if len(secret) == 0 {
		return MFAFactor{}, fmt.Errorf("%w: a TOTP secret is required", ErrInvalidIdentityInput)
	}
	id, err := newUUID()
	if err != nil {
		return MFAFactor{}, &IdentityError{Op: "add totp factor"}
	}
	keyID, sealed, err := p.keyring.Seal(secret, factorAdditionalData(id, userID))
	if err != nil {
		return MFAFactor{}, identityFailure("add totp factor", err)
	}
	factor, err := scanFactor(p.pool.QueryRow(ctx, `INSERT INTO mfa_factors (id, user_id, type, label, sealed_secret, secret_key_id, created_at)
        VALUES ($1, $2, 'totp', $3, $4, $5, $6) RETURNING `+factorColumns, id, userID, strings.TrimSpace(label), sealed, keyID, p.identityNow()))
	return factor, identityFailure("add totp factor", err)
}

func (p *Postgres) AddPasskeyFactor(ctx context.Context, userID, label string, credentialID, publicKey []byte, signCount uint32) (MFAFactor, error) {
	if len(credentialID) == 0 || len(publicKey) == 0 {
		return MFAFactor{}, fmt.Errorf("%w: a passkey needs a credential id and a public key", ErrInvalidIdentityInput)
	}
	id, err := newUUID()
	if err != nil {
		return MFAFactor{}, &IdentityError{Op: "add passkey factor"}
	}
	factor, err := scanFactor(p.pool.QueryRow(ctx, `INSERT INTO mfa_factors (id, user_id, type, label, credential_id, public_key, sign_count, created_at)
        VALUES ($1, $2, 'passkey', $3, $4, $5, $6, $7) RETURNING `+factorColumns, id, userID, strings.TrimSpace(label), credentialID, publicKey, int64(signCount), p.identityNow()))
	return factor, identityFailure("add passkey factor", err)
}

func (p *Postgres) ListMFAFactors(ctx context.Context, userID string) ([]MFAFactor, error) {
	rows, err := p.pool.Query(ctx, `SELECT `+factorColumns+` FROM mfa_factors WHERE user_id = $1 ORDER BY created_at, id`, userID)
	if err != nil {
		return nil, identityFailure("list mfa factors", err)
	}
	defer rows.Close()
	var out []MFAFactor
	for rows.Next() {
		factor, err := scanFactor(rows)
		if err != nil {
			return nil, identityFailure("list mfa factors", err)
		}
		out = append(out, factor)
	}
	return out, identityFailure("list mfa factors", rows.Err())
}

func (p *Postgres) ConfirmMFAFactor(ctx context.Context, id string) (MFAFactor, error) {
	var out MFAFactor
	err := p.identityTx(ctx, "confirm mfa factor", func(tx pgx.Tx) error {
		var confirmed bool
		if err := tx.QueryRow(ctx, `SELECT confirmed_at IS NOT NULL FROM mfa_factors WHERE id = $1 FOR UPDATE`, id).Scan(&confirmed); err != nil {
			return err
		}
		factor, err := scanFactor(tx.QueryRow(ctx, `UPDATE mfa_factors SET confirmed_at = COALESCE(confirmed_at, $2) WHERE id = $1 RETURNING `+factorColumns, id, p.identityNow()))
		if err != nil {
			return err
		}
		out = factor
		if confirmed {
			return nil
		}
		return p.recordIdentity(ctx, tx, audit.EventMFAFactorAdded, "", map[string]any{"target_user_id": factor.UserID, "factor_type": factor.Type})
	})
	return out, err
}

// RecordMFAFactorUse records a successful use. For a passkey the signature
// counter must go up (or stay zero for an authenticator that has none); a
// counter that does not increase suggests a cloned authenticator and is refused.
func (p *Postgres) RecordMFAFactorUse(ctx context.Context, id string, signCount *uint32) (MFAFactor, error) {
	var counter *int64
	if signCount != nil {
		value := int64(*signCount)
		counter = &value
	}
	factor, err := scanFactor(p.pool.QueryRow(ctx, `UPDATE mfa_factors SET last_used_at = $2, sign_count = COALESCE($3::bigint, sign_count)
        WHERE id = $1 AND ($3::bigint IS NULL OR $3::bigint > sign_count OR ($3::bigint = 0 AND sign_count = 0))
        RETURNING `+factorColumns, id, p.identityNow(), counter))
	if errors.Is(err, pgx.ErrNoRows) {
		var exists bool
		if p.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM mfa_factors WHERE id = $1)`, id).Scan(&exists) == nil && exists {
			return MFAFactor{}, ErrPasskeyCounter
		}
	}
	return factor, identityFailure("record mfa factor use", err)
}

func (p *Postgres) OpenTOTPSecret(ctx context.Context, factorID string) ([]byte, error) {
	if p.keyring == nil {
		return nil, ErrKeyMissing
	}
	var userID, keyID string
	var sealed []byte
	err := p.pool.QueryRow(ctx, `SELECT user_id::text, secret_key_id, sealed_secret FROM mfa_factors WHERE id = $1 AND type = 'totp'`, factorID).Scan(&userID, &keyID, &sealed)
	if err != nil {
		return nil, identityFailure("open totp secret", err)
	}
	return p.keyring.Open(keyID, sealed, factorAdditionalData(factorID, userID))
}

func (p *Postgres) RotateSecretKey(ctx context.Context) (int, error) {
	if p.keyring == nil {
		return 0, ErrKeyMissing
	}
	rotated := 0
	err := p.identityTx(ctx, "rotate secret key", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id::text, user_id::text, secret_key_id, sealed_secret FROM mfa_factors WHERE type = 'totp' ORDER BY id FOR UPDATE`)
		if err != nil {
			return err
		}
		type sealedFactor struct {
			id, userID, keyID string
			sealed            []byte
		}
		var factors []sealedFactor
		for rows.Next() {
			var f sealedFactor
			if err := rows.Scan(&f.id, &f.userID, &f.keyID, &f.sealed); err != nil {
				rows.Close()
				return err
			}
			factors = append(factors, f)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, f := range factors {
			if f.keyID == p.keyring.PrimaryID() {
				continue
			}
			aad := factorAdditionalData(f.id, f.userID)
			plaintext, err := p.keyring.Open(f.keyID, f.sealed, aad)
			if err != nil {
				return err
			}
			keyID, sealed, err := p.keyring.Seal(plaintext, aad)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE mfa_factors SET sealed_secret = $2, secret_key_id = $3 WHERE id = $1`, f.id, sealed, keyID); err != nil {
				return err
			}
			rotated++
		}
		emails, err := p.rotateEmailKeys(ctx, tx)
		rotated += emails
		return err
	})
	if err != nil {
		return 0, err
	}
	return rotated, nil
}

// ---- recovery codes ----

func (p *Postgres) ReplaceRecoveryCodes(ctx context.Context, userID string, codes []RecoveryCodeHash) (string, error) {
	if err := validateRecoveryCodes(codes); err != nil {
		return "", err
	}
	var setID string
	err := p.identityTx(ctx, "replace recovery codes", func(tx pgx.Tx) (err error) {
		setID, err = p.storeRecoveryCodes(ctx, tx, userID, codes)
		return err
	})
	return setID, err
}

func validateRecoveryCodes(codes []RecoveryCodeHash) error {
	if len(codes) == 0 || len(codes) > 32 {
		return fmt.Errorf("%w: a recovery code set holds 1 to 32 codes", ErrInvalidIdentityInput)
	}
	for _, code := range codes {
		if len(code.Salt) < 16 || len(code.Hash) != 32 {
			return ErrInvalidCredential
		}
	}
	return nil
}

// storeRecoveryCodes revokes the unused codes of the person's earlier set and
// stores the new one, inside the caller's transaction.
func (p *Postgres) storeRecoveryCodes(ctx context.Context, tx pgx.Tx, userID string, codes []RecoveryCodeHash) (string, error) {
	setID, err := newUUID()
	if err != nil {
		return "", &IdentityError{Op: "replace recovery codes"}
	}
	now := p.identityNow()
	replaced, err := tx.Exec(ctx, `UPDATE recovery_codes SET revoked_at = $2 WHERE user_id = $1 AND used_at IS NULL AND revoked_at IS NULL`, userID, now)
	if err != nil {
		return "", err
	}
	for _, code := range codes {
		if _, err := tx.Exec(ctx, `INSERT INTO recovery_codes (user_id, set_id, salt, code_hash, created_at) VALUES ($1, $2, $3, $4, $5)`, userID, setID, code.Salt, code.Hash, now); err != nil {
			return "", err
		}
	}
	event := audit.EventMFACodesGenerated
	if replaced.RowsAffected() > 0 {
		event = audit.EventMFACodesReplaced
	}
	// Only the number of codes is recorded, never a code or its hash.
	return setID, p.recordIdentity(ctx, tx, event, "", map[string]any{"target_user_id": userID, "count": len(codes)})
}

func (p *Postgres) ListUnusedRecoveryCodes(ctx context.Context, userID string) ([]RecoveryCode, error) {
	rows, err := p.pool.Query(ctx, `SELECT id::text, user_id::text, set_id::text, salt, code_hash, created_at FROM recovery_codes
        WHERE user_id = $1 AND used_at IS NULL AND revoked_at IS NULL ORDER BY created_at, id`, userID)
	if err != nil {
		return nil, identityFailure("list recovery codes", err)
	}
	defer rows.Close()
	var out []RecoveryCode
	for rows.Next() {
		var code RecoveryCode
		if err := rows.Scan(&code.ID, &code.UserID, &code.SetID, &code.Salt, &code.Hash, &code.CreatedAt); err != nil {
			return nil, identityFailure("list recovery codes", err)
		}
		out = append(out, code)
	}
	return out, identityFailure("list recovery codes", rows.Err())
}

func (p *Postgres) UseRecoveryCode(ctx context.Context, id string) error {
	return p.identityTx(ctx, "use recovery code", func(tx pgx.Tx) error {
		var userID string
		err := tx.QueryRow(ctx, `UPDATE recovery_codes SET used_at = $2 WHERE id = $1 AND used_at IS NULL AND revoked_at IS NULL RETURNING user_id::text`, id, p.identityNow()).Scan(&userID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrRecoveryCodeUsed
		}
		if err != nil {
			return err
		}
		return p.recordIdentity(ctx, tx, audit.EventMFARecoveryUsed, "", map[string]any{"target_user_id": userID})
	})
}

// ---- sessions ----

func (p *Postgres) CreateSession(ctx context.Context, input NewSession) (Session, error) {
	if err := validateTokenHash(input.TokenHash); err != nil {
		return Session{}, err
	}
	if input.AuthMethod != AuthLocal && input.AuthMethod != AuthOIDC {
		return Session{}, fmt.Errorf("%w: unknown authentication method", ErrInvalidIdentityInput)
	}
	if input.MFAState != MFANotRequired && input.MFAState != MFAPending && input.MFAState != MFAVerified {
		return Session{}, fmt.Errorf("%w: unknown MFA state", ErrInvalidIdentityInput)
	}
	now := p.identityNow()
	idle, absolute := input.IdleExpiresAt.UTC().Truncate(time.Microsecond), input.AbsoluteExpiresAt.UTC().Truncate(time.Microsecond)
	if !absolute.After(now) || idle.After(absolute) || !idle.After(now) {
		return Session{}, fmt.Errorf("%w: session expiry must be in the future and the idle expiry no later than the absolute expiry", ErrInvalidIdentityInput)
	}
	var strong *time.Time
	if input.StrongAuth {
		strong = &now
	}
	var session Session
	err := p.identityTx(ctx, "create session", func(tx pgx.Tx) (err error) {
		if input.SSO != nil {
			if err = checkSSOProof(ctx, tx, input.UserID, *input.SSO); err != nil {
				return err
			}
		}
		if input.CredentialChangedAt != nil {
			// The lock makes a password change wait, so its revocation sees this
			// session; if the change came first, the time no longer matches.
			var changed time.Time
			if err = tx.QueryRow(ctx, `SELECT changed_at FROM password_credentials WHERE user_id = $1 FOR SHARE`, input.UserID).Scan(&changed); err != nil {
				return err
			}
			if !changed.Equal(*input.CredentialChangedAt) {
				return ErrCredentialChanged
			}
		}
		// Only an active account can start a session.
		session, err = scanSession(tx.QueryRow(ctx, `INSERT INTO auth_sessions (token_hash, user_id, auth_method, mfa_state, created_at, last_seen_at, idle_expires_at, absolute_expires_at, last_strong_auth_at)
        SELECT $1::bytea, u.id, $3::text, $4::text, $5::timestamptz, $5::timestamptz, $6::timestamptz, $7::timestamptz, $8::timestamptz FROM users u WHERE u.id = $2 AND u.status = 'active'
        RETURNING `+sessionColumns, input.TokenHash, input.UserID, input.AuthMethod, input.MFAState, now, idle, absolute, strong))
		return err
	})
	return session, err
}

// GetSessionByTokenHash returns a session only while it is usable: a revoked or
// expired session reports ErrSessionInactive, an unknown one ErrIdentityNotFound.
func (p *Postgres) GetSessionByTokenHash(ctx context.Context, hash []byte) (Session, error) {
	if err := validateTokenHash(hash); err != nil {
		return Session{}, ErrIdentityNotFound
	}
	session, err := scanSession(p.pool.QueryRow(ctx, `SELECT `+sessionColumns+` FROM auth_sessions WHERE token_hash = $1`, hash))
	if err != nil {
		return Session{}, identityFailure("get session", err)
	}
	now := p.identityNow()
	if session.RevokedAt != nil || !session.IdleExpiresAt.After(now) || !session.AbsoluteExpiresAt.After(now) {
		return Session{}, ErrSessionInactive
	}
	return session, nil
}

func (p *Postgres) TouchSession(ctx context.Context, id string, idleExpiresAt time.Time) (Session, error) {
	now := p.identityNow()
	session, err := scanSession(p.pool.QueryRow(ctx, `UPDATE auth_sessions SET last_seen_at = $2, idle_expires_at = LEAST($3, absolute_expires_at)
        WHERE id = $1 AND revoked_at IS NULL AND idle_expires_at > $2 AND absolute_expires_at > $2 RETURNING `+sessionColumns,
		id, now, idleExpiresAt.UTC().Truncate(time.Microsecond)))
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, ErrSessionInactive
	}
	return session, identityFailure("touch session", err)
}

func (p *Postgres) UpdateSessionAuth(ctx context.Context, id, mfaState string, strongAuth bool) (Session, error) {
	if mfaState != MFANotRequired && mfaState != MFAPending && mfaState != MFAVerified {
		return Session{}, fmt.Errorf("%w: unknown MFA state", ErrInvalidIdentityInput)
	}
	now := p.identityNow()
	session, err := scanSession(p.pool.QueryRow(ctx, `UPDATE auth_sessions SET mfa_state = $2, last_strong_auth_at = CASE WHEN $3 THEN $4 ELSE last_strong_auth_at END
        WHERE id = $1 AND revoked_at IS NULL AND idle_expires_at > $4 AND absolute_expires_at > $4 RETURNING `+sessionColumns, id, mfaState, strongAuth, now))
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, ErrSessionInactive
	}
	return session, identityFailure("update session", err)
}

func validateRevocationReason(reason string) error {
	if reason == "" || len(reason) > 64 {
		return fmt.Errorf("%w: a revocation reason of 1 to 64 characters is required", ErrInvalidIdentityInput)
	}
	return nil
}

func (p *Postgres) RevokeSession(ctx context.Context, id, reason string) error {
	if err := validateRevocationReason(reason); err != nil {
		return err
	}
	return p.identityTx(ctx, "revoke session", func(tx pgx.Tx) error {
		var userID string
		var ended bool
		if err := tx.QueryRow(ctx, `SELECT user_id::text, revoked_at IS NOT NULL FROM auth_sessions WHERE id = $1 FOR UPDATE`, id).Scan(&userID, &ended); err != nil {
			return err
		}
		if ended {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE auth_sessions SET revoked_at = $2, revoked_reason = $3 WHERE id = $1`, id, p.identityNow(), reason); err != nil {
			return err
		}
		// Signing out is recorded once, as a sign-out, by the request that did it.
		if reason == "sign_out" {
			return nil
		}
		return p.recordIdentity(ctx, tx, audit.EventSessionRevoked, "", map[string]any{"target_user_id": userID, "reason": reason, "count": 1})
	})
}

func (p *Postgres) RevokeUserSessions(ctx context.Context, userID, reason string) (int, error) {
	if err := validateRevocationReason(reason); err != nil {
		return 0, err
	}
	var count int
	err := p.identityTx(ctx, "revoke user sessions", func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE auth_sessions SET revoked_at = $2, revoked_reason = $3 WHERE user_id = $1 AND revoked_at IS NULL`, userID, p.identityNow(), reason)
		if err != nil {
			return err
		}
		count = int(tag.RowsAffected())
		if count == 0 {
			return nil
		}
		return p.recordIdentity(ctx, tx, audit.EventSessionRevoked, "", map[string]any{"target_user_id": userID, "reason": reason, "count": count})
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// ---- external identities ----

func (p *Postgres) LinkExternalIdentity(ctx context.Context, issuer, subject, userID string) (ExternalIdentity, error) {
	var out ExternalIdentity
	err := p.identityTx(ctx, "link external identity", func(tx pgx.Tx) (err error) {
		if out, err = linkExternalIdentity(ctx, tx, issuer, subject, userID, p.identityNow()); err != nil {
			return err
		}
		// The issuer and subject identify a person at another service, so only the user is recorded.
		return p.recordIdentity(ctx, tx, audit.EventSSOIdentityLinked, "", map[string]any{"target_user_id": userID, "method": "sso"})
	})
	return out, err
}

func linkExternalIdentity(ctx context.Context, q identityQuerier, issuer, subject, userID string, now time.Time) (ExternalIdentity, error) {
	issuer, subject = strings.TrimSpace(issuer), strings.TrimSpace(subject)
	if issuer == "" || subject == "" {
		return ExternalIdentity{}, fmt.Errorf("%w: an issuer and a subject are required", ErrInvalidIdentityInput)
	}
	var out ExternalIdentity
	err := q.QueryRow(ctx, `INSERT INTO external_identities (issuer, subject, user_id, linked_at) VALUES ($1, $2, $3, $4) RETURNING issuer, subject, user_id::text, linked_at`,
		issuer, subject, userID, now).Scan(&out.Issuer, &out.Subject, &out.UserID, &out.LinkedAt)
	return out, identityFailure("link external identity", err)
}

func (p *Postgres) FindExternalIdentity(ctx context.Context, issuer, subject string) (ExternalIdentity, error) {
	var out ExternalIdentity
	err := p.pool.QueryRow(ctx, `SELECT issuer, subject, user_id::text, linked_at FROM external_identities WHERE issuer = $1 AND subject = $2`, issuer, subject).
		Scan(&out.Issuer, &out.Subject, &out.UserID, &out.LinkedAt)
	return out, identityFailure("find external identity", err)
}

// ---- one-time tokens ----

func (p *Postgres) CreateOneTimeToken(ctx context.Context, input NewOneTimeToken) (OneTimeToken, error) {
	var out OneTimeToken
	err := p.identityTx(ctx, "create token", func(tx pgx.Tx) error {
		now := p.identityNow()
		if input.Purpose == PurposeSetup {
			// The lock makes simultaneous requests replace each other in turn.
			var completed *time.Time
			if err := tx.QueryRow(ctx, `SELECT setup_completed_at FROM identity_instance FOR UPDATE`).Scan(&completed); err != nil {
				return err
			}
			if completed != nil {
				return ErrSetupCompleted
			}
			// A new setup token replaces any earlier one that is still live.
			if _, err := tx.Exec(ctx, `UPDATE one_time_tokens SET revoked_at = $1 WHERE purpose = 'setup' AND used_at IS NULL AND revoked_at IS NULL`, now); err != nil {
				return err
			}
		}
		token, err := insertToken(ctx, tx, input, now)
		if err != nil {
			return err
		}
		out = token
		if input.Purpose == PurposeSetup {
			return p.recordIdentity(ctx, tx, audit.EventSetupCodeIssued, "", nil)
		}
		return nil
	})
	return out, err
}

func (p *Postgres) GetOneTimeToken(ctx context.Context, purpose string, hash []byte) (OneTimeToken, error) {
	if err := validateTokenHash(hash); err != nil {
		return OneTimeToken{}, ErrIdentityNotFound
	}
	token, err := scanToken(p.pool.QueryRow(ctx, `SELECT `+singleUseColumns+` FROM one_time_tokens WHERE token_hash = $1 AND purpose = $2`, hash, purpose))
	return token, identityFailure("get token", err)
}

func (p *Postgres) ConsumeOneTimeToken(ctx context.Context, purpose string, hash []byte) (OneTimeToken, error) {
	token, err := consumeToken(ctx, p.pool, purpose, hash, p.identityNow())
	return token, identityFailure("consume token", err)
}

// ---- invitations ----

func (p *Postgres) CreateInvitation(ctx context.Context, input NewInvitation) (Invitation, error) {
	if err := validateRole(input.Role); err != nil {
		return Invitation{}, err
	}
	email, normalized, err := NormalizeEmail(input.Email)
	if err != nil {
		return Invitation{}, err
	}
	var out Invitation
	ctx = withCorrelation(ctx)
	err = p.identityTx(ctx, "create invitation", func(tx pgx.Tx) error {
		now := p.identityNow()
		var taken bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM user_identifiers WHERE normalized = $1)`, normalized).Scan(&taken); err != nil {
			return err
		}
		if taken {
			return ErrIdentifierTaken
		}
		// Inviting the same address again replaces the earlier pending invitation.
		if _, err := tx.Exec(ctx, `UPDATE one_time_tokens SET revoked_at = $2 WHERE used_at IS NULL AND revoked_at IS NULL
            AND id IN (SELECT token_id FROM invitations WHERE email_normalized = $1 AND status = 'pending')`, normalized, now); err != nil {
			return err
		}
		replaced, err := tx.Query(ctx, `UPDATE invitations SET status = 'revoked', revoked_at = $2 WHERE email_normalized = $1 AND status = 'pending' RETURNING id::text`, normalized, now)
		if err != nil {
			return err
		}
		var earlier []string
		for replaced.Next() {
			var earlierID string
			if err := replaced.Scan(&earlierID); err != nil {
				replaced.Close()
				return err
			}
			earlier = append(earlier, earlierID)
		}
		replaced.Close()
		if err := replaced.Err(); err != nil {
			return err
		}
		for _, earlierID := range earlier {
			if err := p.recordIdentity(ctx, tx, audit.EventInvitationCancelled, "invitation_replaced", map[string]any{"target": earlierID}); err != nil {
				return err
			}
		}
		token, err := insertToken(ctx, tx, NewOneTimeToken{Purpose: PurposeInvitation, Hash: input.TokenHash, ExpiresAt: input.ExpiresAt}, now)
		if err != nil {
			return err
		}
		out, err = scanInvitation(tx.QueryRow(ctx, `INSERT INTO invitations (email, email_normalized, role, can_approve, invited_by, token_id, created_at)
            VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING `+inviteColumns, email, normalized, input.Role, input.CanApprove, input.InvitedBy, token.ID, now))
		if err != nil {
			return err
		}
		// The invited address is personal data and is not copied into the audit history.
		return p.recordIdentity(ctx, tx, audit.EventInvitationCreated, "", map[string]any{"target": out.ID, "role": input.Role, "can_approve": input.CanApprove})
	})
	return out, err
}

func (p *Postgres) GetInvitation(ctx context.Context, id string) (Invitation, error) {
	invitation, err := scanInvitation(p.pool.QueryRow(ctx, `SELECT `+inviteColumns+` FROM invitations WHERE id = $1`, id))
	return invitation, identityFailure("get invitation", err)
}

func (p *Postgres) RevokeInvitation(ctx context.Context, id string) (Invitation, error) {
	var out Invitation
	err := p.identityTx(ctx, "revoke invitation", func(tx pgx.Tx) error {
		now := p.identityNow()
		invitation, err := scanInvitation(tx.QueryRow(ctx, `UPDATE invitations SET status = 'revoked', revoked_at = $2 WHERE id = $1 AND status = 'pending' RETURNING `+inviteColumns, id, now))
		if errors.Is(err, pgx.ErrNoRows) {
			var exists bool
			if tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM invitations WHERE id = $1)`, id).Scan(&exists) == nil && exists {
				return ErrInvitationUnavailable
			}
			return ErrIdentityNotFound
		}
		if err != nil {
			return err
		}
		if invitation.TokenID != "" {
			if _, err := tx.Exec(ctx, `UPDATE one_time_tokens SET revoked_at = $2 WHERE id = $1 AND used_at IS NULL AND revoked_at IS NULL`, invitation.TokenID, now); err != nil {
				return err
			}
		}
		out = invitation
		return p.recordIdentity(ctx, tx, audit.EventInvitationCancelled, "", map[string]any{"target": invitation.ID})
	})
	return out, err
}

func (p *Postgres) AcceptInvitation(ctx context.Context, input AcceptInvitationInput) (User, error) {
	if (input.PasswordHash != "") == (input.External != nil) {
		return User{}, fmt.Errorf("%w: give either a password hash or an external identity", ErrInvalidIdentityInput)
	}
	if input.PasswordHash != "" {
		if err := validatePasswordHash(input.PasswordHash); err != nil {
			return User{}, err
		}
	}
	var out User
	ctx = withCorrelation(ctx)
	err := p.identityTx(ctx, "accept invitation", func(tx pgx.Tx) error {
		now := p.identityNow()
		token, err := consumeToken(ctx, tx, PurposeInvitation, input.TokenHash, now)
		if err != nil {
			return err
		}
		invitation, err := scanInvitation(tx.QueryRow(ctx, `SELECT `+inviteColumns+` FROM invitations WHERE token_id = $1 AND status = 'pending' FOR UPDATE`, token.ID))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInvitationUnavailable
		}
		if err != nil {
			return err
		}
		out, err = insertUser(ctx, tx, NewUser{Username: input.Username, Email: invitation.Email, DisplayName: input.DisplayName, Role: invitation.Role, CanApprove: invitation.CanApprove}, now)
		if err != nil {
			return err
		}
		if input.PasswordHash != "" {
			if err := setPasswordHash(ctx, tx, out.ID, input.PasswordHash, now); err != nil {
				return err
			}
		} else if _, err := linkExternalIdentity(ctx, tx, input.External.Issuer, input.External.Subject, out.ID, now); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE invitations SET status = 'accepted', accepted_at = $2, accepted_user_id = $3 WHERE id = $1`, invitation.ID, now, out.ID); err != nil {
			return err
		}
		// Nobody is signed in yet, so the new person is the actor.
		actx := actedBy(ctx, out.ID)
		method := "local"
		if input.External != nil {
			method = "sso"
			if err = p.recordIdentity(actx, tx, audit.EventSSOIdentityLinked, "", map[string]any{"target_user_id": out.ID, "method": method}); err != nil {
				return err
			}
		}
		return p.recordIdentity(actx, tx, audit.EventInvitationAccepted, "", map[string]any{"target": invitation.ID, "target_user_id": out.ID, "role": out.Role, "can_approve": out.CanApprove, "method": method})
	})
	return out, err
}

// ---- instance state and first administrator ----

func (p *Postgres) GetIdentityInstance(ctx context.Context) (IdentityInstance, error) {
	return readIdentityInstance(ctx, p.pool)
}

func readIdentityInstance(ctx context.Context, q identityQuerier) (IdentityInstance, error) {
	var out IdentityInstance
	var settings []byte
	err := q.QueryRow(ctx, `SELECT setup_completed_at, local_sign_in_enabled, sso_verified_at, sign_in_settings, updated_at FROM identity_instance`).
		Scan(&out.SetupCompletedAt, &out.LocalSignInEnabled, &out.SSOVerifiedAt, &settings, &out.UpdatedAt)
	out.SignInSettings = json.RawMessage(settings)
	return out, identityFailure("read identity instance", err)
}

func (p *Postgres) CreateFirstAdministrator(ctx context.Context, input FirstAdministrator) (User, error) {
	if err := validatePasswordHash(input.PasswordHash); err != nil {
		return User{}, err
	}
	var out User
	ctx = withCorrelation(ctx)
	err := p.identityTx(ctx, "create first administrator", func(tx pgx.Tx) error {
		now := p.identityNow()
		// Lock the instance row so concurrent setup attempts run one at a time.
		var completed *time.Time
		if err := tx.QueryRow(ctx, `SELECT setup_completed_at FROM identity_instance FOR UPDATE`).Scan(&completed); err != nil {
			return err
		}
		if completed != nil {
			return ErrSetupCompleted
		}
		if _, err := consumeToken(ctx, tx, PurposeSetup, input.SetupTokenHash, now); err != nil {
			return err
		}
		user, err := insertUser(ctx, tx, NewUser{Username: input.Username, Email: input.Email, DisplayName: input.DisplayName, Role: RoleAdmin, CanApprove: true}, now)
		if err != nil {
			return err
		}
		if err := setPasswordHash(ctx, tx, user.ID, input.PasswordHash, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE identity_instance SET setup_completed_at = $1, updated_at = $1`, now); err != nil {
			return err
		}
		// The person holding the setup token is the actor until a session exists.
		actx := actedBy(ctx, user.ID)
		if err := p.recordIdentity(actx, tx, audit.EventSetupCodeConsumed, "", nil); err != nil {
			return err
		}
		if err := p.recordIdentity(actx, tx, audit.EventFirstAdminCreated, "", map[string]any{"target_user_id": user.ID, "role": RoleAdmin}); err != nil {
			return err
		}
		out = user
		return nil
	})
	return out, err
}

func (p *Postgres) UpdateSignInSettings(ctx context.Context, localSignInEnabled bool, settings json.RawMessage) (IdentityInstance, error) {
	if len(settings) == 0 {
		settings = json.RawMessage(`{}`)
	}
	var object map[string]json.RawMessage
	if len(settings) > 64<<10 || json.Unmarshal(settings, &object) != nil {
		return IdentityInstance{}, fmt.Errorf("%w: sign-in settings must be a JSON object of at most 64 KiB", ErrInvalidIdentityInput)
	}
	var out IdentityInstance
	err := p.identityTx(ctx, "update sign-in settings", func(tx pgx.Tx) error {
		var wasLocal bool
		var previous []byte
		if err := tx.QueryRow(ctx, `SELECT local_sign_in_enabled, sign_in_settings FROM identity_instance FOR UPDATE`).Scan(&wasLocal, &previous); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE identity_instance SET local_sign_in_enabled = $1, sign_in_settings = $2, updated_at = $3`, localSignInEnabled, []byte(settings), p.identityNow()); err != nil {
			return err
		}
		var err error
		out, err = readIdentityInstance(ctx, tx)
		if err != nil {
			return err
		}
		// Only the names of what changed are recorded. The settings can hold
		// provider details, and the audit history must not.
		var changed []string
		if wasLocal != localSignInEnabled {
			changed = append(changed, "local_sign_in")
		}
		if !sameSettingsJSON(previous, out.SignInSettings) {
			changed = append(changed, "provider_settings")
		}
		if len(changed) == 0 {
			return nil
		}
		return p.recordIdentity(ctx, tx, audit.EventSSOSettingsChanged, "", map[string]any{"changed_fields": changed})
	})
	return out, err
}

func (p *Postgres) RecordSSOVerified(ctx context.Context) (IdentityInstance, error) {
	var out IdentityInstance
	err := p.identityTx(ctx, "record sso verified", func(tx pgx.Tx) error {
		now := p.identityNow()
		var verified bool
		if err := tx.QueryRow(ctx, `SELECT sso_verified_at IS NOT NULL FROM identity_instance FOR UPDATE`).Scan(&verified); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE identity_instance SET sso_verified_at = $1, updated_at = $1`, now); err != nil {
			return err
		}
		var err error
		out, err = readIdentityInstance(ctx, tx)
		if err != nil || verified {
			return err
		}
		// Each call moves the time, but only the first is an event of its own.
		return p.recordIdentity(ctx, tx, audit.EventSSOTested, "sso_first_verified", nil)
	})
	return out, err
}

// ---- maintenance ----

func (p *Postgres) PurgeExpiredIdentity(ctx context.Context, before time.Time) (IdentityPurge, error) {
	before = before.UTC().Truncate(time.Microsecond)
	var out IdentityPurge
	err := p.identityTx(ctx, "purge expired identity records", func(tx pgx.Tx) error {
		tokens, err := tx.Exec(ctx, `DELETE FROM one_time_tokens WHERE expires_at < $1 OR used_at < $1 OR revoked_at < $1`, before)
		if err != nil {
			return err
		}
		// An unconfirmed setup cannot be confirmed after its short window, so it is
		// not kept for the longer retention of the records above.
		enrolments, err := tx.Exec(ctx, `DELETE FROM mfa_factors WHERE confirmed_at IS NULL AND created_at < $1`, p.identityNow().Add(-EnrolmentLifetime))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM passkey_challenges WHERE expires_at <= $1`, p.identityNow()); err != nil {
			return err
		}
		sessions, err := tx.Exec(ctx, `DELETE FROM auth_sessions WHERE absolute_expires_at < $1 OR idle_expires_at < $1 OR revoked_at < $1`, before)
		if err != nil {
			return err
		}
		limits, err := tx.Exec(ctx, `DELETE FROM attempt_limits WHERE keep_until < $1`, p.identityNow())
		if err != nil {
			return err
		}
		out = IdentityPurge{OneTime: int(tokens.RowsAffected()), Sessions: int(sessions.RowsAffected()), Limits: int(limits.RowsAffected()), Enrolments: int(enrolments.RowsAffected())}
		return nil
	})
	return out, err
}

// sameSettingsJSON reports whether two JSON documents mean the same thing, whatever
// their key order or spacing.
func sameSettingsJSON(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return string(a) == string(b)
	}
	return reflect.DeepEqual(x, y)
}
