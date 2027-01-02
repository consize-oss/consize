package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/jackc/pgx/v5"
)

var (
	_ UserDirectory = (*Postgres)(nil)

	roleRank = map[string]int{RoleViewer: 1, RoleOperator: 2, RoleAdmin: 3}
)

const directoryColumns = `u.id::text, u.username, u.username_normalized, u.email, u.email_normalized, u.email_verified_at,
    u.display_name, u.role, u.can_approve, u.status, u.created_at, u.updated_at, u.disabled_at, u.last_sign_in_at, u.version,
    EXISTS (SELECT 1 FROM password_credentials c WHERE c.user_id = u.id),
    EXISTS (SELECT 1 FROM external_identities e WHERE e.user_id = u.id),
    EXISTS (SELECT 1 FROM mfa_factors f WHERE f.user_id = u.id AND f.confirmed_at IS NOT NULL)`

// activeSession is a signed-in session that still works at time $1.
const activeSession = `s.revoked_at IS NULL AND s.mfa_state <> 'pending' AND s.idle_expires_at > $1 AND s.absolute_expires_at > $1`

func scanDirectoryUser(row pgx.Row) (DirectoryUser, error) {
	var d DirectoryUser
	var password, sso bool
	err := row.Scan(&d.ID, &d.Username, &d.UsernameNormalized, &d.Email, &d.EmailNormalized, &d.EmailVerifiedAt,
		&d.DisplayName, &d.Role, &d.CanApprove, &d.Status, &d.CreatedAt, &d.UpdatedAt, &d.DisabledAt, &d.LastSignInAt, &d.Version,
		&password, &sso, &d.MFAEnrolled, &d.ActiveSessions)
	d.SignInMethods = []string{}
	if password {
		d.SignInMethods = append(d.SignInMethods, AuthLocal)
	}
	if sso {
		d.SignInMethods = append(d.SignInMethods, AuthOIDC)
	}
	return d, err
}

func (p *Postgres) directorySelect() string {
	return `SELECT ` + directoryColumns + `, (SELECT count(*) FROM auth_sessions s WHERE s.user_id = u.id AND ` + activeSession + `) FROM users u`
}

func (p *Postgres) ListDirectory(ctx context.Context, q UserQuery) ([]DirectoryUser, bool, error) {
	args := []any{p.identityNow()}
	where := []string{"true"}
	add := func(condition string, value any) {
		args = append(args, value)
		where = append(where, strings.ReplaceAll(condition, "?", "$"+strconv.Itoa(len(args))))
	}
	if q.Search != "" {
		// The text is matched as written: % and _ are not wildcards.
		pattern := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(strings.ToLower(q.Search)) + "%"
		add(`(u.username_normalized LIKE ? OR u.email_normalized LIKE ? OR lower(u.display_name) LIKE ?)`, pattern)
	}
	if q.Role != "" {
		add(`u.role = ?`, q.Role)
	}
	if q.Status != "" {
		add(`u.status = ?`, q.Status)
	}
	switch q.SignInMethod {
	case AuthLocal:
		where = append(where, `EXISTS (SELECT 1 FROM password_credentials c WHERE c.user_id = u.id)`)
	case AuthOIDC:
		where = append(where, `EXISTS (SELECT 1 FROM external_identities e WHERE e.user_id = u.id)`)
	}
	if q.MFAEnrolled != nil {
		add(`EXISTS (SELECT 1 FROM mfa_factors f WHERE f.user_id = u.id AND f.confirmed_at IS NOT NULL) = ?`, *q.MFAEnrolled)
	}
	if q.After != "" {
		add(`u.username_normalized COLLATE "C" > ?`, q.After)
	}
	limit := collectionLimit(q.Limit)
	rows, err := p.pool.Query(ctx, p.directorySelect()+` WHERE `+strings.Join(where, " AND ")+
		` ORDER BY u.username_normalized COLLATE "C" LIMIT `+strconv.Itoa(limit+1), args...)
	if err != nil {
		return nil, false, identityFailure("list users", err)
	}
	defer rows.Close()
	out := []DirectoryUser{}
	for rows.Next() {
		user, err := scanDirectoryUser(rows)
		if err != nil {
			return nil, false, identityFailure("list users", err)
		}
		out = append(out, user)
	}
	if err := rows.Err(); err != nil {
		return nil, false, identityFailure("list users", err)
	}
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

func (p *Postgres) GetDirectoryUser(ctx context.Context, id string) (DirectoryUser, error) {
	user, err := scanDirectoryUser(p.pool.QueryRow(ctx, p.directorySelect()+` WHERE u.id = $2`, p.identityNow(), id))
	return user, identityFailure("get user", err)
}

// lockUser reads an account and holds it until the transaction ends.
func lockUser(ctx context.Context, tx pgx.Tx, id string) (user User, version int64, err error) {
	if err = tx.QueryRow(ctx, `SELECT version FROM users WHERE id = $1 FOR UPDATE`, id).Scan(&version); err != nil {
		return User{}, 0, err
	}
	user, err = scanUser(tx.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE id = $1`, id))
	return user, version, err
}

func (p *Postgres) ChangeUserAccess(ctx context.Context, id string, change AccessChange) error {
	ctx = withCorrelation(ctx)
	return p.identityTx(ctx, "change user access", func(tx pgx.Tx) error {
		user, version, err := lockUser(ctx, tx, id)
		if err != nil {
			return err
		}
		if version != change.Version {
			return ErrVersionConflict
		}
		role, canApprove := user.Role, user.CanApprove
		if change.Role != nil {
			role = *change.Role
		}
		if change.CanApprove != nil {
			canApprove = *change.CanApprove
		}
		if err := validateRole(role); err != nil {
			return err
		}
		// A viewer only reads. A demotion to viewer drops approval with it.
		if role == RoleViewer && canApprove {
			if change.CanApprove != nil {
				return fmt.Errorf("%w: a viewer cannot approve changes", ErrInvalidIdentityInput)
			}
			canApprove = false
		}
		_, err = p.applyAccess(ctx, tx, user, role, canApprove)
		return err
	})
}

// applyAccess is the only place a role or approval permission changes, so its
// consequences apply however the change was asked for. The caller holds the
// account's row lock.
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
	if before.CanApprove != canApprove {
		if err := p.recordIdentity(ctx, tx, audit.EventUserApprovalChanged, "", map[string]any{"target_user_id": before.ID, "previous_can_approve": before.CanApprove, "can_approve": canApprove}); err != nil {
			return User{}, err
		}
	}
	mayApprove := func(role string, canApprove bool) bool {
		return role == RoleAdmin || role == RoleOperator && canApprove
	}
	// Only an Instance administrator creates and rotates service credentials,
	// so losing that role takes theirs with it.
	if role != RoleAdmin {
		if err := p.revokeServiceCredentialsOf(ctx, tx, before.ID, "owner_lost_access"); err != nil {
			return User{}, err
		}
	}
	if before.Role == RoleAdmin && role != RoleAdmin {
		if err := p.withdrawIssued(ctx, tx, before.ID); err != nil {
			return User{}, err
		}
	}
	if mayApprove(before.Role, before.CanApprove) && !mayApprove(role, canApprove) {
		if err := p.staleApprovals(ctx, tx, before.ID, false); err != nil {
			return User{}, err
		}
	}
	return user, nil
}

// revokeSessions ends every session of a user and records it if any ended.
func (p *Postgres) revokeSessions(ctx context.Context, tx pgx.Tx, userID, reason string) (int, error) {
	tag, err := tx.Exec(ctx, `UPDATE auth_sessions SET revoked_at = $2, revoked_reason = $3 WHERE user_id = $1 AND revoked_at IS NULL`, userID, p.identityNow(), reason)
	if err != nil {
		return 0, err
	}
	count := int(tag.RowsAffected())
	if count == 0 {
		return 0, nil
	}
	return count, p.recordIdentity(ctx, tx, audit.EventSessionRevoked, "", map[string]any{"target_user_id": userID, "reason": reason, "count": count})
}

// withdrawIssued cancels the invitations and reset links a person created and
// have not been used.
func (p *Postgres) withdrawIssued(ctx context.Context, tx pgx.Tx, userID string) error {
	now := p.identityNow()
	if _, err := tx.Exec(ctx, `UPDATE one_time_tokens SET revoked_at = $2 WHERE created_by = $1 AND used_at IS NULL AND revoked_at IS NULL`, userID, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE one_time_tokens SET revoked_at = $2 WHERE used_at IS NULL AND revoked_at IS NULL
        AND id IN (SELECT token_id FROM invitations WHERE invited_by = $1 AND status = 'pending')`, userID, now); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `UPDATE invitations SET status = 'revoked', revoked_at = $2 WHERE invited_by = $1 AND status = 'pending' RETURNING id::text`, userID, now)
	if err != nil {
		return err
	}
	cancelled, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range cancelled {
		if err := p.recordIdentity(ctx, tx, audit.EventInvitationCancelled, "inviter_lost_access", map[string]any{"target": id}); err != nil {
			return err
		}
	}
	return nil
}

// staleApprovals withdraws the open approvals a person decided and, if asked,
// those they requested, so neither can dispatch a change.
func (p *Postgres) staleApprovals(ctx context.Context, tx pgx.Tx, userID string, requested bool) error {
	rows, err := tx.Query(ctx, `SELECT payload FROM approvals WHERE status IN ('pending','approved') ORDER BY id FOR UPDATE`)
	if err != nil {
		return err
	}
	payloads, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
	if err != nil {
		return err
	}
	actor := "consize"
	if a, ok := audit.ActorFromContext(ctx); ok {
		actor = a.ID
	}
	now := p.now().UTC()
	for _, payload := range payloads {
		approval, err := decode[Approval](payload)
		if err != nil {
			return err
		}
		decided := approval.Decision != nil && samePerson(approval.Decision.By, userID)
		if !decided && !(requested && samePerson(approval.Requester, userID)) {
			continue
		}
		next, err := invalidateApproval(approval, actor, now)
		if errors.Is(err, ErrApprovalExpired) {
			continue
		}
		if err != nil {
			return err
		}
		if err := writeApproval(ctx, tx, next, approvalEvent(next, actor, approval.Status, now, false)); err != nil {
			return err
		}
	}
	return nil
}

func (p *Postgres) EnableUser(ctx context.Context, id string) error {
	ctx = withCorrelation(ctx)
	return p.identityTx(ctx, "enable user", func(tx pgx.Tx) error {
		user, _, err := lockUser(ctx, tx, id)
		if err != nil || user.Status == UserActive {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET status = 'active', disabled_at = NULL, updated_at = $2 WHERE id = $1`, id, p.identityNow()); err != nil {
			return err
		}
		return p.recordIdentity(ctx, tx, audit.EventUserEnabled, "", map[string]any{"target_user_id": id})
	})
}

func (p *Postgres) SetDisplayName(ctx context.Context, id, name string) error {
	name = strings.TrimSpace(name)
	if len(name) > 128 {
		return fmt.Errorf("%w: display name is longer than 128 bytes", ErrInvalidIdentityInput)
	}
	tag, err := p.pool.Exec(ctx, `UPDATE users SET display_name = $2, updated_at = $3 WHERE id = $1`, id, name, p.identityNow())
	if err == nil && tag.RowsAffected() == 0 {
		return ErrIdentityNotFound
	}
	return identityFailure("set display name", err)
}

func (p *Postgres) ListUserSessions(ctx context.Context, userID string, after *SessionCursor, limit int) ([]OwnSession, bool, error) {
	limit = collectionLimit(limit)
	args := []any{p.identityNow(), userID}
	where := ""
	if after != nil {
		args = append(args, after.CreatedAt, after.ID)
		where = ` AND (s.created_at, s.id::text) < ($3, $4)`
	}
	rows, err := p.pool.Query(ctx, `SELECT s.id::text, s.auth_method, s.browser, s.created_at, s.last_seen_at FROM auth_sessions s
        WHERE s.user_id = $2 AND `+activeSession+where+` ORDER BY s.created_at DESC, s.id::text DESC LIMIT `+strconv.Itoa(limit+1), args...)
	if err != nil {
		return nil, false, identityFailure("list sessions", err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[OwnSession])
	if err != nil {
		return nil, false, identityFailure("list sessions", err)
	}
	if len(out) > limit {
		return slices.Clip(out[:limit]), true, nil
	}
	return out, false, nil
}

func (p *Postgres) RevokeUserSession(ctx context.Context, userID, sessionID, reason string) error {
	if err := validateRevocationReason(reason); err != nil {
		return err
	}
	return p.identityTx(ctx, "revoke session", func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE auth_sessions SET revoked_at = $3, revoked_reason = $4 WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL`,
			sessionID, userID, p.identityNow(), reason)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrIdentityNotFound
		}
		return p.recordIdentity(ctx, tx, audit.EventSessionRevoked, "", map[string]any{"target_user_id": userID, "reason": reason, "count": 1})
	})
}

func (p *Postgres) CreateResetLink(ctx context.Context, link ResetLink) (time.Time, error) {
	if link.CreatedBy == "" || link.Reason == "" {
		return time.Time{}, fmt.Errorf("%w: a reset link needs its creator and a reason", ErrInvalidIdentityInput)
	}
	var expires time.Time
	err := p.identityTx(ctx, "create reset link", func(tx pgx.Tx) error {
		user, _, err := lockUser(ctx, tx, link.UserID)
		if err != nil {
			return err
		}
		if err := requireLocalPassword(ctx, tx, user); err != nil {
			return err
		}
		if _, err := p.revokeResetLinks(ctx, tx, user.ID); err != nil {
			return err
		}
		now := p.identityNow()
		token, err := insertToken(ctx, tx, NewOneTimeToken{Purpose: PurposeReset, Hash: link.Hash, UserID: user.ID, ExpiresAt: now.Add(ResetLinkLifetime)}, now)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE one_time_tokens SET created_by = $2 WHERE id = $1`, token.ID, link.CreatedBy); err != nil {
			return err
		}
		expires = token.ExpiresAt
		return p.recordIdentity(ctx, tx, audit.EventPassResetAsked, "", map[string]any{"target_user_id": user.ID, "reason": link.Reason})
	})
	return expires, err
}

func (p *Postgres) ResetMFA(ctx context.Context, reset MFAReset) error {
	if reset.ResetBy == "" || reset.Reason == "" {
		return fmt.Errorf("%w: an MFA reset needs who made it and a reason", ErrInvalidIdentityInput)
	}
	ctx = withCorrelation(ctx)
	return p.identityTx(ctx, "reset mfa", func(tx pgx.Tx) error {
		// Enrolment and removal take the same lock, so neither runs alongside.
		user, _, err := lockUser(ctx, tx, reset.UserID)
		if err != nil {
			return err
		}
		if user.Status != UserActive {
			return ErrUserDisabled
		}
		removed, err := tx.Exec(ctx, `DELETE FROM mfa_factors WHERE user_id = $1`, user.ID)
		if err != nil {
			return err
		}
		now := p.identityNow()
		if _, err := tx.Exec(ctx, `UPDATE recovery_codes SET revoked_at = $2 WHERE user_id = $1 AND used_at IS NULL AND revoked_at IS NULL`, user.ID, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET mfa_enrolment_required = true, updated_at = $2 WHERE id = $1`, user.ID, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO credential_resets (user_id, reset_by, reset_at) VALUES ($1, $2, $3)`, user.ID, reset.ResetBy, now); err != nil {
			return err
		}
		if err := p.recordIdentity(ctx, tx, audit.EventMFAReset, "", map[string]any{"target_user_id": user.ID, "reason": reset.Reason, "count": removed.RowsAffected()}); err != nil {
			return err
		}
		_, err = p.revokeSessions(ctx, tx, user.ID, "mfa_reset")
		return err
	})
}

// requireLocalPassword allows a reset only for an active account that signs in
// with a password, while password sign-in is on.
func requireLocalPassword(ctx context.Context, tx pgx.Tx, user User) error {
	if user.Status != UserActive {
		return ErrUserDisabled
	}
	var usable bool
	err := tx.QueryRow(ctx, `SELECT (SELECT local_sign_in_enabled FROM identity_instance)
        AND EXISTS (SELECT 1 FROM password_credentials WHERE user_id = $1)`, user.ID).Scan(&usable)
	if err == nil && !usable {
		return ErrNoLocalSignIn
	}
	return err
}

func (p *Postgres) revokeResetLinks(ctx context.Context, tx pgx.Tx, userID string) (int64, error) {
	tag, err := tx.Exec(ctx, `UPDATE one_time_tokens SET revoked_at = $3 WHERE user_id = $1 AND purpose = $2 AND used_at IS NULL AND revoked_at IS NULL`,
		userID, PurposeReset, p.identityNow())
	return tag.RowsAffected(), err
}

func (p *Postgres) CancelResetLinks(ctx context.Context, userID string) error {
	return p.identityTx(ctx, "cancel reset links", func(tx pgx.Tx) error {
		if _, _, err := lockUser(ctx, tx, userID); err != nil {
			return err
		}
		cancelled, err := p.revokeResetLinks(ctx, tx, userID)
		if err != nil || cancelled == 0 {
			return err
		}
		return p.recordIdentity(ctx, tx, audit.EventPassResetCancelled, "", map[string]any{"target_user_id": userID})
	})
}

// resetToken explains why a link cannot be used. A replaced or cancelled link
// is reported like one that never existed.
func (p *Postgres) resetToken(ctx context.Context, q identityQuerier, hash []byte) (userID, createdBy string, err error) {
	if err := validateTokenHash(hash); err != nil {
		return "", "", ErrSingleUseInvalid
	}
	var expires time.Time
	var used, revoked *time.Time
	err = q.QueryRow(ctx, `SELECT user_id::text, created_by, expires_at, used_at, revoked_at FROM one_time_tokens WHERE token_hash = $1 AND purpose = $2`,
		hash, PurposeReset).Scan(&userID, &createdBy, &expires, &used, &revoked)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", "", ErrSingleUseInvalid
	case err != nil:
		return "", "", err
	case used != nil:
		return "", "", ErrLinkUsed
	case revoked != nil:
		return "", "", ErrSingleUseInvalid
	case !expires.After(p.identityNow()):
		return "", "", ErrLinkExpired
	}
	return userID, createdBy, nil
}

func (p *Postgres) CheckResetToken(ctx context.Context, hash []byte) (User, error) {
	var out User
	err := p.identityTx(ctx, "check reset link", func(tx pgx.Tx) error {
		userID, _, err := p.resetToken(ctx, tx, hash)
		if err != nil {
			return err
		}
		if out, err = scanUser(tx.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE id = $1`, userID)); err != nil {
			return err
		}
		if err := requireLocalPassword(ctx, tx, out); err != nil {
			return ErrSingleUseInvalid
		}
		return nil
	})
	if err != nil {
		return User{}, err
	}
	return out, nil
}

func (p *Postgres) CompletePasswordReset(ctx context.Context, tokenHash []byte, passwordHash string) error {
	if err := validatePasswordHash(passwordHash); err != nil {
		return err
	}
	ctx = withCorrelation(ctx)
	return p.identityTx(ctx, "reset password", func(tx pgx.Tx) error {
		userID, _, err := p.resetToken(ctx, tx, tokenHash)
		if err != nil {
			return err
		}
		// The account is locked before the link, in the order every other
		// change uses, and the link is then read again by consuming it.
		user, _, err := lockUser(ctx, tx, userID)
		if err != nil {
			return err
		}
		userID, createdBy, err := p.resetToken(ctx, tx, tokenHash)
		if err != nil {
			return err
		}
		if err := requireLocalPassword(ctx, tx, user); err != nil {
			return ErrSingleUseInvalid
		}
		now := p.identityNow()
		if _, err := consumeToken(ctx, tx, PurposeReset, tokenHash, now); err != nil {
			return err
		}
		// The time always moves forward, so a sign-in with the old password fails.
		if _, err := tx.Exec(ctx, `UPDATE password_credentials SET hash = $2, changed_at = GREATEST($3, changed_at + interval '1 microsecond') WHERE user_id = $1`,
			userID, passwordHash, now); err != nil {
			return err
		}
		if _, err := p.revokeResetLinks(ctx, tx, userID); err != nil {
			return err
		}
		if createdBy != "" {
			if _, err := tx.Exec(ctx, `INSERT INTO credential_resets (user_id, reset_by, reset_at) VALUES ($1, $2, $3)`, userID, createdBy, now); err != nil {
				return err
			}
		}
		// Nobody is signed in, so the account holder is the actor.
		actx := actedBy(ctx, userID)
		if err := p.recordIdentity(actx, tx, audit.EventPassResetDone, "", map[string]any{"target_user_id": userID}); err != nil {
			return err
		}
		_, err = p.revokeSessions(actx, tx, userID, "password_reset")
		return err
	})
}
