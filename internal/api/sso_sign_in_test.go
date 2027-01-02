package api

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"testing"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/session/sessiontest"
	"github.com/consize-oss/consize/internal/store"
)

// linkedStore adds provider links to the session fake.
type linkedStore struct {
	*sessiontest.Store
	links map[string]string // issuer and subject to user ID
}

func (s linkedStore) FindExternalIdentity(_ context.Context, issuer, subject string) (store.ExternalIdentity, error) {
	userID, ok := s.links[issuer+" "+subject]
	if !ok {
		return store.ExternalIdentity{}, store.ErrIdentityNotFound
	}
	return store.ExternalIdentity{Issuer: issuer, Subject: subject, UserID: userID}, nil
}

// enabledSSO is a harness with a tested, enabled provider.
func enabledSSO(t *testing.T) (*ssoHarness, linkedStore) {
	t.Helper()
	h := newSSOHarness(t)
	linked := linkedStore{h.users, map[string]string{}}
	h.s.identities, h.data.people = linked, linked
	h.put(h.settings())
	if got := h.signInTest(); got.Get("sso_test") != "passed" {
		t.Fatal(got)
	}
	on := h.settings()
	on["enabled"] = true
	delete(on, "client_secret")
	if status, body := h.put(on); status != http.StatusOK {
		t.Fatal(status, body)
	}
	return h, linked
}

// startSignIn begins a sign-in and returns the callback query and the cookie.
func (h *ssoHarness) startSignIn(body string, cookies ...*http.Cookie) (url.Values, *http.Cookie) {
	h.t.Helper()
	r := browser("POST", "/api/auth/sso/start", "", "Origin", siteOrigin)
	r.Body, r.ContentLength = nopBody(body), int64(len(body))
	r.Header.Set("Content-Type", "application/json")
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := do(h.s, r)
	status, out := decoded(h.t, w)
	if status != http.StatusOK {
		h.t.Fatalf("start: %d %v", status, out)
	}
	set := w.Result().Cookies()
	if len(set) != 1 || set[0].Name != ssoBindingSecureCookie || !set[0].HttpOnly || !set[0].Secure || set[0].SameSite != http.SameSiteLaxMode || set[0].MaxAge <= 0 {
		h.t.Fatalf("binding cookie: %v", set)
	}
	code, state := h.idp.Approve(h.t, out["authorization_url"].(string))
	return url.Values{"code": {code}, "state": {state}}, set[0]
}

// finish calls back and returns the redirect and whether a session was given.
func (h *ssoHarness) finish(query url.Values, cookie *http.Cookie) (string, string) {
	h.t.Helper()
	r := browser("GET", "/api/auth/sso/callback?"+query.Encode(), "")
	if cookie != nil {
		r.AddCookie(cookie)
	}
	w := do(h.s, r)
	if w.Code != http.StatusSeeOther || w.Header().Get("Referrer-Policy") != "no-referrer" || w.Header().Get("Cache-Control") != "no-store" {
		h.t.Fatalf("callback: %d %s %v", w.Code, w.Body, w.Header())
	}
	token := ""
	for _, c := range w.Result().Cookies() {
		if c.Name == session.SecureCookieName {
			token = c.Value
		}
	}
	return w.Header().Get("Location"), token
}

func TestSSOSignInGivesOnlyAConsizeSessionToALinkedAccount(t *testing.T) {
	h, linked := enabledSSO(t)
	const signInAsRoot = `{"purpose":"sign_in","return_to":"/policies"}`

	// The same email address at the provider does not make an account.
	query, cookie := h.startSignIn(signInAsRoot)
	if to, token := h.finish(query, cookie); to != "/sign-in?check=not_linked&error=sso_failed" || token != "" {
		t.Fatal("an unlinked person", to, token)
	}
	page, err := h.s.st.(audit.Store).QueryAuditEvents(context.Background(), audit.Query{Family: string(audit.FamilySecurity), Limit: 200})
	if err != nil || !slices.ContainsFunc(page.Events, func(e audit.Event) bool { return e.Type == audit.EventSSOSignInDenied }) {
		t.Fatal("the refusal is not on record", err)
	}
	linked.links[h.idp.URL+" person-1"] = "viewer"
	query, cookie = h.startSignIn(signInAsRoot)
	// A second tab keeps the cookie, and both attempts stay usable.
	second, again := h.startSignIn(`{"purpose":"sign_in"}`, cookie)
	if again.Value != cookie.Value {
		t.Fatal("a second tab replaced the binding")
	}
	// Another browser cannot finish it, and does not use it up.
	if _, token := h.finish(query, &http.Cookie{Name: ssoBindingSecureCookie, Value: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}); token != "" {
		t.Fatal("another browser signed in")
	}
	if _, token := h.finish(query, nil); token != "" {
		t.Fatal("no cookie signed in")
	}
	to, token := h.finish(query, cookie)
	if to != "/policies" || token == "" {
		t.Fatal(to, token)
	}
	current, err := h.s.sessions.Resolve(context.Background(), token)
	if err != nil || current.User.ID != "viewer" || current.Session.AuthMethod != store.AuthOIDC || current.State != session.Active {
		t.Fatalf("%+v %v", current, err)
	}
	if _, replay := h.finish(query, cookie); replay != "" {
		t.Fatal("the callback was replayed")
	}
	if to, token := h.finish(second, cookie); to != "/" || token == "" {
		t.Fatal("the other tab", to, token)
	}
}

func TestSSOSignInRefusals(t *testing.T) {
	h, linked := enabledSSO(t)
	linked.links[h.idp.URL+" person-1"] = "viewer"
	const body = `{"purpose":"sign_in"}`
	expect := func(what, want string, query url.Values, cookie *http.Cookie) {
		t.Helper()
		if to, token := h.finish(query, cookie); to != "/sign-in?"+want || token != "" {
			t.Errorf("%s: %s %q", what, to, token)
		}
	}
	query, cookie := h.startSignIn(body)
	expect("cancelled", "check=provider&error=sso_cancelled", url.Values{"state": query["state"], "error": {"access_denied"}}, cookie)

	query, cookie = h.startSignIn(body)
	query.Set("code", "wrong")
	expect("refused code", "check=client_credential&error=sso_failed", query, cookie)

	query, cookie = h.startSignIn(body)
	user := h.users.Users["viewer"]
	user.Status = store.UserDisabled
	h.users.Users["viewer"] = user
	expect("disabled account", "check=account&error=sso_failed", query, cookie)

	query, cookie = h.startSignIn(body)
	off := h.settings()
	delete(off, "client_secret")
	h.put(off)
	expect("turned off during sign-in", "check=settings_changed&error=sso_failed", query, cookie)

	start := func(payload, origin string) (int, string) {
		t.Helper()
		r := browser("POST", "/api/auth/sso/start", "", "Origin", origin)
		r.Body, r.ContentLength = nopBody(payload), int64(len(payload))
		r.Header.Set("Content-Type", "application/json")
		status, out := decoded(t, do(h.s, r))
		code, _ := out["code"].(string)
		return status, code
	}
	if status, code := start(body, siteOrigin); status != http.StatusConflict || code != "feature_not_configured" {
		t.Error("disabled provider", status, code)
	}
	for _, payload := range []string{
		`{"purpose":"reauthenticate"}`,
		`{"purpose":"sign_in","return_to":"https://other.example.com/"}`,
		`{"purpose":"sign_in","return_to":"//other.example.com"}`,
		`{"purpose":"sign_in","return_to":"/\\other.example.com"}`,
		`{"purpose":"sign_in","return_to":"javascript:alert(1)"}`,
	} {
		if status, code := start(payload, siteOrigin); status != http.StatusBadRequest || code != "invalid_request" {
			t.Error(payload, status, code)
		}
	}
	if status, code := start(body, "https://other.example.com"); status != http.StatusForbidden || code != "csrf_failed" {
		t.Error("another origin", status, code)
	}
}
