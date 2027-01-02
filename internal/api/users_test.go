package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/store"
)

const testPhrase = "correct horse battery staple"

type directoryFixture struct {
	t  *testing.T
	s  *Server
	st *store.Postgres
}

func newDirectoryFixture(t *testing.T) directoryFixture {
	t.Helper()
	s, st := postgresServer(t)()
	t.Cleanup(func() { st.Close() })
	return directoryFixture{t, s, st}
}

// person creates an account with a password.
func (f directoryFixture) person(name, role string) store.User {
	f.t.Helper()
	ctx := context.Background()
	user, err := f.st.CreateUser(ctx, store.NewUser{Username: name, Email: name + "@example.com", Role: role})
	if err != nil {
		f.t.Fatal(err)
	}
	hash, err := f.s.hasher.Hash(ctx, testPhrase)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.st.SetPasswordHash(ctx, user.ID, hash); err != nil {
		f.t.Fatal(err)
	}
	return user
}

// signedIn returns a complete session, satisfying MFA where the account needs it.
func (f directoryFixture) signedIn(user store.User) string {
	f.t.Helper()
	ctx := context.Background()
	// The role may have changed since the account was created.
	user, err := f.st.GetUser(ctx, user.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	factors, err := f.st.ListMFAFactors(ctx, user.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	if session.NeedsMFA(user) && len(factors) == 0 {
		factor, err := f.st.AddPasskeyFactor(ctx, user.ID, "key", []byte("key-"+user.ID), []byte("public"), 0)
		if err == nil {
			_, err = f.st.ConfirmMFAFactor(ctx, factor.ID)
		}
		if err != nil {
			f.t.Fatal(err)
		}
	}
	token, current, err := f.s.sessions.Start(ctx, user.ID, store.AuthLocal)
	if err == nil && current.State != session.Active {
		token, err = f.s.sessions.CompleteMFA(ctx, token)
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return token
}

func (f directoryFixture) call(token, method, path string, body any) *httptest.ResponseRecorder {
	r := browser(method, path, token)
	r.Header.Set("Origin", siteOrigin)
	if body != nil {
		raw, _ := json.Marshal(body)
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
		r.Header.Set("Content-Type", "application/json")
	}
	return do(f.s, r)
}

func (f directoryFixture) status(what string, w *httptest.ResponseRecorder, want int) {
	f.t.Helper()
	if w.Code != want {
		f.t.Fatalf("%s: %d %s, want %d", what, w.Code, w.Body, want)
	}
}

func (f directoryFixture) user(token, id string) directoryUserView {
	f.t.Helper()
	w := f.call(token, "GET", "/api/users/"+id, nil)
	f.status("get user", w, 200)
	var out directoryUserView
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		f.t.Fatal(err)
	}
	return out
}

// resetToken makes a link as an administrator and returns its token.
func (f directoryFixture) resetToken(admin, id string) string {
	f.t.Helper()
	w := f.call(admin, "POST", "/api/users/"+id+"/password-reset", map[string]string{"reason": "forgot it"})
	f.status("create link", w, 201)
	var out struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		f.t.Fatal(err)
	}
	token, found := strings.CutPrefix(out.URL, siteOrigin+"/reset-password#token=")
	if !found || token == "" {
		f.t.Fatalf("link %q does not carry the token in its fragment", out.URL)
	}
	return token
}

func (f directoryFixture) complete(token, value string) *httptest.ResponseRecorder {
	return f.call("", "POST", "/api/auth/password-reset/complete", map[string]string{"token": token, "password": value})
}

func TestOnlyAccessManagersReachTheUserDirectory(t *testing.T) {
	f := newDirectoryFixture(t)
	admin := f.person("alice", store.RoleAdmin)
	for _, role := range []string{store.RoleViewer, store.RoleOperator} {
		person := f.person(role+"-person", role)
		held := f.signedIn(person)
		for _, item := range [][2]string{
			{"GET", "/api/users"}, {"GET", "/api/users/" + admin.ID}, {"PATCH", "/api/users/" + admin.ID},
			{"PATCH", "/api/users/" + person.ID}, {"POST", "/api/users/" + admin.ID + "/disable"},
			{"POST", "/api/users/" + admin.ID + "/enable"}, {"GET", "/api/users/" + admin.ID + "/sessions"},
			{"DELETE", "/api/users/" + admin.ID + "/sessions/" + admin.ID}, {"POST", "/api/users/" + admin.ID + "/revoke-sessions"},
			{"POST", "/api/users/" + admin.ID + "/password-reset"}, {"DELETE", "/api/users/" + admin.ID + "/password-reset"},
		} {
			refused(t, role+" "+item[0]+" "+item[1], f.call(held, item[0], item[1], map[string]any{"role": "admin", "version": 1}), 403, "permission_denied")
		}
	}
	// A configured administrator token is not a person and cannot manage accounts.
	r := httptest.NewRequest("GET", "/api/users", nil)
	r.Header.Set("Authorization", "Bearer "+bearer("admin"))
	refused(t, "bearer token", do(f.s, r), 401, "not_signed_in")
}

func TestAccessChanges(t *testing.T) {
	f := newDirectoryFixture(t)
	admin, member := f.person("alice", store.RoleAdmin), f.person("bob", store.RoleViewer)
	held := f.signedIn(admin)
	own := "/api/users/" + admin.ID
	change := func(version int64, fields map[string]any) map[string]any {
		fields["version"] = version
		return fields
	}

	// Nobody changes their own access, however their ID is spelled.
	version := f.user(held, admin.ID).Version
	refused(t, "own role", f.call(held, "PATCH", own, change(version, map[string]any{"role": "viewer"})), 409, "own_account_change")
	refused(t, "own role, other case", f.call(held, "PATCH", "/api/users/"+strings.ToUpper(admin.ID), change(version, map[string]any{"role": "viewer"})), 409, "own_account_change")
	refused(t, "own role, no hyphens", f.call(held, "PATCH", "/api/users/"+strings.ReplaceAll(admin.ID, "-", ""), change(version, map[string]any{"role": "viewer"})), 404, "not_found")
	refused(t, "own role, braces", f.call(held, "PATCH", "/api/users/%7B"+admin.ID+"%7D", change(version, map[string]any{"role": "viewer"})), 404, "not_found")
	refused(t, "own disable", f.call(held, "POST", own+"/disable", nil), 409, "own_account_change")
	refused(t, "own reset link", f.call(held, "POST", own+"/password-reset", map[string]string{"reason": "x"}), 409, "own_account_change")

	path := "/api/users/" + member.ID
	theirs := f.signedIn(member)
	before := f.user(held, member.ID)
	if before.ActiveSessions != 1 || before.LastSignInAt == nil || len(before.SignInMethods) != 1 || before.MFAEnrolled {
		t.Fatalf("user: %+v", before)
	}
	refused(t, "viewer approval", f.call(held, "PATCH", path, change(before.Version, map[string]any{"can_approve": true})), 422, "validation_failed")

	// Granting approval holds an open session until MFA is set up.
	f.status("grant", f.call(held, "PATCH", path, change(before.Version, map[string]any{"role": "operator", "can_approve": true})), 200)
	refused(t, "after grant", f.call(theirs, "GET", "/api/discovery/runs", nil), 403, "mfa_enrolment_required")
	refused(t, "stale version", f.call(held, "PATCH", path, change(before.Version, map[string]any{"role": "viewer"})), 409, "version_conflict")

	// Removing access keeps the session and applies to its next request.
	theirs = f.signedIn(member)
	f.status("operator can discover", f.call(theirs, "GET", "/api/discovery/runs", nil), 200)
	current := f.user(held, member.ID)
	f.status("demote", f.call(held, "PATCH", path, change(current.Version, map[string]any{"role": "viewer"})), 200)
	refused(t, "after demotion", f.call(theirs, "GET", "/api/discovery/runs", nil), 403, "permission_denied")
	if got := f.user(held, member.ID); got.Role != "viewer" || got.CanApprove {
		t.Fatalf("demoted: %+v", got)
	}

	f.status("disable", f.call(held, "POST", path+"/disable", nil), 200)
	refused(t, "session after disable", f.call(theirs, "GET", "/api/auth/session", nil), 401, "session_expired")
	refused(t, "link for disabled", f.call(held, "POST", path+"/password-reset", map[string]string{"reason": "x"}), 409, "user_disabled")
	f.status("enable", f.call(held, "POST", path+"/enable", nil), 200)
	refused(t, "old session after enable", f.call(theirs, "GET", "/api/auth/session", nil), 401, "session_expired")
	refused(t, "unknown user", f.call(held, "POST", "/api/users/00000000-0000-0000-0000-000000000001/revoke-sessions", nil), 404, "not_found")

	page, err := f.st.QueryAuditEvents(context.Background(), audit.Query{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, event := range page.Events {
		if event.Details["target_user_id"] != member.ID {
			continue
		}
		seen[event.Type] = true
		if event.Type == audit.EventUserRoleChanged && (event.Actor.ID != admin.ID || event.Details["previous_role"] == nil || event.Details["role"] == nil) {
			t.Errorf("role change event: %+v", event)
		}
	}
	for _, want := range []string{audit.EventUserRoleChanged, audit.EventUserApprovalChanged, audit.EventUserDisabled, audit.EventUserEnabled, audit.EventSessionRevoked} {
		if !seen[want] {
			t.Errorf("no %s event", want)
		}
	}
}

func TestAccessChangesNeedRecentAuthentication(t *testing.T) {
	f := newDirectoryFixture(t)
	admin, member := f.person("alice", store.RoleAdmin), f.person("bob", store.RoleViewer)
	held := f.signedIn(admin)
	f.s.sessions = f.s.sessions.WithClock(func() time.Time { return time.Now().Add(session.RecentAuth + time.Minute) })
	f.status("reading needs no confirmation", f.call(held, "GET", "/api/users/"+member.ID, nil), 200)
	for _, item := range [][2]string{{"PATCH", ""}, {"POST", "/disable"}, {"POST", "/enable"}, {"POST", "/revoke-sessions"}, {"POST", "/password-reset"}, {"DELETE", "/password-reset"}} {
		refused(t, item[0]+item[1], f.call(held, item[0], "/api/users/"+member.ID+item[1], nil), 403, "recent_authentication_required")
	}
}

func TestResetLink(t *testing.T) {
	f := newDirectoryFixture(t)
	admin, member := f.person("alice", store.RoleAdmin), f.person("bob", store.RoleAdmin)
	held := f.signedIn(admin)
	theirs := f.signedIn(member)

	first := f.resetToken(held, member.ID)
	// Making a link changes nothing yet.
	f.status("session after link", f.call(theirs, "GET", "/api/auth/session", nil), 200)
	second := f.resetToken(held, member.ID)
	refused(t, "replaced link", f.complete(first, "another long passphrase"), 400, "token_invalid")
	refused(t, "weak password", f.complete(second, "short"), 422, "validation_failed")
	f.status("cancel", f.call(held, "DELETE", "/api/users/"+member.ID+"/password-reset", nil), 204)
	refused(t, "cancelled link", f.complete(second, "another long passphrase"), 400, "token_invalid")

	third := f.resetToken(held, member.ID)
	w := f.complete(third, "another long passphrase")
	f.status("complete", w, 204)
	if len(w.Result().Cookies()) != 0 {
		t.Fatal("the link signed somebody in")
	}
	refused(t, "used link", f.complete(third, "yet another long passphrase"), 410, "token_used")
	refused(t, "old session", f.call(theirs, "GET", "/api/auth/session", nil), 401, "session_expired")
	before := testPhrase
	refused(t, "old password", f.call("", "POST", "/api/auth/sign-in", map[string]string{"identifier": "bob", "password": before}), 401, "invalid_credentials")
	w = f.call("", "POST", "/api/auth/sign-in", map[string]string{"identifier": "bob", "password": "another long passphrase"})
	f.status("new password", w, 200)
	if !strings.Contains(w.Body.String(), `"state":"mfa_`) {
		t.Fatalf("a reset skipped MFA: %s", w.Body)
	}
	if got := f.user(held, member.ID); got.EmailVerified {
		t.Fatal("a reset verified the address")
	}

	page, err := f.st.QueryAuditEvents(context.Background(), audit.Query{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(page.Events)
	for _, secret := range []string{first, second, third, "another long passphrase", "$argon2id$"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("the audit history holds %q", secret)
		}
	}
}

func TestOwnSessionsAndProfile(t *testing.T) {
	f := newDirectoryFixture(t)
	member, other := f.person("bob", store.RoleViewer), f.person("carol", store.RoleViewer)
	first, second, third := f.signedIn(member), f.signedIn(member), f.signedIn(member)
	theirs := f.signedIn(other)

	type page struct {
		Sessions []struct {
			ID      string `json:"id"`
			Current bool   `json:"current"`
		} `json:"sessions"`
		NextCursor string `json:"next_cursor"`
		HasMore    bool   `json:"has_more"`
	}
	list := func(token, query string) page {
		t.Helper()
		w := f.call(token, "GET", "/api/account/sessions"+query, nil)
		f.status("list", w, 200)
		var out page
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	start := list(first, "?limit=2")
	rest := list(first, "?limit=2&cursor="+start.NextCursor)
	if len(start.Sessions) != 2 || !start.HasMore || len(rest.Sessions) != 1 || rest.HasMore || !rest.Sessions[0].Current {
		t.Fatalf("pages: %+v %+v", start, rest)
	}
	mine := list(theirs, "").Sessions
	if len(mine) != 1 {
		t.Fatalf("another person sees %d sessions", len(mine))
	}
	refused(t, "another person's session", f.call(first, "DELETE", "/api/account/sessions/"+mine[0].ID, nil), 404, "not_found")
	f.status("revoke one", f.call(first, "DELETE", "/api/account/sessions/"+start.Sessions[0].ID, nil), 204)
	refused(t, "revoked session", f.call(third, "GET", "/api/auth/session", nil), 401, "session_expired")
	f.status("revoke others", f.call(first, "POST", "/api/account/revoke-other-sessions", nil), 204)
	refused(t, "other session", f.call(second, "GET", "/api/auth/session", nil), 401, "session_expired")
	f.status("current survives", f.call(first, "GET", "/api/auth/session", nil), 200)
	f.status("carol survives", f.call(theirs, "GET", "/api/auth/session", nil), 200)

	f.status("rename", f.call(first, "PATCH", "/api/account/profile", map[string]string{"display_name": " Bobby "}), 204)
	refused(t, "control characters", f.call(first, "PATCH", "/api/account/profile", map[string]string{"display_name": "a\nb"}), 422, "validation_failed")
	refused(t, "no other field", f.call(first, "PATCH", "/api/account/profile", map[string]any{"display_name": "x", "role": "admin"}), 400, "invalid_request")
	if got, err := f.st.GetUser(context.Background(), member.ID); err != nil || got.DisplayName != "Bobby" || got.Role != store.RoleViewer {
		t.Fatalf("profile: %+v %v", got, err)
	}
}

func TestUserListFiltersAndPages(t *testing.T) {
	f := newDirectoryFixture(t)
	admin := f.person("alice", store.RoleAdmin)
	for _, name := range []string{"bob", "dave", "erin_x", "erinax"} {
		f.person(name, store.RoleViewer)
	}
	held := f.signedIn(admin)
	list := func(query string) (names []string, cursor string) {
		t.Helper()
		w := f.call(held, "GET", "/api/users?"+query, nil)
		f.status("list "+query, w, 200)
		if strings.Contains(w.Body.String(), "argon2") {
			t.Fatal("a password hash was returned")
		}
		var out struct {
			Users      []directoryUserView `json:"users"`
			NextCursor string              `json:"next_cursor"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		for _, user := range out.Users {
			names = append(names, user.Username)
		}
		return names, out.NextCursor
	}
	names, cursor := list("limit=2")
	// An account added before the cursor does not shift the next page.
	f.person("abe", store.RoleViewer)
	next, _ := list("limit=2&cursor=" + cursor)
	if got := strings.Join(append(names, next...), ","); got != "alice,bob,dave,erin_x" {
		t.Fatalf("pages: %s", got)
	}
	for query, want := range map[string]string{
		"role=admin": "alice", "q=ERIN_": "erin_x", "q=%25": "", "status=disabled": "",
		"sign_in_method=oidc": "", "mfa_enrolled=true": "alice", "q=bob%40example.com": "bob",
	} {
		if got, _ := list(query); strings.Join(got, ",") != want {
			t.Errorf("%s: %v, want %q", query, got, want)
		}
	}
	for _, query := range []string{"role=root", "status=gone", "limit=0", "limit=201", "cursor=!", "mfa_enrolled=yes", "q=%00"} {
		refused(t, query, f.call(held, "GET", "/api/users?"+query, nil), 400, "invalid_request")
	}
}

func TestResetLinksAreRateLimited(t *testing.T) {
	f := newDirectoryFixture(t)
	admin, member := f.person("alice", store.RoleAdmin), f.person("bob", store.RoleViewer)
	held := f.signedIn(admin)
	// Guesses at links stop being answered, whatever link they try.
	limited := func(what string, call func() *httptest.ResponseRecorder, most int) {
		t.Helper()
		for i := 0; i <= most; i++ {
			if w := call(); w.Code == 429 {
				if w.Header().Get("Retry-After") == "" {
					t.Fatalf("%s: no Retry-After", what)
				}
				return
			}
		}
		t.Fatalf("%s: %d requests were all answered", what, most+1)
	}
	limited("creating links", func() *httptest.ResponseRecorder {
		return f.call(held, "POST", "/api/users/"+member.ID+"/password-reset", map[string]string{"reason": "again"})
	}, 10)
	limited("one wrong link", func() *httptest.ResponseRecorder { return f.complete("not-a-link", "another long passphrase") }, 20)
	limited("many wrong links", func() func() *httptest.ResponseRecorder {
		n := 0
		return func() *httptest.ResponseRecorder {
			n++
			return f.complete("guess-"+strconv.Itoa(n), "another long passphrase")
		}
	}(), 50)
}

func TestNoResetWhilePasswordSignInIsOff(t *testing.T) {
	f := newDirectoryFixture(t)
	admin, member := f.person("alice", store.RoleAdmin), f.person("bob", store.RoleViewer)
	held := f.signedIn(admin)
	// The database allows this only once SSO works, so the answer is faked.
	f.s.identities = signInOff{f.s.identities}
	if w := f.call(held, "POST", "/api/users/"+member.ID+"/password-reset", map[string]string{"reason": "forgot"}); w.Code != 409 || !strings.Contains(w.Body.String(), "no_local_password") {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if w := f.complete("any-link", "another long passphrase"); w.Code != 409 || !strings.Contains(w.Body.String(), "feature_not_configured") {
		t.Fatalf("complete: %d %s", w.Code, w.Body)
	}
}

type signInOff struct{ store.IdentityStore }

func (s signInOff) GetIdentityInstance(ctx context.Context) (store.IdentityInstance, error) {
	instance, err := s.IdentityStore.GetIdentityInstance(ctx)
	instance.LocalSignInEnabled = false
	return instance, err
}
