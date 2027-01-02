package access

import (
	"context"
	"encoding/hex"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/sso/ssotest"
)

func (i *installation) provider(idp *ssotest.Provider, enabled bool) map[string]any {
	settings := map[string]any{"display_name": "Example", "issuer_url": idp.URL, "client_id": ssotest.ClientID, "ca_certificate": idp.CA(),
		"enabled": enabled, "group_claim": "groups", "uninvited_access": "deny", "default_role": "viewer"}
	if !enabled {
		settings["client_secret"] = idp.Accepts
	}
	return settings
}

// enableSSO configures, tests and enables the provider as the administrator.
func (i *installation) enableSSO(admin *browser) *ssotest.Provider {
	i.t.Helper()
	idp := ssotest.New(i.t)
	idp.Accepts = hex.EncodeToString(random(16))
	i.private["single sign-on client secret"] = idp.Accepts
	admin.want(200, "PUT", "/api/settings/sso", i.provider(idp, false))
	if a := admin.send("PUT", "/api/settings/sso", i.provider(idp, true)); a.status < 400 {
		i.t.Fatal("single sign-on was enabled before a test sign-in")
	}
	checks := admin.want(200, "POST", "/api/settings/sso/test", nil)
	if checks.body["ok"] != true {
		i.t.Fatalf("the provider check failed: %s", checks.text)
	}
	started := admin.want(200, "POST", "/api/settings/sso/test-sign-in", nil)
	code, state := idp.Approve(i.t, started.body["authorization_url"].(string))
	back := admin.send("GET", "/api/auth/sso/callback?"+url.Values{"code": {code}, "state": {state}}.Encode(), nil)
	if to, _ := url.Parse(back.header.Get("Location")); back.status != http.StatusSeeOther || to.Query().Get("sso_test") != "passed" {
		i.t.Fatalf("test sign-in: %d %s", back.status, back.header.Get("Location"))
	}
	admin.want(200, "PUT", "/api/settings/sso", i.provider(idp, true))
	return idp
}

// approve signs in at the provider and returns the callback address.
func (b *browser) approve(idp *ssotest.Provider, returnTo string) string {
	b.i.t.Helper()
	return b.approveFor(idp, "sign_in", returnTo)
}

func (b *browser) approveFor(idp *ssotest.Provider, purpose, returnTo string) string {
	b.i.t.Helper()
	started := b.want(200, "POST", "/api/auth/sso/start", map[string]string{"purpose": purpose, "return_to": returnTo})
	code, state := idp.Approve(b.i.t, started.body["authorization_url"].(string))
	return "/api/auth/sso/callback?" + url.Values{"code": {code}, "state": {state}}.Encode()
}

// as makes the provider sign in this person, just now, with these groups.
func as(idp *ssotest.Provider, name string, groups ...string) {
	idp.Claims = func(c map[string]any) {
		c["sub"], c["email"], c["email_verified"], c["preferred_username"] = "sub-"+name, name+"@example.com", true, name
		c["groups"], c["auth_time"] = groups, time.Now().Unix()
	}
}

// Journey 5: groups give, change and remove access.
func TestSingleSignOnGroups(t *testing.T) {
	t.Parallel()
	i := install(t)
	i.start()
	_, admin := i.firstAdministrator()
	idp := i.enableSSO(admin)
	enter := func(name string, groups ...string) (*browser, string) {
		t.Helper()
		as(idp, name, groups...)
		b := i.browser()
		a := b.send("GET", b.approve(idp, "/"), nil)
		to, _ := url.Parse(a.header.Get("Location"))
		return b, to.Query().Get("check")
	}
	made := admin.want(201, "POST", "/api/settings/sso/group-mappings", map[string]any{"group": "staff", "role": "viewer"})
	admin.want(201, "POST", "/api/settings/sso/group-mappings", map[string]any{"group": "platform", "role": "operator"})

	if b, check := enter("lee", "Platform"); b.session() != "" || check != "not_linked" {
		t.Errorf("a group in another case: session %t, check %q", b.session() != "", check)
	}
	first, _ := enter("lee", "platform", "staff", "unmapped")
	if u := first.want(200, "GET", "/api/auth/session", nil).body["user"].(map[string]any); u["role"] != "operator" {
		t.Fatalf("highest role: %v", u)
	}
	second, _ := enter("lee", "staff")
	if u := second.want(200, "GET", "/api/auth/session", nil).body["user"].(map[string]any); u["role"] != "viewer" {
		t.Errorf("after leaving a group: %v", u)
	}
	first.refused("a session from before the change", 401, "session_expired", "GET", "/api/resources", nil)

	// Removing the mapping ends access without waiting for a sign-in.
	admin.want(204, "DELETE", "/api/settings/sso/group-mappings/"+made.body["id"].(string), nil)
	second.refused("a removed mapping", 401, "session_expired", "GET", "/api/resources", nil)
	if b, check := enter("lee", "staff"); b.session() != "" || check != "no_access" {
		t.Errorf("no mapped group: session %t, check %q", b.session() != "", check)
	}
}

// Journey 5: an email address never joins accounts, and connecting is explicit.
func TestSingleSignOnLinking(t *testing.T) {
	t.Parallel()
	i := install(t)
	i.start()
	_, admin := i.firstAdministrator()
	idp := i.enableSSO(admin)
	admin.want(201, "POST", "/api/settings/sso/group-mappings", map[string]any{"group": "staff", "role": "admin"})
	vera := i.person("vera", "viewer", false)
	as(idp, "vera", "staff")
	stranger := i.browser()
	if a := stranger.send("GET", stranger.approve(idp, "/"), nil); stranger.session() != "" || !strings.Contains(a.header.Get("Location"), "check=email_in_use") {
		t.Fatalf("the same email address: %s", a.header.Get("Location"))
	}
	stranger.refused("connecting while signed out", 401, "not_signed_in", "POST", "/api/auth/sso/start", map[string]string{"purpose": "link"})

	b := i.join(vera)
	if a := b.send("GET", b.approveFor(idp, "link", "/"), nil); !strings.Contains(a.header.Get("Location"), "sso_link=connected") {
		t.Fatalf("connecting: %s", a.header.Get("Location"))
	}
	linked := i.browser()
	linked.send("GET", linked.approve(idp, "/"), nil)
	if u := linked.want(200, "GET", "/api/auth/session", nil).body["user"].(map[string]any); u["id"] != vera.id || u["role"] != "viewer" {
		t.Errorf("a connected account keeps the role Consize gave it: %v", u)
	}
	b.want(204, "DELETE", "/api/account/sso-link", nil)
	linked.refused("disconnected", 401, "session_expired", "GET", "/api/resources", nil)
	b.want(200, "GET", "/api/resources", nil)
}

// Journeys 5 and 8: with local sign-in off, only the provider and the recovery
// command let anyone in.
func TestLocalSignInOff(t *testing.T) {
	t.Parallel()
	i := install(t)
	i.start()
	ada, admin := i.firstAdministrator()
	idp := i.enableSSO(admin)
	off := map[string]any{"local_sign_in_enabled": false}
	if a := admin.send("PUT", "/api/settings/sign-in", off); a.status < 400 {
		t.Fatal("local sign-in was turned off before an administrator used the provider")
	}
	as(idp, "ada")
	admin.send("GET", admin.approveFor(idp, "link", "/"), nil)
	b := i.browser()
	b.send("GET", b.approve(idp, "/"), nil)
	if b.userID() != ada.id {
		t.Fatal("the administrator did not sign in through the provider")
	}
	admin.want(200, "PUT", "/api/settings/sign-in", off)
	local := func(p *person) int {
		return i.browser().send("POST", "/api/auth/sign-in", fields("identifier", p.name, "password", p.phrase)).status
	}
	vera := i.person("vera", "viewer", false)
	if got := []int{local(ada), local(vera)}; got[0] < 400 || got[1] < 400 {
		t.Errorf("a password worked with local sign-in off: %v", got)
	}
	if _, err := i.recover(ada.name, "-local-sign-in-for", "1h"); err != nil {
		t.Fatal(err)
	}
	if got := []int{local(ada), local(vera)}; got[0] != 200 || got[1] < 400 {
		t.Errorf("recovery lets in only the person it names: %v", got)
	}
}

// Journey 5: configure, test, enable and sign in to a connected account.
func TestSingleSignOn(t *testing.T) {
	t.Parallel()
	i := install(t)
	i.start()
	_, admin := i.firstAdministrator()
	visitor := i.browser()
	visitor.refused("before it is set up", 409, "feature_not_configured", "POST", "/api/auth/sso/start", map[string]string{"purpose": "sign_in"})
	idp := i.enableSSO(admin)

	// The provider knowing someone does not give them access.
	stranger := i.browser()
	if a := stranger.send("GET", stranger.approve(idp, "/"), nil); a.status != http.StatusSeeOther || stranger.session() != "" {
		t.Errorf("a person without an account: %d, session %t", a.status, stranger.session() != "")
	}

	vera := i.person("vera", "viewer", false)
	if _, err := i.identities().LinkExternalIdentity(context.Background(), idp.URL, "person-1", vera.id); err != nil {
		t.Fatal(err)
	}
	b := i.browser()
	callback := b.approve(idp, "/policies")
	// A callback works only in the browser that began, and only once.
	other := i.browser()
	if other.send("GET", callback, nil); other.session() != "" {
		t.Error("another browser finished the sign-in")
	}
	if a := b.send("GET", callback, nil); a.status != http.StatusSeeOther || a.header.Get("Location") != "/policies" {
		t.Fatalf("callback: %d %s", a.status, a.header.Get("Location"))
	}
	if b.userID() != vera.id {
		t.Error("the session is for someone else")
	}
	b.want(200, "GET", "/api/resources", nil)
	b.refused("more than the role allows", 403, "permission_denied", "GET", "/api/settings/sso", nil)
	again := b.copy()
	delete(again.cookies, "consize_session")
	if again.send("GET", callback, nil); again.session() != "" {
		t.Error("the callback was used twice")
	}

	// A disabled account stays out, whatever the provider says.
	if _, err := i.identities().DisableUser(context.Background(), vera.id); err != nil {
		t.Fatal(err)
	}
	b.refused("disabled", 401, "session_expired", "GET", "/api/resources", nil)
	late := i.browser()
	if late.send("GET", late.approve(idp, "/"), nil); late.session() != "" {
		t.Error("a disabled person signed in through the provider")
	}
}

// Journey 6: when the provider is down nobody gets in through it, and the
// password still works.
func TestSingleSignOnProviderDown(t *testing.T) {
	t.Parallel()
	i := install(t)
	i.start()
	ada, admin := i.firstAdministrator()
	idp := i.enableSSO(admin)
	if _, err := i.identities().LinkExternalIdentity(context.Background(), idp.URL, "person-1", ada.id); err != nil {
		t.Fatal(err)
	}
	b := i.browser()
	callback := b.approve(idp, "/")
	idp.Close()
	if a := b.send("GET", callback, nil); a.status != http.StatusSeeOther || b.session() != "" {
		t.Errorf("finishing without the provider: %d, session %t", a.status, b.session() != "")
	}
	i.restart() // nothing remembered about the provider
	b.refused("starting without the provider", 503, "sso_provider_unavailable", "POST", "/api/auth/sso/start", map[string]string{"purpose": "sign_in"})
	if b.session() != "" {
		t.Error("a session was made without the provider")
	}
	b.signIn(ada)
	b.want(200, "GET", "/api/resources", nil)
}

// A sign-in returns only to a page of this installation.
func TestUnsafeReturnAddresses(t *testing.T) {
	t.Parallel()
	i := install(t)
	i.start()
	_, admin := i.firstAdministrator()
	i.enableSSO(admin)
	for _, address := range []string{"https://evil.example", "//evil.example", `/\evil.example`, `\\evil.example`, "javascript:alert(1)", "evil.example", "/\t/evil.example", "/ok\r\nSet-Cookie: x=y", "https:evil.example", " /x"} {
		i.browser().refused("return to "+address, 400, "invalid_request", "POST", "/api/auth/sso/start", map[string]string{"purpose": "sign_in", "return_to": address})
	}
}
