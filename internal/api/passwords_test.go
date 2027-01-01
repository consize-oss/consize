package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/password"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/session/sessiontest"
	"github.com/consize-oss/consize/internal/store"
)

const (
	phraseA = "kestrel orbit lantern"
	phraseB = "copper meadow satellite"
)

// withPasswords adds passwords to the people in withSessions. "sso" has none.
func withPasswords(t *testing.T) (*Server, *sessiontest.Store) {
	t.Helper()
	s, st := withSessions(t)
	s.hasher = testHasher(t, 64)
	st.AddUser("disabled", store.RoleViewer, false)
	st.AddUser("sso", store.RoleViewer, false)
	for _, name := range []string{"viewer", "operator", "admin", "new-admin", "disabled"} {
		hash, err := s.hasher.Hash(context.Background(), phraseA)
		if err != nil {
			t.Fatal(err)
		}
		_ = st.SetPasswordHash(context.Background(), name, hash)
	}
	st.SetUser("disabled", func(u *store.User) { u.Status = store.UserDisabled })
	return s, st
}

func testHasher(t *testing.T, memory uint32) *password.Hasher {
	t.Helper()
	h, err := password.NewHasher(password.Params{MemoryKiB: memory, Time: 1, Threads: 1}, 4, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// sendJSON posts a body as the page does.
func sendJSON(path, held string, body any, headers ...string) *http.Request {
	raw, _ := json.Marshal(body)
	r := browser("POST", path, held, headers...)
	replaced := httptest.NewRequest("POST", path, bytes.NewReader(raw))
	r.Body, r.ContentLength = replaced.Body, replaced.ContentLength
	if r.Header.Get("Content-Type") == "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if r.Header.Get("Origin") == "" && !slices.Contains(headers, "Origin") {
		r.Header.Set("Origin", siteOrigin)
	}
	return r
}

func signInRequest(identifier, phrase string, headers ...string) *http.Request {
	return sendJSON("/api/auth/sign-in", "", map[string]string{"identifier": identifier, "password": phrase}, headers...)
}

// heldCookie returns the session cookie a response set.
func heldCookie(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	for _, c := range w.Result().Cookies() {
		if c.Name == session.SecureCookieName && c.Value != "" {
			if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode {
				t.Fatalf("cookie attributes: %+v", c)
			}
			return c.Value
		}
	}
	t.Fatalf("no session cookie: %d %s", w.Code, w.Body)
	return ""
}

func securityEvents(t *testing.T, s *Server) []audit.Event {
	t.Helper()
	page, err := s.st.(audit.Store).QueryAuditEvents(context.Background(), audit.Query{Family: string(audit.FamilySecurity), Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	return page.Events
}

func TestSignInGivesTheRightSession(t *testing.T) {
	s, _ := withPasswords(t)
	for _, tc := range []struct{ identifier, state string }{
		{"viewer", "active"}, {"VIEWER@example.com", "active"}, {"admin", "mfa_required"}, {"new-admin", "mfa_enrolment_required"},
	} {
		w := do(s, signInRequest(tc.identifier, phraseA))
		view := decode[sessionView](t, w, 200)
		if string(view.State) != tc.state || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %+v %v", tc.identifier, view, w.Header())
		}
		held := heldCookie(t, w)
		got := do(s, browser("GET", "/api/resources", held))
		if tc.state == "active" {
			if got.Code != 200 {
				t.Errorf("%s cannot read: %d", tc.identifier, got.Code)
			}
		} else {
			refused(t, tc.identifier, got, 403, tc.state)
		}
	}
	events := securityEvents(t, s)
	if len(events) != 4 || events[0].Type != audit.EventSignInSucceeded || events[0].Details["source_address"] == nil || events[0].Result != audit.ResultSucceeded {
		t.Fatalf("%+v", events)
	}
}

func TestEveryFailedSignInLooksTheSame(t *testing.T) {
	s, _ := withPasswords(t)
	var first string
	for _, tc := range []struct{ identifier, phrase, reason, target string }{
		{"viewer", "wrong " + phraseA, "wrong_password", "viewer"},
		{"nobody", phraseA, "unknown_account", ""},
		{"not an identifier !!", phraseA, "unknown_account", ""},
		{"disabled", phraseA, "account_disabled", "disabled"},
		{"disabled", "wrong " + phraseA, "wrong_password", "disabled"},
		{"sso", phraseA, "no_password", "sso"},
		{"admin", "wrong " + phraseA, "wrong_password", "admin"},
	} {
		seen := map[string]bool{}
		for _, event := range securityEvents(t, s) {
			seen[event.ID] = true
		}
		w := do(s, signInRequest(tc.identifier, tc.phrase))
		refused(t, tc.identifier, w, 401, "invalid_credentials")
		w.Header().Del("X-Request-ID")
		got := fmt.Sprint(w.Code, w.Header(), w.Body)
		if first == "" {
			first = got
		}
		if got != first {
			t.Errorf("%s answers differently:\n%s\n%s", tc.identifier, got, first)
		}
		added := slices.DeleteFunc(securityEvents(t, s), func(e audit.Event) bool { return seen[e.ID] })
		if len(added) != 1 {
			t.Fatalf("%s: %d events added", tc.identifier, len(added))
		}
		event := added[0]
		target, _ := event.Details["target_user_id"].(string)
		if event.Type != audit.EventSignInFailed || event.ReasonCode != tc.reason || event.Actor.ID != "anonymous" || target != tc.target || event.Details["source_address"] == nil {
			t.Errorf("%s: %+v", tc.identifier, event)
		}
	}
}

func TestOnlyAdministratorsSeeFailedSignIns(t *testing.T) {
	s, _ := withPasswords(t)
	refused(t, "wrong password", do(s, signInRequest("admin", "wrong "+phraseA)), 401, "invalid_credentials")
	refused(t, "unknown account", do(s, signInRequest("nobody", phraseA)), 401, "invalid_credentials")
	for _, name := range []string{"viewer", "operator"} {
		held := heldCookie(t, do(s, signInRequest(name, phraseA)))
		for _, path := range []string{"/api/audit", "/api/audit/export"} {
			w := do(s, browser("GET", path, held))
			if body := w.Body.String(); w.Code != 200 || !strings.Contains(body, audit.EventSignInSucceeded) ||
				strings.Contains(body, "wrong_password") || strings.Contains(body, "unknown_account") || strings.Contains(body, "source_address") {
				t.Errorf("%s reading %s: %d %s", name, path, w.Code, body)
			}
		}
	}
	failed := 0
	for _, event := range audit.Restrict(securityEvents(t, s), true) {
		if event.ReasonCode == "wrong_password" || event.ReasonCode == "unknown_account" {
			failed++
		}
	}
	if failed != 2 {
		t.Errorf("an administrator sees %d failed sign-ins, want 2", failed)
	}
}

// With the real settings, hashing dominates the response, so an attacker
// cannot tell which accounts exist. The limit is loose because machines vary.
func TestFailedSignInsTakeComparableTime(t *testing.T) {
	s, st := withPasswords(t)
	var err error
	if s.hasher, err = password.NewHasher(password.Default, 1, time.Minute); err != nil {
		t.Fatal(err)
	}
	hash, err := s.hasher.Hash(context.Background(), phraseA)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"viewer", "disabled"} {
		_ = st.SetPasswordHash(context.Background(), name, hash)
	}
	cases := []string{"viewer", "nobody", "disabled", "sso"}
	times := map[string][]time.Duration{}
	for range 9 {
		clear(st.Limits)
		for _, identifier := range cases {
			started := time.Now()
			refused(t, identifier, do(s, signInRequest(identifier, phraseB)), 401, "invalid_credentials")
			times[identifier] = append(times[identifier], time.Since(started))
		}
	}
	median := func(name string) float64 { slices.Sort(times[name]); return float64(times[name][4]) }
	for _, identifier := range cases[1:] {
		if ratio := median(identifier) / median("viewer"); math.Abs(ratio-1) > 0.5 {
			t.Errorf("%s takes %.2f times as long as a wrong password", identifier, ratio)
		}
	}
}

func TestSignInRefusesUnsafeRequests(t *testing.T) {
	s, st := withPasswords(t)
	for name, tc := range map[string]struct {
		request *http.Request
		status  int
		code    string
	}{
		"foreign origin":     {signInRequest("viewer", phraseA, "Origin", "https://evil.example"), 403, "csrf_failed"},
		"developer origin":   {signInRequest("viewer", phraseA, "Origin", "http://127.0.0.1:3030"), 403, "csrf_failed"},
		"no origin":          {signInRequest("viewer", phraseA, "Origin", ""), 403, "csrf_failed"},
		"public plain HTTP":  {signInRequest("viewer", phraseA, "X-Forwarded-Proto", "http"), 403, "insecure_transport"},
		"form encoding":      {signInRequest("viewer", phraseA, "Content-Type", "application/x-www-form-urlencoded"), 400, "invalid_request"},
		"text encoding":      {signInRequest("viewer", phraseA, "Content-Type", "text/plain"), 400, "invalid_request"},
		"password missing":   {signInRequest("viewer", ""), 400, "invalid_request"},
		"no identifier":      {signInRequest("", phraseA), 400, "invalid_request"},
		"long identifier":    {signInRequest(strings.Repeat("a", 255), phraseA), 400, "invalid_request"},
		"1025 characters":    {signInRequest("viewer", strings.Repeat("a", 1025)), 400, "invalid_request"},
		"oversized body":     {signInRequest("viewer", strings.Repeat("a", 70<<10)), 400, "invalid_request"},
		"unknown field":      {sendJSON("/api/auth/sign-in", "", map[string]any{"identifier": "viewer", "password": phraseA, "role": "admin"}), 400, "invalid_request"},
		"not an object":      {sendJSON("/api/auth/sign-in", "", []string{"viewer"}), 400, "invalid_request"},
		"other content kind": {sendJSON("/api/auth/sign-in", "", map[string]any{"identifier": "viewer", "password": 7}), 400, "invalid_request"},
	} {
		w := do(s, tc.request)
		refused(t, name, w, tc.status, tc.code)
		if len(w.Result().Cookies()) != 0 {
			t.Errorf("%s set a cookie", name)
		}
	}
	if w := do(s, browser("GET", "/api/auth/sign-in", "")); w.Code != 405 {
		t.Errorf("GET: %d", w.Code)
	}
	if n := len(securityEvents(t, s)); n != 0 {
		t.Errorf("%d events for requests that tried no password", n)
	}
	st.Instance.LocalSignInEnabled = false
	refused(t, "local sign-in off", do(s, signInRequest("viewer", phraseA)), 409, "feature_not_configured")
	st.Err = errors.New("postgres://user:secret@db refused")
	refused(t, "database down", do(s, signInRequest("viewer", phraseA)), 503, "unavailable")
	s.auth, _ = auth.New(auth.Config{})
	refused(t, "authentication off", do(s, signInRequest("viewer", phraseA)), 409, "feature_not_configured")
	plain, _, _ := apiFixture(t)
	withPrincipals(t, plain)
	plain.transport = s.transport
	refused(t, "no PostgreSQL", do(plain, signInRequest("viewer", phraseA)), 409, "feature_not_configured")
}

func TestSignInReplacesTheBrowsersSession(t *testing.T) {
	s, _ := withPasswords(t)
	held := heldCookie(t, do(s, signInRequest("viewer", phraseA)))
	elsewhere := heldCookie(t, do(s, signInRequest("viewer", phraseA)))
	r := signInRequest("operator", phraseA)
	r.AddCookie(&http.Cookie{Name: session.SecureCookieName, Value: held})
	next := heldCookie(t, do(s, r))
	refused(t, "replaced", do(s, browser("GET", "/api/auth/session", held)), 401, "session_expired")
	for _, live := range []string{elsewhere, next} {
		if w := do(s, browser("GET", "/api/auth/session", live)); w.Code != 200 {
			t.Errorf("another session ended: %d", w.Code)
		}
	}
}

// A sign-in that cannot be recorded gives no access.
func TestSignInNeedsAnAuditRecord(t *testing.T) {
	s, _ := withPasswords(t)
	s.audit = nil
	w := do(s, signInRequest("viewer", phraseA))
	refused(t, "no audit", w, 503, "unavailable")
	if len(w.Result().Cookies()) != 0 {
		t.Fatal("a cookie was set")
	}
}

func TestSignInRaisesAnOldHash(t *testing.T) {
	s, st := withPasswords(t)
	before := st.Credentials["viewer"]
	s.hasher = testHasher(t, 128)
	refused(t, "wrong password", do(s, signInRequest("viewer", phraseB)), 401, "invalid_credentials")
	if st.Credentials["viewer"] != before {
		t.Fatal("a failed sign-in changed the hash")
	}
	heldCookie(t, do(s, signInRequest("viewer", phraseA)))
	after := st.Credentials["viewer"]
	if !strings.Contains(after.Hash, "m=128,") || !after.ChangedAt.Equal(before.ChangedAt) {
		t.Fatalf("%+v", after)
	}
	heldCookie(t, do(s, signInRequest("viewer", phraseA)))
	if st.Credentials["viewer"] != after {
		t.Fatal("a current hash was replaced")
	}
}

func reauthenticate(held, phrase string) *http.Request {
	return sendJSON("/api/auth/reauthenticate", held, map[string]string{"method": "password", "password": phrase})
}

func changePassword(held, current, next string) *http.Request {
	return sendJSON("/api/account/password", held, map[string]string{"current_password": current, "new_password": next})
}

func TestReauthenticate(t *testing.T) {
	s, st := withPasswords(t)
	held := heldCookie(t, do(s, signInRequest("viewer", phraseA)))
	st.Advance(session.RecentAuth)
	refused(t, "stale session", do(s, changePassword(held, phraseA, phraseB)), 403, "recent_authentication_required")
	refused(t, "wrong password", do(s, reauthenticate(held, phraseB)), 401, "invalid_credentials")
	refused(t, "still stale", do(s, changePassword(held, phraseA, phraseB)), 403, "recent_authentication_required")

	w := do(s, reauthenticate(held, phraseA))
	view := decode[sessionView](t, w, 200)
	if until := st.Now.Add(session.RecentAuth); view.RecentAuthExpiresAt == nil || !view.RecentAuthExpiresAt.Equal(until) {
		t.Fatalf("%+v", view)
	}
	next := heldCookie(t, w)
	refused(t, "old cookie", do(s, browser("GET", "/api/auth/session", held)), 401, "not_signed_in")
	if w := do(s, changePassword(next, phraseA, phraseB)); w.Code != 204 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}

	// Someone with a factor cannot skip it.
	admin := signIn(t, s, "admin", true)
	refused(t, "factor enrolled", do(s, reauthenticate(admin, phraseA)), 403, "mfa_required")
	operator := signIn(t, s, "operator", false)
	for name, body := range map[string]any{
		"totp is not served yet":    map[string]any{"method": "totp", "password": phraseA, "code": "123456"},
		"passkey is not served yet": map[string]any{"method": "passkey", "credential": map[string]any{"id": "x"}},
		"no method":                 map[string]any{"password": phraseA},
		"extra code":                map[string]any{"method": "password", "password": phraseA, "code": "123456"},
	} {
		refused(t, name, do(s, sendJSON("/api/auth/reauthenticate", operator, body)), 400, "invalid_request")
	}
	refused(t, "configured token", do(s, sendJSON("/api/auth/reauthenticate", "", map[string]string{"method": "password", "password": phraseA},
		"Authorization", "Bearer "+bearer("viewer"))), 401, "not_signed_in")
}

func TestChangePassword(t *testing.T) {
	s, st := withPasswords(t)
	held := heldCookie(t, do(s, signInRequest("viewer", phraseA)))
	elsewhere := heldCookie(t, do(s, signInRequest("viewer", phraseA)))
	refused(t, "wrong current password", do(s, changePassword(held, phraseB, phraseB)), 401, "invalid_credentials")
	for name, next := range map[string]string{"short": "kestrel", "common": "passwordpassword", "long": strings.Repeat("a", 1025)} {
		w := do(s, changePassword(held, phraseA, next))
		body := decode[validationError](t, w, 422)
		if body.Code != "validation_failed" || len(body.Violations) != 1 || body.Violations[0].Field != "new_password" || body.Violations[0].Message == "" {
			t.Errorf("%s: %+v", name, body)
		}
	}
	refused(t, "empty", do(s, changePassword(held, phraseA, "")), 400, "invalid_request")
	if w := do(s, browser("GET", "/api/auth/session", elsewhere)); w.Code != 200 {
		t.Fatal("a refused change ended a session")
	}

	st.Advance(time.Minute)
	w := do(s, changePassword(held, phraseA, phraseB))
	if w.Code != 204 || w.Body.Len() != 0 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	next := heldCookie(t, w)
	refused(t, "old cookie", do(s, browser("GET", "/api/auth/session", held)), 401, "not_signed_in")
	refused(t, "other session", do(s, browser("GET", "/api/auth/session", elsewhere)), 401, "session_expired")
	view := decode[sessionView](t, do(s, browser("GET", "/api/auth/session", next)), 200)
	// Knowing the password is not a fresh confirmation of identity.
	if !view.RecentAuthExpiresAt.Equal(st.Now.Add(session.RecentAuth - time.Minute)) {
		t.Errorf("the recent window moved to %v", view.RecentAuthExpiresAt)
	}
	refused(t, "old password", do(s, signInRequest("viewer", phraseA)), 401, "invalid_credentials")
	heldCookie(t, do(s, signInRequest("viewer", phraseB)))

	refused(t, "SSO account", do(s, changePassword(signIn(t, s, "sso", false), phraseA, phraseB)), 409, "feature_not_configured")
	st.Instance.LocalSignInEnabled = false
	refused(t, "local sign-in off", do(s, changePassword(signIn(t, s, "operator", false), phraseA, phraseB)), 409, "feature_not_configured")
}

func TestPasswordsAreNeverKeptOrReturned(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	s, st := withPasswords(t)
	var out strings.Builder
	send := func(r *http.Request) *httptest.ResponseRecorder {
		w := do(s, r)
		out.WriteString(w.Body.String())
		return w
	}
	typed := "typed-by-mistake-into-the-name-field"
	send(signInRequest(typed, phraseA))
	held := heldCookie(t, send(signInRequest("viewer", phraseA)))
	held = heldCookie(t, send(reauthenticate(held, phraseA)))
	send(changePassword(held, phraseA, "short secret"))
	send(changePassword(held, "wrong secret value", phraseB))
	send(changePassword(held, phraseA, phraseB))
	st.Err = errors.New("down")
	send(signInRequest("viewer", phraseB))
	events, _ := json.Marshal(securityEvents(t, s))
	hash := st.Credentials["viewer"].Hash
	for where, text := range map[string]string{"responses": out.String(), "logs": logs.String(), "audit": string(events)} {
		for _, value := range []string{phraseA, phraseB, "short secret", "wrong secret value", typed, held, hash, "argon2id"} {
			if strings.Contains(text, value) {
				t.Errorf("%q is in the %s", value, where)
			}
		}
	}
	for _, event := range []string{audit.EventSignInFailed, audit.EventSignInSucceeded, "session.reauthenticated", "account.password_change_failed", "account.password_changed"} {
		if !strings.Contains(string(events), event) {
			t.Errorf("%s was not recorded", event)
		}
	}
}

// The same flow against PostgreSQL, from a database with no accounts.
func TestPostgresPasswordSignIn(t *testing.T) {
	open := postgresServer(t)
	s, st := open()
	ctx := context.Background()
	s.hasher = testHasher(t, 64)
	for _, name := range []string{"admin", "administrator", "consize"} {
		refused(t, "default account "+name, do(s, signInRequest(name, "admin")), 401, "invalid_credentials")
	}
	user, err := st.CreateUser(ctx, store.NewUser{Username: "sam", Email: "sam@example.com", DisplayName: "Sam", Role: store.RoleOperator})
	if err != nil {
		t.Fatal(err)
	}
	refused(t, "no password yet", do(s, signInRequest("sam", phraseA)), 401, "invalid_credentials")
	hash, err := s.hasher.Hash(ctx, phraseA)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.SetPasswordHash(ctx, user.ID, hash); err != nil {
		t.Fatal(err)
	}
	held := heldCookie(t, do(s, signInRequest("SAM", phraseA)))
	elsewhere := heldCookie(t, do(s, signInRequest("sam@example.com", phraseA)))
	held = heldCookie(t, do(s, reauthenticate(held, phraseA)))
	w := do(s, changePassword(held, phraseA, phraseB))
	if w.Code != 204 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	held = heldCookie(t, w)
	refused(t, "other session", do(s, browser("GET", "/api/auth/session", elsewhere)), 401, "session_expired")
	refused(t, "old password", do(s, signInRequest("sam", phraseA)), 401, "invalid_credentials")
	st.Close()

	s, st = open()
	t.Cleanup(func() { st.Close() })
	if w := do(s, browser("GET", "/api/auth/session", held)); w.Code != 200 {
		t.Fatalf("after a restart: %d %s", w.Code, w.Body)
	}
	heldCookie(t, do(s, signInRequest("sam", phraseB)))
	if _, err = st.DisableUser(ctx, user.ID); err != nil {
		t.Fatal(err)
	}
	refused(t, "disabled", do(s, signInRequest("sam", phraseB)), 401, "invalid_credentials")
}
