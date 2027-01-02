package access

import (
	"context"
	"encoding/hex"
	"net/http"
	"net/url"
	"testing"

	"github.com/consize-oss/consize/internal/sso/ssotest"
)

func (i *installation) provider(idp *ssotest.Provider, enabled bool) map[string]any {
	settings := map[string]any{"display_name": "Example", "issuer_url": idp.URL, "client_id": ssotest.ClientID, "ca_certificate": idp.CA(),
		"enabled": enabled, "uninvited_access": "deny", "default_role": "viewer"}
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
	started := b.want(200, "POST", "/api/auth/sso/start", map[string]string{"purpose": "sign_in", "return_to": returnTo})
	code, state := idp.Approve(b.i.t, started.body["authorization_url"].(string))
	return "/api/auth/sso/callback?" + url.Values{"code": {code}, "state": {state}}.Encode()
}

// Journey 5, as far as it is served: configure, test, enable and sign in.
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
