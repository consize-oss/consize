package store

import (
	"bytes"
	"context"
	"errors"
	"slices"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/jackc/pgx/v5"
)

const ssoColumns = `display_name, issuer_url, client_id, COALESCE(credential_key_id, ''), sealed_credential, COALESCE(credential_env, ''), scopes, group_claim, ca_certificate,
	uninvited_access, default_role, enabled, revision, COALESCE(tested_revision, 0), tested_at, tested_callback, tested_credential, enabled_callback, enabled_at, updated_at`

func scanSSOProvider(row pgx.Row) (SSOProvider, error) {
	var p SSOProvider
	err := row.Scan(&p.DisplayName, &p.IssuerURL, &p.ClientID, &p.CredentialKeyID, &p.SealedCredential, &p.CredentialEnv, &p.Scopes, &p.GroupClaim, &p.CACertificate,
		&p.UninvitedAccess, &p.DefaultRole, &p.Enabled, &p.Revision, &p.TestedRevision, &p.TestedAt, &p.TestedCallback, &p.TestedCredential, &p.EnabledCallback, &p.EnabledAt, &p.UpdatedAt)
	return p, err
}

func (p *Postgres) GetSSOProvider(ctx context.Context) (SSOProvider, error) {
	out, err := scanSSOProvider(p.pool.QueryRow(ctx, `SELECT `+ssoColumns+` FROM sso_provider`))
	if errors.Is(err, pgx.ErrNoRows) {
		return SSOProvider{}, ErrNotFound
	}
	return out, err
}

func (p *Postgres) UpdateSSOProvider(ctx context.Context, change func(*SSOProvider) (SSOProvider, error)) (SSOProvider, error) {
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return SSOProvider{}, err
	}
	defer tx.Rollback(ctx)
	// An advisory lock also covers the first save, when there is no row to lock.
	if _, err := tx.Exec(ctx, lockProvider); err != nil {
		return SSOProvider{}, err
	}
	ctx = withCorrelation(ctx)
	var current *SSOProvider
	stored, err := scanSSOProvider(tx.QueryRow(ctx, `SELECT `+ssoColumns+` FROM sso_provider`))
	switch {
	case err == nil:
		// A copy, so that what was stored can still be compared afterwards.
		seen := stored
		current = &seen
	case !errors.Is(err, pgx.ErrNoRows):
		return SSOProvider{}, err
	}
	next, err := change(current)
	if err != nil {
		return SSOProvider{}, err
	}
	if current != nil && (next.Revision != current.Revision || current.Enabled && !next.Enabled) {
		var local bool
		// The lock keeps local sign-in from being disabled while this commits.
		if err := tx.QueryRow(ctx, `SELECT local_sign_in_enabled FROM identity_instance FOR UPDATE`).Scan(&local); err != nil {
			return SSOProvider{}, err
		}
		if !local {
			return SSOProvider{}, ErrSSORequired
		}
		if next.Revision != current.Revision {
			if _, err := tx.Exec(ctx, `UPDATE identity_instance SET sso_verified_at = NULL`); err != nil {
				return SSOProvider{}, err
			}
		}
	}
	// Turning the provider off, or pointing at another issuer, strands everyone
	// who has no password.
	if current != nil && (current.Enabled && !next.Enabled || current.IssuerURL != next.IssuerURL) {
		// People are locked first, as everywhere else. They lose what the old
		// provider gave them.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE access_source = 'sso' ORDER BY id FOR UPDATE`); err != nil {
			return SSOProvider{}, err
		}
		// The lock the users table takes before an administrator is disabled or
		// demoted, so the count below cannot change under it.
		if _, err := tx.Exec(ctx, lockAdministrators); err != nil {
			return SSOProvider{}, err
		}
		var stranded bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users u JOIN external_identities e ON e.user_id = u.id WHERE u.status = 'active' AND u.role = 'admin' AND e.issuer = $1)
			AND NOT EXISTS (SELECT 1 FROM users u JOIN password_credentials c ON c.user_id = u.id WHERE u.status = 'active' AND u.role = 'admin')`, current.IssuerURL).Scan(&stranded); err != nil {
			return SSOProvider{}, err
		}
		if stranded {
			return SSOProvider{}, ErrLastAdministrator
		}
	}
	next.UpdatedAt = p.identityNow()
	if next.Enabled && (current == nil || !current.Enabled) {
		next.EnabledAt = &next.UpdatedAt
	}
	if next.Scopes == nil {
		next.Scopes = []string{}
	}
	var sealed []byte
	if len(next.SealedCredential) > 0 {
		sealed = next.SealedCredential
	}
	var tested *int64
	if next.TestedRevision > 0 {
		tested = &next.TestedRevision
	}
	_, err = tx.Exec(ctx, `INSERT INTO sso_provider (display_name, issuer_url, client_id, credential_key_id, sealed_credential, credential_env, scopes, group_claim, ca_certificate,
		uninvited_access, default_role, enabled, revision, tested_revision, tested_at, tested_callback, enabled_at, updated_at, tested_credential, enabled_callback)
		VALUES ($1,$2,$3,NULLIF($4,''),$5,NULLIF($6,''),$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20)
		ON CONFLICT (singleton) DO UPDATE SET display_name=$1, issuer_url=$2, client_id=$3, credential_key_id=NULLIF($4,''), sealed_credential=$5, credential_env=NULLIF($6,''),
		scopes=$7, group_claim=$8, ca_certificate=$9, uninvited_access=$10, default_role=$11, enabled=$12, revision=$13, tested_revision=$14, tested_at=$15, tested_callback=$16, enabled_at=$17, updated_at=$18, tested_credential=$19, enabled_callback=$20`,
		next.DisplayName, next.IssuerURL, next.ClientID, next.CredentialKeyID, sealed, next.CredentialEnv, next.Scopes, next.GroupClaim, next.CACertificate,
		next.UninvitedAccess, next.DefaultRole, next.Enabled, next.Revision, tested, next.TestedAt, next.TestedCallback, next.EnabledAt, next.UpdatedAt, next.TestedCredential, next.EnabledCallback)
	if err != nil {
		return SSOProvider{}, err
	}
	if err := p.recordSSOChange(ctx, tx, current, next); err != nil {
		return SSOProvider{}, err
	}
	if current != nil {
		if err := p.followProviderChange(ctx, tx, stored, next); err != nil {
			return SSOProvider{}, identityFailure("follow provider change", err)
		}
	}
	return next, tx.Commit(ctx)
}

// recordSSOChange writes the audit events of a save. Only the names of what
// changed are recorded, never the settings.
func (p *Postgres) recordSSOChange(ctx context.Context, tx pgx.Tx, before *SSOProvider, after SSOProvider) error {
	old := SSOProvider{}
	if before != nil {
		old = *before
	}
	if after.TestedAt != nil && (old.TestedAt == nil || !after.TestedAt.Equal(*old.TestedAt)) {
		if err := p.recordIdentity(ctx, tx, audit.EventSSOTested, "test_sign_in_succeeded", nil); err != nil {
			return err
		}
	}
	var changed []string
	for _, field := range []struct {
		name    string
		differs bool
	}{
		{"ca_certificate", old.CACertificate != after.CACertificate},
		// Sealing the same secret under a newer key is not a change.
		{"client_credential", old.CredentialEnv != after.CredentialEnv || old.Revision != after.Revision && !bytes.Equal(old.SealedCredential, after.SealedCredential)},
		{"client_id", old.ClientID != after.ClientID},
		{"default_role", old.DefaultRole != after.DefaultRole},
		{"display_name", old.DisplayName != after.DisplayName},
		{"enabled", old.Enabled != after.Enabled || after.EnabledCallback != "" && old.EnabledCallback != after.EnabledCallback},
		{"group_claim", old.GroupClaim != after.GroupClaim},
		{"issuer_url", old.IssuerURL != after.IssuerURL},
		{"scopes", !slices.Equal(old.Scopes, after.Scopes)},
		{"uninvited_access", old.UninvitedAccess != after.UninvitedAccess},
	} {
		if field.differs {
			changed = append(changed, field.name)
		}
	}
	if len(changed) == 0 {
		return nil
	}
	status := map[bool]string{true: "enabled", false: "disabled"}
	return p.recordIdentity(ctx, tx, audit.EventSSOSettingsChanged, "sso_provider_saved",
		map[string]any{"changed_fields": changed, "status": status[after.Enabled], "previous_status": status[old.Enabled]})
}

func (p *Postgres) CreateSSOTestAttempt(ctx context.Context, a SSOTestAttempt) error {
	if _, err := p.pool.Exec(ctx, `DELETE FROM sso_test_attempts WHERE expires_at <= $1`, p.identityNow()); err != nil {
		return err
	}
	_, err := p.pool.Exec(ctx, `INSERT INTO sso_test_attempts (state_hash, session_id, nonce, code_verifier, revision, callback_url, expires_at) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		a.StateHash, a.SessionID, a.Nonce, a.CodeVerifier, a.Revision, a.CallbackURL, a.ExpiresAt)
	return err
}

func (p *Postgres) TakeSSOTestAttempt(ctx context.Context, stateHash []byte, sessionID string) (SSOTestAttempt, error) {
	a := SSOTestAttempt{StateHash: stateHash, SessionID: sessionID}
	err := p.pool.QueryRow(ctx, `DELETE FROM sso_test_attempts WHERE state_hash=$1 AND session_id=$2 AND expires_at > $3 RETURNING nonce, code_verifier, revision, callback_url, expires_at`,
		stateHash, sessionID, p.identityNow()).Scan(&a.Nonce, &a.CodeVerifier, &a.Revision, &a.CallbackURL, &a.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return SSOTestAttempt{}, ErrNotFound
	}
	return a, err
}

func (p *Postgres) CreateSSOSignInAttempt(ctx context.Context, a SSOSignInAttempt) error {
	if _, err := p.pool.Exec(ctx, `DELETE FROM sso_sign_in_attempts WHERE expires_at <= $1`, p.identityNow()); err != nil {
		return err
	}
	tag, err := p.pool.Exec(ctx, `INSERT INTO sso_sign_in_attempts (state_hash, binding_hash, nonce, code_verifier, revision, callback_url, return_to, expires_at, link_session_id)
		SELECT $1,$2,$3,$4,$5,$6,$7,$8,NULLIF($10,'')::uuid WHERE (SELECT count(*) FROM sso_sign_in_attempts) < $9`,
		a.StateHash, a.BindingHash, a.Nonce, a.CodeVerifier, a.Revision, a.CallbackURL, a.ReturnTo, a.ExpiresAt, MaxSSOSignInAttempts, a.LinkSessionID)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrSSOAttemptLimit
	}
	return err
}

func (p *Postgres) TakeSSOSignInAttempt(ctx context.Context, stateHash, bindingHash []byte) (SSOSignInAttempt, error) {
	a := SSOSignInAttempt{StateHash: stateHash, BindingHash: bindingHash}
	err := p.pool.QueryRow(ctx, `DELETE FROM sso_sign_in_attempts WHERE state_hash=$1 AND binding_hash=$2 AND expires_at > $3 RETURNING nonce, code_verifier, revision, callback_url, return_to, expires_at, COALESCE(link_session_id::text, '')`,
		stateHash, bindingHash, p.identityNow()).Scan(&a.Nonce, &a.CodeVerifier, &a.Revision, &a.CallbackURL, &a.ReturnTo, &a.ExpiresAt, &a.LinkSessionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return SSOSignInAttempt{}, ErrNotFound
	}
	return a, err
}

func (p *Postgres) CountSSOOnlyUsers(ctx context.Context) (int, error) {
	var n int
	err := p.pool.QueryRow(ctx, `SELECT count(*) FROM users u WHERE u.status = 'active'
		AND EXISTS (SELECT 1 FROM external_identities e JOIN sso_provider s ON s.issuer_url = e.issuer WHERE e.user_id = u.id)
		AND NOT EXISTS (SELECT 1 FROM password_credentials c WHERE c.user_id = u.id)`).Scan(&n)
	return n, err
}
