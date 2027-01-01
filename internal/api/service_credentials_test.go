package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/session/sessiontest"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
)

func withServiceCredentials(t *testing.T) (*Server, *sessiontest.Store, string) {
	t.Helper()
	s, st := withSessions(t)
	s.credentials = st
	s.now = st.Clock
	return s, st, signIn(t, s, "admin", true)
}

func send(s *Server, method, path, cookie, body string, headers ...string) *httptest.ResponseRecorder {
	r := browser(method, path, cookie, headers...)
	r.Body = http.NoBody
	if body != "" {
		copied := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Body, r.ContentLength = copied.Body, copied.ContentLength
		r.Header.Set("Content-Type", "application/json")
	}
	return do(s, r)
}

func viaBearer(s *Server, method, path, value string) *httptest.ResponseRecorder {
	return send(s, method, path, "", "", "Authorization", "Bearer "+value)
}

func issue(t *testing.T, s *Server, st *sessiontest.Store, admin string, permissions ...auth.Permission) issuedCredential {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"name": "ci", "purpose": "pipeline", "permissions": permissions, "expires_at": st.Now.Add(48 * time.Hour)})
	w := send(s, "POST", "/api/service-credentials", admin, string(body))
	var out issuedCredential
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	return out
}

func TestServiceCredentialValueIsShownOnce(t *testing.T) {
	s, st, admin := withServiceCredentials(t)
	created := issue(t, s, st, admin, auth.PermissionRead)
	if !strings.HasPrefix(created.Value, auth.ServiceCredentialPrefix) || len(created.Value) != len(auth.ServiceCredentialPrefix)+43 {
		t.Fatalf("value shape: %d characters", len(created.Value))
	}
	w := send(s, "GET", "/api/service-credentials", admin, "")
	if w.Code != 200 || strings.Contains(w.Body.String(), created.Value) || strings.Contains(w.Body.String(), auth.ServiceCredentialPrefix) {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	if created.Credential.CreatedBy != "admin" || created.Credential.Status != "expiring" {
		t.Fatalf("%+v", created.Credential)
	}
}

// A credential can do exactly what it was granted, on every route and method.
func TestServiceCredentialPermissionMatrix(t *testing.T) {
	s, st, admin := withServiceCredentials(t)
	for _, granted := range auth.Permissions() {
		if !auth.Grantable(granted) {
			continue
		}
		value := issue(t, s, st, admin, granted).Value
		for _, rt := range s.routes() {
			if rt.public || rt.session != nil {
				continue
			}
			for verb, permission := range rt.needs {
				reached := false
				w := httptest.NewRecorder()
				guarded(s, rt, &reached)(w, browser(verb, strings.ReplaceAll(rt.pattern, "{id}", "1"), "", "Authorization", "Bearer "+value))
				if want := permission == granted && !rt.person; reached != want {
					t.Errorf("granted %s, %s %s: reached=%t (%d)", granted, verb, rt.pattern, reached, w.Code)
				}
			}
		}
	}
}

func TestServiceCredentialRefusals(t *testing.T) {
	s, st, admin := withServiceCredentials(t)
	expires := st.Now.Add(time.Hour).Format(time.RFC3339)
	for name, tc := range map[string]struct {
		body, code string
		status     int
	}{
		"manage access":  {`{"name":"x","permissions":["access.manage"],"expires_at":"` + expires + `"}`, "permission_not_grantable", 409},
		"approve":        {`{"name":"x","permissions":["read","changes.approve"],"expires_at":"` + expires + `"}`, "permission_not_grantable", 409},
		"nothing chosen": {`{"name":"x","permissions":[],"expires_at":"` + expires + `"}`, "validation_failed", 422},
		"unknown":        {`{"name":"x","permissions":["everything"],"expires_at":"` + expires + `"}`, "validation_failed", 422},
		"no expiry":      {`{"name":"x","permissions":["read"]}`, "validation_failed", 422},
		"too far":        {`{"name":"x","permissions":["read"],"expires_at":"` + st.Now.Add(366*24*time.Hour).Format(time.RFC3339) + `"}`, "validation_failed", 422},
		"expires now":    {`{"name":"x","permissions":["read"],"expires_at":"` + st.Now.Format(time.RFC3339) + `"}`, "validation_failed", 422},
		"control name":   {`{"name":"x\u202e","permissions":["read"],"expires_at":"` + expires + `"}`, "validation_failed", 422},
		"chosen owner":   {`{"name":"x","created_by":"viewer","permissions":["read"],"expires_at":"` + expires + `"}`, "invalid_request", 400},
	} {
		refused(t, name, send(s, "POST", "/api/service-credentials", admin, tc.body), tc.status, tc.code)
	}
	refused(t, "operator", send(s, "GET", "/api/service-credentials", signIn(t, s, "operator", false), ""), 403, "permission_denied")
	refused(t, "static admin token", viaBearer(s, "GET", "/api/service-credentials", bearer("admin")), 403, "permission_denied")
	refused(t, "no CSRF", send(s, "POST", "/api/service-credentials", admin, `{}`, session.CSRFHeader, ""), 403, "csrf_failed")

	st.Now = st.Now.Add(20 * time.Minute)
	refused(t, "stale sign-in", send(s, "POST", "/api/service-credentials/1/revoke", admin, ""), 403, "recent_authentication_required")
}

func TestServiceCredentialIsOnlyABearerCredential(t *testing.T) {
	s, st, admin := withServiceCredentials(t)
	value := issue(t, s, st, admin, auth.PermissionRead).Value

	if w := viaBearer(s, "GET", "/api/resources", value); w.Code != 200 {
		t.Fatalf("bearer: %d %s", w.Code, w.Body)
	}
	refused(t, "query string", send(s, "GET", "/api/resources?access_token="+value, "", ""), 401, "not_signed_in")
	refused(t, "cookie", send(s, "GET", "/api/resources", value, ""), 401, "not_signed_in")
	s.hasher = testHasher(t, 64)
	w := do(s, signInRequest("admin", value))
	refused(t, "sign-in form", w, 401, "invalid_credentials")
	if len(w.Result().Cookies()) != 0 {
		t.Fatal("a session cookie was set")
	}
	for _, path := range []string{"/api/auth/reauthenticate", "/api/account/password", "/api/auth/sign-out"} {
		if w := viaBearer(s, "POST", path, value); w.Code != 401 || len(w.Result().Cookies()) != 0 {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	// It is described as a token, under its own name, with no role.
	w = viaBearer(s, "GET", "/api/auth/session", value)
	var view sessionView
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil || view.Kind != auth.KindToken || view.User.DisplayName != "ci" || view.User.Role != "" || !slices.Equal(view.Permissions, []auth.Permission{auth.PermissionRead}) {
		t.Fatalf("session: %d %s", w.Code, w.Body)
	}
}

func TestServiceCredentialRotationExpiryAndRevocation(t *testing.T) {
	s, st, admin := withServiceCredentials(t)
	first := issue(t, s, st, admin, auth.PermissionRead)
	works := func(what, value string, want bool) {
		t.Helper()
		if w := viaBearer(s, "GET", "/api/resources", value); (w.Code == 200) != want {
			t.Errorf("%s: %d %s", what, w.Code, w.Body)
		}
	}
	rotate := func(body string) issuedCredential {
		t.Helper()
		w := send(s, "POST", "/api/service-credentials/"+first.Credential.ID+"/rotate", admin, body)
		var out issuedCredential
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusCreated {
			t.Fatalf("rotate: %d %s", w.Code, w.Body)
		}
		return out
	}
	second := rotate("")
	works("new value", second.Value, true)
	works("old value in the overlap", first.Value, true)
	st.Now = st.Now.Add(store.DefaultRotationOverlap)
	works("old value after the overlap", first.Value, false)

	admin = signIn(t, s, "admin", true)
	third := rotate(`{"overlap_seconds":0}`)
	works("no overlap", second.Value, false)
	refused(t, "long overlap", send(s, "POST", "/api/service-credentials/"+first.Credential.ID+"/rotate", admin, `{"overlap_seconds":86401}`), 422, "validation_failed")

	st.Now = third.Credential.ExpiresAt.Add(-time.Second)
	works("just before expiry", third.Value, true)
	st.Now = third.Credential.ExpiresAt
	works("at expiry", third.Value, false)

	admin = signIn(t, s, "admin", true)
	refused(t, "rotate expired without a new expiry", send(s, "POST", "/api/service-credentials/"+first.Credential.ID+"/rotate", admin, ""), 422, "validation_failed")
	fourth := rotate(`{"expires_at":"` + st.Now.Add(time.Hour).Format(time.RFC3339) + `"}`)
	works("renewed", fourth.Value, true)
	works("expired value gets no overlap", third.Value, false)

	fifth := rotate("")
	for range 2 {
		if w := send(s, "POST", "/api/service-credentials/"+first.Credential.ID+"/revoke", admin, ""); w.Code != 204 {
			t.Fatalf("revoke: %d %s", w.Code, w.Body)
		}
	}
	works("revoked", fifth.Value, false)
	works("revoked, previous value", fourth.Value, false)
	refused(t, "rotate revoked", send(s, "POST", "/api/service-credentials/"+first.Credential.ID+"/rotate", admin, ""), 404, "not_found")
}

// The repository's secret scanner must catch a real value.
func TestSecretScannerRuleMatchesIssuedValues(t *testing.T) {
	config, err := os.ReadFile("../../.gitleaks.toml")
	if err != nil {
		t.Fatal(err)
	}
	_, rule, found := strings.Cut(string(config), `id = "consize-service-credential"`)
	match := regexp.MustCompile(`regex = '''(.+)'''`).FindStringSubmatch(rule)
	if !found || match == nil {
		t.Fatal("no scanner rule for service credentials")
	}
	value, _, err := newCredentialValue()
	if err != nil {
		t.Fatal(err)
	}
	if got := regexp.MustCompile(match[1]).FindString("key: " + value + "\n"); got != value {
		t.Fatalf("the rule matched %d of %d characters", len(got), len(value))
	}
}

// Configured tokens can be removed once accounts exist, but not before.
func TestAuthenticationWithoutStaticTokensNeedsAccounts(t *testing.T) {
	_, err := NewServer(store.NewMemory(), plugin.NewManager(), policy.NewEngine(), bootstrap.Config{Auth: auth.Config{Enabled: true}})
	if err == nil || !strings.Contains(err.Error(), "no tokens are configured") {
		t.Fatalf("a server nobody can use started: %v", err)
	}
}

// A configured token is still used, with a warning that it is going away.
func TestStaticTokensAreWarnedAbout(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	t.Setenv("CON98_STATIC", bearer("static"))
	cfg := bootstrap.Config{Auth: auth.Config{Enabled: true, Tokens: []auth.TokenConfig{{Subject: "static", Role: auth.RoleViewer, TokenEnv: "CON98_STATIC"}}}}
	if _, err := NewServer(store.NewMemory(), plugin.NewManager(), policy.NewEngine(), cfg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "deprecated") || strings.Contains(logs.String(), bearer("static")) {
		t.Fatalf("logs: %s", logs.String())
	}
}

// Accepting a recommendation is what lets a change run.
func TestServiceCredentialCannotAcceptARecommendation(t *testing.T) {
	s, st, admin := withServiceCredentials(t)
	value := issue(t, s, st, admin, auth.PermissionReviewRecommendations, auth.PermissionRequestChanges).Value
	refused(t, "accept", viaBearer(s, "POST", "/api/recommendations/1/accept", value), 403, "permission_denied")
}

func TestStaticAndManagedCredentialsWorkTogether(t *testing.T) {
	s, st, admin := withServiceCredentials(t)
	value := issue(t, s, st, admin, auth.PermissionRead).Value
	for name, presented := range map[string]string{"static": bearer("viewer"), "managed": value} {
		if w := viaBearer(s, "GET", "/api/resources", presented); w.Code != 200 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	refused(t, "unknown managed", viaBearer(s, "GET", "/api/resources", auth.ServiceCredentialPrefix+strings.Repeat("A", 43)), 401, "not_signed_in")
}
