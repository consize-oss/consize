package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/jackc/pgx/v5"
)

// Access through single sign-on (CON-106). Locks are always taken in this
// order, so that no two operations wait for each other: the provider, the
// instance row, people, then the lock that keeps an administrator.
const (
	lockProvider       = `SELECT pg_advisory_xact_lock(hashtext('consize.sso_provider'))`
	lockProviderShared = `SELECT pg_advisory_xact_lock_shared(hashtext('consize.sso_provider'))`
	lockAdministrators = `SELECT pg_advisory_xact_lock(7340290614118201)`
)

// currentProvider reads the provider and keeps it, its mappings and its rules
// from changing until the transaction ends. It returns ErrSSOChanged unless the
// provider is on and still has the given revision.
func currentProvider(ctx context.Context, tx pgx.Tx, revision int64) (SSOProvider, error) {
	if _, err := tx.Exec(ctx, lockProviderShared); err != nil {
		return SSOProvider{}, err
	}
	provider, err := scanSSOProvider(tx.QueryRow(ctx, `SELECT `+ssoColumns+` FROM sso_provider`))
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (!provider.Enabled || provider.Revision != revision) {
		return SSOProvider{}, ErrSSOChanged
	}
	return provider, err
}

// checkSSOProof makes a new session wait for, and then notice, a change to the
// provider or to the person since the sign-in was decided.
func checkSSOProof(ctx context.Context, tx pgx.Tx, userID string, proof SSOSessionProof) error {
	if _, err := currentProvider(ctx, tx, proof.Revision); err != nil {
		return err
	}
	// The row lock makes a change to the person wait until the session exists.
	// It is exclusive because starting the session also writes this row, which
	// two sign-ins holding a shared lock would wait on each other to do.
	var same bool
	err := tx.QueryRow(ctx, `SELECT updated_at = $2 FROM users WHERE id = $1 FOR UPDATE`, userID, proof.UserUpdatedAt).Scan(&same)
	if err == nil && !same {
		return ErrSSOChanged
	}
	return err
}

func setManualAccess(ctx context.Context, tx pgx.Tx, userID string) error {
	_, err := tx.Exec(ctx, `UPDATE users SET access_source = 'manual', sso_groups = '{}' WHERE id = $1 AND access_source = 'sso'`, userID)
	return err
}

// managedByGroups is whether the groups of the current provider decide the
// access of user u.
const managedByGroups = `(u.access_source = 'sso' AND EXISTS (SELECT 1 FROM external_identities e JOIN sso_provider s ON s.issuer_url = e.issuer WHERE e.user_id = u.id))`

// takeManualAccess lets an administrator set the role of a locked person. While
// the person is linked to the current provider its groups decide, and this is
// refused. Otherwise, such as after the provider was replaced, nobody would.
func takeManualAccess(ctx context.Context, tx pgx.Tx, userID string) error {
	var managed bool
	if err := tx.QueryRow(ctx, `SELECT `+managedByGroups+` FROM users u WHERE id = $1`, userID).Scan(&managed); err != nil {
		return err
	}
	if managed {
		return ErrAccessManagedByGroups
	}
	return setManualAccess(ctx, tx, userID)
}

// administratorCanSignIn reports whether any active administrator has a way in.
// The caller holds the administrator lock.
func administratorCanSignIn(ctx context.Context, tx pgx.Tx) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users u WHERE u.role = 'admin' AND u.status = 'active' AND (
		EXISTS (SELECT 1 FROM external_identities e JOIN sso_provider s ON s.issuer_url = e.issuer AND s.enabled WHERE e.user_id = u.id)
		OR (SELECT local_sign_in_enabled FROM identity_instance) AND EXISTS (SELECT 1 FROM password_credentials c WHERE c.user_id = u.id)))`).Scan(&ok)
	return ok, err
}

func readMappings(ctx context.Context, q identityQuerier) ([]GroupMapping, error) {
	rows, err := q.Query(ctx, `SELECT id::text, group_name, role, can_approve FROM sso_group_mappings
		ORDER BY CASE role WHEN 'admin' THEN 1 WHEN 'operator' THEN 2 ELSE 3 END, group_name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (GroupMapping, error) {
		var m GroupMapping
		err := row.Scan(&m.ID, &m.Group, &m.Role, &m.CanApprove)
		return m, err
	})
}

// ---- sign-in ----

func (p *Postgres) AdmitSSO(ctx context.Context, identity SSOIdentity, revision int64) (SSOAdmission, error) {
	ctx = withCorrelation(ctx)
	for attempt := 1; ; attempt++ {
		var out SSOAdmission
		err := p.identityTx(ctx, "admit single sign-on", func(tx pgx.Tx) (err error) {
			out, err = p.admitSSO(ctx, tx, identity, revision, attempt > 1)
			return err
		})
		if errors.Is(err, ErrSSOChanged) {
			return SSOAdmission{Refused: RefusedSettingsChanged}, nil
		}
		// Another sign-in took the name, or created this very account, first.
		if (errors.Is(err, ErrIdentifierTaken) || errors.Is(err, ErrExternalIdentityLinked)) && attempt < 4 {
			continue
		}
		if err != nil {
			return SSOAdmission{}, err
		}
		return out, nil
	}
}

func (p *Postgres) admitSSO(ctx context.Context, tx pgx.Tx, identity SSOIdentity, revision int64, contested bool) (SSOAdmission, error) {
	provider, err := currentProvider(ctx, tx, revision)
	if err != nil {
		return SSOAdmission{}, err
	}
	if identity.Issuer != provider.IssuerURL || identity.Subject == "" {
		return SSOAdmission{}, ErrSSOChanged
	}
	// Two tabs of the same new person take turns. Otherwise the second would find
	// the address of the account the first just created, and call it a stranger's.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(106, hashtext($1))`, identity.Issuer+"\n"+identity.Subject); err != nil {
		return SSOAdmission{}, err
	}
	user, err := scanUser(tx.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE id = (SELECT user_id FROM external_identities WHERE issuer = $1 AND subject = $2) FOR UPDATE`,
		identity.Issuer, identity.Subject))
	known := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return SSOAdmission{}, err
	}
	if known {
		if user.Status != UserActive {
			return SSOAdmission{User: user, Refused: RefusedAccount}, nil
		}
		var source string
		if err := tx.QueryRow(ctx, `SELECT access_source FROM users WHERE id = $1`, user.ID).Scan(&source); err != nil {
			return SSOAdmission{}, err
		}
		if source == AccessManual {
			return SSOAdmission{User: user}, nil
		}
	}
	// A list that may be missing groups is not an empty list. Nobody gains
	// access from it, and nobody loses any.
	if identity.GroupsProblem != "" {
		return SSOAdmission{User: user, Refused: identity.GroupsProblem}, nil
	}
	mappings, err := readMappings(ctx, tx)
	if err != nil {
		return SSOAdmission{}, err
	}
	granted := accessRules{mappings, provider.UninvitedAccess, provider.DefaultRole}.resolve(identity.Groups)
	if known {
		return p.admitManaged(ctx, tx, user, granted)
	}
	return p.admitNewPerson(ctx, tx, identity, granted, contested)
}

// admitManaged gives a group-managed person what their groups grant today.
func (p *Postgres) admitManaged(ctx context.Context, tx pgx.Tx, user User, granted grantedAccess) (SSOAdmission, error) {
	change := func(tx pgx.Tx) (User, error) {
		out := user
		// Losing access also touches the row of someone whose role stays the same,
		// so that a sign-in allowed a moment ago cannot start a session.
		if user.Role != granted.role || user.CanApprove != granted.approve || !granted.allowed {
			var err error
			if out, err = p.applyAccess(ctx, tx, user, granted.role, granted.approve); err != nil {
				return User{}, err
			}
		}
		if user.Role == RoleAdmin && granted.role != RoleAdmin {
			ok, err := administratorCanSignIn(ctx, tx)
			if err != nil {
				return User{}, err
			}
			if !ok {
				return User{}, ErrLastAdministrator
			}
		}
		// Sessions opened with other access end, whether it was more or less.
		if !granted.allowed {
			return out, p.endSessionsOf(ctx, tx, user.ID, "access_removed")
		}
		if out.Role != user.Role || out.CanApprove != user.CanApprove {
			return out, p.endSessionsOf(ctx, tx, user.ID, "access_changed")
		}
		return out, nil
	}
	// A savepoint, so that a refused reduction leaves the sign-in to go on.
	attempt, err := tx.Begin(ctx)
	if err != nil {
		return SSOAdmission{}, err
	}
	out, err := change(attempt)
	kept := errors.Is(identityFailure("change access", err), ErrLastAdministrator)
	switch {
	case kept:
		if err := attempt.Rollback(ctx); err != nil {
			return SSOAdmission{}, err
		}
		out = user
		if err := p.recordIdentity(ctx, tx, audit.EventSSOAdminKept, "", map[string]any{"target_user_id": user.ID, "role": user.Role}); err != nil {
			return SSOAdmission{}, err
		}
	case err != nil:
		return SSOAdmission{}, err
	default:
		if err := attempt.Commit(ctx); err != nil {
			return SSOAdmission{}, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE users SET sso_groups = $2 WHERE id = $1`, user.ID, granted.groups); err != nil {
		return SSOAdmission{}, err
	}
	if !granted.allowed && !kept {
		return SSOAdmission{User: out, Refused: RefusedNoAccess}, nil
	}
	return SSOAdmission{User: out, Kept: kept}, nil
}

// admitNewPerson creates an account when a group or the default role allows it.
func (p *Postgres) admitNewPerson(ctx context.Context, tx pgx.Tx, identity SSOIdentity, granted grantedAccess, contested bool) (SSOAdmission, error) {
	// An address that is in use never leads to that account. The person is told
	// to sign in and connect it. Before access is known, only someone whose
	// provider checked the address is told that it is in use.
	clash := RefusedEmailMissing
	if _, normalized, err := NormalizeEmail(identity.Email); err == nil {
		var taken, invited bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM user_identifiers WHERE normalized = $1),
			EXISTS (SELECT 1 FROM invitations i JOIN one_time_tokens t ON t.id = i.token_id WHERE i.email_normalized = $1 AND i.status = 'pending'
				AND t.used_at IS NULL AND t.revoked_at IS NULL AND t.expires_at > $2)`, normalized, p.identityNow()).Scan(&taken, &invited); err != nil {
			return SSOAdmission{}, err
		}
		switch {
		case taken:
			clash = RefusedEmailInUse
		case invited:
			// The invitation decides the access of this person, not a group.
			clash = RefusedInvitationPending
		default:
			clash = ""
		}
	}
	if clash != "" && (granted.allowed || identity.EmailVerified && clash != RefusedEmailMissing) {
		return SSOAdmission{Refused: clash}, nil
	}
	if !granted.allowed {
		return SSOAdmission{Refused: RefusedNotLinked}, nil
	}
	username, err := freeUsername(ctx, tx, identity, contested)
	if err != nil {
		return SSOAdmission{}, err
	}
	now := p.identityNow()
	user, err := insertUser(ctx, tx, NewUser{Username: username, Email: identity.Email, DisplayName: displayName(identity.Name),
		Role: granted.role, CanApprove: granted.approve, EmailVerified: identity.EmailVerified}, now)
	if err != nil {
		return SSOAdmission{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE users SET access_source = 'sso', sso_groups = $2 WHERE id = $1`, user.ID, granted.groups); err != nil {
		return SSOAdmission{}, err
	}
	if _, err := linkExternalIdentity(ctx, tx, identity.Issuer, identity.Subject, user.ID, now); err != nil {
		return SSOAdmission{}, err
	}
	decision := "default_role"
	if len(granted.groups) > 0 {
		decision = "group_mapping"
	}
	return SSOAdmission{User: user, Created: true}, p.recordIdentity(actedBy(ctx, user.ID), tx, audit.EventSSOIdentityLinked, "account_created",
		map[string]any{"target_user_id": user.ID, "method": "sso", "role": user.Role, "can_approve": user.CanApprove, "decision": decision})
}

// displayName cuts a provider's name to what an account can hold.
func displayName(name string) string {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(name, "")))
	for len(name) > 128 {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	return name
}

// freeUsername suggests a name nobody has, from what the provider calls the
// person. It is only a label: it never connects anyone to an account.
// A contested name was just taken by a simultaneous sign-in, so the next ones
// would be too, and a random one is used.
func freeUsername(ctx context.Context, tx pgx.Tx, identity SSOIdentity, contested bool) (string, error) {
	base := ""
	for _, source := range []string{identity.PreferredUsername, identity.Email} {
		source, _, _ = strings.Cut(strings.ToLower(source), "@")
		source = strings.Trim(strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-' {
				return r
			}
			return '-'
		}, source), "._-")
		if len(source) > 56 {
			source = strings.TrimRight(source[:56], "._-")
		}
		if len(source) >= 3 {
			base = source
			break
		}
	}
	id, err := newUUID()
	if err != nil {
		return "", err
	}
	candidates := []string{"user-" + id[:8]}
	if base != "" {
		candidates = []string{base, base + "-2", base + "-3", base + "-4", base + "-" + id[:6], candidates[0]}
	}
	if contested && base != "" {
		candidates = candidates[4:]
	}
	for _, candidate := range candidates {
		var taken bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM user_identifiers WHERE normalized = $1)`, candidate).Scan(&taken); err != nil {
			return "", err
		}
		if !taken {
			return candidate, nil
		}
	}
	return "", ErrIdentifierTaken
}

// ---- sessions ----

func (p *Postgres) endSessionsOf(ctx context.Context, tx pgx.Tx, userID, reason string) error {
	tag, err := tx.Exec(ctx, `UPDATE auth_sessions SET revoked_at = $2, revoked_reason = $3 WHERE user_id = $1 AND revoked_at IS NULL`, userID, p.identityNow(), reason)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	return p.recordIdentity(ctx, tx, audit.EventSessionRevoked, reason, map[string]any{"target_user_id": userID, "reason": reason, "count": int(tag.RowsAffected())})
}

// ---- linking ----

func (p *Postgres) LinkSSO(ctx context.Context, userID, issuer, subject string, revision int64) error {
	return p.identityTx(ctx, "link single sign-on", func(tx pgx.Tx) error {
		provider, err := currentProvider(ctx, tx, revision)
		if err != nil {
			return err
		}
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM users WHERE id = $1 FOR UPDATE`, userID).Scan(&status); err != nil {
			return err
		}
		if status != UserActive || provider.IssuerURL != issuer {
			return ErrSSOChanged
		}
		if _, err := linkExternalIdentity(ctx, tx, issuer, subject, userID, p.identityNow()); err != nil {
			return err
		}
		return p.recordIdentity(ctx, tx, audit.EventSSOIdentityLinked, "", map[string]any{"target_user_id": userID, "method": "sso"})
	})
}

func (p *Postgres) UnlinkSSO(ctx context.Context, userID string) error {
	ctx = withCorrelation(ctx)
	return p.identityTx(ctx, "unlink single sign-on", func(tx pgx.Tx) error {
		// Local sign-in cannot be turned off while this decides.
		var local bool
		if err := tx.QueryRow(ctx, `SELECT local_sign_in_enabled FROM identity_instance FOR SHARE`).Scan(&local); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, userID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM external_identities WHERE user_id = $1`, userID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrIdentityNotFound
		}
		var hasPassword bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM password_credentials WHERE user_id = $1)`, userID).Scan(&hasPassword); err != nil {
			return err
		}
		if !local || !hasPassword {
			return ErrLastSignInMethod
		}
		// A sign-in that was already allowed must not start a session now.
		if _, err := tx.Exec(ctx, `UPDATE users SET updated_at = $2 WHERE id = $1`, userID, p.identityNow()); err != nil {
			return err
		}
		ended, err := tx.Exec(ctx, `UPDATE auth_sessions SET revoked_at = $2, revoked_reason = 'sso_unlinked' WHERE user_id = $1 AND auth_method = 'oidc' AND revoked_at IS NULL`, userID, p.identityNow())
		if err != nil {
			return err
		}
		return p.recordIdentity(ctx, tx, audit.EventSSOIdentityUnlinked, "", map[string]any{"target_user_id": userID, "method": "sso", "count": int(ended.RowsAffected())})
	})
}

// ---- group mappings ----

func (p *Postgres) ListGroupMappings(ctx context.Context) ([]GroupMapping, error) {
	out, err := readMappings(ctx, p.pool)
	if err != nil {
		return nil, identityFailure("list group mappings", err)
	}
	for i := range out {
		if err := readMembers(ctx, p.pool, &out[i]); err != nil {
			return nil, identityFailure("list group mappings", err)
		}
	}
	return out, nil
}

func readMembers(ctx context.Context, q identityQuerier, m *GroupMapping) (err error) {
	m.MemberCount, m.Members, err = readPeople(ctx, q, `u.access_source = 'sso' AND $1 = ANY (u.sso_groups)`, m.Group)
	return err
}

// readPeople counts the active people who match, and names the first of them.
func readPeople(ctx context.Context, q identityQuerier, where string, args ...any) (int, []Person, error) {
	rows, err := q.Query(ctx, fmt.Sprintf(`SELECT u.id::text, u.username, count(*) OVER () FROM users u WHERE u.status = 'active' AND %s ORDER BY u.username_normalized LIMIT %d`, where, peopleShown), args...)
	if err != nil {
		return 0, nil, err
	}
	total := 0
	people, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Person, error) {
		var person Person
		err := row.Scan(&person.ID, &person.Username, &total)
		return person, err
	})
	return total, people, err
}

// changeMappings runs one change to the mappings and applies its effect on the
// people already known. change returns the ID of what it touched.
func (p *Postgres) changeMappings(ctx context.Context, op, reason, actorID string, change func(tx pgx.Tx) (string, map[string]any, error)) (GroupMapping, error) {
	var out GroupMapping
	ctx = withCorrelation(ctx)
	err := p.identityTx(ctx, op, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, lockProvider); err != nil {
			return err
		}
		provider, err := scanSSOProvider(tx.QueryRow(ctx, `SELECT `+ssoColumns+` FROM sso_provider`))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrIdentityNotFound
		}
		if err != nil {
			return err
		}
		before, err := readMappings(ctx, tx)
		if err != nil {
			return err
		}
		id, details, err := change(tx)
		if err != nil {
			return err
		}
		after, err := readMappings(ctx, tx)
		if err != nil {
			return err
		}
		affected, err := p.applyRules(ctx, tx, accessRules{before, provider.UninvitedAccess, provider.DefaultRole}, accessRules{after, provider.UninvitedAccess, provider.DefaultRole}, actorID)
		if err != nil {
			return err
		}
		details["target"], details["count"] = id, affected
		if err := p.recordIdentity(ctx, tx, audit.EventSSOAccessMapChanged, reason, details); err != nil {
			return err
		}
		if i := slices.IndexFunc(after, func(m GroupMapping) bool { return m.ID == id }); i >= 0 {
			out = after[i]
			return readMembers(ctx, tx, &out)
		}
		return nil
	})
	return out, err
}

// applyRules finds the group-managed people whom new rules treat differently,
// going by the groups of their last sign-in. What they lose, they lose now. What
// they gain waits until the provider confirms their groups again, so their
// sessions end in either case. It returns how many people that is.
func (p *Postgres) applyRules(ctx context.Context, tx pgx.Tx, before, after accessRules, actorID string) (int, error) {
	type managed struct {
		user   User
		groups []string
	}
	rows, err := tx.Query(ctx, `SELECT id::text, role, can_approve, sso_groups FROM users WHERE access_source = 'sso' ORDER BY id FOR UPDATE`)
	if err != nil {
		return 0, err
	}
	people, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (managed, error) {
		var m managed
		err := row.Scan(&m.user.ID, &m.user.Role, &m.user.CanApprove, &m.groups)
		return m, err
	})
	if err != nil {
		return 0, err
	}
	affected, demoted := 0, false
	for _, m := range people {
		now := after.resolve(m.groups)
		if before.resolve(m.groups).same(now) {
			continue
		}
		affected++
		role, approve := m.user.Role, m.user.CanApprove && now.approve
		if roleOrder[now.role] < roleOrder[role] {
			role = now.role
		}
		if role != m.user.Role || approve != m.user.CanApprove || !now.allowed {
			if m.user.ID == actorID {
				return 0, ErrOwnAccountChange
			}
			demoted = demoted || m.user.Role == RoleAdmin && role != RoleAdmin
			if _, err := p.applyAccess(ctx, tx, m.user, role, approve); err != nil {
				return 0, err
			}
		}
		if err := p.endSessionsOf(ctx, tx, m.user.ID, "access_mapping_changed"); err != nil {
			return 0, err
		}
	}
	if demoted {
		ok, err := administratorCanSignIn(ctx, tx)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, ErrLastAdministrator
		}
	}
	return affected, nil
}

func validateMapping(input GroupMappingInput) error {
	if err := validateRole(input.Role); err != nil {
		return err
	}
	if input.Group == "" || utf8.RuneCountInString(input.Group) > 256 || input.Role == RoleViewer && input.CanApprove {
		return ErrInvalidIdentityInput
	}
	return nil
}

func (p *Postgres) CreateGroupMapping(ctx context.Context, input GroupMappingInput) (GroupMapping, error) {
	if err := validateMapping(input); err != nil {
		return GroupMapping{}, err
	}
	return p.changeMappings(ctx, "create group mapping", "mapping_created", "", func(tx pgx.Tx) (string, map[string]any, error) {
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM sso_group_mappings`).Scan(&count); err != nil {
			return "", nil, err
		}
		if count >= MaxGroupMappings {
			return "", nil, ErrTooManyMappings
		}
		var id string
		err := tx.QueryRow(ctx, `INSERT INTO sso_group_mappings (group_name, role, can_approve, created_at, updated_at) VALUES ($1, $2, $3, $4, $4) RETURNING id::text`,
			input.Group, input.Role, input.CanApprove, p.identityNow()).Scan(&id)
		return id, map[string]any{"group": input.Group, "role": input.Role, "can_approve": input.CanApprove}, err
	})
}

func (p *Postgres) UpdateGroupMapping(ctx context.Context, id string, input GroupMappingInput, actorID string) (GroupMapping, error) {
	if err := validateMapping(input); err != nil {
		return GroupMapping{}, err
	}
	return p.changeMappings(ctx, "update group mapping", "mapping_updated", actorID, func(tx pgx.Tx) (string, map[string]any, error) {
		var old GroupMapping
		if err := tx.QueryRow(ctx, `SELECT id::text, group_name, role, can_approve FROM sso_group_mappings WHERE id = $1`, id).Scan(&old.ID, &old.Group, &old.Role, &old.CanApprove); err != nil {
			return "", nil, err
		}
		_, err := tx.Exec(ctx, `UPDATE sso_group_mappings SET group_name = $2, role = $3, can_approve = $4, updated_at = $5 WHERE id = $1`, id, input.Group, input.Role, input.CanApprove, p.identityNow())
		details := map[string]any{"group": input.Group, "previous_role": old.Role, "role": input.Role, "previous_can_approve": old.CanApprove, "can_approve": input.CanApprove}
		if old.Group != input.Group {
			details["changed_fields"] = []string{"group"}
		}
		return old.ID, details, err
	})
}

func (p *Postgres) DeleteGroupMapping(ctx context.Context, id, actorID string) error {
	_, err := p.changeMappings(ctx, "delete group mapping", "mapping_deleted", actorID, func(tx pgx.Tx) (string, map[string]any, error) {
		var old GroupMapping
		err := tx.QueryRow(ctx, `DELETE FROM sso_group_mappings WHERE id = $1 RETURNING id::text, group_name, role, can_approve`, id).Scan(&old.ID, &old.Group, &old.Role, &old.CanApprove)
		return old.ID, map[string]any{"group": old.Group, "previous_role": old.Role, "previous_can_approve": old.CanApprove}, err
	})
	return err
}

// ---- changes to the provider ----

// followProviderChange applies to people what a saved change of the provider
// means for them, in the transaction that saves it.
func (p *Postgres) followProviderChange(ctx context.Context, tx pgx.Tx, before, after SSOProvider) error {
	replaced := before.IssuerURL != after.IssuerURL
	// Another client ID is another application at the provider. New credentials
	// or scopes are not, so replacing those does not sign anyone out.
	turnedOff := before.Enabled && !after.Enabled && before.Revision == after.Revision
	if replaced || turnedOff || before.ClientID != after.ClientID {
		reason := "sso_turned_off"
		if !turnedOff {
			reason = "sso_provider_replaced"
		}
		tag, err := tx.Exec(ctx, `UPDATE auth_sessions SET revoked_at = $1, revoked_reason = $2 WHERE auth_method = 'oidc' AND revoked_at IS NULL`, p.identityNow(), reason)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			if err := p.recordIdentity(ctx, tx, audit.EventSessionRevoked, reason, map[string]any{"reason": reason, "method": "sso", "count": int(tag.RowsAffected())}); err != nil {
				return err
			}
		}
	}
	mappings, err := readMappings(ctx, tx)
	if err != nil {
		return err
	}
	rules := accessRules{mappings, before.UninvitedAccess, before.DefaultRole}
	if replaced {
		// A group of the old provider means nothing at the new one, even if it has
		// the same name.
		if len(mappings) > 0 {
			if _, err := tx.Exec(ctx, `DELETE FROM sso_group_mappings`); err != nil {
				return err
			}
			if err := p.recordIdentity(ctx, tx, audit.EventSSOAccessMapChanged, "sso_provider_replaced", map[string]any{"count": len(mappings)}); err != nil {
				return err
			}
		}
		if _, err := p.applyRules(ctx, tx, accessRules{mappings, "default_role", RoleAdmin}, accessRules{}, ""); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE users SET sso_groups = '{}' WHERE access_source = 'sso'`)
		return err
	}
	if before.UninvitedAccess != after.UninvitedAccess || before.DefaultRole != after.DefaultRole {
		if _, err := p.applyRules(ctx, tx, rules, accessRules{mappings, after.UninvitedAccess, after.DefaultRole}, ""); err != nil {
			return err
		}
	}
	if before.GroupClaim != after.GroupClaim {
		// The groups on record came from another claim, so they are read again.
		tag, err := tx.Exec(ctx, `UPDATE auth_sessions SET revoked_at = $1, revoked_reason = 'group_claim_changed' WHERE revoked_at IS NULL AND user_id IN (SELECT id FROM users WHERE access_source = 'sso')`, p.identityNow())
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			return p.recordIdentity(ctx, tx, audit.EventSessionRevoked, "group_claim_changed", map[string]any{"reason": "group_claim_changed", "method": "sso", "count": int(tag.RowsAffected())})
		}
	}
	return nil
}

// ---- local sign-in ----

func (p *Postgres) GetLocalSignIn(ctx context.Context) (LocalSignIn, error) {
	out, err := p.readLocalSignIn(ctx, p.pool)
	return out, identityFailure("read local sign-in", err)
}

func (p *Postgres) readLocalSignIn(ctx context.Context, q identityQuerier) (LocalSignIn, error) {
	var out LocalSignIn
	if err := q.QueryRow(ctx, `SELECT local_sign_in_enabled, COALESCE(sso_verified_at > $1, false) AND EXISTS (SELECT 1 FROM sso_provider WHERE enabled) FROM identity_instance`,
		p.identityNow().Add(-SSOVerificationWindow)).Scan(&out.Enabled, &out.Verified); err != nil {
		return out, err
	}
	var err error
	out.WithoutSSO, out.People, err = readPeople(ctx, q, `NOT EXISTS (SELECT 1 FROM external_identities e JOIN sso_provider s ON s.issuer_url = e.issuer WHERE e.user_id = u.id)`)
	return out, err
}

func (p *Postgres) SetLocalSignIn(ctx context.Context, enabled bool) (LocalSignIn, error) {
	var out LocalSignIn
	err := p.identityTx(ctx, "change local sign-in", func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, lockProvider); err != nil {
			return err
		}
		var was bool
		if err := tx.QueryRow(ctx, `SELECT local_sign_in_enabled FROM identity_instance FOR UPDATE`).Scan(&was); err != nil {
			return err
		}
		now, err := p.readLocalSignIn(ctx, tx)
		if err != nil {
			return err
		}
		if was == enabled {
			out = now
			return nil
		}
		if !enabled {
			if !now.Verified {
				return ErrSignInGuard
			}
			if _, err := tx.Exec(ctx, lockAdministrators); err != nil {
				return err
			}
			var linked bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users u JOIN external_identities e ON e.user_id = u.id JOIN sso_provider s ON s.issuer_url = e.issuer
				WHERE u.role = 'admin' AND u.status = 'active')`).Scan(&linked); err != nil {
				return err
			}
			if !linked {
				return ErrLastAdministrator
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE identity_instance SET local_sign_in_enabled = $1, updated_at = $2`, enabled, p.identityNow()); err != nil {
			return err
		}
		out = now
		out.Enabled = enabled
		status := map[bool]string{true: "enabled", false: "disabled"}
		return p.recordIdentity(ctx, tx, audit.EventSSOSettingsChanged, "local_sign_in_changed",
			map[string]any{"changed_fields": []string{"local_sign_in"}, "status": status[enabled], "previous_status": status[was], "count": now.WithoutSSO})
	})
	return out, err
}
