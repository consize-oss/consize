// Package ssotest is an in-process OpenID Connect provider for tests.
package ssotest

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

const (
	ClientID = "consize"
	// ClientPassphrase is the client secret the provider accepts.
	ClientPassphrase = "fake-provider-passphrase"
)

type grant struct{ nonce, challenge, redirect string }

// Provider is the fake. Change its fields only between requests.
type Provider struct {
	*httptest.Server
	// Metadata changes the discovery document before it is sent.
	Metadata func(map[string]any)
	// Accepts replaces ClientPassphrase when it is not empty.
	Accepts string
	// Claims changes the ID token before it is signed.
	Claims func(map[string]any)

	mu     sync.Mutex
	key    *rsa.PrivateKey
	keyID  string
	grants map[string]grant
	seq    int
}

// New starts a provider with its own certificate.
func New(t testing.TB) *Provider {
	t.Helper()
	p := &Provider{grants: map[string]grant{}}
	p.Rotate(t)
	p.Server = httptest.NewTLSServer(http.HandlerFunc(p.serve))
	t.Cleanup(p.Close)
	return p
}

// CA is the certificate to trust, in PEM.
func (p *Provider) CA() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: p.Certificate().Raw}))
}

// Rotate replaces the signing key, as a provider does.
func (p *Provider) Rotate(t testing.TB) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seq++
	p.key, p.keyID = key, "key-"+string(rune('a'+p.seq))
}

// Approve plays the person signing in at an authorization address and returns
// the code the provider would send back.
func (p *Provider) Approve(t testing.TB, authorizationURL string) (code, state string) {
	t.Helper()
	u, err := url.Parse(authorizationURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("client_id") != ClientID || q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || q.Get("nonce") == "" {
		t.Fatalf("authorization request = %s", u.RawQuery)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seq++
	code = "code-" + string(rune('a'+p.seq))
	p.grants[code] = grant{q.Get("nonce"), q.Get("code_challenge"), q.Get("redirect_uri")}
	return code, q.Get("state")
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (p *Provider) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		algs := []string{"RS256"}
		document := map[string]any{
			"issuer": p.URL, "authorization_endpoint": p.URL + "/authorize", "token_endpoint": p.URL + "/exchange", "jwks_uri": p.URL + "/keys",
			"response_types_supported": []string{"code"}, "code_challenge_methods_supported": []string{"S256"},
			"id_token_signing_alg_values_supported": algs,
		}
		if p.Metadata != nil {
			p.Metadata(document)
		}
		reply(w, http.StatusOK, document)
	case "/keys":
		p.mu.Lock()
		defer p.mu.Unlock()
		reply(w, http.StatusOK, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &p.key.PublicKey, KeyID: p.keyID, Algorithm: "RS256", Use: "sig"}}})
	case "/exchange":
		p.token(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	id, passphrase, _ := r.BasicAuth()
	want := ClientPassphrase
	if p.Accepts != "" {
		want = p.Accepts
	}
	if id != ClientID || passphrase != want {
		reply(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client", "error_description": "provider detail that must not be repeated"})
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	g, ok := p.grants[r.PostFormValue("code")]
	delete(p.grants, r.PostFormValue("code"))
	sum := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
	if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge || r.PostFormValue("redirect_uri") != g.redirect {
		reply(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	claims := map[string]any{"iss": p.URL, "sub": "person-1", "aud": ClientID, "nonce": g.nonce,
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix()}
	if p.Claims != nil {
		p.Claims(claims)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: p.key}, (&jose.SignerOptions{}).WithHeader("kid", p.keyID))
	if err != nil {
		reply(w, http.StatusInternalServerError, nil)
		return
	}
	payload, _ := json.Marshal(claims)
	signed, err := signer.Sign(payload)
	if err != nil {
		reply(w, http.StatusInternalServerError, nil)
		return
	}
	raw, _ := signed.CompactSerialize()
	reply(w, http.StatusOK, map[string]any{"access_token": "unused", "token_type": "Bearer", "id_token": raw})
}
