package store

import (
	"context"
	"errors"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/jackc/pgx/v5"
)

// accountMailLifetime is how long a message waits to be queued before it is no
// longer worth sending.
const accountMailLifetime = 24 * time.Hour

// queueNotice owes the person a notice, if they have a verified address. Call
// it in the transaction that makes the change.
func queueNotice(ctx context.Context, tx pgx.Tx, userID, kind string) error {
	_, err := tx.Exec(ctx, `INSERT INTO account_mail (user_id, kind, recipient)
		SELECT id, $2, email FROM users WHERE id = $1 AND email <> '' AND email_verified_at IS NOT NULL`, userID, kind)
	return err
}

// SendAccountMail passes the oldest due message to send. It is removed if send
// succeeds and tried again in a minute if not. Of several servers, one takes
// it. It reports whether there may be more.
//
// send may lock the account while this holds the message, so a transaction that
// locks an account must never change or delete a waiting message.
func (p *Postgres) SendAccountMail(ctx context.Context, send func(context.Context, AccountMail) error) (bool, error) {
	if _, err := p.pool.Exec(ctx, `DELETE FROM account_mail WHERE created_at < now() - make_interval(secs => $1)`, accountMailLifetime.Seconds()); err != nil {
		return false, identityFailure("expire account mail", err)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return false, identityFailure("send account mail", err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	var m AccountMail
	err = tx.QueryRow(ctx, `SELECT id::text, user_id::text, kind, recipient, created_at FROM account_mail
		WHERE next_attempt_at <= now() ORDER BY next_attempt_at, created_at LIMIT 1 FOR UPDATE SKIP LOCKED`).
		Scan(&m.ID, &m.UserID, &m.Kind, &m.Recipient, &m.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, identityFailure("send account mail", err)
	}
	sendErr := send(ctx, m)
	statement := `DELETE FROM account_mail WHERE id = $1`
	if sendErr != nil {
		statement = `UPDATE account_mail SET next_attempt_at = now() + interval '1 minute' WHERE id = $1`
	}
	if _, err := tx.Exec(ctx, statement, m.ID); err != nil {
		return false, identityFailure("send account mail", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, identityFailure("send account mail", err)
	}
	return true, sendErr
}

// VerifyEmailFromProvider marks the address verified when a validated sign-in
// token says the provider verified that same address. It identifies no one:
// the account is already known.
func (p *Postgres) VerifyEmailFromProvider(ctx context.Context, userID, address string) error {
	_, normalized, err := NormalizeEmail(address)
	if err != nil {
		return nil
	}
	ctx = withCorrelation(ctx)
	return p.identityTx(ctx, "verify email from provider", func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE users SET email_verified_at = $3, updated_at = $3
			WHERE id = $1 AND email_normalized = $2 AND email_verified_at IS NULL`, userID, normalized, p.identityNow())
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return p.recordIdentity(actedBy(ctx, userID), tx, audit.EventEmailVerified, "", map[string]any{"target_user_id": userID})
	})
}
