package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/session/sessiontest"
	"github.com/consize-oss/consize/internal/sso/ssotest"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
)

// ssoFake keeps provider settings in memory. The rules about who could still
// sign in are tested against PostgreSQL.
type ssoFake struct {
	store.SSOAccessStore // whatever is not implemented below panics
	people               linkedStore
	mu                   sync.Mutex
	provider             *store.SSOProvider
	attempts             map[string]store.SSOTestAttempt
	signIns              map[string]store.SSOSignInAttempt
}

func (f *ssoFake) GetSSOProvider(context.Context) (store.SSOProvider, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.provider == nil {
		return store.SSOProvider{}, store.ErrNotFound
	}
	return *f.provider, nil
}

func (f *ssoFake) UpdateSSOProvider(_ context.Context, change func(*store.SSOProvider) (store.SSOProvider, error)) (store.SSOProvider, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var current *store.SSOProvider
	if f.provider != nil {
		copied := *f.provider
		current = &copied
	}
	next, err := change(current)
	if err != nil {
		return store.SSOProvider{}, err
	}
	next.UpdatedAt = time.Now()
	if next.Enabled && (current == nil || !current.Enabled) {
		next.EnabledAt = &next.UpdatedAt
	}
	f.provider = &next
	return next, nil
}

func (f *ssoFake) CreateSSOTestAttempt(_ context.Context, a store.SSOTestAttempt) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts[string(a.StateHash)] = a
	return nil
}

func (f *ssoFake) TakeSSOTestAttempt(_ context.Context, hash []byte, sessionID string) (store.SSOTestAttempt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.attempts[string(hash)]
	if !ok || a.SessionID != sessionID || time.Now().After(a.ExpiresAt) {
		return store.SSOTestAttempt{}, store.ErrNotFound
	}
	delete(f.attempts, string(hash))
	return a, nil
}

func (f *ssoFake) CreateSSOSignInAttempt(_ context.Context, a store.SSOSignInAttempt) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.signIns[string(a.StateHash)] = a
	return nil
}

func (f *ssoFake) TakeSSOSignInAttempt(_ context.Context, hash, binding []byte) (store.SSOSignInAttempt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.signIns[string(hash)]
	if !ok || !bytes.Equal(a.BindingHash, binding) || time.Now().After(a.ExpiresAt) {
		return store.SSOSignInAttempt{}, store.ErrNotFound
	}
	delete(f.signIns, string(hash))
	return a, nil
}

// AdmitSSO lets in the linked people of the fake. Everything else about access
// is tested against PostgreSQL.
func (f *ssoFake) AdmitSSO(ctx context.Context, i store.SSOIdentity, _ int64) (store.SSOAdmission, error) {
	link, err := f.people.FindExternalIdentity(ctx, i.Issuer, i.Subject)
	if err != nil {
		return store.SSOAdmission{Refused: store.RefusedNotLinked}, nil
	}
	user, err := f.people.GetUser(ctx, link.UserID)
	if err == nil && user.Status != store.UserActive {
		return store.SSOAdmission{User: user, Refused: store.RefusedAccount}, nil
	}
	return store.SSOAdmission{User: user}, err
}

func (f *ssoFake) CountSSOOnlyUsers(context.Context) (int, error) { return 2, nil }

type ssoHarness struct {
	t     *testing.T
	s     *Server
	users *sessiontest.Store
	data  *ssoFake
	idp   *ssotest.Provider
	admin string
}

func newSSOHarness(t *testing.T) *ssoHarness {
	t.Helper()
	s, users := withSessions(t)
	data := &ssoFake{attempts: map[string]store.SSOTestAttempt{}, signIns: map[string]store.SSOSignInAttempt{}}
	key := store.SecretKey{ID: "k1", Key: []byte(strings.Repeat("k", 32))}
	ring, err := store.NewKeyring(key)
	if err != nil {
		t.Fatal(err)
	}
	s.sso.store, s.sso.keys, s.sso.publicOrigin, s.sso.allowLoopback = data, ring, siteOrigin, true
	s.sso.environment = map[string]string{}
	return &ssoHarness{t: t, s: s, users: users, data: data, idp: ssotest.New(t), admin: signIn(t, s, "admin", true)}
}

func (h *ssoHarness) send(method, path, token, body string) *httptest.ResponseRecorder {
	r := browser(method, path, token)
	if body != "" {
		r.Body, r.ContentLength = nopBody(body), int64(len(body))
		r.Header.Set("Content-Type", "application/json")
	}
	return do(h.s, r)
}

func (h *ssoHarness) settings() map[string]any {
	pass := ssotest.ClientPassphrase
	return map[string]any{"display_name": "Example SSO", "issuer_url": h.idp.URL, "client_id": ssotest.ClientID,
		"client_secret": pass, "ca_certificate": h.idp.CA(), "enabled": false, "uninvited_access": "deny", "default_role": "viewer"}
}

func (h *ssoHarness) put(settings map[string]any) (int, map[string]any) {
	h.t.Helper()
	raw, _ := json.Marshal(settings)
	return decoded(h.t, h.send("PUT", "/api/settings/sso", h.admin, string(raw)))
}

func decoded(t *testing.T, w *httptest.ResponseRecorder) (int, map[string]any) {
	t.Helper()
	out := map[string]any{}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	return w.Code, out
}

// signInTest runs the whole test sign-in and returns where the callback went.
func (h *ssoHarness) signInTest() url.Values {
	h.t.Helper()
	status, body := decoded(h.t, h.send("POST", "/api/settings/sso/test-sign-in", h.admin, ""))
	if status != http.StatusOK {
		h.t.Fatalf("test sign-in: %d %v", status, body)
	}
	code, state := h.idp.Approve(h.t, body["authorization_url"].(string))
	return h.callback(h.admin, url.Values{"code": {code}, "state": {state}})
}

// signInTestWith is a test sign-in at a provider whose client secret changed.
func (h *ssoHarness) signInTestWith(value string) url.Values {
	h.idp.Accepts = value
	return h.signInTest()
}

func (h *ssoHarness) callback(token string, query url.Values) url.Values {
	h.t.Helper()
	w := h.send("GET", "/api/auth/sso/callback?"+query.Encode(), token, "")
	if w.Code != http.StatusSeeOther || len(w.Result().Cookies()) != 0 {
		h.t.Fatalf("callback: %d %s %v", w.Code, w.Body, w.Result().Cookies())
	}
	target, err := url.Parse(w.Header().Get("Location"))
	if err != nil || target.Host != "" || target.Path != "/" {
		h.t.Fatalf("redirect = %q", w.Header().Get("Location"))
	}
	return target.Query()
}

func (h *ssoHarness) offered() bool {
	h.t.Helper()
	_, body := decoded(h.t, h.send("GET", "/api/auth/status", "", ""))
	return body["sso"].(map[string]any)["enabled"] == true
}

func TestSSOIsEnabledOnlyAfterATestSignIn(t *testing.T) {
	h := newSSOHarness(t)
	if _, body := decoded(t, h.send("GET", "/api/settings/sso", h.admin, "")); body["state"] != "not_configured" || body["callback_url"] != siteOrigin+"/api/auth/sso/callback" {
		t.Fatalf("%v", body)
	}
	enabled := h.settings()
	enabled["enabled"] = true
	if status, body := h.put(enabled); status != http.StatusConflict || body["code"] != "sso_not_verified" {
		t.Fatalf("enabling untested settings: %d %v", status, body)
	}
	status, body := h.put(h.settings())
	if status != http.StatusOK || body["state"] != "draft" || body["enabled"] != false || body["client_credential_stored"] != true || h.offered() {
		t.Fatalf("saved: %d %v", status, body)
	}
	if status, body := decoded(t, h.send("POST", "/api/settings/sso/test", h.admin, "")); status != http.StatusOK || body["ok"] != true {
		t.Fatalf("connection test: %d %v", status, body)
	}
	// The connection test alone does not prove the client.
	delete(enabled, "client_secret")
	if status, body := h.put(enabled); status != http.StatusConflict {
		t.Fatalf("enabled after a connection test only: %d %v", status, body)
	}
	before := len(h.users.Users)
	if got := h.signInTest(); got.Get("sso_test") != "passed" {
		t.Fatalf("test sign-in: %v", got)
	}
	if len(h.users.Users) != before || do(h.s, browser("GET", "/api/auth/session", h.admin)).Code != http.StatusOK {
		t.Fatal("the test changed people or the session")
	}
	if _, body := decoded(t, h.send("GET", "/api/settings/sso", h.admin, "")); body["state"] != "tested" || body["tested_at"] == nil || h.offered() {
		t.Fatalf("after the test: %v", body)
	}
	if status, body := h.put(enabled); status != http.StatusOK || body["state"] != "enabled" || !h.offered() {
		t.Fatalf("enable: %d %v", status, body)
	}
	disabled := h.settings()
	delete(disabled, "client_secret")
	if status, body := h.put(disabled); status != http.StatusOK || body["state"] != "disabled" || body["sso_only_users"] != float64(2) || h.offered() {
		t.Fatalf("disable: %d %v", status, body)
	}
}

func TestSSOChangesReturnToDraft(t *testing.T) {
	for name, change := range map[string]func(*ssoHarness, map[string]any){
		"issuer": func(h *ssoHarness, m map[string]any) {
			m["issuer_url"] = h.idp.URL + "/other"
			m["client_secret"] = "x-passphrase"
		},
		"client id":     func(_ *ssoHarness, m map[string]any) { m["client_id"] = "another" },
		"client secret": func(_ *ssoHarness, m map[string]any) { m["client_secret"] = "another-passphrase" },
		"scopes":        func(_ *ssoHarness, m map[string]any) { m["scopes"] = []string{"groups"} },
		"certificate":   func(_ *ssoHarness, m map[string]any) { m["ca_certificate"] = "" },
		"public address": func(h *ssoHarness, _ map[string]any) {
			h.s.sso.publicOrigin = "https://moved.example.com"
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSSOHarness(t)
			h.put(h.settings())
			h.signInTest()
			settings := h.settings()
			settings["enabled"] = true
			if status, body := h.put(settings); status != http.StatusOK || !h.offered() {
				t.Fatalf("enable: %d %v", status, body)
			}
			settings["enabled"] = false
			change(h, settings)
			status, body := h.put(settings)
			if status != http.StatusOK || body["state"] != "draft" || h.offered() {
				t.Fatalf("after the change: %d %v", status, body)
			}
			settings["enabled"] = true
			if status, _ := h.put(settings); status != http.StatusConflict {
				t.Fatalf("enabled again without a test: %d", status)
			}
		})
	}
	// Names and roles do not affect the connection.
	h := newSSOHarness(t)
	h.put(h.settings())
	h.signInTest()
	settings := h.settings()
	settings["display_name"], settings["default_role"] = "Renamed", "operator"
	if _, body := h.put(settings); body["state"] != "tested" {
		t.Fatalf("%v", body)
	}
}

func TestSSOSecretIsNeverReturnedOrAudited(t *testing.T) {
	h := newSSOHarness(t)
	h.put(h.settings())
	h.signInTest()
	var seen []string
	seen = append(seen, h.send("GET", "/api/settings/sso", h.admin, "").Body.String())
	seen = append(seen, h.send("POST", "/api/settings/sso/test", h.admin, "").Body.String())
	page, err := h.s.st.(audit.Store).QueryAuditEvents(context.Background(), audit.Query{Family: string(audit.FamilyConfiguration), Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	types := []string{}
	for _, e := range page.Events {
		types = append(types, e.Type)
		raw, _ := json.Marshal(e)
		seen = append(seen, string(raw))
	}
	// Saved settings and a passed test sign-in are recorded by the store.
	for _, want := range []string{"sso.tested"} {
		if !slices.Contains(types, want) {
			t.Errorf("no %s event in %v", want, types)
		}
	}
	for _, text := range seen {
		if strings.Contains(text, ssotest.ClientPassphrase) {
			t.Fatalf("the secret appears in %s", text)
		}
	}
	if strings.Contains(string(h.data.provider.SealedCredential), ssotest.ClientPassphrase) {
		t.Fatal("the secret is stored in the clear")
	}
	// A kept secret is never sent to another issuer.
	settings := h.settings()
	delete(settings, "client_secret")
	settings["issuer_url"] = "https://other.example.com"
	if status, body := h.put(settings); status != http.StatusUnprocessableEntity || body["code"] != "validation_failed" {
		t.Fatalf("%d %v", status, body)
	}
}

func TestSSOSettingsAreValidated(t *testing.T) {
	h := newSSOHarness(t)
	t.Setenv("CONSIZE_SSO_TEST_VALUE", ssotest.ClientPassphrase)
	for field, value := range map[string]any{
		"issuer_url": "http://idp.example.com", "display_name": " ", "client_id": "", "default_role": "admin",
		"uninvited_access": "allow", "ca_certificate": "not a certificate", "scopes": []string{"two words"}, "client_env_variable": "DATABASE_URL",
	} {
		settings := h.settings()
		settings[field] = value
		if field == "client_env_variable" {
			delete(settings, "client_secret")
		}
		if status, body := h.put(settings); status != http.StatusUnprocessableEntity {
			t.Errorf("%s = %v: %d %v", field, value, status, body)
		}
	}
	settings := h.settings()
	delete(settings, "client_secret")
	settings["client_env_variable"] = "CONSIZE_SSO_TEST_VALUE"
	// Declared for no issuer, then for another one.
	for _, declared := range []string{"", "https://other.example.com"} {
		h.s.sso.environment["CONSIZE_SSO_TEST_VALUE"] = declared
		if status, _ := h.put(settings); status != http.StatusUnprocessableEntity {
			t.Errorf("a variable declared for %q was accepted: %d", declared, status)
		}
	}
	h.s.sso.environment["CONSIZE_SSO_TEST_VALUE"] = h.idp.URL
	if status, body := h.put(settings); status != http.StatusOK || body["client_credential_stored"] != true {
		t.Fatalf("environment reference: %d %v", status, body)
	}
	if got := h.signInTest(); got.Get("sso_test") != "passed" {
		t.Fatalf("%v", got)
	}
	// A new value in the variable has not been tested.
	settings["enabled"] = true
	if status, _ := h.put(settings); status != http.StatusOK || !h.offered() {
		t.Fatalf("enable: %d", status)
	}
	t.Setenv("CONSIZE_SSO_TEST_VALUE", "a-rotated-passphrase")
	if _, body := decoded(t, h.send("GET", "/api/settings/sso", h.admin, "")); body["state"] != "draft" || h.offered() {
		t.Fatalf("after the value changed: %v", body)
	}
	// Testing the new value does not turn single sign-on back on; saving does.
	if got := h.signInTestWith("a-rotated-passphrase"); got.Get("sso_test") != "passed" {
		t.Fatalf("%v", got)
	}
	if _, body := decoded(t, h.send("GET", "/api/settings/sso", h.admin, "")); body["enabled"] != false || body["state"] != "disabled" || h.offered() {
		t.Fatalf("a test turned it on: %v", body)
	}
	if status, _ := h.put(settings); status != http.StatusOK || !h.offered() {
		t.Fatalf("enable again: %d", status)
	}
	// Without a key, a secret cannot be stored.
	h.s.sso.keys = nil
	if status, _ := h.put(h.settings()); status != http.StatusUnprocessableEntity {
		t.Fatalf("stored without a key: %d", status)
	}
}

func TestSSOCallbackRefusals(t *testing.T) {
	h := newSSOHarness(t)
	h.put(h.settings())
	start := func() (string, string) {
		_, body := decoded(t, h.send("POST", "/api/settings/sso/test-sign-in", h.admin, ""))
		return h.idp.Approve(t, body["authorization_url"].(string))
	}
	expect := func(got url.Values, code, check string) {
		t.Helper()
		if got.Get("error") != code || got.Get("check") != check {
			t.Errorf("got %v, want %s %s", got, code, check)
		}
	}
	if w := h.send("GET", "/api/auth/sso/callback", h.admin, ""); w.Code != http.StatusBadRequest {
		t.Errorf("no state: %d", w.Code)
	}
	code, state := start()
	query := url.Values{"code": {code}, "state": {state}}
	expect(h.callback("", query), "sso_failed", "session")
	// Another administrator's session cannot use the attempt.
	expect(h.callback(signIn(t, h.s, "admin", true), query), "sso_failed", "state")
	expect(h.callback(signIn(t, h.s, "operator", false), query), "sso_failed", "session")
	if got := h.callback(h.admin, query); got.Get("sso_test") != "passed" {
		t.Errorf("the owner: %v", got)
	}
	expect(h.callback(h.admin, query), "sso_failed", "state")

	_, state = start()
	expect(h.callback(h.admin, url.Values{"state": {state}, "error": {"access_denied"}}), "sso_cancelled", "provider")

	code, state = start()
	changed := h.settings()
	changed["client_id"] = "another"
	h.put(changed)
	expect(h.callback(h.admin, url.Values{"code": {code}, "state": {state}}), "sso_failed", "settings_changed")

	wrong := h.settings()
	wrong["client_secret"] = "not-the-right-one"
	h.put(wrong)
	expect(h.signInTest(), "sso_failed", "client_credential")
	page, err := h.s.st.(audit.Store).QueryAuditEvents(context.Background(), audit.Query{Family: string(audit.FamilyConfiguration), Limit: 20})
	if err != nil || !slices.ContainsFunc(page.Events, func(e audit.Event) bool {
		return e.Type == audit.EventSSOTestFailed && e.Details["error_code"] == "client_credential" && e.Actor.ID == "admin"
	}) {
		t.Errorf("the failed test was not recorded: %+v %v", page.Events, err)
	}
	if h.data.provider.TestedRevision != 0 {
		t.Error("a failed test marked the settings tested")
	}
}

func TestSSOSettingsNeedARecentAdministratorSession(t *testing.T) {
	h := newSSOHarness(t)
	h.put(h.settings())
	h.users.Advance(session.RecentAuth + time.Minute)
	for _, request := range [][2]string{{"PUT", "/api/settings/sso"}, {"POST", "/api/settings/sso/test"}, {"POST", "/api/settings/sso/test-sign-in"}} {
		refused(t, request[1], do(h.s, browser(request[0], request[1], h.admin)), http.StatusForbidden, "recent_authentication_required")
	}
	if w := h.send("GET", "/api/settings/sso", h.admin, ""); w.Code != http.StatusOK {
		t.Errorf("reading: %d %s", w.Code, w.Body)
	}
	// A token is not a person, whatever its role.
	refused(t, "token", do(h.s, browser("GET", "/api/settings/sso", "", "Authorization", "Bearer "+bearer("admin"))), http.StatusUnauthorized, "not_signed_in")
	// A request without the CSRF header is refused.
	fresh := signIn(t, h.s, "admin", true)
	refused(t, "no CSRF", do(h.s, browser("PUT", "/api/settings/sso", fresh, session.CSRFHeader, "")), http.StatusForbidden, "csrf_failed")
}

func nopBody(s string) io.ReadCloser { return io.NopCloser(strings.NewReader(s)) }

func TestSSOATestDoesNotReEnableAfterTheAddressMoves(t *testing.T) {
	h := newSSOHarness(t)
	h.put(h.settings())
	h.signInTest()
	settings := h.settings()
	settings["enabled"] = true
	h.put(settings)
	h.s.sso.publicOrigin = "https://moved.example.com"
	if got := h.signInTest(); got.Get("sso_test") != "passed" {
		t.Fatalf("%v", got)
	}
	if _, body := decoded(t, h.send("GET", "/api/settings/sso", h.admin, "")); body["enabled"] != false || body["state"] != "disabled" || h.offered() {
		t.Fatalf("a test turned it on: %v", body)
	}
	if status, body := h.put(settings); status != http.StatusOK || !h.offered() {
		t.Fatalf("enable again: %d %v", status, body)
	}
}

func TestSSOSecretMovesToTheNewKey(t *testing.T) {
	h := newSSOHarness(t)
	h.put(h.settings())
	h.signInTest()
	first, second := store.SecretKey{ID: "k1", Key: []byte(strings.Repeat("k", 32))}, store.SecretKey{ID: "k2", Key: []byte(strings.Repeat("n", 32))}
	var err error
	if h.s.sso.keys, err = store.NewKeyring(second, first); err != nil {
		t.Fatal(err)
	}
	if _, body := h.put(h.settings()); body["state"] != "tested" || h.data.provider.CredentialKeyID != "k2" {
		t.Fatalf("sealed by %s: %v", h.data.provider.CredentialKeyID, body)
	}
	if h.s.sso.keys, err = store.NewKeyring(second); err != nil {
		t.Fatal(err)
	}
	if got := h.signInTest(); got.Get("sso_test") != "passed" {
		t.Fatalf("without the old key: %v", got)
	}
}

func TestSSOClientCredentialsMustBeTheirOwnVariables(t *testing.T) {
	t.Setenv("CONSIZE_SSO_SHARED", bearer("admin"))
	cfg := bootstrap.Config{Auth: auth.Config{Enabled: true, Tokens: []auth.TokenConfig{{Subject: "a", Role: auth.RoleAdmin, TokenEnv: "CONSIZE_SSO_SHARED"}},
		ClientCredentials: []auth.ClientCredential{{Env: "CONSIZE_SSO_SHARED", Issuer: "https://idp.example.com"}}}}
	if _, err := NewServer(store.NewMemory(), plugin.NewManager(), policy.NewEngine(), cfg); err == nil || !strings.Contains(err.Error(), "client_credentials") {
		t.Fatalf("a token variable was accepted: %v", err)
	}
}
