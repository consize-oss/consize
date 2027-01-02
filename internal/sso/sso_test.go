package sso

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/sso/ssotest"
)

const redirect = "https://consize.example.com/api/auth/sso/callback"

func TestBlockedAddresses(t *testing.T) {
	for _, value := range []string{
		"169.254.169.254", "169.254.170.2", "100.100.100.200", "168.63.129.16", "192.0.0.192", "0.0.0.0", "0.1.2.3", "255.255.255.255", "224.0.0.1",
		"fe80::1", "fe80::1%eth0", "fd00:ec2::254", "fd20:ce::254", "::", "ff02::1",
		"::ffff:169.254.169.254", "64:ff9b::a9fe:a9fe", "2002:a9fe:a9fe::1", "::a9fe:a9fe", "127.0.0.1", "::1", "::ffff:127.0.0.1",
	} {
		if !blocked(netip.MustParseAddr(value), false) {
			t.Errorf("%s was allowed", value)
		}
	}
	for _, value := range []string{"10.0.0.5", "172.16.1.1", "192.168.1.10", "fd12:3456::1", "93.184.216.34", "2606:2800:220:1::1"} {
		if blocked(netip.MustParseAddr(value), false) {
			t.Errorf("%s was refused", value)
		}
	}
	// Allowing loopback must not open anything else.
	if blocked(netip.MustParseAddr("127.0.0.1"), true) || !blocked(netip.MustParseAddr("169.254.169.254"), true) {
		t.Error("the loopback setting changed the wrong addresses")
	}
}

func TestIssuerAddress(t *testing.T) {
	for _, value := range []string{"http://idp.example.com", "https://user@idp.example.com", "https://idp.example.com?a=1", "https://idp.example.com#x", "ftp://idp.example.com", "idp.example.com", "", "http://localhost:8080"} {
		if ValidateIssuer(value, false) == nil {
			t.Errorf("%q was accepted", value)
		}
	}
	if err := ValidateIssuer("http://localhost:8080/realms/a", true); err != nil {
		t.Error(err)
	}
	if ValidateIssuer("http://10.0.0.1", true) == nil {
		t.Error("http was accepted away from loopback")
	}
}

func client(t *testing.T, issuer, ca string) *Provider {
	t.Helper()
	p, err := New(Settings{Issuer: issuer, ClientID: ssotest.ClientID, Credential: ssotest.ClientPassphrase, CACertificate: ca, AllowLoopback: true})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func failed(t *testing.T, p *Provider, check, say string) {
	t.Helper()
	ok, results := p.Test(context.Background())
	if ok {
		t.Fatalf("the test passed, want %s to fail", check)
	}
	after := false
	for _, r := range results {
		switch {
		case r.Name == check:
			after = true
			if r.Status != "failed" || !strings.Contains(r.Message, say) {
				t.Fatalf("%s = %+v, want a message with %q", check, r, say)
			}
		case after && r.Status != "skipped", !after && r.Status != "passed":
			t.Fatalf("results = %+v", results)
		}
	}
	if !after {
		t.Fatalf("no %s result: %+v", check, results)
	}
}

func TestConnectionTestNamesTheFailedCheck(t *testing.T) {
	fake := ssotest.New(t)
	if ok, results := client(t, fake.URL, fake.CA()).Test(context.Background()); !ok || len(results) != 6 {
		t.Fatalf("a working provider failed: %+v", results)
	}
	failed(t, client(t, fake.URL, ""), CheckTLS, "certificate")
	failed(t, client(t, "https://no-such-host.invalid", ""), CheckDNS, "did not resolve")
	failed(t, client(t, "https://169.254.169.254", ""), CheckDNS, "blocked")
	failed(t, client(t, fake.URL+"/elsewhere", fake.CA()), CheckDiscovery, "status 404")

	for name, tc := range map[string]struct {
		change     func(map[string]any)
		check, say string
	}{
		"wrong issuer":     {func(m map[string]any) { m["issuer"] = "https://evil.example.com" }, CheckIssuer, "different issuer"},
		"no PKCE":          {func(m map[string]any) { delete(m, "code_challenge_methods_supported") }, CheckFeatures, "PKCE"},
		"plain PKCE":       {func(m map[string]any) { m["code_challenge_methods_supported"] = []string{"plain"} }, CheckFeatures, "PKCE"},
		"no code flow":     {func(m map[string]any) { m["response_types_supported"] = []string{"id_token"} }, CheckFeatures, "code flow"},
		"unsigned tokens":  {func(m map[string]any) { m["id_token_signing_alg_values_supported"] = []string{"none", "HS256"} }, CheckFeatures, "public-key"},
		"http endpoint":    {func(m map[string]any) { m["token_endpoint"] = "http://idp.example.com/token" }, CheckFeatures, "token endpoint"},
		"no key address":   {func(m map[string]any) { delete(m, "jwks_uri") }, CheckFeatures, "key endpoint"},
		"metadata keys":    {func(m map[string]any) { m["jwks_uri"] = "https://169.254.169.254/keys" }, CheckKeys, "blocked"},
		"missing keys":     {func(m map[string]any) { m["jwks_uri"] = fake.URL + "/none" }, CheckKeys, "status 404"},
		"oversized answer": {func(m map[string]any) { m["padding"] = strings.Repeat("a", maxResponse) }, CheckDiscovery, "larger than"},
	} {
		t.Run(name, func(t *testing.T) {
			fake.Metadata = tc.change
			failed(t, client(t, fake.URL, fake.CA()), tc.check, tc.say)
		})
	}
}

// A redirect, and a name that resolves to loopback, are checked where the
// connection is made.
func TestRedirectsAndResolvedNamesAreChecked(t *testing.T) {
	var target string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, http.StatusFound)
	}))
	defer server.Close()
	for _, tc := range []struct{ target, check, say string }{
		{"https://169.254.169.254/latest/meta-data/", CheckDNS, "blocked"},
		{"http://169.254.169.254/latest/meta-data/", CheckDiscovery, "redirected"},
		{"file:///etc/passwd", CheckDiscovery, "redirected"},
		{server.URL + "/again", CheckDiscovery, "redirected"},
	} {
		target = tc.target
		failed(t, client(t, server.URL, ""), tc.check, tc.say)
	}
	strict, err := httpClient("", false)
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := strings.Cut(strings.TrimPrefix(server.URL, "http://"), ":")
	if _, err := strict.Get("https://localhost:" + port); !errors.Is(err, errBlockedAddress) {
		t.Fatalf("a name resolving to loopback: %v", err)
	}
}

func TestSlowProviderTimesOut(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer server.Close()
	defer close(release)
	p := client(t, server.URL, "")
	p.client.Timeout = 50 * time.Millisecond
	failed(t, p, CheckDiscovery, "in time")
}

func signInAt(t *testing.T, p *Provider, fake *ssotest.Provider, nonce, expected string) (Identity, error) {
	t.Helper()
	verifier := strings.Repeat("v", 43)
	address, err := p.AuthorizationURL(context.Background(), redirect, "state", nonce, verifier)
	if err != nil {
		t.Fatal(err)
	}
	code, _ := fake.Approve(t, address)
	return p.Exchange(context.Background(), redirect, code, expected, verifier)
}

func TestSignInVerifiesTheToken(t *testing.T) {
	fake := ssotest.New(t)
	p := client(t, fake.URL, fake.CA())
	identity, err := signInAt(t, p, fake, "n1", "n1")
	if err != nil || identity.Issuer != fake.URL || identity.Subject != "person-1" {
		t.Fatalf("%+v %v", identity, err)
	}
	// Keys are fetched again when a token names a new one.
	fake.Rotate(t)
	if _, err := signInAt(t, p, fake, "n2", "n2"); err != nil {
		t.Fatalf("after key rotation: %v", err)
	}
	if _, err := signInAt(t, p, fake, "n3", "another"); err == nil {
		t.Fatal("a wrong nonce was accepted")
	}
	for name, change := range map[string]func(map[string]any){
		"audience":         func(c map[string]any) { c["aud"] = "other" },
		"issuer":           func(c map[string]any) { c["iss"] = "https://evil.example.com" },
		"expired":          func(c map[string]any) { c["exp"] = time.Now().Add(-time.Hour).Unix() },
		"extra audience":   func(c map[string]any) { c["aud"] = []string{ssotest.ClientID, "other"} },
		"authorized party": func(c map[string]any) { c["azp"] = "other" },
		"no subject":       func(c map[string]any) { c["sub"] = "" },
	} {
		fake.Claims = change
		var failure *Failure
		if _, err := signInAt(t, p, fake, "n", "n"); !errors.As(err, &failure) || failure.Check != CheckIdentity {
			t.Errorf("%s: %v", name, err)
		}
	}
	fake.Claims = nil
	p.settings.Credential = "wrong-passphrase-value"
	var failure *Failure
	if _, err := signInAt(t, p, fake, "n", "n"); !errors.As(err, &failure) || failure.Check != CheckClient || strings.Contains(err.Error(), "provider detail") {
		t.Fatalf("wrong client secret: %v", err)
	}
}

// The address a provider vouches for is read as claimed, and only a true value
// counts. Nothing else identifies the person.
func TestSignInReadsTheVerifiedAddressStrictly(t *testing.T) {
	fake := ssotest.New(t)
	p := client(t, fake.URL, fake.CA())
	for name, c := range map[string]struct {
		claims   func(map[string]any)
		verified bool
	}{
		"true":              {func(c map[string]any) { c["email"] = "kim@example.com"; c["email_verified"] = true }, true},
		"the word true":     {func(c map[string]any) { c["email"] = "kim@example.com"; c["email_verified"] = "true" }, true},
		"false":             {func(c map[string]any) { c["email"] = "kim@example.com"; c["email_verified"] = false }, false},
		"the word false":    {func(c map[string]any) { c["email"] = "kim@example.com"; c["email_verified"] = "false" }, false},
		"another word":      {func(c map[string]any) { c["email"] = "kim@example.com"; c["email_verified"] = "yes" }, false},
		"a number":          {func(c map[string]any) { c["email"] = "kim@example.com"; c["email_verified"] = 1 }, false},
		"a list":            {func(c map[string]any) { c["email"] = "kim@example.com"; c["email_verified"] = []bool{true} }, false},
		"null":              {func(c map[string]any) { c["email"] = "kim@example.com"; c["email_verified"] = nil }, false},
		"not said":          {func(c map[string]any) { c["email"] = "kim@example.com" }, false},
		"no address at all": {func(c map[string]any) { c["email_verified"] = true }, true},
	} {
		fake.Claims = c.claims
		identity, err := signInAt(t, p, fake, "n", "n")
		if err != nil || identity.EmailVerified != c.verified || identity.Subject != "person-1" {
			t.Errorf("%s: %+v %v", name, identity, err)
		}
		if name == "true" && identity.Email != "kim@example.com" {
			t.Errorf("the address: %+v", identity)
		}
	}
}

func TestNoConnectionIsNotReportedAsPassedTLS(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	address := server.URL
	server.Close()
	failed(t, client(t, address, ""), CheckTLS, "no connection")
}

// A key the provider has withdrawn stops being trusted once metadata expires.
func TestWithdrawnKeysExpire(t *testing.T) {
	fake := ssotest.New(t)
	p := client(t, fake.URL, fake.CA())
	if _, err := signInAt(t, p, fake, "n", "n"); err != nil {
		t.Fatal(err)
	}
	_, before, err := p.current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return time.Now().Add(metadataTTL + time.Second) }
	_, after, err := p.current(context.Background())
	if err != nil || before == after {
		t.Fatalf("the key set was kept: %v", err)
	}
}
