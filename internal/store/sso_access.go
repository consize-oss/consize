package store

import (
	"context"
	"slices"
	"time"
)

// Who decides a person's role: an administrator of Consize, or the groups the
// sign-in provider reports. It is never both.
const (
	AccessManual = "manual"
	AccessSSO    = "sso"
)

const (
	// MaxGroupMappings bounds the mappings of one installation.
	MaxGroupMappings = 200
	// SSOVerificationWindow is how recently an administrator must have signed in
	// through the provider before local sign-in can be turned off.
	SSOVerificationWindow = time.Hour
	// peopleShown is how many people a list names. Counts are always complete.
	peopleShown = 20
)

// Problems with the group claim of a verified ID token.
const (
	GroupsInvalid    = "groups_invalid"
	GroupsIncomplete = "groups_incomplete"
)

// Why a person the provider verified is not let in.
const (
	RefusedSettingsChanged   = "settings_changed"
	RefusedAccount           = "account"
	RefusedNotLinked         = "not_linked"
	RefusedNoAccess          = "no_access"
	RefusedInvitationPending = "invitation_pending"
	RefusedEmailInUse        = "email_in_use"
	RefusedEmailMissing      = "email_missing"
)

var (
	ErrAccessManagedByGroups = &identityFault{"access of this account is managed by the sign-in provider's groups"}
	ErrAccountHasLink        = &identityFault{"the account is already linked to an identity at this provider"}
	ErrLastSignInMethod      = &identityFault{"the account would have no way to sign in"}
	ErrSSOChanged            = &identityFault{"the single sign-on settings or the account changed during the sign-in"}
	ErrGroupMapped           = &identityFault{"the group already has a mapping"}
	ErrTooManyMappings       = &identityFault{"the installation already has the most group mappings allowed"}
	ErrOwnAccountChange      = &identityFault{"the change would reduce the access of the person making it"}
)

// SSOIdentity is what a provider's verified ID token says about a person. Only
// Issuer and Subject identify them. GroupsProblem is set when the group claim
// could not be trusted to be the whole list.
type SSOIdentity struct {
	Issuer, Subject   string
	Email             string
	EmailVerified     bool
	Name              string
	PreferredUsername string
	Groups            []string
	GroupsProblem     string
}

// SSOAdmission is the decision on one sign-in. Refused is empty when the person
// may come in. User is set whenever an account is known.
type SSOAdmission struct {
	User    User
	Refused string
	Created bool
	// Kept is set when the provider no longer grants the role, and it was kept
	// because no other administrator could sign in.
	Kept bool
}

// GroupMapping gives the members of one provider group a role.
type GroupMapping struct {
	ID         string
	Group      string
	Role       string
	CanApprove bool
	// MemberCount and Members are the people who had the group at their last
	// sign-in. Consize does not know about anyone else.
	MemberCount int
	Members     []Person
}

type GroupMappingInput struct {
	Group      string
	Role       string
	CanApprove bool
}

type Person struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

// LocalSignIn is the state of local sign-in, and who depends on it.
type LocalSignIn struct {
	Enabled bool
	// Verified is set while an administrator's sign-in through the provider is
	// recent enough to turn local sign-in off.
	Verified bool
	// WithoutSSO counts the active people who could not sign in without it.
	WithoutSSO int
	People     []Person
}

// SSOSessionProof ties a new session to the decision that allowed it. The
// session does not start if the provider or the account has changed since.
type SSOSessionProof struct {
	Revision      int64
	UserUpdatedAt time.Time
}

// SSOAccessStore decides who gets in through the provider, and with what role.
type SSOAccessStore interface {
	// AdmitSSO decides on a verified identity, for the settings of the given
	// revision. It can create an account, change the role of a group-managed one,
	// or refuse. It never uses an email address to find an account.
	AdmitSSO(ctx context.Context, identity SSOIdentity, revision int64) (SSOAdmission, error)
	// LinkSSO connects an identity to a signed-in person. It returns
	// ErrSSOChanged, ErrAccountHasLink, or ErrExternalIdentityLinked when the
	// identity belongs to someone else.
	LinkSSO(ctx context.Context, userID, issuer, subject string, revision int64) error
	// UnlinkSSO removes a person's identities and ends the sessions that used
	// them. It returns ErrLastSignInMethod when nothing else would work.
	UnlinkSSO(ctx context.Context, userID string) error

	ListGroupMappings(ctx context.Context) ([]GroupMapping, error)
	// CreateGroupMapping returns ErrNotFound when no provider is saved, and
	// ErrGroupMapped or ErrTooManyMappings.
	CreateGroupMapping(ctx context.Context, input GroupMappingInput) (GroupMapping, error)
	// UpdateGroupMapping and DeleteGroupMapping reduce the access of the people
	// they affect at once, and end their sessions. They change nothing and return
	// ErrLastAdministrator when no administrator could sign in afterwards, or
	// ErrOwnAccountChange when actorID would lose access.
	UpdateGroupMapping(ctx context.Context, id string, input GroupMappingInput, actorID string) (GroupMapping, error)
	DeleteGroupMapping(ctx context.Context, id, actorID string) error

	GetLocalSignIn(ctx context.Context) (LocalSignIn, error)
	// SetLocalSignIn turns local sign-in on or off. Turning it off returns
	// ErrSignInGuard without a recent sign-in of an administrator through the
	// provider, and ErrLastAdministrator when none is linked to it.
	SetLocalSignIn(ctx context.Context, enabled bool) (LocalSignIn, error)
}

// accessRules is everything that turns groups into access.
type accessRules struct {
	mappings  []GroupMapping
	uninvited string
	fallback  string
}

type grantedAccess struct {
	allowed bool
	role    string
	approve bool
	groups  []string
}

// No role includes another, but this is the order in which one is chosen when
// several groups match, and in which access counts as reduced.
var roleOrder = map[string]int{RoleViewer: 1, RoleOperator: 2, RoleAdmin: 3}

// resolve turns a complete list of groups into access. Names match exactly. Of
// several mappings the highest role applies, and approval if any grants it. The
// default role is only for people none of whose groups is mapped.
func (r accessRules) resolve(groups []string) grantedAccess {
	out := grantedAccess{groups: []string{}}
	for _, m := range r.mappings {
		if !slices.Contains(groups, m.Group) {
			continue
		}
		out.allowed = true
		out.groups = append(out.groups, m.Group)
		if roleOrder[m.Role] > roleOrder[out.role] {
			out.role = m.Role
		}
		out.approve = out.approve || m.CanApprove
	}
	if !out.allowed && r.uninvited == "default_role" {
		out.allowed, out.role = true, r.fallback
	}
	if !out.allowed {
		// What is left of an account without access, until it has some again.
		out.role, out.approve = RoleViewer, false
	}
	// The role includes approval, so the two never differ.
	out.approve = out.approve || out.role == RoleAdmin
	slices.Sort(out.groups)
	return out
}

func (g grantedAccess) same(o grantedAccess) bool {
	return g.allowed == o.allowed && g.role == o.role && g.approve == o.approve
}
