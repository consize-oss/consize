package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ViewPostgres opens a database without migrating it, for diagnostics that only
// read. Use it once InspectPostgres reports that the schema is current.
func ViewPostgres(ctx context.Context, databaseURL string) (*Postgres, error) {
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database_url: %w", err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	return &Postgres{pool: pool}, nil
}

// SealedKeyError says which key does not open what the database holds.
type SealedKeyError struct {
	KeyID string
	Err   error
}

func (e *SealedKeyError) Error() string { return fmt.Sprintf("key %q: %v", e.KeyID, e.Err) }
func (e *SealedKeyError) Unwrap() error { return e.Err }

// CheckSealedSecrets opens one TOTP secret and one waiting message for every
// key in use, so that a lost or replaced key is found before someone needs it.
func (p *Postgres) CheckSealedSecrets(ctx context.Context) error {
	rows, err := p.pool.Query(ctx, `
		(SELECT DISTINCT ON (secret_key_id) secret_key_id, sealed_secret, id::text, user_id::text FROM mfa_factors WHERE sealed_secret IS NOT NULL ORDER BY secret_key_id, created_at DESC)
		UNION ALL
		(SELECT DISTINCT ON (key_id) key_id, sealed_message, id, '' FROM email_messages WHERE sealed_message IS NOT NULL ORDER BY key_id, created_at DESC)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var failures []error
	for rows.Next() {
		var keyID, id, userID string
		var sealed []byte
		if err := rows.Scan(&keyID, &sealed, &id, &userID); err != nil {
			return err
		}
		additional := emailMessageData(id)
		if userID != "" {
			additional = factorAdditionalData(id, userID)
		}
		if _, err := p.keyring.Open(keyID, sealed, additional); err != nil {
			failures = append(failures, &SealedKeyError{keyID, err})
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return errors.Join(failures...)
}
