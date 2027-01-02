package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
)

const testIssuer = "https://idp.example.com"

// accessFixture is a store with an enabled provider and one local administrator.
type accessFixture struct {
	t     *testing.T
	st    *Postgres
	admin User
}

func newAccessFixture(t *testing.T, change func(*SSOProvider)) accessFixture {
	t.Helper()
	f := accessFixture{t: t, st: identityTestStore(t)}
	f.admin = identityTestUser(t, f.st, "root", RoleAdmin)
	f.must(f.st.SetPasswordHash(context.Background(), f.admin.ID, fixturePasswordHash))
	now := time.Now()
	f.save(func(p *SSOProvider) {
		p.GroupClaim = "groups"
		p.TestedRevision, p.TestedAt, p.TestedCallback, p.Enabled = p.Revision, &now, "cb", true
		if change != nil {
			change(p)
		}
	})
	return f
}

func (f accessFixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f accessFixture) save(change func(*SSOProvider)) {
	f.t.Helper()
	_, err := ssoTestSave(f.st, change)
	f.must(err)
}

func (f accessFixture) mapping(group, role string, approve bool) GroupMapping {
	f.t.Helper()
	m, err := f.st.CreateGroupMapping(context.Background(), GroupMappingInput{Group: group, Role: role, CanApprove: approve})
	f.must(err)
	return m
}

func person(name string, groups ...string) SSOIdentity {
	return SSOIdentity{Issuer: testIssuer, Subject: "sub-" + name, Email: name + "@example.com", EmailVerified: true, PreferredUsername: name, Groups: groups}
}

func (f accessFixture) admit(i SSOIdentity) SSOAdmission {
	f.t.Helper()
	p, err := f.st.GetSSOProvider(context.Background())
	f.must(err)
	out, err := f.st.AdmitSSO(context.Background(), i, p.Revision)
	f.must(err)
	return out
}

// enter admits a person and starts a session, as a sign-in does.
func (f accessFixture) enter(i SSOIdentity) (User, Session) {
	f.t.Helper()
	got := f.admit(i)
	if got.Refused != "" {
		f.t.Fatalf("%s refused: %s", i.Subject, got.Refused)
	}
	return got.User, f.session(got.User, AuthOIDC)
}

func (f accessFixture) session(u User, method string) Session {
	f.t.Helper()
	_, hash, err := NewOneTimeSecret()
	f.must(err)
	s, err := f.st.CreateSession(context.Background(), NewSession{TokenHash: hash, UserID: u.ID, AuthMethod: method, MFAState: MFANotRequired,
		IdleExpiresAt: f.st.now().Add(time.Hour), AbsoluteExpiresAt: f.st.now().Add(time.Hour)})
	f.must(err)
	return s
}

func (f accessFixture) user(id string) User {
	f.t.Helper()
	u, err := f.st.GetUser(context.Background(), id)
	f.must(err)
	return u
}

func (f accessFixture) live(s Session) bool {
	f.t.Helper()
	var live bool
	f.must(f.st.pool.QueryRow(context.Background(), `SELECT revoked_at IS NULL FROM auth_sessions WHERE id = $1`, s.ID).Scan(&live))
	return live
}

func (f accessFixture) count(table string) int {
	f.t.Helper()
	var n int
	f.must(f.st.pool.QueryRow(context.Background(), `SELECT count(*) FROM `+table).Scan(&n))
	return n
}

func TestAccessRulesResolve(t *testing.T) {
	mappings := []GroupMapping{{Group: "admins", Role: RoleAdmin}, {Group: "ops", Role: RoleOperator}, {Group: "approvers", Role: RoleOperator, CanApprove: true}, {Group: "all", Role: RoleViewer}}
	for name, c := range map[string]struct {
		rules   accessRules
		groups  []string
		allowed bool
		role    string
		approve bool
	}{
		"no groups":                {accessRules{mappings, "deny", RoleViewer}, nil, false, RoleViewer, false},
		"unmapped":                 {accessRules{mappings, "deny", RoleViewer}, []string{"x"}, false, RoleViewer, false},
		"another case":             {accessRules{mappings, "deny", RoleViewer}, []string{"Admins", "admins "}, false, RoleViewer, false},
		"one":                      {accessRules{mappings, "deny", RoleViewer}, []string{"ops"}, true, RoleOperator, false},
		"highest wins":             {accessRules{mappings, "deny", RoleViewer}, []string{"all", "ops", "admins"}, true, RoleAdmin, true},
		"approval from either":     {accessRules{mappings, "deny", RoleViewer}, []string{"ops", "approvers"}, true, RoleOperator, true},
		"default role":             {accessRules{mappings, "default_role", RoleOperator}, []string{"x"}, true, RoleOperator, false},
		"a mapping beats default":  {accessRules{mappings, "default_role", RoleOperator}, []string{"all"}, true, RoleViewer, false},
		"no mappings, no default":  {accessRules{nil, "deny", RoleOperator}, []string{"admins"}, false, RoleViewer, false},
		"no mappings, but default": {accessRules{nil, "default_role", RoleViewer}, []string{"admins"}, true, RoleViewer, false},
	} {
		if got := c.rules.resolve(c.groups); got.allowed != c.allowed || got.role != c.role || got.approve != c.approve {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestPostgresSSOCreatesAnAccountOnlyWhenARuleAllowsIt(t *testing.T) {
	f := newAccessFixture(t, nil)
	f.mapping("ops", RoleOperator, true)
	people, links := f.count("users"), f.count("external_identities")
	for name, c := range map[string]struct {
		change func(*SSOIdentity)
		want   string
	}{
		"no group":               {func(i *SSOIdentity) { i.Groups = nil }, RefusedNotLinked},
		"unmapped group":         {func(i *SSOIdentity) { i.Groups = []string{"Ops"} }, RefusedNotLinked},
		"malformed groups":       {func(i *SSOIdentity) { i.Groups, i.GroupsProblem = []string{"ops"}, GroupsInvalid }, GroupsInvalid},
		"shortened groups":       {func(i *SSOIdentity) { i.Groups, i.GroupsProblem = []string{"ops"}, GroupsIncomplete }, GroupsIncomplete},
		"another issuer":         {func(i *SSOIdentity) { i.Issuer = "https://old.example.com" }, RefusedSettingsChanged},
		"no subject":             {func(i *SSOIdentity) { i.Subject = "" }, RefusedSettingsChanged},
		"no address":             {func(i *SSOIdentity) { i.Email = "" }, RefusedEmailMissing},
		"an invalid address":     {func(i *SSOIdentity) { i.Email = "not an address" }, RefusedEmailMissing},
		"an address in use":      {func(i *SSOIdentity) { i.Email = "ROOT@example.com" }, RefusedEmailInUse},
		"in use, without groups": {func(i *SSOIdentity) { i.Email, i.Groups = "root@example.com", nil }, RefusedEmailInUse},
		"in use, not verified":   {func(i *SSOIdentity) { i.Email, i.Groups, i.EmailVerified = "root@example.com", nil, false }, RefusedNotLinked},
	} {
		i := person("nina", "ops")
		c.change(&i)
		if got := f.admit(i); got.Refused != c.want || got.Created {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if f.count("users") != people || f.count("external_identities") != links {
		t.Fatal("a refused sign-in left an account or a link")
	}

	i := person("nina", "ops", "unrelated")
	i.Name = "Nina\x00 Example"
	got := f.admit(i)
	if !got.Created || got.User.Role != RoleOperator || !got.User.CanApprove || got.User.Username != "nina" || got.User.DisplayName != "Nina Example" || got.User.EmailVerifiedAt == nil {
		t.Fatalf("%+v", got)
	}
	var groups []string
	f.must(f.st.pool.QueryRow(context.Background(), `SELECT sso_groups FROM users WHERE id = $1`, got.User.ID).Scan(&groups))
	if len(groups) != 1 || groups[0] != "ops" {
		t.Fatalf("groups without a mapping were kept: %v", groups)
	}
	event := onlyEvent(t, f.st, audit.EventSSOIdentityLinked)
	if event.ReasonCode != "account_created" || event.Details["decision"] != "group_mapping" || event.Details["role"] != RoleOperator || event.Actor.ID != got.User.ID {
		t.Fatalf("%+v", event)
	}

	// The same subject with another address and name is the same person, and the
	// account keeps what it has. The same address with another subject is not.
	moved := person("nina", "ops")
	moved.Email, moved.PreferredUsername, moved.Name = "root@example.com", "root", "Root"
	if again := f.admit(moved); again.Created || again.User.ID != got.User.ID || again.User.Email != "nina@example.com" || again.User.Username != "nina" || again.User.DisplayName != "Nina Example" {
		t.Fatalf("%+v", again)
	}
	other := person("nina", "ops")
	other.Subject = "sub-other"
	if got := f.admit(other); got.Refused != RefusedEmailInUse || got.User.ID != "" {
		t.Fatalf("%+v", got)
	}
	// A taken username gets another one. It never leads to that account.
	twin := person("nina", "ops")
	twin.Subject, twin.Email, twin.EmailVerified = "sub-twin", "twin@example.com", false
	if got := f.admit(twin); got.User.Username != "nina-2" || got.User.EmailVerifiedAt != nil {
		t.Fatalf("%+v", got)
	}
}

func TestPostgresSSODefaultRoleAndInvitations(t *testing.T) {
	ctx := context.Background()
	f := newAccessFixture(t, func(p *SSOProvider) { p.UninvitedAccess = "default_role" })
	if _, err := f.st.CreateInvitation(ctx, NewInvitation{Email: "ina@example.com", Role: RoleOperator, InvitedBy: f.admin.ID, TokenHash: fixtureHash(9), ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if got := f.admit(person("ina")); got.Refused != RefusedInvitationPending || got.Created {
		t.Fatalf("an invited person got the default role: %+v", got)
	}
	got := f.admit(person("dan", "whatever"))
	if !got.Created || got.User.Role != RoleViewer || got.User.CanApprove {
		t.Fatalf("%+v", got)
	}
	// With the setting off again, the same person has no access.
	f.save(func(p *SSOProvider) { p.UninvitedAccess = "deny" })
	if got := f.admit(person("dan", "whatever")); got.Refused != RefusedNoAccess {
		t.Fatalf("%+v", got)
	}
	// An invitation that has ended no longer stands in the way.
	f.must(func() error {
		_, err := f.st.pool.Exec(ctx, `UPDATE one_time_tokens SET revoked_at = now()`)
		return err
	}())
	if got := f.admit(person("ina")); got.Refused != RefusedNotLinked {
		t.Fatalf("%+v", got)
	}
}

func TestPostgresSSOGroupsDecideAtEverySignIn(t *testing.T) {
	ctx := context.Background()
	f := newAccessFixture(t, nil)
	f.mapping("ops", RoleOperator, false)
	f.mapping("admins", RoleAdmin, false)
	u, first := f.enter(person("nina", "ops"))
	if got := f.admit(person("nina", "admins")); got.User.Role != RoleAdmin || !got.User.CanApprove || f.live(first) {
		t.Fatalf("more access must end the sessions that had less: %+v", got)
	}
	_, first = f.enter(person("nina", "admins"))
	// An unreliable list changes nothing and lets nobody in.
	for _, problem := range []string{GroupsInvalid, GroupsIncomplete} {
		i := person("nina")
		i.GroupsProblem = problem
		if got := f.admit(i); got.Refused != problem || f.user(u.ID).Role != RoleAdmin || !f.live(first) {
			t.Fatalf("%s: %+v", problem, got)
		}
	}
	if got := f.admit(person("nina")); got.Refused != RefusedNoAccess {
		t.Fatalf("%+v", got)
	}
	if now := f.user(u.ID); now.Role != RoleViewer || now.CanApprove || now.Status != UserActive || f.live(first) {
		t.Fatalf("access was not removed: %+v, session live %v", now, f.live(first))
	}
	if n := len(identityEvents(t, f.st, audit.EventUserRoleChanged)); n != 2 {
		t.Fatalf("%d role events", n)
	}
	// Back in the group, back in.
	if got := f.admit(person("nina", "ops")); got.Refused != "" || got.User.Role != RoleOperator {
		t.Fatalf("%+v", got)
	}
	// An administrator cannot also set the role, nor give a password.
	if _, err := f.st.UpdateUserAccess(ctx, u.ID, RoleAdmin, true); !errors.Is(err, ErrAccessManagedByGroups) {
		t.Fatalf("manual change: %v", err)
	}
	if err := f.st.SetPasswordHash(ctx, u.ID, fixturePasswordHash); !errors.Is(err, ErrAccessManagedByGroups) {
		t.Fatalf("password: %v", err)
	}
	// Disabled comes before every rule.
	if _, err := f.st.DisableUser(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if got := f.admit(person("nina", "admins")); got.Refused != RefusedAccount || f.user(u.ID).Role != RoleOperator {
		t.Fatalf("%+v", got)
	}
}

func TestPostgresSSOLeavesManualAccessAlone(t *testing.T) {
	ctx := context.Background()
	f := newAccessFixture(t, nil)
	m := f.mapping("admins", RoleAdmin, false)
	sam := identityTestUser(t, f.st, "sam", RoleViewer)
	f.must(f.st.SetPasswordHash(ctx, sam.ID, fixturePasswordHash))
	f.must(f.st.LinkSSO(ctx, sam.ID, testIssuer, "sub-sam", 1))
	for _, i := range []SSOIdentity{person("sam", "admins"), person("sam"), {Issuer: testIssuer, Subject: "sub-sam", GroupsProblem: GroupsInvalid}} {
		if got := f.admit(i); got.Refused != "" || got.User.ID != sam.ID || got.User.Role != RoleViewer {
			t.Fatalf("%+v", got)
		}
	}
	f.must(f.st.DeleteGroupMapping(ctx, m.ID, f.admin.ID))
	if _, err := f.st.UpdateUserAccess(ctx, sam.ID, RoleOperator, true); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresSSOKeepsTheLastAdministratorWhoCanSignIn(t *testing.T) {
	ctx := context.Background()
	f := newAccessFixture(t, nil)
	f.mapping("admins", RoleAdmin, false)
	nina, _ := f.enter(person("nina", "admins"))
	// Another active administrator exists, but has no way in.
	_, err := f.st.pool.Exec(ctx, `DELETE FROM password_credentials`)
	f.must(err)
	got := f.admit(person("nina"))
	if got.Refused != "" || !got.Kept || got.User.Role != RoleAdmin {
		t.Fatalf("%+v", got)
	}
	if onlyEvent(t, f.st, audit.EventSSOAdminKept).Details["target_user_id"] != nina.ID || len(identityEvents(t, f.st, audit.EventUserRoleChanged)) != 0 {
		t.Fatal("the record is wrong")
	}
	// Her groups are empty now, and that does not hold up other changes.
	other := f.mapping("other", RoleOperator, false)
	f.must(f.st.DeleteGroupMapping(ctx, other.ID, ""))
	// With someone else able to sign in, the groups decide again.
	f.must(f.st.SetPasswordHash(ctx, f.admin.ID, fixturePasswordHash))
	if got := f.admit(person("nina")); got.Refused != RefusedNoAccess || f.user(nina.ID).Role != RoleViewer {
		t.Fatalf("%+v", got)
	}
}

func TestPostgresMappingChangesReachThePeopleTheyAffect(t *testing.T) {
	ctx := context.Background()
	f := newAccessFixture(t, nil)
	ops, all := f.mapping("ops", RoleOperator, true), f.mapping("all", RoleViewer, false)
	nina, ninaSession := f.enter(person("nina", "ops", "all"))
	omar, omarSession := f.enter(person("omar", "all"))

	list, err := f.st.ListGroupMappings(ctx)
	if err != nil || len(list) != 2 || list[0].Group != "ops" || list[0].MemberCount != 1 || list[0].Members[0].Username != "nina" || list[1].MemberCount != 2 {
		t.Fatalf("%+v %v", list, err)
	}
	// Less access applies at once.
	if _, err := f.st.UpdateGroupMapping(ctx, ops.ID, GroupMappingInput{Group: "ops", Role: RoleOperator}, f.admin.ID); err != nil {
		t.Fatal(err)
	}
	if f.user(nina.ID).CanApprove || f.live(ninaSession) || !f.live(omarSession) {
		t.Fatal("removing approval did not reach exactly the people affected")
	}
	// More access waits for the next sign-in.
	_, ninaSession = f.enter(person("nina", "ops", "all"))
	if _, err := f.st.UpdateGroupMapping(ctx, all.ID, GroupMappingInput{Group: "all", Role: RoleAdmin}, f.admin.ID); err != nil {
		t.Fatal(err)
	}
	if f.user(nina.ID).Role != RoleOperator || f.user(omar.ID).Role != RoleViewer || f.live(omarSession) || f.live(ninaSession) {
		t.Fatal("a raised mapping was applied from stored groups, or left sessions")
	}
	omar, omarSession = f.enter(person("omar", "all"))
	if omar.Role != RoleAdmin {
		t.Fatalf("%+v", omar)
	}
	// Renaming a mapping takes access from the old group.
	if _, err := f.st.UpdateGroupMapping(ctx, all.ID, GroupMappingInput{Group: "everyone", Role: RoleAdmin}, omar.ID); !errors.Is(err, ErrOwnAccountChange) {
		t.Fatalf("own access: %v", err)
	}
	if f.user(omar.ID).Role != RoleAdmin || !f.live(omarSession) {
		t.Fatal("a refused change was applied")
	}
	if err := f.st.DeleteGroupMapping(ctx, all.ID, omar.ID); !errors.Is(err, ErrOwnAccountChange) {
		t.Fatalf("own access: %v", err)
	}
	f.must(f.st.DeleteGroupMapping(ctx, all.ID, f.admin.ID))
	if f.user(omar.ID).Role != RoleViewer || f.live(omarSession) || f.admit(person("omar", "all")).Refused != RefusedNoAccess {
		t.Fatal("a deleted mapping still gives access")
	}
	events := identityEvents(t, f.st, audit.EventSSOAccessMapChanged)
	deleted := 0 // one event that says it reached both people
	for _, e := range events {
		if e.ReasonCode == "mapping_deleted" && e.Details["group"] == "all" && fmt.Sprint(e.Details["count"]) == "2" {
			deleted++
		}
	}
	if len(events) != 5 || deleted != 1 {
		t.Fatalf("%d mapping events, %d deletions", len(events), deleted)
	}
}

func TestPostgresMappingChangesAreRefusedWhole(t *testing.T) {
	ctx := context.Background()
	f := newAccessFixture(t, nil)
	admins := f.mapping("admins", RoleAdmin, false)
	nina, _ := f.enter(person("nina", "admins"))
	_, err := f.st.pool.Exec(ctx, `DELETE FROM password_credentials`)
	f.must(err)
	if err := f.st.DeleteGroupMapping(ctx, admins.ID, f.admin.ID); !errors.Is(err, ErrLastAdministrator) {
		t.Fatalf("delete: %v", err)
	}
	if _, err := f.st.UpdateGroupMapping(ctx, admins.ID, GroupMappingInput{Group: "admins", Role: RoleViewer}, f.admin.ID); !errors.Is(err, ErrLastAdministrator) {
		t.Fatalf("update: %v", err)
	}
	if list, _ := f.st.ListGroupMappings(ctx); len(list) != 1 || list[0].Role != RoleAdmin || f.user(nina.ID).Role != RoleAdmin {
		t.Fatalf("a refused change was applied: %+v", list)
	}
	if _, err := f.st.CreateGroupMapping(ctx, GroupMappingInput{Group: "admins", Role: RoleViewer}); !errors.Is(err, ErrGroupMapped) {
		t.Fatalf("duplicate: %v", err)
	}
	for _, in := range []GroupMappingInput{{"", RoleViewer, false}, {"g", "owner", false}, {"g", RoleViewer, true}, {strings.Repeat("g", 257), RoleViewer, false}} {
		if _, err := f.st.CreateGroupMapping(ctx, in); !errors.Is(err, ErrInvalidIdentityInput) {
			t.Errorf("%+v: %v", in, err)
		}
	}
	for _, id := range []string{"00000000-0000-4000-8000-000000000000", "not-an-id"} {
		if err := f.st.DeleteGroupMapping(ctx, id, ""); !errors.Is(err, ErrIdentityNotFound) {
			t.Errorf("%s: %v", id, err)
		}
	}
	if _, err := f.st.pool.Exec(ctx, fmt.Sprintf(`INSERT INTO sso_group_mappings (group_name, role, created_at, updated_at) SELECT 'g' || n, 'viewer', now(), now() FROM generate_series(2, %d) n`, MaxGroupMappings)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CreateGroupMapping(ctx, GroupMappingInput{Group: "one more", Role: RoleViewer}); !errors.Is(err, ErrTooManyMappings) {
		t.Fatalf("limit: %v", err)
	}
	empty := identityTestStore(t)
	if _, err := empty.CreateGroupMapping(ctx, GroupMappingInput{Group: "g", Role: RoleViewer}); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatalf("without a provider: %v", err)
	}
}

func TestPostgresProviderChangesEndAccess(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		change                 func(*SSOProvider)
		localOIDC, managed     bool // sessions that stay
		keepsMapping, keepRole bool
	}{
		"renamed":         {func(p *SSOProvider) { p.DisplayName = "New" }, true, true, true, true},
		"new credentials": {func(p *SSOProvider) { p.CredentialEnv = "OTHER"; p.Revision++; p.Enabled, p.TestedRevision = false, 0 }, true, true, true, true},
		"turned off":      {func(p *SSOProvider) { p.Enabled = false }, false, false, true, true},
		"another client":  {func(p *SSOProvider) { p.ClientID = "c2"; p.Revision++; p.Enabled, p.TestedRevision = false, 0 }, false, false, true, true},
		"another claim":   {func(p *SSOProvider) { p.GroupClaim = "roles" }, true, false, true, true},
		"another issuer": {func(p *SSOProvider) {
			p.IssuerURL = "https://new.example.com"
			p.Revision++
			p.Enabled, p.TestedRevision = false, 0
		}, false, false, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAccessFixture(t, nil)
			f.mapping("ops", RoleOperator, true)
			sam := identityTestUser(t, f.st, "sam", RoleOperator)
			f.must(f.st.SetPasswordHash(ctx, sam.ID, fixturePasswordHash))
			f.must(f.st.LinkSSO(ctx, sam.ID, testIssuer, "sub-sam", 1))
			local := f.session(sam, AuthLocal)
			_, samSSO := f.enter(person("sam"))
			nina, ninaSSO := f.enter(person("nina", "ops"))
			f.save(c.change)
			if !f.live(local) || f.live(samSSO) != c.localOIDC || f.live(ninaSSO) != c.managed {
				t.Errorf("sessions: local %v, linked %v, managed %v", f.live(local), f.live(samSSO), f.live(ninaSSO))
			}
			list, err := f.st.ListGroupMappings(ctx)
			f.must(err)
			if len(list) == 1 != c.keepsMapping || (f.user(nina.ID).Role == RoleOperator) != c.keepRole || f.user(nina.ID).CanApprove != c.keepRole {
				t.Errorf("mappings %d, access %+v", len(list), f.user(nina.ID))
			}
			if f.user(sam.ID).Role != RoleOperator {
				t.Error("manual access changed")
			}
		})
	}
}

// After the provider is replaced nobody decides for its people, so an
// administrator can.
func TestPostgresReplacedProviderLeavesPeopleToTheAdministrator(t *testing.T) {
	ctx := context.Background()
	f := newAccessFixture(t, nil)
	f.mapping("ops", RoleOperator, false)
	nina, _ := f.enter(person("nina", "ops"))
	f.save(func(p *SSOProvider) {
		p.IssuerURL = "https://new.example.com"
		p.Revision++
		p.Enabled, p.TestedRevision = false, 0
	})
	if got, err := f.st.AdmitSSO(ctx, person("nina", "ops"), 1); err != nil || got.Refused != RefusedSettingsChanged {
		t.Fatalf("the old provider still works: %+v %v", got, err)
	}
	if got, err := f.st.UpdateUserAccess(ctx, nina.ID, RoleOperator, false); err != nil || got.Role != RoleOperator {
		t.Fatalf("%+v %v", got, err)
	}
	f.must(f.st.SetPasswordHash(ctx, nina.ID, fixturePasswordHash))
}

func TestPostgresLinkAndUnlink(t *testing.T) {
	ctx := context.Background()
	f := newAccessFixture(t, nil)
	sam, eve := identityTestUser(t, f.st, "sam", RoleOperator), identityTestUser(t, f.st, "eve", RoleViewer)
	f.must(f.st.SetPasswordHash(ctx, sam.ID, fixturePasswordHash))
	for name, err := range map[string]error{
		"old settings":   f.st.LinkSSO(ctx, sam.ID, testIssuer, "sub-1", 7),
		"another issuer": f.st.LinkSSO(ctx, sam.ID, "https://old.example.com", "sub-1", 1),
	} {
		if !errors.Is(err, ErrSSOChanged) {
			t.Errorf("%s: %v", name, err)
		}
	}
	f.must(f.st.LinkSSO(ctx, sam.ID, testIssuer, "sub-1", 1))
	if err := f.st.LinkSSO(ctx, eve.ID, testIssuer, "sub-1", 1); !errors.Is(err, ErrExternalIdentityLinked) {
		t.Fatalf("someone else's identity: %v", err)
	}
	if err := f.st.LinkSSO(ctx, sam.ID, testIssuer, "sub-2", 1); !errors.Is(err, ErrAccountHasLink) {
		t.Fatalf("a second identity: %v", err)
	}
	local, viaSSO := f.session(sam, AuthLocal), f.session(sam, AuthOIDC)
	before := f.user(sam.ID)

	// A way in that is switched off does not count.
	_, err := f.st.RecordSSOVerified(ctx)
	f.must(err)
	_, err = f.st.UpdateSignInSettings(ctx, false, nil)
	f.must(err)
	if err := f.st.UnlinkSSO(ctx, sam.ID); !errors.Is(err, ErrLastSignInMethod) || !f.live(viaSSO) {
		t.Fatalf("with local sign-in off: %v", err)
	}
	_, err = f.st.UpdateSignInSettings(ctx, true, nil)
	f.must(err)
	f.must(f.st.UnlinkSSO(ctx, sam.ID))
	if !f.live(local) || f.live(viaSSO) {
		t.Fatal("the wrong sessions ended")
	}
	if err := f.st.UnlinkSSO(ctx, sam.ID); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatalf("again: %v", err)
	}
	if onlyEvent(t, f.st, audit.EventSSOIdentityUnlinked).Details["target_user_id"] != sam.ID {
		t.Fatal("the record names the wrong person")
	}
	// A sign-in decided before the unlink starts no session after it.
	if err := f.startWithProof(sam.ID, SSOSessionProof{1, before.UpdatedAt}); !errors.Is(err, ErrSSOChanged) {
		t.Fatalf("session after unlink: %v", err)
	}
	// No password, no unlink. That also covers everyone groups manage.
	f.must(f.st.LinkSSO(ctx, eve.ID, testIssuer, "sub-eve", 1))
	if err := f.st.UnlinkSSO(ctx, eve.ID); !errors.Is(err, ErrLastSignInMethod) {
		t.Fatalf("without a password: %v", err)
	}
}

func (f accessFixture) startWithProof(userID string, proof SSOSessionProof) error {
	_, hash, err := NewOneTimeSecret()
	f.must(err)
	_, err = f.st.CreateSession(context.Background(), NewSession{TokenHash: hash, UserID: userID, AuthMethod: AuthOIDC, MFAState: MFANotRequired,
		IdleExpiresAt: time.Now().Add(time.Hour), AbsoluteExpiresAt: time.Now().Add(time.Hour), SSO: &proof})
	return err
}

func TestPostgresSessionNeedsTheDecisionToStillHold(t *testing.T) {
	ctx := context.Background()
	for name, change := range map[string]func(f accessFixture, m GroupMapping, u User){
		"nothing":     nil,
		"turned off":  func(f accessFixture, _ GroupMapping, _ User) { f.save(func(p *SSOProvider) { p.Enabled = false }) },
		"new mapping": func(f accessFixture, m GroupMapping, _ User) { f.must(f.st.DeleteGroupMapping(ctx, m.ID, "")) },
		"disabled":    func(f accessFixture, _ GroupMapping, u User) { _, err := f.st.DisableUser(ctx, u.ID); f.must(err) },
	} {
		f := newAccessFixture(t, nil)
		m := f.mapping("ops", RoleOperator, false)
		got := f.admit(person("nina", "ops"))
		if change != nil {
			change(f, m, got.User)
		}
		err := f.startWithProof(got.User.ID, SSOSessionProof{1, got.User.UpdatedAt})
		if change == nil && err != nil || change != nil && !errors.Is(err, ErrSSOChanged) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestPostgresSessionsOfOnePersonCanStartTogether(t *testing.T) {
	f := newAccessFixture(t, nil)
	f.mapping("staff", RoleViewer, false)
	nina := f.admit(person("nina", "staff")).User
	for _, err := range runTogether(20, func(int) error {
		_, hash, err := NewOneTimeSecret()
		if err != nil {
			return err
		}
		_, err = f.st.CreateSession(context.Background(), NewSession{TokenHash: hash, UserID: nina.ID, AuthMethod: AuthOIDC, MFAState: MFANotRequired,
			IdleExpiresAt: time.Now().Add(time.Hour), AbsoluteExpiresAt: time.Now().Add(time.Hour), SSO: &SSOSessionProof{Revision: 1, UserUpdatedAt: nina.UpdatedAt}})
		return err
	}) {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestPostgresDirectoryLeavesGroupManagedAccessAlone(t *testing.T) {
	ctx := context.Background()
	f := newAccessFixture(t, nil)
	f.mapping("staff", RoleViewer, false)
	nina, _ := f.enter(person("nina", "staff"))
	sam := identityTestUser(t, f.st, "sam", RoleViewer)
	change := func(id string) error {
		u, err := f.st.GetDirectoryUser(ctx, id)
		f.must(err)
		if u.ManagedByGroups != (id == nina.ID && u.Role == RoleViewer) {
			t.Fatalf("%s managed by groups: %t", u.Username, u.ManagedByGroups)
		}
		role := RoleAdmin
		return f.st.ChangeUserAccess(ctx, id, AccessChange{Role: &role, Version: u.Version})
	}
	f.must(change(sam.ID))
	if err := change(nina.ID); !errors.Is(err, ErrAccessManagedByGroups) || f.user(nina.ID).Role != RoleViewer {
		t.Fatalf("an administrator overrode the groups: %v", err)
	}
	// Nor can a reset link give the account a password.
	if _, err := f.st.CreateResetLink(ctx, ResetLink{UserID: nina.ID, CreatedBy: f.admin.ID, Reason: "asked", Hash: fixtureHash(90)}); !errors.Is(err, ErrNoLocalSignIn) {
		t.Fatalf("reset link: %v", err)
	}
	// After the provider is replaced nobody else can, so an administrator does.
	f.save(func(p *SSOProvider) { p.IssuerURL = "https://new.example.com"; p.Enabled = false })
	u, err := f.st.GetDirectoryUser(ctx, nina.ID)
	f.must(err)
	role := RoleOperator
	f.must(f.st.ChangeUserAccess(ctx, nina.ID, AccessChange{Role: &role, Version: u.Version}))
	if u.ManagedByGroups || f.user(nina.ID).Role != RoleOperator {
		t.Fatal("the account stayed with a provider that is gone")
	}
}

func TestPostgresLosingAccessStopsASignInUnderWay(t *testing.T) {
	f := newAccessFixture(t, nil)
	f.mapping("staff", RoleViewer, false)
	allowed := f.admit(person("nina", "staff"))
	proof := SSOSessionProof{Revision: 1, UserUpdatedAt: allowed.User.UpdatedAt}
	f.must(f.startWithProof(allowed.User.ID, proof))
	if got := f.admit(person("nina")); got.Refused != RefusedNoAccess {
		t.Fatalf("%+v", got)
	}
	if err := f.startWithProof(allowed.User.ID, proof); !errors.Is(err, ErrSSOChanged) {
		t.Fatalf("a viewer who lost access still got a session: %v", err)
	}
}

func TestPostgresLocalSignInCanBeTurnedOffOnlyWithAWayBackIn(t *testing.T) {
	ctx := context.Background()
	f := newAccessFixture(t, nil)
	identityTestUser(t, f.st, "sam", RoleViewer)
	if _, err := f.st.SetLocalSignIn(ctx, false); !errors.Is(err, ErrSignInGuard) {
		t.Fatalf("never verified: %v", err)
	}
	_, err := f.st.RecordSSOVerified(ctx)
	f.must(err)
	if _, err := f.st.SetLocalSignIn(ctx, false); !errors.Is(err, ErrLastAdministrator) {
		t.Fatalf("no linked administrator: %v", err)
	}
	f.must(f.st.LinkSSO(ctx, f.admin.ID, testIssuer, "sub-root", 1))
	_, err = f.st.pool.Exec(ctx, `UPDATE identity_instance SET sso_verified_at = now() - interval '61 minutes'`)
	f.must(err)
	if _, err := f.st.SetLocalSignIn(ctx, false); !errors.Is(err, ErrSignInGuard) {
		t.Fatalf("verified too long ago: %v", err)
	}
	// A later sign-in counts, not only the first.
	_, err = f.st.RecordSSOVerified(ctx)
	f.must(err)
	got, err := f.st.SetLocalSignIn(ctx, false)
	if err != nil || got.Enabled || got.WithoutSSO != 1 || got.People[0].Username != "sam" {
		t.Fatalf("%+v %v", got, err)
	}
	// An administrator who cannot sign in is not one that is left.
	other := identityTestUser(t, f.st, "other", RoleAdmin)
	f.must(f.st.SetPasswordHash(ctx, other.ID, fixturePasswordHash))
	if _, err := f.st.DisableUser(ctx, f.admin.ID); !errors.Is(err, ErrLastAdministrator) {
		t.Fatalf("the only linked administrator was disabled: %v", err)
	}
	if _, err := f.st.DisableUser(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
	// Turning it on needs nothing.
	_, err = f.st.pool.Exec(ctx, `UPDATE identity_instance SET sso_verified_at = now() - interval '9 days'`)
	f.must(err)
	if got, err := f.st.SetLocalSignIn(ctx, true); err != nil || !got.Enabled || got.Verified {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestPostgresRecoveryTakesAnAccountOutOfTheGroups(t *testing.T) {
	ctx := context.Background()
	f := newAccessFixture(t, nil)
	_, err := f.st.pool.Exec(ctx, `UPDATE identity_instance SET setup_completed_at = now()`)
	f.must(err)
	f.mapping("admins", RoleAdmin, false)
	nina, _ := f.enter(person("nina", "admins"))
	hash, _ := NewOneTimeSecretForTest(t)
	if _, err := f.st.RecoverAdministrator(ctx, RecoveryRequest{Identifier: "nina", Reason: "provider is gone", Operator: "ops", ResetHash: hash, ResetExpires: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CompletePasswordReset(ctx, hash, fixturePasswordHash); err != nil {
		t.Fatal(err)
	}
	if got := f.admit(person("nina")); got.Refused != "" || got.User.ID != nina.ID || got.User.Role != RoleAdmin {
		t.Fatalf("groups still decide: %+v", got)
	}
}

// The same new person in several tabs, and changes that cross a sign-in.
func TestPostgresSSOAccessUnderConcurrency(t *testing.T) {
	ctx := context.Background()
	f := newAccessFixture(t, nil)
	f.mapping("admins", RoleAdmin, false)
	errs := runTogether(12, func(i int) error {
		who := person("nina", "admins")
		if i%2 == 0 { // different people who want the same username
			who.Subject, who.Email = fmt.Sprintf("s%d", i), fmt.Sprintf("p%d@example.com", i)
		}
		got, err := f.st.AdmitSSO(ctx, who, 1)
		if err == nil && got.Refused != "" {
			err = errors.New(got.Refused)
		}
		return err
	})
	for _, err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if n := f.count("external_identities"); n != 7 {
		t.Fatalf("%d accounts for 7 people", n)
	}
	// Every administrator loses the group at once, and none has a password.
	_, err := f.st.pool.Exec(ctx, `DELETE FROM password_credentials`)
	f.must(err)
	errs = runTogether(14, func(i int) error {
		who := person("nina")
		if i < 12 && i%2 == 0 {
			who.Subject = fmt.Sprintf("s%d", i)
		}
		if i == 13 {
			_, err := f.st.UpdateUserAccess(ctx, f.admin.ID, RoleViewer, false)
			if errors.Is(err, ErrLastAdministrator) {
				return nil
			}
			return err
		}
		_, err := f.st.AdmitSSO(ctx, who, 1)
		return err
	})
	for _, err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	var left int
	f.must(f.st.pool.QueryRow(ctx, `SELECT count(*) FROM users u JOIN external_identities e ON e.user_id = u.id WHERE role = 'admin' AND status = 'active'`).Scan(&left))
	if left != 1 {
		t.Fatalf("%d administrators can sign in, want 1", left)
	}
}
