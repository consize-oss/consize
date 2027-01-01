package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/auth"
	"github.com/jackc/pgx/v5"
)

const serviceCredentialColumns = `id, name, purpose, permissions, created_by::text, created_at, expires_at, COALESCE(rotated_by::text, ''), rotated_at, last_used_at, revoked_at, COALESCE(revoked_reason, '')`

func scanServiceCredential(row pgx.Row, extra ...any) (ServiceCredential, error) {
	var c ServiceCredential
	var permissions []string
	err := row.Scan(append([]any{&c.ID, &c.Name, &c.Purpose, &permissions, &c.CreatedBy, &c.CreatedAt, &c.ExpiresAt, &c.RotatedBy, &c.RotatedAt, &c.LastUsedAt, &c.RevokedAt, &c.RevokedReason}, extra...)...)
	for _, p := range permissions {
		c.Permissions = append(c.Permissions, auth.Permission(p))
	}
	return c, err
}

// lockAdministrator holds the person's row, so they cannot be disabled or
// demoted while a credential is written in their name.
func lockAdministrator(ctx context.Context, tx pgx.Tx, userID string) error {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT status = 'active' AND role = 'admin' FROM users WHERE id = $1 FOR SHARE`, userID).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !ok {
		return ErrNotAdministrator
	}
	return err
}

func validExpiry(expires, now time.Time) bool {
	return expires.After(now) && !expires.After(now.Add(MaxServiceCredentialLifetime))
}

func (p *Postgres) CreateServiceCredential(ctx context.Context, input NewServiceCredential) (ServiceCredential, error) {
	now := p.identityNow()
	permissions := []string{}
	for _, permission := range auth.Permissions() {
		for _, wanted := range input.Permissions {
			if wanted == permission && auth.Grantable(permission) {
				permissions = append(permissions, string(permission))
				break
			}
		}
	}
	for _, wanted := range input.Permissions {
		if !auth.Grantable(wanted) {
			return ServiceCredential{}, ErrInvalidIdentityInput
		}
	}
	if len(permissions) == 0 || len(input.Digest) != 32 || input.Name == "" || !ValidCredentialText(input.Name, 128) ||
		!ValidCredentialText(input.Purpose, 512) || !validExpiry(input.ExpiresAt, now) {
		return ServiceCredential{}, ErrInvalidIdentityInput
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return ServiceCredential{}, err
	}
	id := "svc_" + hex.EncodeToString(random[:])
	var out ServiceCredential
	ctx = withCorrelation(ctx)
	err := p.identityTx(ctx, "create service credential", func(tx pgx.Tx) (err error) {
		if err = lockAdministrator(ctx, tx, input.CreatedBy); err != nil {
			return err
		}
		out, err = scanServiceCredential(tx.QueryRow(ctx, `INSERT INTO service_credentials (id, name, purpose, permissions, current_hash, created_by, created_at, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING `+serviceCredentialColumns,
			id, input.Name, input.Purpose, permissions, input.Digest, input.CreatedBy, now, input.ExpiresAt.UTC()))
		if err != nil {
			return err
		}
		return p.recordIdentity(ctx, tx, audit.EventServiceCredCreated, "", map[string]any{"target": id, "permissions": permissions, "expires_at": out.ExpiresAt.UTC().Format(time.RFC3339)})
	})
	if err != nil {
		return ServiceCredential{}, err
	}
	return out, nil
}

func (p *Postgres) ListServiceCredentials(ctx context.Context) ([]ServiceCredential, error) {
	rows, err := p.pool.Query(ctx, `SELECT `+serviceCredentialColumns+` FROM service_credentials ORDER BY created_at DESC, id`)
	if err != nil {
		return nil, identityFailure("list service credentials", err)
	}
	defer rows.Close()
	out := []ServiceCredential{}
	for rows.Next() {
		c, err := scanServiceCredential(rows)
		if err != nil {
			return nil, identityFailure("list service credentials", err)
		}
		out = append(out, c)
	}
	return out, identityFailure("list service credentials", rows.Err())
}

func (p *Postgres) RotateServiceCredential(ctx context.Context, id string, input ServiceCredentialRotation) (ServiceCredential, error) {
	if len(input.Digest) != 32 || input.Overlap < 0 || input.Overlap > MaxRotationOverlap {
		return ServiceCredential{}, ErrInvalidIdentityInput
	}
	var out ServiceCredential
	ctx = withCorrelation(ctx)
	err := p.identityTx(ctx, "rotate service credential", func(tx pgx.Tx) (err error) {
		now := p.identityNow()
		// The person first, then the credential: the order disabling them takes.
		if err = lockAdministrator(ctx, tx, input.RotatedBy); err != nil {
			return err
		}
		var expires time.Time
		var revoked *time.Time
		if err = tx.QueryRow(ctx, `SELECT expires_at, revoked_at FROM service_credentials WHERE id = $1 FOR UPDATE`, id).Scan(&expires, &revoked); err != nil {
			return err
		}
		if revoked != nil {
			return ErrIdentityNotFound
		}
		next := expires
		if input.ExpiresAt != nil {
			next = input.ExpiresAt.UTC()
		}
		if !validExpiry(next, now) {
			return ErrInvalidIdentityInput
		}
		// The replaced value never outlives the expiry it was issued with.
		until := now.Add(input.Overlap)
		if expires.Before(until) {
			until = expires
		}
		keep := until.After(now)
		out, err = scanServiceCredential(tx.QueryRow(ctx, `UPDATE service_credentials SET
				previous_hash = CASE WHEN $3 THEN current_hash END, previous_expires_at = CASE WHEN $3 THEN $4::timestamptz END,
				previous_issued_by = CASE WHEN $3 THEN COALESCE(rotated_by, created_by) END,
				current_hash = $2, expires_at = $5, rotated_by = $6, rotated_at = $7, expiry_recorded_at = NULL
			WHERE id = $1 RETURNING `+serviceCredentialColumns, id, input.Digest, keep, until, next, input.RotatedBy, now))
		if err != nil {
			return err
		}
		return p.recordIdentity(ctx, tx, audit.EventServiceCredRotated, "", map[string]any{"target": id, "expires_at": next.UTC().Format(time.RFC3339)})
	})
	if err != nil {
		return ServiceCredential{}, err
	}
	return out, nil
}

func (p *Postgres) RevokeServiceCredential(ctx context.Context, id string) error {
	ctx = withCorrelation(ctx)
	return p.identityTx(ctx, "revoke service credential", func(tx pgx.Tx) error {
		var revoked *time.Time
		if err := tx.QueryRow(ctx, `SELECT revoked_at FROM service_credentials WHERE id = $1 FOR UPDATE`, id).Scan(&revoked); err != nil {
			return err
		}
		if revoked != nil {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE service_credentials SET revoked_at = $2, revoked_reason = 'revoked', previous_hash = NULL, previous_expires_at = NULL, previous_issued_by = NULL WHERE id = $1`, id, p.identityNow()); err != nil {
			return err
		}
		return p.recordIdentity(ctx, tx, audit.EventServiceCredRevoked, "", map[string]any{"target": id, "reason": "revoked"})
	})
}

// revokeServiceCredentialsOf revokes every credential a person created or last
// rotated, in the transaction that removes their access.
func (p *Postgres) revokeServiceCredentialsOf(ctx context.Context, tx pgx.Tx, userID, reason string) error {
	rows, err := tx.Query(ctx, `UPDATE service_credentials SET revoked_at = $2, revoked_reason = $3, previous_hash = NULL, previous_expires_at = NULL, previous_issued_by = NULL
		WHERE revoked_at IS NULL AND (created_by = $1 OR rotated_by = $1 OR previous_issued_by = $1 AND previous_expires_at > $2) RETURNING id`, userID, p.identityNow(), reason)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := p.recordIdentity(ctx, tx, audit.EventServiceCredRevoked, reason, map[string]any{"target": id, "reason": reason, "target_user_id": userID}); err != nil {
			return err
		}
	}
	return nil
}

func (p *Postgres) UseServiceCredential(ctx context.Context, digest []byte) (ServiceCredential, error) {
	var out ServiceCredential
	usable := false
	ctx = withCorrelation(ctx)
	err := p.identityTx(ctx, "use service credential", func(tx pgx.Tx) (err error) {
		now := p.identityNow()
		var current, owned bool
		var previousExpires *time.Time
		// The owner check backs up revocation: it holds even if access was
		// removed by a path that did not revoke.
		out, err = scanServiceCredential(tx.QueryRow(ctx, `SELECT `+serviceCredentialColumns+`, current_hash = $1, previous_expires_at,
				NOT EXISTS (SELECT 1 FROM users u WHERE u.id IN (c.created_by, c.rotated_by, CASE WHEN c.previous_hash = $1 THEN c.previous_issued_by END) AND (u.status <> 'active' OR u.role <> 'admin'))
			FROM service_credentials c WHERE current_hash = $1 OR previous_hash = $1`, digest), &current, &previousExpires, &owned)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if out.RevokedAt != nil || !owned || !current && (previousExpires == nil || !previousExpires.After(now)) {
			return nil
		}
		if !out.ExpiresAt.After(now) {
			return p.recordExpiry(ctx, tx, out.ID)
		}
		usable = true
		actor := audit.WithActor(ctx, audit.Actor{Type: audit.ActorServiceCredential, ID: out.ID})
		if out.LastUsedAt == nil {
			tag, err := tx.Exec(ctx, `UPDATE service_credentials SET last_used_at = $2 WHERE id = $1 AND last_used_at IS NULL`, out.ID, now)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			return p.recordIdentity(actor, tx, audit.EventServiceCredFirstUsed, "", map[string]any{"target": out.ID})
		}
		if now.Sub(*out.LastUsedAt) >= LastUsedResolution {
			_, err = tx.Exec(ctx, `UPDATE service_credentials SET last_used_at = $2 WHERE id = $1 AND last_used_at < $3`, out.ID, now, now.Add(-LastUsedResolution))
		}
		return err
	})
	if err != nil {
		return ServiceCredential{}, err
	}
	if !usable {
		return ServiceCredential{}, ErrCredentialRejected
	}
	return out, nil
}

func (p *Postgres) recordExpiry(ctx context.Context, tx pgx.Tx, id string) error {
	tag, err := tx.Exec(ctx, `UPDATE service_credentials SET expiry_recorded_at = $2 WHERE id = $1 AND expiry_recorded_at IS NULL`, id, p.identityNow())
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	// Expiry is Consize's doing, whoever presented the value.
	ctx = audit.WithActor(ctx, audit.Actor{Type: audit.ActorConsize, ID: "consize"})
	return p.recordIdentity(ctx, tx, audit.EventServiceCredExpired, "", map[string]any{"target": id})
}

func (p *Postgres) ServiceCredentialActive(ctx context.Context, id string) (bool, error) {
	var active bool
	err := p.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM service_credentials WHERE id = $1 AND revoked_at IS NULL AND expires_at > $2)`, id, p.identityNow()).Scan(&active)
	return active, identityFailure("check service credential", err)
}

func (p *Postgres) RecordExpiredServiceCredentials(ctx context.Context) error {
	ctx = withCorrelation(ctx)
	return p.identityTx(ctx, "record expired service credentials", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id FROM service_credentials WHERE revoked_at IS NULL AND expiry_recorded_at IS NULL AND expires_at <= $1 FOR UPDATE SKIP LOCKED`, p.identityNow())
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := p.recordExpiry(ctx, tx, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// attributeServiceCredential makes any event a credential caused show that it
// was one, with its name and owner. Background work records only the ID that
// asked for it, so this is done where events are written.
func attributeServiceCredential(ctx context.Context, db rowQuerier, event audit.Event) (audit.Event, error) {
	if !strings.HasPrefix(event.Actor.ID, "svc_") {
		return event, nil
	}
	var name, owner string
	err := db.QueryRow(ctx, `SELECT c.name, COALESCE(NULLIF(u.display_name, ''), u.username) FROM service_credentials c JOIN users u ON u.id = c.created_by WHERE c.id = $1`, event.Actor.ID).Scan(&name, &owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return event, nil
	}
	if err != nil {
		return event, err
	}
	event.Actor.Type = audit.ActorServiceCredential
	event.Actor.Display = name + " (owner: " + owner + ")"
	return event, nil
}
