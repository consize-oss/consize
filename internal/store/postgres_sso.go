package store

import (
	"context"
	"errors"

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
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('consize.sso_provider'))`); err != nil {
		return SSOProvider{}, err
	}
	var current *SSOProvider
	stored, err := scanSSOProvider(tx.QueryRow(ctx, `SELECT `+ssoColumns+` FROM sso_provider`))
	switch {
	case err == nil:
		current = &stored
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
		// The lock the users table takes before an administrator is disabled or
		// demoted, so the count below cannot change under it.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7340290614118201)`); err != nil {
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
	return next, tx.Commit(ctx)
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

func (p *Postgres) CountSSOOnlyUsers(ctx context.Context) (int, error) {
	var n int
	err := p.pool.QueryRow(ctx, `SELECT count(*) FROM users u WHERE u.status = 'active'
		AND EXISTS (SELECT 1 FROM external_identities e JOIN sso_provider s ON s.issuer_url = e.issuer WHERE e.user_id = u.id)
		AND NOT EXISTS (SELECT 1 FROM password_credentials c WHERE c.user_id = u.id)`).Scan(&n)
	return n, err
}
