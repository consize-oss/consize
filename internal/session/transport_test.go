package session

import (
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/consize-oss/consize/internal/auth"
)

func transport(t *testing.T, public string, proxies ...string) *Transport {
	t.Helper()
	tr, err := NewTransport(auth.Config{PublicURL: public, TrustedProxies: proxies})
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func request(peer, host string, headers ...string) *http.Request {
	r := httptest.NewRequest("GET", "/api/auth/session", nil)
	r.RemoteAddr, r.Host = peer+":5000", host
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Add(headers[i], headers[i+1])
	}
	return r
}

func TestDescribeConnection(t *testing.T) {
	proxied := []string{"X-Forwarded-Proto", "https", "X-Forwarded-Host", "consize.example.com", "X-Forwarded-For", "203.0.113.9"}
	local := []string{"X-Forwarded-Proto", "http", "X-Forwarded-Host", "127.0.0.1:3030"}
	for name, c := range map[string]struct {
		r                *http.Request
		secure, loopback bool
		client           string
	}{
		"direct loopback":               {request("127.0.0.1", "127.0.0.1:8080"), false, true, "127.0.0.1"},
		"direct network":                {request("203.0.113.9", "consize.example.com"), false, false, "203.0.113.9"},
		"network claims loopback host":  {request("203.0.113.9", "127.0.0.1:8080"), false, false, "203.0.113.9"},
		"trusted proxy":                 {request("10.0.0.5", "consize-api", proxied...), true, false, "203.0.113.9"},
		"port-forward to the UI":        {request("10.0.0.5", "consize-api", local...), false, true, "10.0.0.5"},
		"untrusted peer claims https":   {request("203.0.113.9", "consize-api", "X-Forwarded-Proto", "https"), false, false, "203.0.113.9"},
		"untrusted peer claims local":   {request("203.0.113.9", "consize-api", local...), false, false, "203.0.113.9"},
		"untrusted peer claims address": {request("203.0.113.9", "consize-api", "X-Forwarded-For", "127.0.0.1"), false, false, "203.0.113.9"},
		"one hop was plain HTTP":        {request("10.0.0.5", "consize-api", "X-Forwarded-Proto", "https, http"), false, false, "10.0.0.5"},
		"forged first address":          {request("10.0.0.5", "consize-api", "X-Forwarded-For", "1.2.3.4, 203.0.113.9, 10.0.0.6"), false, false, "203.0.113.9"},
		"two hosts":                     {request("10.0.0.5", "consize-api", "X-Forwarded-Host", "127.0.0.1, evil.example"), false, false, "10.0.0.5"},
	} {
		got := transport(t, "", "127.0.0.0/8", "10.0.0.0/24").Describe(c.r)
		if got.Secure != c.secure || got.Loopback != c.loopback || got.Client.String() != c.client {
			t.Errorf("%s: %+v", name, got)
		}
	}
	direct := request("203.0.113.9", "consize.example.com")
	direct.TLS = &tls.ConnectionState{}
	if !transport(t, "").Describe(direct).Secure {
		t.Error("a direct TLS connection is secure")
	}
	// The default trusts a UI on the same machine and nothing else.
	if !transport(t, "").Describe(request("127.0.0.1", "127.0.0.1:8080", "X-Forwarded-Proto", "https")).Secure {
		t.Error("loopback is trusted by default")
	}
	if transport(t, "").Describe(request("10.0.0.5", "x", "X-Forwarded-Proto", "https")).Secure {
		t.Error("a private address was trusted by default")
	}
}

func TestSameOrigin(t *testing.T) {
	tr := transport(t, "https://Consize.example.com:443/", "10.0.0.5")
	public := tr.Describe(request("10.0.0.5", "consize-api", "X-Forwarded-Proto", "https", "X-Forwarded-Host", "consize.example.com"))
	local := tr.Describe(request("10.0.0.5", "consize-api", "X-Forwarded-Proto", "http", "X-Forwarded-Host", "127.0.0.1:3030"))
	for _, c := range []struct {
		connection Connection
		origin     string
		want       bool
	}{
		{public, "https://consize.example.com", true},
		{public, "http://consize.example.com", false},
		{public, "https://evil.example", false},
		{public, "https://consize.example.com.evil.example", false},
		{public, "null", false},
		{public, "", false},
		{local, "http://127.0.0.1:3030", true},
		{local, "http://127.0.0.1:9999", false},
		{local, "http://localhost:3030", false},
		// DNS rebinding: the page and the host agree, but the host is not local.
		{tr.Describe(request("127.0.0.1", "evil.example")), "http://evil.example", false},
	} {
		if got := tr.SameOrigin(c.connection, c.origin); got != c.want {
			t.Errorf("%+v from %q: %t", c.connection, c.origin, got)
		}
	}
}

func TestCookieAttributes(t *testing.T) {
	for name, c := range map[string]struct {
		connection Connection
		session    string
		secure     bool
	}{
		"https":    {Connection{Secure: true}, "__Host-consize_session", true},
		"loopback": {Connection{Loopback: true}, "consize_session", false},
	} {
		w := httptest.NewRecorder()
		if err := SetCookies(w, c.connection, "token"); err != nil {
			t.Fatal(err)
		}
		cookies := w.Result().Cookies()
		if len(cookies) != 2 || cookies[0].Name != c.session || cookies[1].Name != "consize_csrf" {
			t.Fatalf("%s: %v", name, cookies)
		}
		for _, item := range cookies {
			if item.Path != "/" || item.Domain != "" || item.SameSite != http.SameSiteLaxMode || item.Secure != c.secure {
				t.Errorf("%s: %s", name, item)
			}
		}
		if !cookies[0].HttpOnly || cookies[1].HttpOnly || cookies[1].Value == "token" {
			t.Errorf("%s: scripts must read the CSRF cookie and never the session", name)
		}
		r := httptest.NewRequest("GET", "/", nil)
		r.AddCookie(cookies[0])
		if token, err := Token(r, c.connection); err != nil || token != "token" {
			t.Errorf("%s: read back %q %v", name, token, err)
		}
		if _, err := Token(r, Connection{}); !errors.Is(err, ErrInsecureTransport) {
			t.Errorf("%s: a cookie over public HTTP: %v", name, err)
		}
		cleared := httptest.NewRecorder()
		ClearCookies(cleared, c.connection)
		for _, item := range cleared.Result().Cookies() {
			if item.MaxAge >= 0 || item.Value != "" {
				t.Errorf("%s: not cleared: %s", name, item)
			}
		}
	}
	w := httptest.NewRecorder()
	if err := SetCookies(w, Connection{}, "token"); !errors.Is(err, ErrInsecureTransport) || len(w.Result().Cookies()) != 0 {
		t.Fatalf("public HTTP got a session: %v", err)
	}
	// On HTTPS a cookie without the prefix could come from another subdomain.
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(&http.Cookie{Name: CookieName, Value: "planted"})
	if token, err := Token(r, Connection{Secure: true}); token != "" || err != nil {
		t.Fatalf("accepted %q %v", token, err)
	}
}

func TestTransportConfiguration(t *testing.T) {
	for _, value := range []string{"consize.example.com", "http://consize.example.com", "https://a.example/path", "https://a.example?x=1", "https://user@a.example", "ftp://a.example", "https://"} {
		if _, err := NewTransport(auth.Config{PublicURL: value}); err == nil || !strings.Contains(err.Error(), "public_url") {
			t.Errorf("public_url %q: %v", value, err)
		}
	}
	for _, value := range []string{"proxy", "0.0.0.0/0", "::/0", "10.0.0.0/99"} {
		if _, err := NewTransport(auth.Config{TrustedProxies: []string{value}}); err == nil {
			t.Errorf("trusted proxy %q was accepted", value)
		}
	}
}
