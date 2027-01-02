package sso

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// Check names, in the order a connection test reports them.
const (
	CheckDNS       = "dns"
	CheckTLS       = "tls"
	CheckDiscovery = "discovery"
	CheckIssuer    = "issuer"
	CheckFeatures  = "features"
	CheckKeys      = "keys"
	// A test sign-in can also fail at these.
	CheckClient   = "client_credential"
	CheckIdentity = "id_token"
	CheckExchange = "token_endpoint"
)

var checkOrder = []string{CheckDNS, CheckTLS, CheckDiscovery, CheckIssuer, CheckFeatures, CheckKeys}

// metadataTTL bounds how long a discovery document is reused. Signing keys are
// fetched again as soon as a token names one that is not cached, and at least
// this often.
const metadataTTL = 10 * time.Minute

// Failure names the check that failed and what to do. It never carries text
// sent by the provider.
type Failure struct{ Check, Message string }

func (f *Failure) Error() string { return f.Check + ": " + f.Message }

func fail(check, message string) error { return &Failure{check, message} }

// Result is one line of a connection test.
type Result struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

type Settings struct {
	Issuer, ClientID, Credential string
	Scopes                       []string
	CACertificate                string
	// AllowLoopback permits a provider on this machine, over http if it has no
	// certificate. It is for local development.
	AllowLoopback bool
}

type metadata struct {
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	JWKSURI               string   `json:"jwks_uri"`
	ResponseTypes         []string `json:"response_types_supported"`
	ChallengeMethods      []string `json:"code_challenge_methods_supported"`
	SigningAlgorithms     []string `json:"id_token_signing_alg_values_supported"`
	TokenAuthMethods      []string `json:"token_endpoint_auth_methods_supported"`
}

// Provider is a client for one set of settings. It is safe for concurrent use.
type Provider struct {
	settings Settings
	client   *http.Client
	now      func() time.Time

	mu      sync.Mutex
	meta    metadata
	keys    oidc.KeySet
	fetched time.Time
}

// CredentialContext binds a sealed client secret to its issuer.
func CredentialContext(issuer string) []byte { return []byte("sso-client\x00" + issuer) }

// ValidateIssuer rejects an address that could never be an issuer.
func ValidateIssuer(issuer string, allowLoopback bool) error {
	u, err := url.Parse(issuer)
	if err != nil || len(issuer) > 2048 || !checkURL(u, allowLoopback) || u.RawQuery != "" || u.ForceQuery {
		return errors.New("the issuer must be an https address without user information, query or fragment")
	}
	return nil
}

func New(settings Settings) (*Provider, error) {
	if err := ValidateIssuer(settings.Issuer, settings.AllowLoopback); err != nil {
		return nil, err
	}
	client, err := httpClient(settings.CACertificate, settings.AllowLoopback)
	if err != nil {
		return nil, err
	}
	return &Provider{settings: settings, client: client, now: time.Now}, nil
}

// requestFailure turns a transport error into the check it belongs to.
func requestFailure(check string, err error) error {
	var dns *net.DNSError
	var certificate *tls.CertificateVerificationError
	var authority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	var record tls.RecordHeaderError
	var network net.Error
	switch {
	case errors.Is(err, errBlockedAddress):
		return fail(CheckDNS, "the address resolves to a link-local, metadata or other blocked address; use the provider's own address")
	case errors.As(err, &dns):
		return fail(CheckDNS, "the host name did not resolve; check the issuer address and DNS")
	case errors.As(err, &certificate), errors.As(err, &authority), errors.As(err, &hostname), errors.As(err, &invalid):
		return fail(CheckTLS, "the certificate is not trusted; check it, or add the provider's certificate authority")
	case errors.As(err, &record):
		return fail(CheckTLS, "the server did not answer with TLS; check the port")
	case errors.Is(err, errRedirect):
		return fail(check, "the provider redirected too often or to an address that is not allowed")
	case errors.Is(err, errTooLarge):
		return fail(check, "the response is larger than 1 MiB; check that the address is an OpenID Connect issuer")
	case errors.As(err, &network) && network.Timeout():
		return fail(check, "the provider did not answer in time")
	}
	return fail(check, "the provider could not be reached; check the address and the network")
}

func (p *Provider) getJSON(ctx context.Context, check, address string, into any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return fail(check, "the address is not valid")
	}
	var connected atomic.Bool
	request = request.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }}))
	response, err := p.client.Do(request)
	if err != nil {
		failure := requestFailure(check, err)
		// Without a connection there was no TLS to pass.
		var named *Failure
		if check == CheckDiscovery && !connected.Load() && errors.As(failure, &named) && named.Check == check {
			return fail(CheckTLS, "no connection was established; check the address, port, firewall and TLS setup")
		}
		return failure
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fail(check, fmt.Sprintf("the provider answered with status %d; check the issuer address", response.StatusCode))
	}
	if err := json.NewDecoder(response.Body).Decode(into); err != nil {
		if errors.Is(err, errTooLarge) {
			return requestFailure(check, err)
		}
		return fail(check, "the response is not a JSON document; check the issuer address")
	}
	return nil
}

func (p *Provider) discover(ctx context.Context) (metadata, error) {
	var m metadata
	if err := p.getJSON(ctx, CheckDiscovery, strings.TrimSuffix(p.settings.Issuer, "/")+"/.well-known/openid-configuration", &m); err != nil {
		return metadata{}, err
	}
	if m.Issuer != p.settings.Issuer {
		return metadata{}, fail(CheckIssuer, "the provider reports a different issuer; enter it exactly as the provider publishes it")
	}
	for _, endpoint := range [][2]string{{"authorization", m.AuthorizationEndpoint}, {"token", m.TokenEndpoint}, {"key", m.JWKSURI}} {
		name := endpoint[0]
		u, err := url.Parse(endpoint[1])
		if err != nil || !checkURL(u, p.settings.AllowLoopback) {
			return metadata{}, fail(CheckFeatures, "the "+name+" endpoint is missing or is not an https address")
		}
	}
	if !slices.Contains(m.ResponseTypes, "code") {
		return metadata{}, fail(CheckFeatures, "the provider does not offer the authorization code flow")
	}
	if !slices.Contains(m.ChallengeMethods, "S256") {
		return metadata{}, fail(CheckFeatures, "the provider does not offer PKCE with S256; enable it for this client")
	}
	if len(signingAlgorithms(m)) == 0 {
		return metadata{}, fail(CheckFeatures, "the provider does not sign ID tokens with a public-key algorithm")
	}
	return m, nil
}

// signingAlgorithms leaves out "none" and the shared-secret algorithms.
func signingAlgorithms(m metadata) []string {
	var out []string
	for _, a := range m.SigningAlgorithms {
		switch a {
		case oidc.RS256, oidc.RS384, oidc.RS512, oidc.ES256, oidc.ES384, oidc.ES512, oidc.PS256, oidc.PS384, oidc.PS512, oidc.EdDSA:
			out = append(out, a)
		}
	}
	return out
}

func (p *Provider) checkKeys(ctx context.Context, m metadata) error {
	var set struct {
		Keys []struct {
			Type string `json:"kty"`
			Use  string `json:"use"`
		} `json:"keys"`
	}
	if err := p.getJSON(ctx, CheckKeys, m.JWKSURI, &set); err != nil {
		// The earlier checks passed, whatever stopped this request.
		var failure *Failure
		if errors.As(err, &failure) {
			return fail(CheckKeys, "the key address failed: "+failure.Message)
		}
		return err
	}
	for _, k := range set.Keys {
		if k.Use != "enc" && (k.Type == "RSA" || k.Type == "EC" || k.Type == "OKP") {
			return nil
		}
	}
	return fail(CheckKeys, "the provider publishes no signing key")
}

// Test runs every connection check and reports each one. It does not prove the
// client ID, secret or callback; only a test sign-in does.
func (p *Provider) Test(ctx context.Context) (bool, []Result) {
	m, err := p.discover(ctx)
	if err == nil {
		err = p.checkKeys(ctx, m)
	}
	var failure *Failure
	if err != nil && !errors.As(err, &failure) {
		failure = &Failure{CheckDiscovery, "the check could not run"}
	}
	results := make([]Result, 0, len(checkOrder))
	failed := false
	for _, name := range checkOrder {
		result := Result{Name: name, Status: "passed"}
		switch {
		case failed:
			result.Status = "skipped"
		case failure != nil && failure.Check == name:
			result.Status, result.Message, failed = "failed", failure.Message, true
		}
		results = append(results, result)
	}
	return failure == nil, results
}

// current returns the cached discovery document and keys.
func (p *Provider) current(ctx context.Context) (metadata, oidc.KeySet, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.keys != nil && p.now().Sub(p.fetched) < metadataTTL {
		return p.meta, p.keys, nil
	}
	m, err := p.discover(ctx)
	if err != nil {
		return metadata{}, nil, err
	}
	// A new set each time, so a key the provider has withdrawn stops being
	// trusted. It outlives this request.
	p.keys = oidc.NewRemoteKeySet(oidc.ClientContext(context.Background(), p.client), m.JWKSURI)
	p.meta, p.fetched = m, p.now()
	return p.meta, p.keys, nil
}

func (p *Provider) oauth(m metadata, redirect string) *oauth2.Config {
	style := oauth2.AuthStyleInHeader
	if !slices.Contains(m.TokenAuthMethods, "client_secret_basic") && slices.Contains(m.TokenAuthMethods, "client_secret_post") {
		style = oauth2.AuthStyleInParams
	}
	scopes := []string{oidc.ScopeOpenID}
	for _, s := range p.settings.Scopes {
		if !slices.Contains(scopes, s) {
			scopes = append(scopes, s)
		}
	}
	proof, at := p.settings.Credential, m.TokenEndpoint
	return &oauth2.Config{
		ClientID: p.settings.ClientID, ClientSecret: proof, RedirectURL: redirect, Scopes: scopes,
		Endpoint: oauth2.Endpoint{AuthURL: m.AuthorizationEndpoint, TokenURL: at, AuthStyle: style},
	}
}

// AuthorizationURL is where the browser goes. The provider is asked to
// authenticate the person again, so an existing session there proves nothing
// by itself.
func (p *Provider) AuthorizationURL(ctx context.Context, redirect, state, nonce, verifier string) (string, error) {
	m, _, err := p.current(ctx)
	if err != nil {
		return "", err
	}
	return p.oauth(m, redirect).AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("prompt", "login")), nil
}

// Identity is what a verified ID token says. Email is the address the provider
// put in the token, and EmailVerified is true only if the provider said, with a
// true value, that it checked that address. Neither identifies the person:
// only Issuer and Subject do.
type Identity struct {
	Issuer, Subject string
	Email           string
	EmailVerified   bool
}

// verifiedClaim reads email_verified. Providers send a boolean; a few send the
// word "true" as a string. Anything else, including a missing claim, is false.
func verifiedClaim(raw json.RawMessage) bool {
	var flag bool
	if json.Unmarshal(raw, &flag) == nil {
		return flag
	}
	var word string
	return json.Unmarshal(raw, &word) == nil && word == "true"
}

// Exchange trades the code for tokens and verifies the ID token. The tokens are
// dropped.
func (p *Provider) Exchange(ctx context.Context, redirect, code, nonce, verifier string) (Identity, error) {
	m, keys, err := p.current(ctx)
	if err != nil {
		return Identity{}, err
	}
	token, err := p.oauth(m, redirect).Exchange(context.WithValue(ctx, oauth2.HTTPClient, p.client), code, oauth2.VerifierOption(verifier))
	if err != nil {
		var refused *oauth2.RetrieveError
		if !errors.As(err, &refused) {
			var transport *url.Error
			if errors.As(err, &transport) {
				return Identity{}, fail(CheckExchange, "the token endpoint could not be reached; check that Consize can connect to it")
			}
			return Identity{}, fail(CheckExchange, "the token endpoint did not answer with a token; check the provider's settings for this client")
		}
		return Identity{}, fail(CheckClient, "the provider refused the code; check the client ID, client secret and callback address")
	}
	raw, ok := token.Extra("id_token").(string)
	if !ok {
		return Identity{}, fail(CheckIdentity, "the provider returned no ID token; check that the openid scope is allowed")
	}
	idToken, err := oidc.NewVerifier(p.settings.Issuer, keys, &oidc.Config{ClientID: p.settings.ClientID, SupportedSigningAlgs: signingAlgorithms(m), Now: p.now}).Verify(ctx, raw)
	if err != nil {
		return Identity{}, fail(CheckIdentity, "the ID token did not verify; check the client ID and the provider's signing keys and clock")
	}
	var claims struct {
		AuthorizedParty string          `json:"azp"`
		Email           string          `json:"email"`
		EmailVerified   json.RawMessage `json:"email_verified"`
	}
	if err := idToken.Claims(&claims); err != nil {
		return Identity{}, fail(CheckIdentity, "the ID token did not verify; check the client ID and the provider's signing keys and clock")
	}
	if idToken.Nonce != nonce || idToken.Subject == "" ||
		claims.AuthorizedParty != "" && claims.AuthorizedParty != p.settings.ClientID ||
		len(idToken.Audience) > 1 && claims.AuthorizedParty == "" {
		return Identity{}, fail(CheckIdentity, "the ID token does not belong to this sign-in")
	}
	return Identity{Issuer: idToken.Issuer, Subject: idToken.Subject, Email: claims.Email, EmailVerified: verifiedClaim(claims.EmailVerified)}, nil
}
