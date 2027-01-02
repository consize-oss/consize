package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/jackc/pgx/v5"
)

// Administrator recovery (CON-115). The operator of the installation, with
// direct access to the database, restores one account. Nothing here is
// reachable over HTTP. See docs/engineering/administrator-recovery.md.

// Actions a recovery run can take, as recorded in the audit event.
const (
	RecoveryReset       = "reset_password"
	RecoveryClearMFA    = "clear_mfa"
	RecoveryReenable    = "re_enable"
	RecoveryLocalSignIn = "local_sign_in"
	RecoveryPromote     = "promote"
)

const (
	// RecoveryResetLifetime is how long a reset value printed by the command works.
	RecoveryResetLifetime = 30 * time.Minute
	// MaxLocalSignInException is the longest local sign-in can be allowed for one
	// administrator while it is off for everyone else.
	MaxLocalSignInException = 24 * time.Hour
	// NoticeRetention is how long a recovery notice is shown to administrators
	// who have not dismissed it.
	NoticeRetention = 30 * 24 * time.Hour
	// RecoveryReasonLimit is the longest written reason.
	RecoveryReasonLimit = 300
)

// Reasons a run is refused. They are stable codes in the audit record.
var (
	ErrRecoveryUnknownAccount     = &identityFault{"no account has that username or email address"}
	ErrRecoverySetupIncomplete    = &identityFault{"first-administrator setup is not complete, so there is nothing to recover; use setup-token"}
	ErrRecoveryNotAdministrator   = &identityFault{"the account is not an administrator; to promote it, when no administrator is active, choose promote"}
	ErrRecoveryAdministratorExist = &identityFault{"an active administrator exists, so no one can be promoted by recovery"}
	ErrRecoveryAccountDisabled    = &identityFault{"the account is disabled; choose re-enable to restore it"}
	ErrRecoveryNothingToDo        = &identityFault{"choose at least one action"}
)

// errDryRun ends a dry run's transaction after every step has been taken, so
// that the result shows exactly what a real run would do.
var errDryRun = errors.New("dry run")

// RecoveryRequest is one run of the command. Secrets are never part of it:
// the reset value arrives only as a hash.
type RecoveryRequest struct {
	// Identifier is the username or email address of the account.
	Identifier string
	// Reason is the operator's written reason.
	Reason string
	// Operator is the identity the operator supplied, such as the operating
	// system user and host. It is recorded as given and is not verified.
	Operator string

	// ResetHash, if set, is the hash of a reset value to issue.
	ResetHash    []byte
	ResetExpires time.Time
	ClearMFA     bool
	Reenable     bool
	// Promote makes the account an administrator, and only when no active
	// administrator exists.
	Promote bool
	// LocalSignInFor allows local sign-in for this account for that long, while
	// it is off for everyone else. Zero leaves it alone.
	LocalSignInFor time.Duration
	// DryRun takes every step and then undoes it, and writes no audit record.
	DryRun bool
}

// Actions lists what the request asks for, in a fixed order.
func (r RecoveryRequest) Actions() []string {
	var out []string
	if len(r.ResetHash) > 0 {
		out = append(out, RecoveryReset)
	}
	if r.ClearMFA {
		out = append(out, RecoveryClearMFA)
	}
	if r.Reenable {
		out = append(out, RecoveryReenable)
	}
	if r.LocalSignInFor > 0 {
		out = append(out, RecoveryLocalSignIn)
	}
	if r.Promote {
		out = append(out, RecoveryPromote)
	}
	return out
}

// RecoveryResult says what a run did, or with DryRun, would do.
type RecoveryResult struct {
	User                 User
	Actions              []string
	SessionsRevoked      int
	ResetLinksRevoked    int
	RecoveryCodesRevoked int
	FactorsRemoved       int
	ResetExpiresAt       time.Time
	LocalSignInUntil     time.Time
	DryRun               bool
}

// RecoverAdministrator restores one account in a single transaction. It ends
// the person's sessions, and revokes their unused reset values and recovery
// codes, whatever else it does. The record of the run is written in the same
// transaction, so a run that cannot be recorded does not happen.
//
// A run that is refused or fails leaves a failed record with the reason code.
// A run that is interrupted leaves no change: the transaction is never
// committed.
func (p *Postgres) RecoverAdministrator(ctx context.Context, req RecoveryRequest) (RecoveryResult, error) {
	req.Reason = strings.TrimSpace(req.Reason)
	req.Operator = strings.TrimSpace(req.Operator)
	if err := validateRecoveryRequest(req); err != nil {
		return RecoveryResult{}, err
	}
	ctx = withCorrelation(ctx)
	ctx = audit.WithActor(ctx, audit.Actor{Type: audit.ActorOperatorCommand, ID: "consize-recover-administrator"})
	details := map[string]any{"operator": req.Operator, "recovery_reason": req.Reason, "actions": req.Actions()}

	if !req.DryRun {
		// The intent is on record before anything changes.
		err := p.identityTx(ctx, "record recovery start", func(tx pgx.Tx) error {
			return p.recordIdentity(ctx, tx, audit.EventRecoveryStarted, "", details)
		})
		if err != nil {
			return RecoveryResult{}, err
		}
	}

	var result RecoveryResult
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return RecoveryResult{}, p.recoveryFailed(ctx, req, "", identityFailure("recover administrator", err), details)
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	targetID, err := p.recoverTx(ctx, tx, req, &result)
	if err == nil && req.DryRun {
		return result, nil
	}
	if err != nil {
		return RecoveryResult{}, p.recoveryFailed(ctx, req, targetID, identityFailure("recover administrator", err), details)
	}
	if err := tx.Commit(ctx); err != nil {
		return RecoveryResult{}, p.recoveryFailed(ctx, req, targetID, identityFailure("recover administrator", err), details)
	}
	return result, nil
}

func validateRecoveryRequest(req RecoveryRequest) error {
	switch {
	case strings.TrimSpace(req.Identifier) == "":
		return fmt.Errorf("%w: name the account", ErrInvalidIdentityInput)
	case req.Reason == "" || len(req.Reason) > RecoveryReasonLimit:
		return fmt.Errorf("%w: a written reason of 1 to %d characters is required", ErrInvalidIdentityInput, RecoveryReasonLimit)
	case req.Operator == "" || len(req.Operator) > 200:
		return fmt.Errorf("%w: the operator identity is required", ErrInvalidIdentityInput)
	case len(req.ResetHash) > 0 && validateTokenHash(req.ResetHash) != nil:
		return ErrInvalidCredential
	case len(req.ResetHash) > 0 && req.ResetExpires.IsZero():
		return fmt.Errorf("%w: a reset value needs an expiry", ErrInvalidIdentityInput)
	case req.LocalSignInFor < 0 || req.LocalSignInFor > MaxLocalSignInException:
		return fmt.Errorf("%w: local sign-in can be allowed for up to %s", ErrInvalidIdentityInput, MaxLocalSignInException)
	case len(req.Actions()) == 0:
		return ErrRecoveryNothingToDo
	}
	return nil
}

// recoveryReason turns a refusal into the stable code in the audit record.
func recoveryReason(err error) string {
	switch {
	case errors.Is(err, ErrRecoveryUnknownAccount):
		return "unknown_account"
	case errors.Is(err, ErrRecoverySetupIncomplete):
		return "setup_incomplete"
	case errors.Is(err, ErrRecoveryNotAdministrator):
		return "not_administrator"
	case errors.Is(err, ErrRecoveryAdministratorExist):
		return "administrator_exists"
	case errors.Is(err, ErrRecoveryAccountDisabled):
		return "account_disabled"
	}
	return "failed"
}

// recoveryFailed records the failed run and returns the original error. If the
// record cannot be written either, the error says so, so the operator knows
// that nothing was changed and nothing was recorded.
func (p *Postgres) recoveryFailed(ctx context.Context, req RecoveryRequest, targetID string, cause error, details map[string]any) error {
	if req.DryRun {
		return cause
	}
	failed := map[string]any{}
	for k, v := range details {
		failed[k] = v
	}
	if targetID != "" {
		failed["target_user_id"] = targetID
	}
	// A cancelled request must still be able to record why it failed.
	write := context.WithoutCancel(ctx)
	if err := p.identityTx(write, "record recovery failure", func(tx pgx.Tx) error {
		return p.recordIdentity(write, tx, audit.EventRecoveryFailed, recoveryReason(cause), failed)
	}); err != nil {
		return fmt.Errorf("%w (the failed run could not be recorded: %v)", cause, err)
	}
	return cause
}

func (p *Postgres) recoverTx(ctx context.Context, tx pgx.Tx, req RecoveryRequest, out *RecoveryResult) (string, error) {
	now := p.identityNow()
	// One lock orders every run, and keeps setup and sign-in settings still
	// while the run decides.
	var completed *time.Time
	if err := tx.QueryRow(ctx, `SELECT setup_completed_at FROM identity_instance FOR UPDATE`).Scan(&completed); err != nil {
		return "", err
	}
	if completed == nil {
		return "", ErrRecoverySetupIncomplete
	}
	normalized, err := recoveryIdentifier(req.Identifier)
	if err != nil {
		return "", ErrRecoveryUnknownAccount
	}
	user, err := scanUser(tx.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE id = (SELECT user_id FROM user_identifiers WHERE normalized = $1) FOR UPDATE`, normalized))
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrRecoveryUnknownAccount
	}
	if err != nil {
		return "", err
	}

	if user.Role != RoleAdmin {
		if !req.Promote {
			return user.ID, ErrRecoveryNotAdministrator
		}
		// The trigger that keeps an administrator serializes on this lock, so
		// two runs cannot both see "none" and promote two people.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7340290614118201)`); err != nil {
			return user.ID, err
		}
		var others bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE role = 'admin' AND status = 'active')`).Scan(&others); err != nil {
			return user.ID, err
		}
		if others {
			return user.ID, ErrRecoveryAdministratorExist
		}
	}
	if user.Status == UserDisabled && !req.Reenable {
		return user.ID, ErrRecoveryAccountDisabled
	}

	// Always: end the person's access and the values that could restore it.
	tag, err := tx.Exec(ctx, `UPDATE auth_sessions SET revoked_at = $2, revoked_reason = 'administrator_recovery' WHERE user_id = $1 AND revoked_at IS NULL`, user.ID, now)
	if err != nil {
		return user.ID, err
	}
	out.SessionsRevoked = int(tag.RowsAffected())
	tag, err = tx.Exec(ctx, `UPDATE one_time_tokens SET revoked_at = $2 WHERE user_id = $1 AND used_at IS NULL AND revoked_at IS NULL`, user.ID, now)
	if err != nil {
		return user.ID, err
	}
	out.ResetLinksRevoked = int(tag.RowsAffected())
	tag, err = tx.Exec(ctx, `UPDATE recovery_codes SET revoked_at = $2 WHERE user_id = $1 AND used_at IS NULL AND revoked_at IS NULL`, user.ID, now)
	if err != nil {
		return user.ID, err
	}
	out.RecoveryCodesRevoked = int(tag.RowsAffected())

	if req.ClearMFA {
		tag, err = tx.Exec(ctx, `DELETE FROM mfa_factors WHERE user_id = $1`, user.ID)
		if err != nil {
			return user.ID, err
		}
		out.FactorsRemoved = int(tag.RowsAffected())
	}
	if req.Reenable && user.Status == UserDisabled {
		if _, err := tx.Exec(ctx, `UPDATE users SET status = 'active', disabled_at = NULL, updated_at = $2 WHERE id = $1`, user.ID, now); err != nil {
			return user.ID, err
		}
		user.Status, user.DisabledAt = UserActive, nil
	}
	if req.Promote && user.Role != RoleAdmin {
		if _, err := tx.Exec(ctx, `UPDATE users SET role = 'admin', updated_at = $2 WHERE id = $1`, user.ID, now); err != nil {
			return user.ID, err
		}
		user.Role = RoleAdmin
	}
	if len(req.ResetHash) > 0 {
		expires := req.ResetExpires.UTC().Truncate(time.Microsecond)
		if _, err := insertToken(ctx, tx, NewOneTimeToken{Purpose: PurposeReset, Hash: req.ResetHash, UserID: user.ID, ExpiresAt: expires}, now); err != nil {
			return user.ID, err
		}
		out.ResetExpiresAt = expires
	}
	if req.LocalSignInFor > 0 {
		until := now.Add(req.LocalSignInFor)
		if _, err := tx.Exec(ctx, `INSERT INTO local_sign_in_exceptions (user_id, granted_at, expires_at) VALUES ($1, $2, $3)
            ON CONFLICT (user_id) DO UPDATE SET granted_at = EXCLUDED.granted_at, expires_at = EXCLUDED.expires_at`, user.ID, now, until); err != nil {
			return user.ID, err
		}
		out.LocalSignInUntil = until
	}

	actions := req.Actions()
	if _, err := tx.Exec(ctx, `INSERT INTO administrator_notices (kind, subject_user_id, actions, created_at) VALUES ('administrator_recovery', $1, $2, $3)`, user.ID, actions, now); err != nil {
		return user.ID, err
	}
	completion := map[string]any{"operator": req.Operator, "recovery_reason": req.Reason, "actions": actions, "target_user_id": user.ID, "count": out.SessionsRevoked}
	if err := p.recordIdentity(ctx, tx, audit.EventRecoveryCompleted, "", completion); err != nil {
		return user.ID, err
	}
	out.User, out.Actions, out.DryRun = user, actions, req.DryRun
	return user.ID, nil
}

func recoveryIdentifier(value string) (string, error) {
	var normalized string
	var err error
	if strings.Contains(value, "@") {
		_, normalized, err = NormalizeEmail(value)
	} else {
		_, normalized, err = NormalizeUsername(value)
	}
	return normalized, err
}

// ---- local sign-in exceptions ----

// LocalSignInAllowed reports whether a person may sign in locally while local
// sign-in is off for everyone else. An exception that has expired counts for
// nothing, and no job has to remove it.
func (p *Postgres) LocalSignInAllowed(ctx context.Context, userID string) (bool, error) {
	var allowed bool
	err := p.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM local_sign_in_exceptions WHERE user_id = $1 AND expires_at > $2)`, userID, p.identityNow()).Scan(&allowed)
	return allowed, identityFailure("check local sign-in exception", err)
}

// LocalSignInExceptionsActive reports whether anyone has an exception now.
func (p *Postgres) LocalSignInExceptionsActive(ctx context.Context) (bool, error) {
	var active bool
	err := p.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM local_sign_in_exceptions WHERE expires_at > $1)`, p.identityNow()).Scan(&active)
	return active, identityFailure("check local sign-in exceptions", err)
}

// ---- administrator notices ----

// AdministratorNotice is what an Instance administrator is told after a
// recovery. It names the account and the actions, not the reason or any value.
type AdministratorNotice struct {
	ID              string    `json:"id"`
	Kind            string    `json:"kind"`
	SubjectUserID   string    `json:"subject_user_id"`
	SubjectUsername string    `json:"subject_username"`
	Actions         []string  `json:"actions"`
	CreatedAt       time.Time `json:"created_at"`
}

// ListAdministratorNotices returns the notices a person has not dismissed.
// Someone who became an administrator after a notice was written is not shown it.
func (p *Postgres) ListAdministratorNotices(ctx context.Context, userID string) ([]AdministratorNotice, error) {
	now := p.identityNow()
	rows, err := p.pool.Query(ctx, `SELECT n.id::text, n.kind, n.subject_user_id::text, u.username, n.actions, n.created_at
        FROM administrator_notices n
        JOIN users u ON u.id = n.subject_user_id
        JOIN users viewer ON viewer.id = $1
        WHERE viewer.role = 'admin' AND viewer.status = 'active'
          AND n.created_at >= viewer.created_at AND n.created_at > $2
          AND NOT EXISTS (SELECT 1 FROM administrator_notice_dismissals d WHERE d.notice_id = n.id AND d.user_id = $1)
        ORDER BY n.created_at DESC, n.id`, userID, now.Add(-NoticeRetention))
	if err != nil {
		return nil, identityFailure("list administrator notices", err)
	}
	defer rows.Close()
	var out []AdministratorNotice
	for rows.Next() {
		var n AdministratorNotice
		if err := rows.Scan(&n.ID, &n.Kind, &n.SubjectUserID, &n.SubjectUsername, &n.Actions, &n.CreatedAt); err != nil {
			return nil, identityFailure("list administrator notices", err)
		}
		out = append(out, n)
	}
	return out, identityFailure("list administrator notices", rows.Err())
}

// DismissAdministratorNotice hides a notice from one administrator. Dismissing
// one that is already dismissed, or that does not exist, is not an error.
func (p *Postgres) DismissAdministratorNotice(ctx context.Context, userID, noticeID string) error {
	_, err := p.pool.Exec(ctx, `INSERT INTO administrator_notice_dismissals (notice_id, user_id, dismissed_at)
        SELECT id, $1, $3 FROM administrator_notices WHERE id::text = $2
        ON CONFLICT DO NOTHING`, userID, noticeID, p.identityNow())
	return identityFailure("dismiss administrator notice", err)
}

// ---- password reset ----

// CompletePasswordReset spends a reset value, sets the new password and ends
// the person's sessions in one transaction. It gives no session: the person
// signs in next, with their second factor if they have one.
func (p *Postgres) CompletePasswordReset(ctx context.Context, tokenHash []byte, passwordHash string) (User, error) {
	if err := validatePasswordHash(passwordHash); err != nil {
		return User{}, err
	}
	var out User
	ctx = withCorrelation(ctx)
	err := p.identityTx(ctx, "complete password reset", func(tx pgx.Tx) error {
		now := p.identityNow()
		if validateTokenHash(tokenHash) != nil {
			return ErrSingleUseInvalid
		}
		// The account is locked before its token, the same order a recovery run
		// takes, so the two cannot wait on each other.
		var owner string
		err := tx.QueryRow(ctx, `SELECT user_id::text FROM one_time_tokens WHERE token_hash = $1 AND purpose = 'password_reset'`, tokenHash).Scan(&owner)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrSingleUseInvalid
		}
		if err != nil {
			return err
		}
		user, err := scanUser(tx.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE id = $1 FOR UPDATE`, owner))
		if err != nil {
			return err
		}
		if _, err := consumeToken(ctx, tx, PurposeReset, tokenHash, now); err != nil {
			return err
		}
		if user.Status != UserActive {
			return ErrSingleUseInvalid
		}
		// An emailed value works only for the address it was sent to, and does
		// not give an account its first password. The operator's has no address.
		var emailed, sameAddress, hasPassword bool
		if err := tx.QueryRow(ctx, `SELECT t.email_normalized IS NOT NULL, COALESCE(t.email_normalized = u.email_normalized, false),
			EXISTS(SELECT 1 FROM password_credentials c WHERE c.user_id = u.id)
			FROM one_time_tokens t JOIN users u ON u.id = t.user_id WHERE t.token_hash = $1`, tokenHash).Scan(&emailed, &sameAddress, &hasPassword); err != nil {
			return err
		}
		if emailed && !(sameAddress && hasPassword) {
			return ErrSingleUseInvalid
		}
		out = user
		ctx = actedBy(ctx, user.ID)
		if err := setPasswordHash(ctx, tx, user.ID, passwordHash, now); err != nil {
			return err
		}
		// Anything else that could reset the password stops working.
		if _, err := tx.Exec(ctx, `UPDATE one_time_tokens SET revoked_at = $2 WHERE user_id = $1 AND purpose = 'password_reset' AND used_at IS NULL AND revoked_at IS NULL`, user.ID, now); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE auth_sessions SET revoked_at = $2, revoked_reason = 'password_reset' WHERE user_id = $1 AND revoked_at IS NULL`, user.ID, now)
		if err != nil {
			return err
		}
		if err := p.recordIdentity(ctx, tx, audit.EventPassResetDone, "", map[string]any{"target_user_id": user.ID, "count": int(tag.RowsAffected())}); err != nil {
			return err
		}
		return nil
	})
	return out, err
}
