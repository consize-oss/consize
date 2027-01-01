package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/email"
	"github.com/jackc/pgx/v5"
)

var _ email.Store = (*Postgres)(nil)

// emailRecordRetention is how long the outcome of a finished message is kept.
// Queueing its ID again within that time sends nothing.
const emailRecordRetention = 30 * 24 * time.Hour

// emailCredentialData binds the sealed password to its server and account, so
// a changed row cannot send it somewhere else.
func emailCredentialData(s email.Settings) []byte {
	return fmt.Appendf(nil, "consize/email/credential/v1:%q:%d:%q", s.Host, s.Port, s.Username)
}

func emailMessageData(id string) []byte { return []byte("consize/email/message/v1:" + id) }

type storedEmailSettings struct {
	email.Settings
	keyID  string
	sealed []byte
}

func readEmailSettings(ctx context.Context, q identityQuerier, lock string) (storedEmailSettings, error) {
	var s storedEmailSettings
	var timeout int64
	err := q.QueryRow(ctx, `SELECT host, port, encryption, username, COALESCE(credential_key_id, ''), sealed_credential, sender_name, sender_address, ca_certificate, timeout_ms FROM email_settings`+lock).
		Scan(&s.Host, &s.Port, &s.Encryption, &s.Username, &s.keyID, &s.sealed, &s.SenderName, &s.SenderAddress, &s.CACertificate, &timeout)
	s.Timeout = time.Duration(timeout) * time.Millisecond
	if errors.Is(err, pgx.ErrNoRows) {
		return s, email.ErrNotConfigured
	}
	return s, err
}

func (p *Postgres) CanSealEmail() bool { return p.keyring != nil }

func (p *Postgres) GetEmailSettings(ctx context.Context) (email.Settings, bool, error) {
	s, err := readEmailSettings(ctx, p.pool, "")
	if err != nil && !errors.Is(err, email.ErrNotConfigured) {
		err = identityFailure("read email settings", err)
	}
	return s.Settings, len(s.sealed) > 0, err
}

func (p *Postgres) OpenEmailSettings(ctx context.Context) (email.Settings, error) {
	s, err := readEmailSettings(ctx, p.pool, "")
	if errors.Is(err, email.ErrNotConfigured) {
		return email.Settings{}, err
	}
	if err != nil {
		return email.Settings{}, identityFailure("read email settings", err)
	}
	if len(s.sealed) > 0 {
		opened, err := p.keyring.Open(s.keyID, s.sealed, emailCredentialData(s.Settings))
		if err != nil {
			return email.Settings{}, err
		}
		text := string(opened)
		s.Password = text
	}
	return s.Settings, nil
}

func (p *Postgres) SaveEmailSettings(ctx context.Context, next email.Settings, password *string) error {
	var refused error
	err := p.identityTx(ctx, "save email settings", func(tx pgx.Tx) error {
		// The status row always exists, so its lock also covers the first save.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM email_status FOR UPDATE`); err != nil {
			return err
		}
		old, err := readEmailSettings(ctx, tx, "")
		if err != nil && !errors.Is(err, email.ErrNotConfigured) {
			return err
		}
		exists := err == nil
		var keyID *string
		var sealed []byte
		switch {
		case next.Username == "":
		case password != nil:
			id, value, err := p.keyring.Seal([]byte(*password), emailCredentialData(next))
			if err != nil {
				return err
			}
			keyID, sealed = &id, value
		case len(old.sealed) == 0 || !old.SameServer(next):
			refused = email.ErrCredentialNeeded
			return refused
		default:
			keyID, sealed = &old.keyID, old.sealed
		}
		var changed []string
		for _, field := range []struct {
			name    string
			differs bool
		}{
			{"ca_certificate", old.CACertificate != next.CACertificate},
			{"encryption", old.Encryption != next.Encryption},
			{"host", old.Host != next.Host},
			{"port", old.Port != next.Port},
			{"sender_address", old.SenderAddress != next.SenderAddress},
			{"sender_name", old.SenderName != next.SenderName},
			{"smtp_credential", password != nil && next.Username != "" || len(old.sealed) > 0 && next.Username == ""},
			{"timeout", old.Timeout != next.Timeout},
			{"username", old.Username != next.Username},
		} {
			if field.differs {
				changed = append(changed, field.name)
			}
		}
		if exists && len(changed) == 0 {
			return nil
		}
		if _, err := tx.Exec(ctx, `INSERT INTO email_settings (host, port, encryption, username, credential_key_id, sealed_credential, sender_name, sender_address, ca_certificate, timeout_ms, updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
			ON CONFLICT (singleton) DO UPDATE SET host=$1, port=$2, encryption=$3, username=$4, credential_key_id=$5, sealed_credential=$6, sender_name=$7, sender_address=$8, ca_certificate=$9, timeout_ms=$10, updated_at=$11`,
			next.Host, next.Port, next.Encryption, next.Username, keyID, sealed, next.SenderName, next.SenderAddress, next.CACertificate, next.Timeout.Milliseconds(), p.identityNow()); err != nil {
			return err
		}
		// What the old settings did says nothing about the new ones.
		if _, err := tx.Exec(ctx, `UPDATE email_status SET last_accepted_at = NULL, last_failure_at = NULL, failure_reason = ''`); err != nil {
			return err
		}
		return p.recordIdentity(ctx, tx, audit.EventEmailSettingsChanged, "", map[string]any{"changed_fields": changed})
	})
	if refused != nil {
		return refused
	}
	return err
}

func (p *Postgres) EnqueueEmail(ctx context.Context, purpose string, m email.Message, expires time.Time) error {
	plain, err := json.Marshal(m)
	if err != nil {
		return err
	}
	keyID, sealed, err := p.keyring.Seal(plain, emailMessageData(m.ID))
	if err != nil {
		return err
	}
	now := p.identityNow()
	_, err = p.pool.Exec(ctx, `INSERT INTO email_messages (id, purpose, key_id, sealed_message, next_attempt_at, expires_at, created_at) VALUES ($1,$2,$3,$4,$5,$6,$5) ON CONFLICT (id) DO NOTHING`,
		m.ID, purpose, keyID, sealed, now, expires)
	return identityFailure("queue email", err)
}

func (p *Postgres) ClaimEmail(ctx context.Context) (*email.Queued, error) {
	now := p.identityNow()
	var q email.Queued
	var purpose, keyID string
	var sealed []byte
	// Moving next_attempt_at is the claim. If this process dies, the message
	// is due again once the lease ends.
	err := p.pool.QueryRow(ctx, `UPDATE email_messages SET attempts = attempts + 1, next_attempt_at = $2 WHERE id = (
			SELECT id FROM email_messages WHERE state = 'queued' AND next_attempt_at <= $1 AND expires_at > $1 AND attempts < $3
			ORDER BY next_attempt_at, id LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING id, purpose, attempts, expires_at, key_id, sealed_message`, now, now.Add(email.Lease), email.MaxAttempts).
		Scan(&q.ID, &purpose, &q.Attempt, &q.Expires, &keyID, &sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, identityFailure("claim email", err)
	}
	plain, err := p.keyring.Open(keyID, sealed, emailMessageData(q.ID))
	if err == nil {
		err = json.Unmarshal(plain, &q.Message)
	}
	if err != nil {
		// A missing key may come back, so this uses up an attempt and not the message.
		return nil, fmt.Errorf("open queued email: %w", err)
	}
	return &q, nil
}

func (p *Postgres) FinishEmail(ctx context.Context, q email.Queued, failed *email.SendError, retry time.Time) error {
	return p.identityTx(ctx, "finish email", func(tx pgx.Tx) error {
		now := p.identityNow()
		reason := ""
		if failed != nil {
			reason = failed.Reason
		}
		if err := recordEmailResult(ctx, tx, reason, now); err != nil {
			return err
		}
		if !retry.IsZero() {
			_, err := tx.Exec(ctx, `UPDATE email_messages SET next_attempt_at = $3, failure_reason = $4 WHERE id = $1 AND attempts = $2 AND state = 'queued'`, q.ID, q.Attempt, retry, reason)
			return err
		}
		state := "accepted"
		if failed != nil {
			state = "failed"
		}
		var purpose string
		err := tx.QueryRow(ctx, `UPDATE email_messages SET state = $3, failure_reason = $4, finished_at = $5, key_id = NULL, sealed_message = NULL
			WHERE id = $1 AND attempts = $2 AND state = 'queued' RETURNING purpose`, q.ID, q.Attempt, state, reason, now).Scan(&purpose)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && failed == nil {
			return nil
		}
		if err != nil {
			return err
		}
		return p.recordIdentity(ctx, tx, audit.EventEmailDeliveryFailed, "", map[string]any{"operation": purpose, "error_code": reason})
	})
}

func (p *Postgres) CleanEmails(ctx context.Context) error {
	return p.identityTx(ctx, "clean email queue", func(tx pgx.Tx) error {
		now := p.identityNow()
		// next_attempt_at has passed, so no attempt is under way. A message that
		// is out of attempts belonged to a process that died during its last one.
		rows, err := tx.Query(ctx, `UPDATE email_messages SET state = 'failed', failure_reason = $2, finished_at = $1, key_id = NULL, sealed_message = NULL
			WHERE id IN (SELECT id FROM email_messages WHERE state = 'queued' AND next_attempt_at <= $1 AND (expires_at <= $1 OR attempts >= $3)
				ORDER BY id LIMIT 500 FOR UPDATE SKIP LOCKED)
			RETURNING purpose`, now, email.ReasonExpired, email.MaxAttempts)
		if err != nil {
			return err
		}
		purposes, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, purpose := range purposes {
			if err := p.recordIdentity(ctx, tx, audit.EventEmailDeliveryFailed, "", map[string]any{"operation": purpose, "error_code": email.ReasonExpired}); err != nil {
				return err
			}
		}
		if len(purposes) > 0 {
			if err := recordEmailResult(ctx, tx, email.ReasonExpired, now); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `DELETE FROM email_messages WHERE state <> 'queued' AND finished_at <= $1`, now.Add(-emailRecordRetention))
		return err
	})
}

func (p *Postgres) EmailStatus(ctx context.Context) (email.Status, error) {
	var s email.Status
	err := p.pool.QueryRow(ctx, `SELECT last_accepted_at, last_failure_at, failure_reason, (SELECT count(*) FROM email_messages WHERE state = 'queued') FROM email_status`).
		Scan(&s.LastAccepted, &s.LastFailure, &s.FailureReason, &s.Queued)
	return s, identityFailure("read email status", err)
}

func (p *Postgres) RecordEmailResult(ctx context.Context, reason string) error {
	return identityFailure("record email result", recordEmailResult(ctx, p.pool, reason, p.identityNow()))
}

func recordEmailResult(ctx context.Context, q identityQuerier, reason string, now time.Time) error {
	if reason == "" {
		_, err := q.Exec(ctx, `UPDATE email_status SET last_accepted_at = $1`, now)
		return err
	}
	_, err := q.Exec(ctx, `UPDATE email_status SET last_failure_at = $1, failure_reason = $2`, now, reason)
	return err
}

// rotateEmailKeys re-seals the password and waiting messages that an older key sealed.
func (p *Postgres) rotateEmailKeys(ctx context.Context, tx pgx.Tx) (int, error) {
	type item struct {
		id, keyID  string
		sealed, to []byte
	}
	var items []item
	// The status row is what SaveEmailSettings locks.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM email_status FOR UPDATE`); err != nil {
		return 0, err
	}
	s, err := readEmailSettings(ctx, tx, "")
	if err != nil && !errors.Is(err, email.ErrNotConfigured) {
		return 0, err
	}
	if len(s.sealed) > 0 {
		items = append(items, item{keyID: s.keyID, sealed: s.sealed, to: emailCredentialData(s.Settings)})
	}
	rows, err := tx.Query(ctx, `SELECT id, key_id, sealed_message FROM email_messages WHERE state = 'queued' ORDER BY id FOR UPDATE`)
	if err != nil {
		return 0, err
	}
	queued, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (i item, err error) {
		err = row.Scan(&i.id, &i.keyID, &i.sealed)
		i.to = emailMessageData(i.id)
		return i, err
	})
	if err != nil {
		return 0, err
	}
	rotated := 0
	for _, i := range append(items, queued...) {
		if i.keyID == p.keyring.PrimaryID() {
			continue
		}
		plain, err := p.keyring.Open(i.keyID, i.sealed, i.to)
		if err != nil {
			return 0, err
		}
		keyID, sealed, err := p.keyring.Seal(plain, i.to)
		if err != nil {
			return 0, err
		}
		if i.id == "" {
			_, err = tx.Exec(ctx, `UPDATE email_settings SET credential_key_id = $1, sealed_credential = $2`, keyID, sealed)
		} else {
			_, err = tx.Exec(ctx, `UPDATE email_messages SET key_id = $1, sealed_message = $2 WHERE id = $3`, keyID, sealed, i.id)
		}
		if err != nil {
			return 0, err
		}
		rotated++
	}
	return rotated, nil
}
