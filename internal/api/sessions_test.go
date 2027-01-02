package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/session/sessiontest"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/jackc/pgx/v5"
)

const (
	siteOrigin = "https://consize.example.com"
	siteHost   = "consize.example.com"
)

// withSessions gives a server an in-memory identity store and the people the
// tests sign in as. Everyone who needs MFA has completed it unless named.
func withSessions(t *testing.T) (*Server, *sessiontest.Store) {
	t.Helper()
	s, _, _ := apiFixture(t)
	withPrincipals(t, s)
	st := sessiontest.New()
	st.AddUser("viewer", store.RoleViewer, false)
	st.AddUser("operator", store.RoleOperator, false)
	st.AddUser("admin", store.RoleAdmin, false)
	st.AddUser("new-admin", store.RoleAdmin, false)
	st.AddFactor("admin", store.FactorTOTP, true)
	s.identities, s.sessions = st, session.NewManager(st).WithClock(st.Clock)
	var err error
	if s.transport, err = session.NewTransport(auth.Config{PublicURL: siteOrigin, TrustedProxies: []string{"10.0.0.5"}}); err != nil {
		t.Fatal(err)
	}
	return s, st
}

func signIn(t *testing.T, s *Server, user string, mfa bool) string {
	t.Helper()
	token, _, err := s.sessions.Start(context.Background(), user, store.AuthLocal)
	if err != nil {
		t.Fatal(err)
	}
	if mfa {
		if token, err = s.sessions.CompleteMFA(context.Background(), token); err != nil {
			t.Fatal(err)
		}
	}
	return token
}

// browser builds a request as the UI proxy forwards it from an HTTPS page.
func browser(method, path, token string, headers ...string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(`{}`))
	r.RemoteAddr = "10.0.0.5:4000"
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Header.Set("X-Forwarded-Host", siteHost)
	if token != "" {
		r.AddCookie(&http.Cookie{Name: session.SecureCookieName, Value: token})
		if method != http.MethodGet {
			r.Header.Set("Origin", siteOrigin)
			r.Header.Set(session.CSRFHeader, session.CSRFToken(token))
		}
	}
	for i := 0; i+1 < len(headers); i += 2 {
		if r.Header.Del(headers[i]); headers[i+1] != "" {
			r.Header.Set(headers[i], headers[i+1])
		}
	}
	return r
}

func do(s *Server, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func refused(t *testing.T, what string, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var body Conflict
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != status || body.Code != code {
		t.Errorf("%s: %d %s, want %d %s", what, w.Code, w.Body, status, code)
	}
}

// guarded replaces a route's handler so a test sees only who gets through.
func guarded(s *Server, rt route, reached *bool) http.HandlerFunc {
	if rt.session != nil {
		stub := func(w http.ResponseWriter, _ *http.Request, _ caller) { *reached = true; w.WriteHeader(204) }
		copied := *rt.session
		copied.handler = stub
		copied.also = slices.Clone(rt.session.also)
		for i := range copied.also {
			copied.also[i].handler = stub
		}
		rt.session = &copied
	} else if rt.person != nil {
		rt.person = func(w http.ResponseWriter, _ *http.Request, _ caller) { *reached = true; w.WriteHeader(204) }
	} else {
		rt.handler = func(w http.ResponseWriter, _ *http.Request) { *reached = true; w.WriteHeader(204) }
	}
	return s.protect(rt)
}

func TestEveryWriteNeedsACSRFTokenAndTheRightOrigin(t *testing.T) {
	s, _ := withSessions(t)
	token, other := signIn(t, s, "admin", true), signIn(t, s, "admin", true)
	writes := 0
	for _, rt := range s.routes() {
		if rt.public {
			continue
		}
		reached := false
		handler := guarded(s, rt, &reached)
		methods := []string{}
		// A challenge route is only for a session that has not passed it.
		held, another := token, other
		if rt.session != nil {
			for _, sr := range rt.session.all() {
				methods = append(methods, sr.method)
			}
			if slices.Equal(rt.session.states, challenge) {
				held, another = signIn(t, s, "admin", false), signIn(t, s, "admin", false)
			}
		}
		for method := range rt.needs {
			methods = append(methods, method)
		}
		for _, method := range methods {
			if method == http.MethodGet {
				continue
			}
			reached = false
			writes++
			reached = false
			for name, headers := range map[string][]string{
				"no CSRF value":         {session.CSRFHeader, ""},
				"wrong CSRF value":      {session.CSRFHeader, "guess"},
				"another session":       {session.CSRFHeader, session.CSRFToken(another)},
				"no origin":             {"Origin", ""},
				"null origin":           {"Origin", "null"},
				"plain HTTP origin":     {"Origin", "http://" + siteHost},
				"developer origin":      {"Origin", "http://127.0.0.1:3030"},
				"foreign origin":        {"Origin", "https://evil.example"},
				"bearer token as well":  {session.CSRFHeader, "", "Authorization", "Bearer " + bearer("operator")},
				"bearer, other origin":  {"Origin", "http://127.0.0.1:3030", "Authorization", "Bearer " + bearer("operator")},
				"subdomain of the site": {"Origin", "https://a." + siteHost},
			} {
				w := httptest.NewRecorder()
				handler(w, browser(method, strings.ReplaceAll(rt.pattern, "{id}", "1"), held, headers...))
				refused(t, fmt.Sprintf("%s %s with %s", method, rt.pattern, name), w, 403, "csrf_failed")
				if reached {
					t.Fatalf("%s %s with %s reached the handler", method, rt.pattern, name)
				}
			}
			if permission := rt.needs[method]; rt.session != nil || (auth.Identity{Role: auth.RoleAdmin, Kind: auth.KindUser}).Can(permission) {
				w := httptest.NewRecorder()
				handler(w, browser(method, strings.ReplaceAll(rt.pattern, "{id}", "1"), held))
				if w.Code != 204 || !reached {
					t.Errorf("%s %s with a valid request: %d %s", method, rt.pattern, w.Code, w.Body)
				}
			}
		}
	}
	if writes < 20 {
		t.Fatalf("only %d writes were checked", writes)
	}
}

// A correct password alone reaches the session operations and nothing else.
func TestUnfinishedMFAReachesOnlyTheSession(t *testing.T) {
	s, _ := withSessions(t)
	for user, code := range map[string]string{"admin": "mfa_required", "new-admin": "mfa_enrolment_required"} {
		token := signIn(t, s, user, false)
		state := session.State(code)
		for _, rt := range s.routes() {
			if rt.public {
				continue
			}
			reached := false
			handler := guarded(s, rt, &reached)
			for _, method := range []string{"GET", "POST", "PUT", "DELETE"} {
				reached = false
				w := httptest.NewRecorder()
				handler(w, browser(method, strings.ReplaceAll(rt.pattern, "{id}", "1"), token))
				// What the route says about this method decides who is let in.
				rule := rt.session.forMethod(method)
				gate := rule
				if gate == nil {
					gate = rt.session
				}
				admits := gate != nil && (gate.partial || slices.Contains(gate.states, state))
				switch {
				case admits && rule != nil:
					if !reached {
						t.Errorf("%s %s %s did not reach its handler: %d %s", user, method, rt.pattern, w.Code, w.Body)
					}
				case admits:
					if reached || w.Code != http.StatusMethodNotAllowed {
						t.Errorf("%s %s %s: %d, want 405", user, method, rt.pattern, w.Code)
					}
				default:
					refused(t, user+" "+method+" "+rt.pattern, w, 403, code)
					if reached {
						t.Fatalf("%s reached %s %s", user, method, rt.pattern)
					}
				}
			}
		}
	}
}

func TestSessionFollowsTheStoredRoleAndEndsWhenRevoked(t *testing.T) {
	s, st := withSessions(t)
	held := signIn(t, s, "operator", false)
	path := "/api/policies/reload"
	if w := do(s, browser("GET", "/api/resources", held)); w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	refused(t, "operator reloads policies", do(s, browser("POST", path, held)), 403, "permission_denied")
	// The refusal is recorded against the person, not the token.
	page, err := s.st.(audit.Store).QueryAuditEvents(context.Background(), audit.Query{Family: string(audit.FamilyAuthorization), Limit: 5})
	if err != nil || len(page.Events) != 1 || page.Events[0].Actor.ID != "operator" {
		t.Fatalf("%+v %v", page.Events, err)
	}
	st.SetUser("operator", func(u *store.User) { u.Status = store.UserDisabled })
	refused(t, "disabled person", do(s, browser("GET", "/api/resources", held)), 401, "session_expired")

	held = signIn(t, s, "viewer", false)
	st.Advance(session.IdleLifetime)
	refused(t, "idle session", do(s, browser("GET", "/api/resources", held)), 401, "session_expired")
	refused(t, "unknown session", do(s, browser("GET", "/api/resources", "made-up")), 401, "not_signed_in")
	// A bad cookie is not rescued by a good bearer token.
	refused(t, "unknown session with a token", do(s, browser("GET", "/api/resources", "made-up", "Authorization", "Bearer "+bearer("admin"))), 401, "not_signed_in")
	st.Err = errors.New("postgres://user:secret@db refused")
	w := do(s, browser("GET", "/api/resources", held))
	refused(t, "database down", w, 503, "unavailable")
	if strings.Contains(w.Body.String(), "secret") {
		t.Fatal("the database error was returned")
	}
}

func TestSignOutEndsTheSession(t *testing.T) {
	s, _ := withSessions(t)
	token := signIn(t, s, "viewer", false)
	w := do(s, browser("POST", "/api/auth/sign-out", token))
	if w.Code != 204 || w.Body.Len() != 0 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 2 || slices.ContainsFunc(cookies, func(c *http.Cookie) bool { return c.MaxAge >= 0 || c.Value != "" }) {
		t.Fatalf("cookies not cleared: %v", cookies)
	}
	refused(t, "after sign-out", do(s, browser("GET", "/api/auth/session", token)), 401, "session_expired")
	refused(t, "token sign-out", serve(t, s, "POST", "/api/auth/sign-out", "", "Authorization", "Bearer "+bearer("viewer")), 401, "not_signed_in")
	page, err := s.st.(audit.Store).QueryAuditEvents(context.Background(), audit.Query{Family: string(audit.FamilySecurity), Limit: 5})
	if err != nil || len(page.Events) != 1 || page.Events[0].Type != "session.signed_out" || page.Events[0].Actor.ID != "viewer" {
		t.Fatalf("%+v %v", page.Events, err)
	}
}

func TestCurrentSession(t *testing.T) {
	s, st := withSessions(t)
	st.AddUser("coder", store.RoleAdmin, false)
	st.AddFactor("coder", store.FactorTOTP, true)
	st.Codes["coder"] = make([]store.RecoveryCode, 3)
	view := func(r *http.Request) string {
		t.Helper()
		w := do(s, r)
		if w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		return strings.TrimSpace(w.Body.String())
	}
	expiry := `"idle_expires_at":"2027-01-01T09:10:00Z","absolute_expires_at":"2027-01-01T09:10:00Z"`
	for user, want := range map[string]string{
		"new-admin": `{"state":"mfa_enrolment_required","kind":"user","user":{"display_name":"new-admin"},"permissions":[],"auth_method":"password",` + expiry + `}`,
		"coder":     `{"state":"mfa_required","kind":"user","user":{"display_name":"coder"},"permissions":[],"mfa_methods":["totp","recovery_code"],"auth_method":"password",` + expiry + `}`,
	} {
		if got := view(browser("GET", "/api/auth/session", signIn(t, s, user, false))); got != want {
			t.Errorf("%s:\ngot  %s\nwant %s", user, got, want)
		}
	}
	got := view(browser("GET", "/api/auth/session", signIn(t, s, "viewer", false)))
	want := `{"state":"active","kind":"user","user":{"id":"viewer","username":"viewer","email":"viewer@example.com","email_verified":false,"display_name":"viewer","role":"viewer","can_approve":false},"permissions":["read"],"auth_method":"password","recovery_codes_remaining":0,"idle_expires_at":"2027-01-01T10:00:00Z","absolute_expires_at":"2027-01-01T21:00:00Z","recent_auth_expires_at":"2027-01-01T09:10:00Z"}`
	if got != want {
		t.Errorf("viewer:\ngot  %s\nwant %s", got, want)
	}
	got = view(browser("GET", "/api/auth/session", "", "Authorization", "Bearer "+bearer("viewer")))
	if want := `{"state":"active","kind":"token","user":{"display_name":"viewer","role":"viewer"},"permissions":["read"]}`; got != want {
		t.Errorf("token: %s", got)
	}
	refused(t, "nobody", do(s, browser("GET", "/api/auth/session", "")), 401, "not_signed_in")
	// Developer mode reports itself and ignores any cookie.
	s.auth, _ = auth.New(auth.Config{})
	if got := view(browser("GET", "/api/auth/session", "left-over")); !strings.Contains(got, `"kind":"local"`) || !strings.Contains(got, `"changes.request"`) {
		t.Errorf("developer mode: %s", got)
	}
}

func TestSignInStatus(t *testing.T) {
	s, st := withSessions(t)
	status := func(r *http.Request) signInStatus {
		t.Helper()
		return decode[signInStatus](t, do(s, r), 200)
	}
	got := status(browser("GET", "/api/auth/status", ""))
	if !got.AuthenticationEnabled || !got.SetupRequired || !got.SetupAllowed || !got.LocalSignInEnabled {
		t.Errorf("before setup: %+v", got)
	}
	done := st.Now
	st.Instance.SetupCompletedAt, st.Instance.LocalSignInEnabled = &done, false
	got = status(browser("GET", "/api/auth/status", "", "X-Forwarded-Proto", "http"))
	if got.SetupRequired || got.SetupAllowed || got.LocalSignInEnabled {
		t.Errorf("public plain HTTP after setup: %+v", got)
	}
	st.Err = errors.New("down")
	refused(t, "database down", do(s, browser("GET", "/api/auth/status", "")), 503, "unavailable")
	// Without PostgreSQL nobody can have an account, so there is nothing to set up.
	plain, _, _ := apiFixture(t)
	withPrincipals(t, plain)
	if got := decode[signInStatus](t, serve(t, plain, "GET", "/api/auth/status", ""), 200); got.SetupRequired || got.LocalSignInEnabled {
		t.Errorf("file store: %+v", got)
	}
}

func TestSessionOverPublicHTTPIsRefused(t *testing.T) {
	s, _ := withSessions(t)
	token := signIn(t, s, "viewer", false)
	refused(t, "plain HTTP hop", do(s, browser("GET", "/api/resources", token, "X-Forwarded-Proto", "http")), 403, "insecure_transport")
	// An untrusted peer cannot claim that the browser used HTTPS.
	r := browser("GET", "/api/resources", token)
	r.RemoteAddr = "203.0.113.9:4000"
	refused(t, "untrusted peer", do(s, r), 403, "insecure_transport")
}

func TestNoOtherOriginMayUseCredentials(t *testing.T) {
	s, _ := withSessions(t)
	s.cfg.AllowedOrigins = []string{"*", "https://tools.example"}
	for _, origin := range []string{siteOrigin, "https://tools.example"} {
		w := do(s, browser("OPTIONS", "/api/resources", "", "Origin", origin))
		if w.Code != 204 || w.Header().Get("Access-Control-Allow-Origin") != origin || w.Header().Get("Access-Control-Allow-Credentials") != "" {
			t.Errorf("%s: %d %v", origin, w.Code, w.Header())
		}
	}
	refused(t, "a wildcard allows nothing", do(s, browser("GET", "/api/resources", "", "Origin", "https://evil.example")), 403, "csrf_failed")
}

func TestSessionTokenNeverLeavesTheCookie(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	s, st := withSessions(t)
	token := signIn(t, s, "viewer", false)
	var bodies strings.Builder
	for _, call := range [][2]string{{"GET", "/api/auth/session"}, {"GET", "/api/auth/status"}, {"GET", "/api/resources"}, {"POST", "/api/discovery"}, {"POST", "/api/auth/sign-out"}, {"GET", "/api/auth/session"}} {
		w := do(s, browser(call[0], call[1], token))
		bodies.WriteString(w.Body.String())
		for name, values := range w.Header() {
			bodies.WriteString(name + strings.Join(values, ""))
		}
	}
	page, err := s.st.(audit.Store).QueryAuditEvents(context.Background(), audit.Query{Limit: 100})
	if err != nil || len(page.Events) == 0 {
		t.Fatalf("%d events %v", len(page.Events), err)
	}
	events, _ := json.Marshal(page.Events)
	for where, text := range map[string]string{"responses": bodies.String(), "logs": logs.String(), "audit": string(events), "database": st.Stored()} {
		for name, secret := range map[string]string{"session token": token, "CSRF value": session.CSRFToken(token)} {
			if strings.Contains(text, secret) {
				t.Errorf("the %s is in the %s", name, where)
			}
		}
	}
	if !strings.Contains(logs.String(), "http request") {
		t.Fatal("no request was logged, so the log check proved nothing")
	}
}

// postgresServer returns a function that starts the API on one empty database.
// The test is skipped without CONSIZE_TEST_DATABASE_URL.
func postgresServer(t *testing.T) func() (*Server, *store.Postgres) {
	t.Helper()
	base := os.Getenv("CONSIZE_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("CONSIZE_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	schema := fmt.Sprintf("consize_api_%d", time.Now().UnixNano())
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		_ = admin.Close(ctx)
	})
	separator := "?"
	if strings.Contains(base, "?") {
		separator = "&"
	}
	t.Setenv("CON85_ADMIN", bearer("admin"))
	callers := []auth.TokenConfig{{Subject: "admin", Role: auth.RoleAdmin}}
	callers[0].TokenEnv = "CON85_ADMIN"
	return func() (*Server, *store.Postgres) {
		t.Helper()
		st, err := store.OpenPostgres(ctx, base+separator+"search_path="+schema)
		if err != nil {
			t.Fatal(err)
		}
		s, err := NewServer(st, plugin.NewManager(), policy.NewEngine(), bootstrap.Config{Auth: auth.Config{Enabled: true,
			Tokens: callers, PublicURL: siteOrigin, TrustedProxies: []string{"10.0.0.5"}}})
		if err != nil {
			t.Fatal(err)
		}
		return s, st
	}
}

// Against PostgreSQL: a session outlives the API process, and ends on request.
func TestPostgresSessionSurvivesARestart(t *testing.T) {
	ctx, open := context.Background(), postgresServer(t)
	s, st := open()
	user, err := st.CreateUser(ctx, store.NewUser{Username: "sam", Email: "sam@example.com", DisplayName: "Sam", Role: store.RoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	partial, _, err := s.sessions.Start(ctx, user.ID, store.AuthLocal)
	if err != nil {
		t.Fatal(err)
	}
	// A person who must use MFA needs a factor for the session to be active.
	factor, err := st.AddPasskeyFactor(ctx, user.ID, "laptop", []byte("fixture-credential"), []byte("fixture-public-key"), 0)
	if err == nil {
		_, err = st.ConfirmMFAFactor(ctx, factor.ID)
	}
	if err != nil {
		t.Fatal(err)
	}
	partial, _, err = s.sessions.Start(ctx, user.ID, store.AuthLocal)
	if err != nil {
		t.Fatal(err)
	}
	refused(t, "before MFA", do(s, browser("GET", "/api/resources", partial)), 403, "mfa_required")
	token, err := s.sessions.CompleteMFA(ctx, partial)
	if err != nil {
		t.Fatal(err)
	}
	refused(t, "token from before MFA", do(s, browser("GET", "/api/resources", partial)), 401, "not_signed_in")
	st.Close()

	s, st = open()
	t.Cleanup(func() { st.Close() })
	if w := do(s, browser("GET", "/api/auth/session", token)); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"active"`) {
		t.Fatalf("after a restart: %d %s", w.Code, w.Body)
	}
	if _, err := st.RevokeUserSessions(ctx, user.ID, "password_reset"); err != nil {
		t.Fatal(err)
	}
	refused(t, "after revocation", do(s, browser("GET", "/api/auth/session", token)), 401, "session_expired")
}

// The contract and the served response must agree on field names.
func TestCurrentSessionMatchesTheContract(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "openapi", "openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for schema, value := range map[string]any{"Session": sessionView{}, "CurrentUser": userView{}, "SignInStatus": signInStatus{}, "User": directoryUserView{}} {
		line := regexp.MustCompile(`(?m)^    ` + schema + `: .*$`).FindString(string(raw))
		if line == "" {
			t.Fatalf("schema %s not found", schema)
		}
		for _, name := range jsonFields(value) {
			if !strings.Contains(line, `"`+name+`": {`) {
				t.Errorf("%s returns %q, which the contract does not declare", schema, name)
			}
		}
	}
}

func jsonFields(value any) []string {
	var out []string
	for _, field := range reflect.VisibleFields(reflect.TypeOf(value)) {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		out = append(out, name)
	}
	return out
}
