package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/sso/ssotest"
	"github.com/consize-oss/consize/internal/store"
)

// realSSO is the API on PostgreSQL with a tested, enabled provider. Only the
// provider is a fake. An administrator with a password is signed in.
func realSSO(t *testing.T) (*ssoHarness, *store.Postgres, store.User) {
	t.Helper()
	s, st := postgresServer(t)()
	t.Cleanup(func() { st.Close() })
	s.hasher = testHasher(t, 64)
	ring, err := store.NewKeyring(store.SecretKey{ID: "k1", Key: []byte(strings.Repeat("k", 32))})
	if err != nil {
		t.Fatal(err)
	}
	st.SetIdentityKeyring(ring)
	s.sso.keys, s.sso.allowLoopback = ring, true
	h := &ssoHarness{t: t, s: s, idp: ssotest.New(t)}
	root := h.local(st, "root", store.RoleAdmin)
	factor, err := st.AddPasskeyFactor(context.Background(), root.ID, "key", []byte("credential"), []byte("public"), 0)
	if err == nil {
		_, err = st.ConfirmMFAFactor(context.Background(), factor.ID)
	}
	if err != nil {
		t.Fatal(err)
	}
	h.admin = signIn(t, s, root.ID, true)
	h.configure(nil)
	return h, st, root
}

func (h *ssoHarness) local(st *store.Postgres, name, role string) store.User {
	h.t.Helper()
	ctx := context.Background()
	user, err := st.CreateUser(ctx, store.NewUser{Username: name, Email: name + "@example.com", Role: role})
	if err == nil {
		var hash string
		if hash, err = h.s.hasher.Hash(ctx, phraseA); err == nil {
			err = st.SetPasswordHash(ctx, user.ID, hash)
		}
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return user
}

// configure saves, tests and enables the provider.
func (h *ssoHarness) configure(extra map[string]any) {
	h.t.Helper()
	settings := h.settings()
	settings["group_claim"] = "groups"
	for k, v := range extra {
		settings[k] = v
	}
	if status, body := h.put(settings); status != http.StatusOK {
		h.t.Fatal(status, body)
	}
	if got := h.signInTest(); got.Get("sso_test") != "passed" {
		h.t.Fatal(got)
	}
	settings["enabled"] = true
	delete(settings, "client_secret")
	if status, body := h.put(settings); status != http.StatusOK || body["enabled"] != true {
		h.t.Fatal(status, body)
	}
}

// claims makes the provider say this about the next person.
func (h *ssoHarness) claims(name string, groups any) {
	h.idp.Claims = func(c map[string]any) {
		c["sub"], c["email"], c["email_verified"], c["preferred_username"] = "sub-"+name, name+"@example.com", true, name
		if groups != nil {
			c["groups"] = groups
		}
	}
}

func (h *ssoHarness) signInAs(name string, groups any) (string, string) {
	h.t.Helper()
	h.claims(name, groups)
	query, cookie := h.startSignIn(`{"purpose":"sign_in"}`)
	return h.finish(query, cookie)
}

func (h *ssoHarness) request(method, path, token string, body any) (int, map[string]any) {
	h.t.Helper()
	raw := ""
	if body != nil {
		encoded, _ := json.Marshal(body)
		raw = string(encoded)
	}
	w := h.send(method, path, token, raw)
	if w.Body.Len() == 0 {
		return w.Code, nil
	}
	return decoded(h.t, w)
}

func (h *ssoHarness) me(token string) map[string]any {
	h.t.Helper()
	status, body := h.request("GET", "/api/auth/session", token, nil)
	if status != http.StatusOK {
		return nil
	}
	return body["user"].(map[string]any)
}

func TestPostgresAPIGroupsGiveAndTakeAccess(t *testing.T) {
	h, _, _ := realSSO(t)
	if !h.offered() {
		t.Fatal("the sign-in page does not offer single sign-on")
	}
	if to, token := h.signInAs("nina", []string{"ops"}); to != "/sign-in?check=not_linked&error=sso_failed" || token != "" {
		t.Fatal(to, token)
	}
	status, created := h.request("POST", "/api/settings/sso/group-mappings", h.admin, map[string]any{"group": "ops", "role": "operator", "can_approve": true})
	if status != http.StatusCreated || created["member_count"] != float64(0) {
		t.Fatal(status, created)
	}
	to, nina := h.signInAs("nina", []string{"ops"})
	if me := h.me(nina); to != "/" || me["role"] != "operator" || me["can_approve"] != true || me["username"] != "nina" {
		t.Fatal(to, me)
	}
	// Every shape of a claim that cannot be trusted refuses, and says which.
	for check, claims := range map[string]func(map[string]any){
		"groups_invalid": func(c map[string]any) { c["groups"] = map[string]any{"ops": true} },
		"groups_incomplete": func(c map[string]any) {
			c["_claim_names"] = map[string]any{"groups": "src1"}
			c["_claim_sources"] = map[string]any{"src1": map[string]any{"endpoint": "https://graph.example.com/groups"}}
		},
	} {
		h.idp.Claims = func(c map[string]any) { c["sub"] = "sub-nina"; claims(c) }
		query, cookie := h.startSignIn(`{"purpose":"sign_in"}`)
		if to, token := h.finish(query, cookie); to != "/sign-in?check="+check+"&error=sso_failed" || token != "" {
			t.Error(check, to, token)
		}
	}
	if h.me(nina) == nil {
		t.Fatal("an unreliable claim ended a session")
	}
	person := "/api/users/" + h.me(nina)["id"].(string)
	_, account := h.request("GET", person, h.admin, nil)
	if status, body := h.request("PATCH", person, h.admin, map[string]any{"role": "admin", "version": account["version"]}); account["access_managed_by_groups"] != true || status != http.StatusConflict || body["code"] != "access_managed_by_groups" {
		t.Fatal(account, status, body)
	}
	_, list := h.request("GET", "/api/settings/sso/group-mappings", h.admin, nil)
	mapping := list["mappings"].([]any)[0].(map[string]any)
	if mapping["member_count"] != float64(1) || mapping["members"].([]any)[0].(map[string]any)["username"] != "nina" {
		t.Fatal(list)
	}
	path := "/api/settings/sso/group-mappings/" + mapping["id"].(string)
	// She cannot manage mappings, and a bearer token cannot either.
	if status, body := h.request("DELETE", path, nina, nil); status != http.StatusForbidden || body["code"] != "permission_denied" {
		t.Fatal(status, body)
	}
	if status, body := h.request("PUT", path, h.admin, map[string]any{"group": "ops", "role": "viewer"}); status != http.StatusOK || body["role"] != "viewer" {
		t.Fatal(status, body)
	}
	if h.me(nina) != nil {
		t.Fatal("the session kept the old access")
	}
	_, nina = h.signInAs("nina", "ops")
	if h.me(nina)["role"] != "viewer" {
		t.Fatal(h.me(nina))
	}
	if to, token := h.signInAs("nina", nil); to != "/sign-in?check=no_access&error=sso_failed" || token != "" || h.me(nina) != nil {
		t.Fatal("out of the group", to, token)
	}
	if status, _ := h.request("DELETE", path, h.admin, nil); status != http.StatusNoContent {
		t.Fatal(status)
	}
	if status, body := h.request("DELETE", path, h.admin, nil); status != http.StatusNotFound || body["code"] != "not_found" {
		t.Fatal(status, body)
	}
}

func TestPostgresAPIMappingsAreValidated(t *testing.T) {
	h, _, _ := realSSO(t)
	path := "/api/settings/sso/group-mappings"
	h.request("POST", path, h.admin, map[string]any{"group": "ops", "role": "operator"})
	for name, c := range map[string]struct {
		body  map[string]any
		field string
	}{
		"no group":          {map[string]any{"group": "", "role": "viewer"}, "group"},
		"a space around it": {map[string]any{"group": "ops ", "role": "viewer"}, "group"},
		"a control":         {map[string]any{"group": "o\nps", "role": "viewer"}, "group"},
		"too long":          {map[string]any{"group": strings.Repeat("é", 257), "role": "viewer"}, "group"},
		"already mapped":    {map[string]any{"group": "ops", "role": "viewer"}, "group"},
		"no role":           {map[string]any{"group": "g"}, "role"},
		"unknown role":      {map[string]any{"group": "g", "role": "owner"}, "role"},
		"approving viewer":  {map[string]any{"group": "g", "role": "viewer", "can_approve": true}, "can_approve"},
	} {
		status, body := h.request("POST", path, h.admin, c.body)
		if status != http.StatusUnprocessableEntity || body["code"] != "validation_failed" || body["violations"].([]any)[0].(map[string]any)["field"] != c.field {
			t.Errorf("%s: %d %v", name, status, body)
		}
	}
	if status, body := h.request("POST", path, h.admin, map[string]any{"group": "g", "role": "viewer", "extra": 1}); status != http.StatusBadRequest {
		t.Error(status, body)
	}
}

// link runs the whole flow from a signed-in browser.
func (h *ssoHarness) link(token, name string, finishAs string) string {
	h.t.Helper()
	h.claims(name, nil)
	return h.linkWith(token, finishAs)
}

func (h *ssoHarness) linkWith(token, finishAs string) string {
	h.t.Helper()
	w := h.send("POST", "/api/auth/sso/start", token, `{"purpose":"link","return_to":"/account?tab=sign-in"}`)
	status, out := decoded(h.t, w)
	if status != http.StatusOK {
		h.t.Fatal(status, out)
	}
	code, state := h.idp.Approve(h.t, out["authorization_url"].(string))
	r := browser("GET", "/api/auth/sso/callback?"+url.Values{"code": {code}, "state": {state}}.Encode(), finishAs)
	r.AddCookie(w.Result().Cookies()[0])
	answer := do(h.s, r)
	for _, c := range answer.Result().Cookies() {
		if c.Name == session.SecureCookieName {
			h.t.Fatal("connecting an account replaced the session")
		}
	}
	return answer.Header().Get("Location")
}

func TestPostgresAPIConnectAndDisconnectAnAccount(t *testing.T) {
	h, st, _ := realSSO(t)
	sam, eve := h.local(st, "sam", store.RoleViewer), h.local(st, "eve", store.RoleViewer)
	samToken, eveToken := signIn(t, h.s, sam.ID, false), signIn(t, h.s, eve.ID, false)

	// The same address at the provider does not connect anything.
	if to, token := h.signInAs("sam", nil); to != "/sign-in?check=email_in_use&error=sso_failed" || token != "" {
		t.Fatal(to, token)
	}
	failed := func(check string) string { return "/account?check=" + check + "&error=sso_failed&tab=sign-in" }
	if to := h.link(samToken, "sam", eveToken); to != failed("session") {
		t.Fatal("finished in another session", to)
	}
	if to := h.link(samToken, "sam", ""); to != failed("session") {
		t.Fatal("finished signed out", to)
	}
	h.idp.Claims = func(c map[string]any) { c["sub"], c["auth_time"] = "sub-sam", time.Now().Add(-time.Hour).Unix() }
	if to := h.linkWith(samToken, samToken); to != failed("not_fresh") {
		t.Fatal("an old sign-in at the provider", to)
	}
	h.idp.Claims = func(c map[string]any) { c["sub"], c["auth_time"] = "sub-sam", time.Now().Unix() }
	if to := h.linkWith(samToken, samToken); to != "/account?sso_link=connected&tab=sign-in" {
		t.Fatal(to)
	}
	if to := h.link(eveToken, "sam", eveToken); to != failed("already_linked") {
		t.Fatal("someone else's identity", to)
	}
	if to := h.link(samToken, "sam2", samToken); to != failed("already_connected") {
		t.Fatal("a second identity", to)
	}
	_, viaSSO := h.signInAs("sam", nil)
	if me := h.me(viaSSO); me["id"] != sam.ID || me["role"] != "viewer" {
		t.Fatal(me)
	}
	refusals := 0
	for _, e := range securityEvents(t, h.s) {
		if e.Type == audit.EventSSOSignInDenied && e.Details["operation"] == "link" {
			refusals++
		}
	}
	if refusals != 5 {
		t.Errorf("%d failed attempts on record, want 5", refusals)
	}
	if status, body := h.request("DELETE", "/api/account/sso-link", eveToken, nil); status != http.StatusNotFound {
		t.Fatal(status, body)
	}
	if status, _ := h.request("DELETE", "/api/account/sso-link", samToken, nil); status != http.StatusNoContent || h.me(viaSSO) != nil || h.me(samToken) == nil {
		t.Fatal(status, "sessions after disconnecting")
	}
}

func TestPostgresAPIConnectingNeedsARecentSession(t *testing.T) {
	h, st, _ := realSSO(t)
	sam := h.local(st, "sam", store.RoleViewer)
	token := signIn(t, h.s, sam.ID, false)
	const body = `{"purpose":"link"}`
	r := browser("POST", "/api/auth/sso/start", "", "Origin", siteOrigin, "Content-Type", "application/json")
	r.Body, r.ContentLength = nopBody(body), int64(len(body))
	refused(t, "signed out", do(h.s, r), http.StatusUnauthorized, "not_signed_in")
	r = browser("POST", "/api/auth/sso/start", token, session.CSRFHeader, "", "Content-Type", "application/json")
	r.Body, r.ContentLength = nopBody(body), int64(len(body))
	refused(t, "no CSRF value", do(h.s, r), http.StatusForbidden, "csrf_failed")
	limited := signIn(t, h.s, h.local(st, "boss", store.RoleAdmin).ID, false)
	refused(t, "before MFA", h.send("POST", "/api/auth/sso/start", limited, body), http.StatusForbidden, "mfa_enrolment_required")
	h.s.sessions.WithClock(func() time.Time { return time.Now().Add(11 * time.Minute) })
	refused(t, "not recent", h.send("POST", "/api/auth/sso/start", token, body), http.StatusForbidden, "recent_authentication_required")
}

func TestPostgresAPITurningOffLocalSignIn(t *testing.T) {
	h, st, root := realSSO(t)
	h.local(st, "sam", store.RoleViewer)
	path := "/api/settings/sign-in"
	off, on := map[string]any{"local_sign_in_enabled": false}, map[string]any{"local_sign_in_enabled": true}
	if status, body := h.request("PUT", path, h.admin, off); status != http.StatusConflict || body["code"] != "sso_not_verified" {
		t.Fatal(status, body)
	}
	if status, body := h.request("PUT", path, h.admin, map[string]any{}); status != http.StatusUnprocessableEntity {
		t.Fatal(status, body)
	}
	if to := h.link(h.admin, "root", h.admin); !strings.Contains(to, "connected") {
		t.Fatal(to)
	}
	// Connecting is not yet a sign-in.
	if status, body := h.request("PUT", path, h.admin, off); status != http.StatusConflict || body["code"] != "sso_not_verified" {
		t.Fatal(status, body)
	}
	_, viaSSO := h.signInAs("root", nil)
	if h.me(viaSSO)["id"] != root.ID {
		t.Fatal(h.me(viaSSO))
	}
	status, body := h.request("GET", path, h.admin, nil)
	if status != http.StatusOK || body["sso_verified"] != true || body["people_without_sso"] != float64(1) || body["people"].([]any)[0].(map[string]any)["username"] != "sam" {
		t.Fatal(status, body)
	}
	// The provider sends people to the old address, so nobody could finish.
	origin := h.s.sso.publicOrigin
	h.s.sso.publicOrigin = "https://moved.example.com"
	if status, body := h.request("PUT", path, viaSSO, off); status != http.StatusConflict || body["code"] != "sso_not_verified" {
		t.Fatal(status, body)
	}
	h.s.sso.publicOrigin = origin
	if status, body := h.request("PUT", path, viaSSO, off); status != http.StatusOK || body["local_sign_in_enabled"] != false {
		t.Fatal(status, body)
	}
	if w := do(h.s, signInRequest("sam", phraseA)); w.Code == http.StatusOK {
		t.Fatal("a password still works")
	}
	// An outage changes nothing by itself. Nobody gets in until someone turns
	// local sign-in on again, or runs the recovery command.
	h.idp.Close()
	r := browser("POST", "/api/auth/sso/start", "", "Origin", siteOrigin, "Content-Type", "application/json")
	h.s.sso.cached = nil
	const start = `{"purpose":"sign_in"}`
	r.Body, r.ContentLength = nopBody(start), int64(len(start))
	refused(t, "the provider is down", do(h.s, r), http.StatusServiceUnavailable, "sso_provider_unavailable")
	if w := do(h.s, signInRequest("sam", phraseA)); w.Code == http.StatusOK {
		t.Fatal("an outage turned local sign-in on")
	}
	if status, body := h.request("PUT", path, viaSSO, on); status != http.StatusOK || body["local_sign_in_enabled"] != true {
		t.Fatal(status, body)
	}
	if w := do(h.s, signInRequest("sam", phraseA)); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body)
	}
}
