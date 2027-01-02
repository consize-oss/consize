package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/jackc/pgx/v5"
)

// Invitations (CON-116).
//
// Every transaction here takes its locks in one order, so that accepting,
// cancelling, resending and demoting an inviter cannot wait on each other:
//
//	the inviter's user row, then the invitation, then its one-time token.
//
// The address is personal data and is never copied into the audit history, and
// neither is a link or its hash.

// inviterMayGrant is the whole rule for what an inviter can give. Only an
// active Instance administrator holds access management, and nobody can give
// more than that, so an administrator can invite into any role.
func inviterMayGrant(role, status string) bool {
	return status == UserActive && role == RoleAdmin
}

// lockInviter reads the inviter's current access and keeps it unchanged until
// the transaction ends. A demotion or disabling waits for it.
func lockInviter(ctx context.Context, tx pgx.Tx, id string) error {
	var role, status string
	err := tx.QueryRow(ctx, `SELECT role, status FROM users WHERE id = $1 FOR SHARE`, id).Scan(&role, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrInviterNotAuthorized
	}
	if err != nil {
		return err
	}
	if !inviterMayGrant(role, status) {
		return ErrInviterNotAuthorized
	}
	return nil
}

func validInvitationDelivery(delivery string) bool {
	return delivery == DeliveryNotConfigured || delivery == DeliveryEmail
}

// endInvitation ends a pending invitation and its link, and records why.
func (p *Postgres) endInvitation(ctx context.Context, tx pgx.Tx, invitation Invitation, now time.Time, event, reason string) error {
	if _, err := tx.Exec(ctx, `UPDATE invitations SET status = 'revoked', revoked_at = $2 WHERE id = $1 AND status = 'pending'`, invitation.ID, now); err != nil {
		return err
	}
	if invitation.TokenID != "" {
		if _, err := tx.Exec(ctx, `UPDATE one_time_tokens SET revoked_at = $2 WHERE id = $1 AND used_at IS NULL AND revoked_at IS NULL`, invitation.TokenID, now); err != nil {
			return err
		}
	}
	return p.recordIdentity(ctx, tx, event, reason, map[string]any{"target": invitation.ID})
}

// cancelInvitationsBy ends every pending invitation a person made. It runs in
// the transaction that takes away their access, with their user row locked.
func (p *Postgres) cancelInvitationsBy(ctx context.Context, tx pgx.Tx, userID, reason string) error {
	rows, err := tx.Query(ctx, `SELECT `+inviteColumns+` FROM invitations i WHERE i.invited_by = $1 AND i.status = 'pending' ORDER BY i.created_at, i.id FOR UPDATE OF i`, userID)
	if err != nil {
		return err
	}
	var pending []Invitation
	for rows.Next() {
		invitation, err := scanInvitation(rows)
		if err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, invitation)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	now := p.identityNow()
	for _, invitation := range pending {
		if err := p.endInvitation(ctx, tx, invitation, now, audit.EventInvitationCancelled, reason); err != nil {
			return err
		}
	}
	return nil
}

func (p *Postgres) CreateInvitation(ctx context.Context, input NewInvitation) (Invitation, error) {
	if err := validateRole(input.Role); err != nil {
		return Invitation{}, err
	}
	if input.CanApprove && input.Role == RoleViewer {
		return Invitation{}, fmt.Errorf("%w: a viewer cannot approve changes", ErrInvalidIdentityInput)
	}
	// A link nobody proved was delivered by Consize is the safe default.
	if input.Delivery == "" {
		input.Delivery = DeliveryNotConfigured
	}
	if !validInvitationDelivery(input.Delivery) {
		return Invitation{}, fmt.Errorf("%w: unknown delivery", ErrInvalidIdentityInput)
	}
	email, normalized, err := NormalizeEmail(input.Email)
	if err != nil {
		return Invitation{}, err
	}
	var out Invitation
	ctx = withCorrelation(ctx)
	err = p.identityTx(ctx, "create invitation", func(tx pgx.Tx) error {
		now := p.identityNow()
		if err := lockInviter(ctx, tx, input.InvitedBy); err != nil {
			return err
		}
		var taken bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM user_identifiers WHERE normalized = $1)`, normalized).Scan(&taken); err != nil {
			return err
		}
		if taken {
			return ErrIdentifierTaken
		}
		// One live invitation per address. One that ran out no longer counts,
		// and is ended here so that the address can be invited again.
		earlier, err := scanInvitation(tx.QueryRow(ctx, `SELECT `+inviteColumns+` FROM invitations i WHERE i.email_normalized = $1 AND i.status = 'pending' FOR UPDATE OF i`, normalized))
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return err
		case earlier.ExpiresAt.After(now):
			return ErrInvitationPending
		default:
			if err := p.endInvitation(ctx, tx, earlier, now, audit.EventInvitationExpired, "expired_before_new_invitation"); err != nil {
				return err
			}
		}
		token, err := insertToken(ctx, tx, NewOneTimeToken{Purpose: PurposeInvitation, Hash: input.TokenHash, ExpiresAt: input.ExpiresAt}, now)
		if err != nil {
			return err
		}
		out, err = scanInvitation(tx.QueryRow(ctx, `INSERT INTO invitations AS i (email, email_normalized, role, can_approve, invited_by, token_id, created_at, expires_at, delivery)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING `+inviteColumns, email, normalized, input.Role, input.CanApprove, input.InvitedBy, token.ID, now, token.ExpiresAt, input.Delivery))
		if err != nil {
			return err
		}
		// The invited address is personal data and is not copied into the audit history.
		return p.recordIdentity(ctx, tx, audit.EventInvitationCreated, "", map[string]any{
			"target": out.ID, "role": out.Role, "can_approve": out.CanApprove, "mode": deliveryMode(out.Delivery), "expires_at": out.ExpiresAt})
	})
	return out, err
}

// deliveryMode names how a link reaches the person, for the audit history.
func deliveryMode(delivery string) string {
	if delivery == DeliveryEmail {
		return "email"
	}
	return "link"
}

func (p *Postgres) GetInvitation(ctx context.Context, id string) (Invitation, error) {
	invitation, err := scanInvitation(p.pool.QueryRow(ctx, `SELECT `+inviteColumns+` FROM invitations i WHERE i.id = $1`, id))
	return invitation, identityFailure("get invitation", err)
}

// invitationStatus is the SQL condition for one status the API shows.
func invitationStatus(status string) (string, bool) {
	switch status {
	case "":
		return "$1::timestamptz IS NOT NULL", true
	case "pending":
		return "i.status = 'pending' AND i.expires_at > $1::timestamptz", true
	case "expired":
		return "i.status = 'pending' AND i.expires_at <= $1::timestamptz", true
	case "accepted":
		return "i.status = 'accepted' AND $1::timestamptz IS NOT NULL", true
	case "cancelled":
		return "i.status = 'revoked' AND $1::timestamptz IS NOT NULL", true
	}
	return "", false
}

func (p *Postgres) ListInvitations(ctx context.Context, query InvitationQuery) (InvitationPage, error) {
	condition, ok := invitationStatus(query.Status)
	if !ok {
		return InvitationPage{}, ErrInvalidIdentityInput
	}
	limit := min(max(query.Limit, 1), 200)
	args := []any{p.identityNow()}
	sql := `SELECT ` + inviteColumns + ` FROM invitations i WHERE ` + condition
	if query.After != nil {
		args = append(args, query.After.CreatedAt, query.After.ID)
		sql += ` AND (i.created_at, i.id) < ($2, $3::uuid)`
	}
	args = append(args, limit+1)
	sql += ` ORDER BY i.created_at DESC, i.id DESC LIMIT $` + strconv.Itoa(len(args))
	rows, err := p.pool.Query(ctx, sql, args...)
	if err != nil {
		return InvitationPage{}, identityFailure("list invitations", err)
	}
	defer rows.Close()
	var page InvitationPage
	for rows.Next() {
		invitation, err := scanInvitation(rows)
		if err != nil {
			return InvitationPage{}, identityFailure("list invitations", err)
		}
		page.Invitations = append(page.Invitations, invitation)
	}
	if err := rows.Err(); err != nil {
		return InvitationPage{}, identityFailure("list invitations", err)
	}
	if len(page.Invitations) > limit {
		page.Invitations, page.HasMore = page.Invitations[:limit], true
	}
	return page, nil
}

func (p *Postgres) RevokeInvitation(ctx context.Context, id string) (Invitation, error) {
	var out Invitation
	ctx = withCorrelation(ctx)
	err := p.identityTx(ctx, "revoke invitation", func(tx pgx.Tx) error {
		invitation, err := lockPendingInvitation(ctx, tx, id)
		if err != nil {
			return err
		}
		now := p.identityNow()
		if err := p.endInvitation(ctx, tx, invitation, now, audit.EventInvitationCancelled, ""); err != nil {
			return err
		}
		invitation.Status, invitation.RevokedAt = InvitationRevoked, &now
		out = invitation
		return nil
	})
	return out, err
}

// lockPendingInvitation locks an invitation that has not been accepted or
// cancelled. It may have run out: it can still be cancelled or sent again.
func lockPendingInvitation(ctx context.Context, tx pgx.Tx, id string) (Invitation, error) {
	invitation, err := scanInvitation(tx.QueryRow(ctx, `SELECT `+inviteColumns+` FROM invitations i WHERE i.id = $1 FOR UPDATE OF i`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Invitation{}, ErrIdentityNotFound
	}
	if err != nil {
		return Invitation{}, err
	}
	if invitation.Status != InvitationPending {
		return Invitation{}, ErrInvitationUnavailable
	}
	return invitation, nil
}

func (p *Postgres) ResendInvitation(ctx context.Context, input ResendInvitation) (Invitation, error) {
	if !validInvitationDelivery(input.Delivery) {
		return Invitation{}, fmt.Errorf("%w: unknown delivery", ErrInvalidIdentityInput)
	}
	var out Invitation
	ctx = withCorrelation(ctx)
	err := p.identityTx(ctx, "resend invitation", func(tx pgx.Tx) error {
		invitation, err := lockPendingInvitation(ctx, tx, input.ID)
		if err != nil {
			return err
		}
		now := p.identityNow()
		var taken bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM user_identifiers WHERE normalized = (SELECT email_normalized FROM invitations WHERE id = $1))`, invitation.ID).Scan(&taken); err != nil {
			return err
		}
		if taken {
			return ErrIdentifierTaken
		}
		if !invitation.ExpiresAt.After(now) {
			if err := p.recordIdentity(ctx, tx, audit.EventInvitationExpired, "expired_before_resend", map[string]any{"target": invitation.ID}); err != nil {
				return err
			}
		}
		// The earlier link stops working in the same transaction that makes the new one.
		if invitation.TokenID != "" {
			if _, err := tx.Exec(ctx, `UPDATE one_time_tokens SET revoked_at = $2 WHERE id = $1 AND used_at IS NULL AND revoked_at IS NULL`, invitation.TokenID, now); err != nil {
				return err
			}
		}
		token, err := insertToken(ctx, tx, NewOneTimeToken{Purpose: PurposeInvitation, Hash: input.TokenHash, ExpiresAt: input.ExpiresAt}, now)
		if err != nil {
			return err
		}
		out, err = scanInvitation(tx.QueryRow(ctx, `UPDATE invitations AS i SET token_id = $2, expires_at = $3, delivery = $4, resent_at = $5 WHERE i.id = $1 RETURNING `+inviteColumns,
			invitation.ID, token.ID, token.ExpiresAt, input.Delivery, now))
		if err != nil {
			return err
		}
		return p.recordIdentity(ctx, tx, audit.EventInvitationResent, "", map[string]any{"target": out.ID, "mode": deliveryMode(out.Delivery), "expires_at": out.ExpiresAt})
	})
	return out, err
}

func (p *Postgres) MarkInvitationDeliveryFailed(ctx context.Context, id, tokenID string) error {
	_, err := p.pool.Exec(ctx, `UPDATE invitations SET delivery = 'failed' WHERE id = $1 AND token_id = $2 AND status = 'pending'`, id, tokenID)
	return identityFailure("mark invitation delivery failed", err)
}

// invitationByLink finds the invitation a link belongs to, and says why the
// link cannot be used if it cannot. inviterGone is true when the inviter no
// longer holds the access to invite; the link is then cancelled.
func invitationByLink(ctx context.Context, q identityQuerier, hash []byte, now time.Time) (invitation Invitation, inviterGone bool, err error) {
	if validateTokenHash(hash) != nil {
		return Invitation{}, false, ErrSingleUseInvalid
	}
	var tokenID string
	var used, revoked *time.Time
	err = q.QueryRow(ctx, `SELECT id::text, used_at, revoked_at FROM one_time_tokens WHERE token_hash = $1 AND purpose = 'invitation'`, hash).Scan(&tokenID, &used, &revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return Invitation{}, false, ErrSingleUseInvalid
	}
	if err != nil {
		return Invitation{}, false, err
	}
	invitation, err = scanInvitation(q.QueryRow(ctx, `SELECT `+inviteColumns+` FROM invitations i WHERE i.token_id = $1`, tokenID))
	if errors.Is(err, pgx.ErrNoRows) {
		// A link that a newer one replaced no longer belongs to any invitation.
		if revoked != nil {
			return Invitation{}, false, ErrInvitationCancelled
		}
		return Invitation{}, false, ErrSingleUseInvalid
	}
	if err != nil {
		return Invitation{}, false, err
	}
	switch {
	case invitation.Status == InvitationAccepted || used != nil:
		return invitation, false, ErrInvitationUsed
	case invitation.Status == InvitationRevoked || revoked != nil:
		return invitation, false, ErrInvitationCancelled
	case !invitation.ExpiresAt.After(now):
		return invitation, false, ErrInvitationExpired
	}
	var role, status string
	err = q.QueryRow(ctx, `SELECT role, status FROM users WHERE id = $1`, invitation.InvitedBy).Scan(&role, &status)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Invitation{}, false, err
	}
	if err != nil || !inviterMayGrant(role, status) {
		return invitation, true, ErrInvitationCancelled
	}
	return invitation, false, nil
}

func (p *Postgres) InspectInvitation(ctx context.Context, tokenHash []byte) (Invitation, error) {
	invitation, _, err := invitationByLink(ctx, p.pool, tokenHash, p.identityNow())
	return invitation, identityFailure("inspect invitation", err)
}

// errInviterGone moves the decision to end an invitation out of a transaction
// that has to roll back.
var errInviterGone = &identityFault{"inviter no longer holds access"}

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
	var ended Invitation
	err := p.identityTx(ctx, "accept invitation", func(tx pgx.Tx) error {
		now := p.identityNow()
		// Read first without locks, to learn whose access to hold.
		found, inviterGone, err := invitationByLink(ctx, tx, input.TokenHash, now)
		if err != nil {
			if inviterGone {
				ended = found
				return errInviterGone
			}
			return err
		}
		if err := lockInviter(ctx, tx, found.InvitedBy); err != nil {
			if errors.Is(err, ErrInviterNotAuthorized) {
				ended = found
				return errInviterGone
			}
			return err
		}
		invitation, err := scanInvitation(tx.QueryRow(ctx, `SELECT `+inviteColumns+` FROM invitations i WHERE i.id = $1 AND i.token_id = $2 AND i.status = 'pending' FOR UPDATE OF i`, found.ID, found.TokenID))
		if errors.Is(err, pgx.ErrNoRows) {
			// Another request finished first. Say what happened to the link.
			if _, _, current := invitationByLink(ctx, tx, input.TokenHash, now); current != nil {
				return current
			}
			return ErrInvitationCancelled
		}
		if err != nil {
			return err
		}
		if !invitation.ExpiresAt.After(now) {
			return ErrInvitationExpired
		}
		// One conditional UPDATE: of any number of simultaneous acceptances,
		// exactly one finds the link unused.
		if _, err := consumeToken(ctx, tx, PurposeInvitation, input.TokenHash, now); err != nil {
			return ErrInvitationCancelled
		}
		_, invitedEmail, err := NormalizeEmail(invitation.Email)
		if err != nil {
			return err
		}
		var taken bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM user_identifiers WHERE normalized = $1)`, invitedEmail).Scan(&taken); err != nil {
			return err
		}
		if taken {
			// Someone has the address since. Accepting must not reach that account.
			return ErrInvitationCancelled
		}
		username, verified := input.Username, invitation.Delivery == DeliveryEmail && !invitation.MessageFailed
		if input.External != nil {
			// The provider must vouch for the invited address itself. A matching
			// subject, a similar address or an unverified one is not enough.
			claimed := ""
			if _, normalized, err := NormalizeEmail(input.External.Email); err == nil {
				claimed = normalized
			}
			if !input.External.EmailVerified || claimed == "" || claimed != invitedEmail {
				return ErrInvitationIdentity
			}
			verified = true
			// A person who joins through the provider chooses no username, so
			// one is made from the address unless the caller gives one.
			if username == "" {
				if username, err = availableUsername(ctx, tx, invitedEmail); err != nil {
					return err
				}
			}
		}
		out, err = insertUser(ctx, tx, NewUser{Username: username, Email: invitation.Email, DisplayName: input.DisplayName,
			Role: invitation.Role, CanApprove: invitation.CanApprove, EmailVerified: verified}, now)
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
	if errors.Is(err, errInviterGone) {
		// The attempt rolled back. End the invitation on its own, so the link
		// says so next time, and so the list shows it as cancelled.
		err = p.identityTx(ctx, "cancel invitation of a former inviter", func(tx pgx.Tx) error {
			current, err := scanInvitation(tx.QueryRow(ctx, `SELECT `+inviteColumns+` FROM invitations i WHERE i.id = $1 AND i.status = 'pending' FOR UPDATE OF i`, ended.ID))
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			return p.endInvitation(ctx, tx, current, p.identityNow(), audit.EventInvitationCancelled, "inviter_lost_access")
		})
		if err == nil {
			err = ErrInvitationCancelled
		}
	}
	return out, identityFailure("accept invitation", err)
}

// availableUsername derives a username from the invited address, for a person
// who joins through single sign-on and so chooses none. It takes the part
// before the @, keeps what a username allows, and adds a number if needed.
func availableUsername(ctx context.Context, q identityQuerier, normalizedEmail string) (string, error) {
	local, _, _ := strings.Cut(normalizedEmail, "@")
	var base strings.Builder
	for _, r := range local {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			base.WriteRune(r)
		default:
			base.WriteByte('_')
		}
	}
	name := strings.TrimLeft(base.String(), "._-")
	if len(name) > 56 {
		name = name[:56]
	}
	if len(name) < 3 {
		name = "user-" + name
	}
	for n := 1; n <= 200; n++ {
		candidate := name
		if n > 1 {
			candidate = name + "-" + strconv.Itoa(n)
		}
		var taken bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM user_identifiers WHERE normalized = $1)`, candidate).Scan(&taken); err != nil {
			return "", err
		}
		if !taken {
			return candidate, nil
		}
	}
	return "", ErrIdentifierTaken
}
