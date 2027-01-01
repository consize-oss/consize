// Package sso talks to the one configured OpenID Connect provider. Every
// address it reaches comes from an administrator or from the provider, so each
// connection is checked where it is made.
package sso

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

const (
	requestTimeout = 10 * time.Second
	maxResponse    = 1 << 20
	maxRedirects   = 3
)

var (
	errBlockedAddress = errors.New("the address is not allowed")
	errRedirect       = errors.New("the redirect is not allowed")
	errTooLarge       = errors.New("the response is too large")
)

// Cloud metadata services outside the link-local ranges.
var metadataAddresses = []netip.Addr{
	netip.MustParseAddr("100.100.100.200"), netip.MustParseAddr("192.0.0.192"), netip.MustParseAddr("168.63.129.16"),
	netip.MustParseAddr("fd00:ec2::254"), netip.MustParseAddr("fd20:ce::254"),
}

// Prefixes whose addresses carry an IPv4 address, at the given byte.
var embeddedIPv4 = []struct {
	prefix netip.Prefix
	at     int
}{
	{netip.MustParsePrefix("64:ff9b::/96"), 12},
	{netip.MustParsePrefix("64:ff9b:1::/48"), 12},
	{netip.MustParsePrefix("::/96"), 12},
	{netip.MustParsePrefix("2002::/16"), 2},
}

// blocked reports whether a connection to address must not be made. Private
// networks are allowed, because providers are often self-hosted.
func blocked(address netip.Addr, allowLoopback bool) bool {
	address = address.Unmap().WithZone("")
	if address.IsLoopback() {
		return !allowLoopback
	}
	if !address.IsValid() || address.IsUnspecified() || address.IsMulticast() || address.IsLinkLocalUnicast() ||
		address.Is4() && (address.As4()[0] == 0 || address.As4() == [4]byte{255, 255, 255, 255}) {
		return true
	}
	for _, metadata := range metadataAddresses {
		if address == metadata {
			return true
		}
	}
	if address.Is6() {
		raw := address.As16()
		for _, e := range embeddedIPv4 {
			if e.prefix.Contains(address) {
				return blocked(netip.AddrFrom4([4]byte(raw[e.at:e.at+4])), allowLoopback)
			}
		}
	}
	return false
}

func loopbackName(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	address, err := netip.ParseAddr(host)
	return err == nil && address.Unmap().IsLoopback()
}

// checkURL accepts an https address, or http on loopback when that is allowed.
func checkURL(u *url.URL, allowLoopback bool) bool {
	if u == nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "http" && allowLoopback && loopbackName(u.Hostname())
}

// limited fails a response longer than maxResponse instead of truncating it.
type limited struct{ next http.RoundTripper }

func (l limited) RoundTrip(r *http.Request) (*http.Response, error) {
	if !checkURL(r.URL, true) {
		return nil, errBlockedAddress
	}
	res, err := l.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	body := res.Body
	res.Body = struct {
		io.Reader
		io.Closer
	}{&capped{r: body, left: maxResponse}, body}
	return res, nil
}

type capped struct {
	r    io.Reader
	left int64
}

func (c *capped) Read(p []byte) (int, error) {
	if c.left < 0 {
		return 0, errTooLarge
	}
	if int64(len(p)) > c.left+1 {
		p = p[:c.left+1]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	if c.left < 0 {
		return n, errTooLarge
	}
	return n, err
}

// httpClient checks the resolved address of every connection, so neither a
// redirect nor a name that resolves differently the second time gets past it.
func httpClient(caCertificate string, allowLoopback bool) (*http.Client, error) {
	var roots *x509.CertPool
	if caCertificate != "" {
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM([]byte(caCertificate)) {
			return nil, errors.New("the certificate authority is not a PEM certificate")
		}
		roots = pool
	}
	dialer := &net.Dialer{Timeout: requestTimeout, Control: func(_, address string, _ syscall.RawConn) error {
		target, err := netip.ParseAddrPort(address)
		if err != nil || blocked(target.Addr(), allowLoopback) {
			return errBlockedAddress
		}
		return nil
	}}
	transport := &http.Transport{
		// A proxy would connect on our behalf and skip the address check.
		Proxy:               nil,
		DialContext:         dialer.DialContext,
		DisableKeepAlives:   true,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
		TLSHandshakeTimeout: requestTimeout,
	}
	return &http.Client{
		Timeout:   requestTimeout,
		Transport: limited{transport},
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			// A redirected POST would repeat the client secret elsewhere.
			if len(via) > maxRedirects || via[0].Method != http.MethodGet || !checkURL(r.URL, allowLoopback) ||
				via[0].URL.Scheme == "https" && r.URL.Scheme != "https" {
				return errRedirect
			}
			return nil
		},
	}, nil
}
