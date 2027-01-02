package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/consize-oss/consize/internal/limit"
)

const (
	RoleViewer   = "viewer"
	RoleOperator = "operator"
	RoleAdmin    = "admin"
)

// Identity kinds. User is a person with a browser session. Local is the loopback mode with authentication off, where
// the one person at the machine holds every permission.
const (
	KindToken = "token"
	KindUser  = "user"
	KindLocal = "local"
	// KindService is a managed service credential. It is never a person.
	KindService = "service_credential"
)

// ServiceCredentialPrefix begins every managed service credential, so secret
// scanners can recognize one.
const ServiceCredentialPrefix = "consize_sc_"

type TokenConfig struct {
	Subject  string `json:"subject"`
	Role     string `json:"role"`
	TokenEnv string `json:"token_env"`
	// CanApprove adds the approval permission to an operator.
	CanApprove bool `json:"can_approve,omitempty"`
}

type Config struct {
	Enabled bool          `json:"enabled"`
	Tokens  []TokenConfig `json:"tokens"`
	// PublicURL is the address people open, such as https://consize.example.com.
	PublicURL string `json:"public_url,omitempty"`
	// TrustedProxies lists the addresses whose X-Forwarded-* headers count.
	TrustedProxies []string `json:"trusted_proxies,omitempty"`
	// EncryptionKeys name the environment variables holding the keys that seal
	// identity data, as 32 bytes in base64. The first seals; the others only
	// open what they sealed.
	EncryptionKeys []EncryptionKey `json:"encryption_keys,omitempty"`
	// AllowLoopbackIssuer permits an OIDC provider on this machine, over http
	// if it has no certificate. It is for local development.
	AllowLoopbackIssuer bool `json:"allow_loopback_issuer,omitempty"`
	// ClientCredentials are the environment variables that Settings may name as
	// an OIDC client secret, each sent only to its own issuer.
	ClientCredentials []ClientCredential `json:"client_credentials,omitempty"`
	// Limits adjusts how guessing is slowed down. It cannot be turned off.
	Limits limit.Config `json:"limits,omitzero"`
}

type ClientCredential struct {
	Env    string `json:"env"`
	Issuer string `json:"issuer"`
}

type EncryptionKey struct {
	ID  string `json:"id"`
	Env string `json:"env"`
}

type Identity struct {
	Subject    string `json:"subject"`
	Role       string `json:"role"`
	Kind       string `json:"kind"`
	CanApprove bool   `json:"can_approve,omitempty"`
	// Name and Grants are set only for a managed service credential, which
	// holds the permissions granted to it and no role.
	Name   string        `json:"name,omitempty"`
	Grants PermissionSet `json:"grants,omitempty"`
}

type credential struct {
	identity Identity
	hash     [sha256.Size]byte
}

type Authorizer struct {
	enabled     bool
	credentials []credential
}

type contextKey struct{}

// MinTokenLength is the shortest API token accepted.
const MinTokenLength = 24

func New(cfg Config) (*Authorizer, error) {
	a := &Authorizer{enabled: cfg.Enabled}
	if !cfg.Enabled {
		return a, nil
	}
	seen := map[string]bool{}
	for _, token := range cfg.Tokens {
		if strings.TrimSpace(token.Subject) == "" || !validRole(token.Role) || strings.TrimSpace(token.TokenEnv) == "" {
			return nil, errors.New("auth tokens require subject, valid role, and token_env")
		}
		if token.CanApprove && !grantableApproval(token.Role) && token.Role != RoleAdmin {
			return nil, fmt.Errorf("auth subject %q: can_approve requires the operator role", token.Subject)
		}
		if seen[token.Subject] {
			return nil, fmt.Errorf("duplicate auth subject %q", token.Subject)
		}
		value, ok := os.LookupEnv(token.TokenEnv)
		if !ok || len(value) < MinTokenLength {
			return nil, fmt.Errorf("auth token environment variable %s is missing or too short", token.TokenEnv)
		}
		seen[token.Subject] = true
		a.credentials = append(a.credentials, credential{identity: Identity{Subject: token.Subject, Role: token.Role, Kind: KindToken, CanApprove: token.CanApprove}, hash: sha256.Sum256([]byte(value))})
	}
	return a, nil
}

// Enabled reports whether callers must sign in or present a token.
func (a *Authorizer) Enabled() bool { return a.enabled }

func (a *Authorizer) Authenticate(r *http.Request) (Identity, error) {
	if !a.enabled {
		return Identity{Subject: "local-operator", Role: RoleAdmin, Kind: KindLocal}, nil
	}
	value, ok := Bearer(r)
	if !ok {
		return Identity{}, errors.New("bearer token is required")
	}
	presented := sha256.Sum256([]byte(value))
	for _, candidate := range a.credentials {
		if subtle.ConstantTimeCompare(presented[:], candidate.hash[:]) == 1 {
			return candidate.identity, nil
		}
	}
	return Identity{}, errors.New("invalid bearer token")
}

// Bearer returns the value presented in the Authorization header. A credential
// is read from nowhere else: not a cookie, a query string or a body.
func Bearer(r *http.Request) (string, bool) {
	value, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	value = strings.TrimSpace(value)
	return value, ok && value != ""
}

// WithIdentity records who is making the request. Only the authorization
// layer may call it, after Authenticate.
func WithIdentity(ctx context.Context, identity Identity) context.Context {
	return context.WithValue(ctx, contextKey{}, identity)
}

func FromContext(ctx context.Context) (Identity, bool) {
	identity, ok := ctx.Value(contextKey{}).(Identity)
	return identity, ok
}

func validRole(role string) bool {
	_, ok := rolePermissions[role]
	return ok
}
