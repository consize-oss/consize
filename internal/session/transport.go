package session

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/consize-oss/consize/internal/auth"
)

const (
	// CookieName is used on loopback HTTP. On HTTPS the cookie carries the
	// __Host- prefix, so another subdomain cannot set or replace it.
	CookieName       = "consize_session"
	SecureCookieName = "__Host-" + CookieName
	// CSRFCookieName is readable by the page, which copies it to CSRFHeader.
	CSRFCookieName = "consize_csrf"
	CSRFHeader     = "X-Consize-CSRF"
)

// ErrInsecureTransport means the browser is not on HTTPS or loopback, where a
// session cookie could be read on the network.
var ErrInsecureTransport = errors.New("use HTTPS or a local port-forward to continue")

// Transport works out how the browser reached Consize. Forwarded headers count
// only when they come from a trusted proxy.
type Transport struct {
	public  string
	trusted []netip.Prefix
}

// NewTransport checks the public address and the trusted proxies. With no list
// configured, only loopback is trusted, which covers a UI on the same machine.
func NewTransport(cfg auth.Config) (*Transport, error) {
	t := &Transport{}
	if cfg.PublicURL != "" {
		origin, err := publicOrigin(cfg.PublicURL)
		if err != nil {
			return nil, err
		}
		t.public = origin
	}
	proxies := cfg.TrustedProxies
	if proxies == nil {
		proxies = []string{"127.0.0.0/8", "::1/128"}
	}
	for _, value := range proxies {
		prefix, err := netip.ParsePrefix(value)
		if err != nil {
			address, addressErr := netip.ParseAddr(value)
			if addressErr != nil {
				return nil, fmt.Errorf("auth.trusted_proxies: %q is not an IP address or CIDR range", value)
			}
			prefix = netip.PrefixFrom(address, address.BitLen())
		}
		if prefix.Bits() == 0 {
			return nil, fmt.Errorf("auth.trusted_proxies: %q trusts every address", value)
		}
		t.trusted = append(t.trusted, prefix.Masked())
	}
	return t, nil
}

func publicOrigin(value string) (string, error) {
	u, err := url.Parse(value)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("auth.public_url must be an address such as https://consize.example.com, without a path")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !loopbackHost(u.Host)) {
		return "", errors.New("auth.public_url must use https, except on a loopback address")
	}
	// Browsers leave the default port out of Origin.
	host := strings.ToLower(u.Host)
	if u.Scheme == "https" {
		host = strings.TrimSuffix(host, ":443")
	} else {
		host = strings.TrimSuffix(host, ":80")
	}
	return u.Scheme + "://" + host, nil
}

// PublicOrigin is the configured public address, or empty.
func (t *Transport) PublicOrigin() string { return t.public }

// Connection is how one request reached Consize.
type Connection struct {
	// Secure means the browser used HTTPS.
	Secure bool
	// Loopback means the browser used plain HTTP to its own machine.
	Loopback bool
	// Host is the host the browser asked for.
	Host string
	// Client is the nearest address that is not a trusted proxy.
	Client netip.Addr
}

// Describe reads the connection, and forwarded headers if the peer is trusted.
func (t *Transport) Describe(r *http.Request) Connection {
	peer := remoteAddress(r.RemoteAddr)
	c := Connection{Secure: r.TLS != nil, Host: r.Host, Client: peer}
	local := peer.IsLoopback()
	if t.trusts(peer) {
		if proto := forwarded(r, "X-Forwarded-Proto"); len(proto) > 0 {
			c.Secure = true
			for _, value := range proto {
				c.Secure = c.Secure && strings.EqualFold(value, "https")
			}
		}
		if host := forwarded(r, "X-Forwarded-Host"); len(host) > 0 {
			// More than one host is ambiguous, so it matches nothing.
			c.Host, local = strings.Join(host, ","), true
		}
		// Each proxy appends the address it saw, so the last entry that is not
		// one of ours is the only one worth believing.
		chain := forwarded(r, "X-Forwarded-For")
		for i := len(chain) - 1; i >= 0 && t.trusts(c.Client); i-- {
			address := remoteAddress(chain[i])
			if !address.IsValid() {
				break
			}
			c.Client = address
		}
	}
	c.Loopback = !c.Secure && local && loopbackHost(c.Host)
	return c
}

// SameOrigin reports whether an Origin header names the page Consize itself
// served: the configured public address, or the loopback address in use.
func (t *Transport) SameOrigin(c Connection, origin string) bool {
	if origin == "" {
		return false
	}
	return t.public != "" && origin == t.public || c.Loopback && origin == "http://"+strings.ToLower(c.Host)
}

func (t *Transport) trusts(address netip.Addr) bool {
	for _, prefix := range t.trusted {
		if prefix.Contains(address) {
			return true
		}
	}
	return false
}

func forwarded(r *http.Request, name string) []string {
	var out []string
	for _, line := range r.Header.Values(name) {
		for _, value := range strings.Split(line, ",") {
			out = append(out, strings.TrimSpace(value))
		}
	}
	return out
}

func remoteAddress(value string) netip.Addr {
	if host, _, err := net.SplitHostPort(value); err == nil {
		value = host
	}
	address, err := netip.ParseAddr(strings.Trim(value, "[]"))
	if err != nil {
		return netip.Addr{}
	}
	return address.Unmap().WithZone("")
}

func loopbackHost(host string) bool {
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	return strings.EqualFold(host, "localhost") || remoteAddress(host).IsLoopback()
}

// SetCookies hands the browser a session. It refuses a connection on which the
// token could be read.
func SetCookies(w http.ResponseWriter, c Connection, token string) error {
	if !c.Secure && !c.Loopback {
		return ErrInsecureTransport
	}
	http.SetCookie(w, cookie(c, sessionCookieName(c), token, true))
	http.SetCookie(w, cookie(c, CSRFCookieName, CSRFToken(token), false))
	return nil
}

// ClearCookies removes the session from the browser.
func ClearCookies(w http.ResponseWriter, c Connection) {
	for _, item := range []*http.Cookie{cookie(c, sessionCookieName(c), "", true), cookie(c, CSRFCookieName, "", false)} {
		item.MaxAge = -1
		http.SetCookie(w, item)
	}
}

// Token returns the session token a request carries, or "" if it has none. A
// cookie sent over a connection that could be read is refused, not ignored.
func Token(r *http.Request, c Connection) (string, error) {
	if !c.Secure && !c.Loopback {
		for _, name := range []string{CookieName, SecureCookieName} {
			if _, err := r.Cookie(name); err == nil {
				return "", ErrInsecureTransport
			}
		}
		return "", nil
	}
	item, err := r.Cookie(sessionCookieName(c))
	if err != nil {
		return "", nil
	}
	return item.Value, nil
}

func sessionCookieName(c Connection) string {
	if c.Secure {
		return SecureCookieName
	}
	return CookieName
}

// cookie has no expiry: the server decides when a session ends.
func cookie(c Connection, name, value string, httpOnly bool) *http.Cookie {
	return &http.Cookie{Name: name, Value: value, Path: "/", HttpOnly: httpOnly, Secure: c.Secure, SameSite: http.SameSiteLaxMode}
}
