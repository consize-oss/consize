package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/sso"
	"github.com/consize-oss/consize/internal/store"
)

const (
	ssoCallbackPath = "/api/auth/sso/callback"
	// ssoResultPath is where the browser lands after a test sign-in.
	ssoResultPath     = "/"
	ssoAttemptTimeout = 10 * time.Minute
)

var scopeName = regexp.MustCompile(`^[\x21\x23-\x5B\x5D-\x7E]{1,128}$`)

// ssoService is what the SSO handlers need besides the server itself.
type ssoService struct {
	store         store.SSOStore
	keys          *store.Keyring
	publicOrigin  string
	allowLoopback bool
	// environment maps each variable Settings may name to its one issuer.
	environment map[string]string
	// signInServed is set by the sign-in flow. Until it exists the sign-in page
	// must not offer a button that leads nowhere.
	signInServed bool

	mu     sync.Mutex
	cached *sso.Provider
	cache  [sha256.Size]byte
}

func (s *Server) configureSSO(st store.Store) error {
	s.sso.allowLoopback = s.cfg.Auth.AllowLoopbackIssuer
	s.sso.publicOrigin = s.transport.PublicOrigin()
	var keys []store.SecretKey
	for _, entry := range s.cfg.Auth.EncryptionKeys {
		value, ok := os.LookupEnv(entry.Env)
		if !ok || value == "" {
			return fmt.Errorf("auth.encryption_keys: environment variable %s is not set", entry.Env)
		}
		key, err := store.SecretKeyFromBase64(entry.ID, value)
		if err != nil {
			return fmt.Errorf("auth.encryption_keys: %w", err)
		}
		keys = append(keys, key)
	}
	if len(keys) > 0 {
		ring, err := store.NewKeyring(keys[0], keys[1:]...)
		if err != nil {
			return fmt.Errorf("auth.encryption_keys: %w", err)
		}
		s.sso.keys = ring
		if identities, ok := st.(interface{ SetIdentityKeyring(*store.Keyring) }); ok {
			identities.SetIdentityKeyring(ring)
		}
	}
	reserved := map[string]bool{}
	for _, entry := range s.cfg.Auth.EncryptionKeys {
		reserved[entry.Env] = true
	}
	for _, entry := range s.cfg.Auth.Tokens {
		reserved[entry.TokenEnv] = true
	}
	s.sso.environment = map[string]string{}
	for _, entry := range s.cfg.Auth.ClientCredentials {
		if entry.Env == "" || reserved[entry.Env] || s.sso.environment[entry.Env] != "" || sso.ValidateIssuer(entry.Issuer, s.sso.allowLoopback) != nil {
			return fmt.Errorf("auth.client_credentials: %q needs its own environment variable, used by nothing else, and an issuer", entry.Env)
		}
		s.sso.environment[entry.Env] = entry.Issuer
	}
	if providers, ok := st.(store.SSOStore); ok && s.identities != nil && s.auth.Enabled() {
		s.sso.store = providers
	}
	return nil
}

func (s *Server) callbackURL() string {
	if s.sso.publicOrigin == "" {
		return ""
	}
	return s.sso.publicOrigin + ssoCallbackPath
}

// environmentSecret reads a declared variable, only for the issuer it is
// declared for.
func (s *Server) environmentSecret(name, issuer string) (string, error) {
	if s.sso.environment[name] != issuer {
		return "", fmt.Errorf("auth.client_credentials does not declare %s for this issuer", name)
	}
	value := os.Getenv(name)
	if value == "" {
		return "", fmt.Errorf("the environment variable %s is not set", name)
	}
	return value, nil
}

func credentialDigest(issuer, value string) []byte {
	sum := sha256.Sum256([]byte(issuer + "\x00" + value))
	return sum[:]
}

// tested means a test sign-in succeeded with these settings, this address and,
// for a secret from the environment, this value.
func (s *Server) tested(p store.SSOProvider) bool {
	if p.TestedRevision != p.Revision || p.TestedCallback == "" || p.TestedCallback != s.callbackURL() {
		return false
	}
	if p.CredentialEnv == "" {
		return true
	}
	value, err := s.environmentSecret(p.CredentialEnv, p.IssuerURL)
	return err == nil && bytes.Equal(p.TestedCredential, credentialDigest(p.IssuerURL, value))
}

// active means enabled, tested and not moved since it was enabled.
func (s *Server) active(p store.SSOProvider) bool {
	return p.Enabled && p.EnabledCallback == s.callbackURL() && s.tested(p)
}

// ssoActive is whether the sign-in page offers single sign-on.
func (s *Server) ssoActive(ctx context.Context) (bool, error) {
	if s.sso.store == nil || !s.sso.signInServed {
		return false, nil
	}
	p, err := s.sso.store.GetSSOProvider(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return s.active(p), nil
}

type ssoSettingsView struct {
	Configured             bool       `json:"configured"`
	State                  string     `json:"state"`
	Enabled                bool       `json:"enabled"`
	DisplayName            string     `json:"display_name,omitempty"`
	IssuerURL              string     `json:"issuer_url,omitempty"`
	ClientID               string     `json:"client_id,omitempty"`
	ClientCredentialStored bool       `json:"client_credential_stored"`
	ClientEnvVariable      string     `json:"client_env_variable,omitempty"`
	Scopes                 []string   `json:"scopes,omitempty"`
	GroupClaim             string     `json:"group_claim,omitempty"`
	CACertificate          string     `json:"ca_certificate,omitempty"`
	CallbackURL            string     `json:"callback_url"`
	UninvitedAccess        string     `json:"uninvited_access"`
	DefaultRole            string     `json:"default_role"`
	TestedAt               *time.Time `json:"tested_at,omitempty"`
	VerifiedAt             *time.Time `json:"verified_at,omitempty"`
	SSOOnlyUsers           int        `json:"sso_only_users"`
}

func (s *Server) settingsView(ctx context.Context, p *store.SSOProvider) (ssoSettingsView, error) {
	view := ssoSettingsView{CallbackURL: s.callbackURL(), UninvitedAccess: "deny", DefaultRole: auth.RoleViewer}
	instance, err := s.identities.GetIdentityInstance(ctx)
	if err != nil {
		return view, err
	}
	view.VerifiedAt = instance.SSOVerifiedAt
	if view.SSOOnlyUsers, err = s.sso.store.CountSSOOnlyUsers(ctx); err != nil {
		return view, err
	}
	if p == nil {
		view.State = "not_configured"
		return view, nil
	}
	view.Configured, view.DisplayName, view.IssuerURL, view.ClientID = true, p.DisplayName, p.IssuerURL, p.ClientID
	view.ClientCredentialStored = len(p.SealedCredential) > 0 || p.CredentialEnv != ""
	view.ClientEnvVariable, view.Scopes, view.GroupClaim, view.CACertificate = p.CredentialEnv, p.Scopes, p.GroupClaim, p.CACertificate
	view.UninvitedAccess, view.DefaultRole = p.UninvitedAccess, p.DefaultRole
	view.State = "draft"
	if s.tested(*p) {
		view.Enabled, view.TestedAt, view.State = s.active(*p), p.TestedAt, "tested"
		switch {
		case view.Enabled:
			view.State = "enabled"
		case p.EnabledAt != nil:
			view.State = "disabled"
		}
	}
	return view, nil
}

// ssoReady refuses when this installation cannot have single sign-on at all.
func (s *Server) ssoReady(w http.ResponseWriter) bool {
	if s.sso.store == nil {
		writeConflict(w, http.StatusConflict, "feature_not_configured", "single sign-on needs authentication and PostgreSQL")
		return false
	}
	return true
}

func (s *Server) ssoUnavailable(w http.ResponseWriter, err error) {
	slog.Error("single sign-on request failed", "error", err)
	refuseUnavailable.write(w)
}

func (s *Server) handleSSOSettings(w http.ResponseWriter, r *http.Request) {
	if s.sso.store == nil {
		refuseUnavailable.write(w)
		return
	}
	if r.Method == http.MethodPut {
		s.saveSSOSettings(w, r)
		return
	}
	var current *store.SSOProvider
	p, err := s.sso.store.GetSSOProvider(r.Context())
	switch {
	case err == nil:
		current = &p
	case !errors.Is(err, store.ErrNotFound):
		s.ssoUnavailable(w, err)
		return
	}
	view, err := s.settingsView(r.Context(), current)
	if err != nil {
		s.ssoUnavailable(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

type ssoSettingsUpdate struct {
	DisplayName       string   `json:"display_name"`
	IssuerURL         string   `json:"issuer_url"`
	ClientID          string   `json:"client_id"`
	ClientSecret      string   `json:"client_secret"`
	ClientEnvVariable string   `json:"client_env_variable"`
	Scopes            []string `json:"scopes"`
	GroupClaim        string   `json:"group_claim"`
	CACertificate     string   `json:"ca_certificate"`
	Enabled           *bool    `json:"enabled"`
	UninvitedAccess   string   `json:"uninvited_access"`
	DefaultRole       string   `json:"default_role"`
}

type violation struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

func printable(value string, max int) bool {
	return utf8.ValidString(value) && utf8.RuneCountInString(value) <= max && !strings.ContainsFunc(value, unicode.IsControl)
}

func certificates(value string) bool {
	rest := []byte(value)
	for {
		block, remainder := pem.Decode(rest)
		if block == nil || block.Type != "CERTIFICATE" {
			return false
		}
		if rest = remainder; len(strings.TrimSpace(string(rest))) == 0 {
			return true
		}
	}
}

func (s *Server) validateSSOUpdate(u ssoSettingsUpdate) []violation {
	var out []violation
	add := func(ok bool, field, message string) {
		if !ok {
			out = append(out, violation{field, message})
		}
	}
	add(strings.TrimSpace(u.DisplayName) != "" && printable(u.DisplayName, 128), "display_name", "enter a name of up to 128 characters")
	add(sso.ValidateIssuer(u.IssuerURL, s.sso.allowLoopback) == nil, "issuer_url", "enter an https address without user information, query or fragment")
	add(u.ClientID != "" && printable(u.ClientID, 128), "client_id", "enter the client ID, up to 128 characters")
	add(printable(u.ClientSecret, 1024), "client_secret", "the client secret must be up to 1024 characters")
	add(u.ClientEnvVariable == "" || s.sso.environment[u.ClientEnvVariable] == u.IssuerURL, "client_env_variable", "name a variable that auth.client_credentials declares for this issuer")
	add(u.ClientSecret == "" || u.ClientEnvVariable == "", "client_env_variable", "send either a client secret or an environment variable, not both")
	add(len(u.Scopes) <= 20 && !slices.ContainsFunc(u.Scopes, func(v string) bool { return !scopeName.MatchString(v) }), "scopes", "enter up to 20 scope names without spaces")
	add(printable(u.GroupClaim, 128), "group_claim", "the claim name must be up to 128 characters")
	add(u.CACertificate == "" || len(u.CACertificate) <= 32<<10 && certificates(u.CACertificate), "ca_certificate", "enter PEM certificates, up to 32 KiB")
	add(u.Enabled != nil, "enabled", "say whether single sign-on is enabled")
	add(u.UninvitedAccess == "deny" || u.UninvitedAccess == "default_role", "uninvited_access", "choose deny or default_role")
	add(u.DefaultRole == auth.RoleViewer || u.DefaultRole == auth.RoleOperator, "default_role", "choose viewer or operator")
	return out
}

func clientSecretContext(issuer string) []byte { return []byte("sso-client\x00" + issuer) }

var (
	errSSONotTested = errors.New("not tested")
	errSSOReentry   = errors.New("secret required")
	errSSONoKey     = errors.New("no encryption key")
)

func (s *Server) saveSSOSettings(w http.ResponseWriter, r *http.Request) {
	var u ssoSettingsUpdate
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&u); err != nil {
		writeConflict(w, http.StatusBadRequest, "invalid_request", "invalid request body")
		return
	}
	if _, err := decoder.Token(); err != io.EOF {
		writeConflict(w, http.StatusBadRequest, "invalid_request", "expected one JSON object")
		return
	}
	u.DisplayName = strings.TrimSpace(u.DisplayName)
	if violations := s.validateSSOUpdate(u); len(violations) > 0 {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "check the highlighted settings", "code": "validation_failed", "violations": violations})
		return
	}
	var changed []string
	var wasEnabled bool
	saved, err := s.sso.store.UpdateSSOProvider(r.Context(), func(current *store.SSOProvider) (store.SSOProvider, error) {
		next := store.SSOProvider{Revision: 1}
		if current != nil {
			next, wasEnabled = *current, current.Enabled
		}
		before := next
		next.DisplayName, next.IssuerURL, next.ClientID = u.DisplayName, u.IssuerURL, u.ClientID
		next.Scopes, next.GroupClaim, next.CACertificate = u.Scopes, u.GroupClaim, u.CACertificate
		next.UninvitedAccess, next.DefaultRole = u.UninvitedAccess, u.DefaultRole
		newIssuer := current == nil || before.IssuerURL != u.IssuerURL
		replaced := false
		switch {
		case u.ClientSecret != "":
			if s.sso.keys == nil {
				return next, errSSONoKey
			}
			// The same value again is not a change.
			if !newIssuer && len(before.SealedCredential) > 0 {
				if old, err := s.sso.keys.Open(before.CredentialKeyID, before.SealedCredential, clientSecretContext(before.IssuerURL)); err == nil && string(old) == u.ClientSecret {
					// Seal it again under the first key, so older ones can go.
					if before.CredentialKeyID != s.sso.keys.PrimaryID() {
						var err error
						if next.CredentialKeyID, next.SealedCredential, err = s.sso.keys.Seal(old, clientSecretContext(u.IssuerURL)); err != nil {
							return next, err
						}
					}
					break
				}
			}
			keyID, sealed, err := s.sso.keys.Seal([]byte(u.ClientSecret), clientSecretContext(u.IssuerURL))
			if err != nil {
				return next, err
			}
			next.CredentialKeyID, next.SealedCredential, next.CredentialEnv, replaced = keyID, sealed, "", true
		case u.ClientEnvVariable != "":
			replaced = before.CredentialEnv != u.ClientEnvVariable
			next.CredentialKeyID, next.SealedCredential, next.CredentialEnv = "", nil, u.ClientEnvVariable
		case newIssuer:
			// A kept secret would be sent to an address it was not meant for.
			return next, errSSOReentry
		}
		if current != nil {
			for name, differs := range map[string]bool{
				"issuer_url": newIssuer, "client_id": before.ClientID != u.ClientID, "client_credential": replaced,
				"scopes": !slices.Equal(before.Scopes, u.Scopes), "ca_certificate": before.CACertificate != u.CACertificate,
			} {
				if differs {
					changed = append(changed, name)
				}
			}
			if len(changed) > 0 {
				next.Revision++
				next.TestedRevision, next.TestedAt, next.TestedCallback, next.TestedCredential = 0, nil, "", nil
			}
			for name, differs := range map[string]bool{
				"display_name": before.DisplayName != u.DisplayName, "group_claim": before.GroupClaim != u.GroupClaim,
				"uninvited_access": before.UninvitedAccess != u.UninvitedAccess, "default_role": before.DefaultRole != u.DefaultRole,
			} {
				if differs {
					changed = append(changed, name)
				}
			}
		}
		next.Enabled = *u.Enabled
		if next.Enabled {
			if !s.tested(next) {
				return next, errSSONotTested
			}
			next.EnabledCallback = s.callbackURL()
		}
		return next, nil
	})
	switch {
	case errors.Is(err, errSSONotTested):
		if instance, err := s.identities.GetIdentityInstance(r.Context()); err == nil && !instance.LocalSignInEnabled {
			writeConflict(w, http.StatusConflict, "sso_required_for_sign_in", "enable local sign-in before changing single sign-on")
			return
		}
		writeConflict(w, http.StatusConflict, "sso_not_verified", "save with single sign-on disabled, complete a test sign-in, then enable it")
		return
	case errors.Is(err, errSSOReentry):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "enter the client secret for this issuer", "code": "validation_failed",
			"violations": []violation{{"client_secret", "enter the client secret or its environment variable again"}}})
		return
	case errors.Is(err, errSSONoKey):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "no encryption key is configured", "code": "validation_failed",
			"violations": []violation{{"client_secret", "configure auth.encryption_keys, or name an environment variable instead"}}})
		return
	case errors.Is(err, store.ErrLastAdministrator):
		writeConflict(w, http.StatusConflict, "last_administrator", "no active administrator has a password; give one a password before turning this provider off or changing its issuer")
		return
	case errors.Is(err, store.ErrSSORequired):
		writeConflict(w, http.StatusConflict, "sso_required_for_sign_in", "enable local sign-in before changing or disabling single sign-on")
		return
	case err != nil:
		s.ssoUnavailable(w, err)
		return
	}
	slices.Sort(changed)
	fields := make([]any, len(changed))
	for i, name := range changed {
		fields[i] = name
	}
	s.auditSSO(r.Context(), "sso.settings_changed", audit.ResultSucceeded, "settings_changed", "Single sign-on settings saved", map[string]any{
		"url": saved.IssuerURL, "changed_fields": fields, "status": enabledStatus(saved.Enabled), "previous_status": enabledStatus(wasEnabled),
	})
	view, err := s.settingsView(r.Context(), &saved)
	if err != nil {
		s.ssoUnavailable(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func enabledStatus(enabled bool) string {
	if enabled {
		return "enabled"
	}
	return "disabled"
}

func (s *Server) auditSSO(ctx context.Context, eventType string, result audit.Result, reason, summary string, details map[string]any) {
	if s.audit == nil {
		slog.Error("single sign-on change not audited", "error", "no audit store")
		return
	}
	severity := audit.SeverityInfo
	if result != audit.ResultSucceeded {
		severity = audit.SeverityWarning
	}
	// A request that ends early must not lose the record of what it did.
	if _, err := s.audit.Append(context.WithoutCancel(ctx), audit.Input{
		Type: eventType, Family: audit.FamilySecurity, Kind: audit.KindOutcome,
		Actor: requestActor(ctx), Source: "api", CorrelationID: correlationFromContext(ctx),
		Result: result, Severity: severity, Visibility: audit.VisibilitySummary,
		ReasonCode: reason, Summary: summary, Details: details,
	}); err != nil {
		slog.Error("single sign-on change not audited", "error", err)
	}
}

// provider returns a client for the saved settings, keeping its cached
// discovery document and keys while they stay the same.
func (s *Server) provider(p store.SSOProvider) (*sso.Provider, error) {
	var value string
	switch {
	case p.CredentialEnv != "":
		var err error
		if value, err = s.environmentSecret(p.CredentialEnv, p.IssuerURL); err != nil {
			return nil, err
		}
	case len(p.SealedCredential) > 0:
		opened, err := s.sso.keys.Open(p.CredentialKeyID, p.SealedCredential, clientSecretContext(p.IssuerURL))
		if err != nil {
			return nil, fmt.Errorf("the stored client secret cannot be read, check auth.encryption_keys: %w", err)
		}
		value = string(opened)
	default:
		return nil, errors.New("no client secret is stored")
	}
	settings := sso.Settings{Issuer: p.IssuerURL, ClientID: p.ClientID, Credential: value, Scopes: p.Scopes, CACertificate: p.CACertificate, AllowLoopback: s.sso.allowLoopback}
	key := sha256.Sum256(fmt.Appendf(nil, "%q %q %q %q %q", settings.Issuer, settings.ClientID, settings.Credential, settings.Scopes, settings.CACertificate))
	s.sso.mu.Lock()
	defer s.sso.mu.Unlock()
	if s.sso.cached == nil || s.sso.cache != key {
		client, err := sso.New(settings)
		if err != nil {
			return nil, err
		}
		s.sso.cached, s.sso.cache = client, key
	}
	return s.sso.cached, nil
}

// savedProvider loads the settings and their client for a test.
func (s *Server) savedProvider(w http.ResponseWriter, r *http.Request) (store.SSOProvider, *sso.Provider, bool) {
	if !s.ssoReady(w) {
		return store.SSOProvider{}, nil, false
	}
	p, err := s.sso.store.GetSSOProvider(r.Context())
	if errors.Is(err, store.ErrNotFound) {
		writeConflict(w, http.StatusConflict, "feature_not_configured", "save the single sign-on settings first")
		return p, nil, false
	}
	if err != nil {
		s.ssoUnavailable(w, err)
		return p, nil, false
	}
	client, err := s.provider(p)
	if err != nil {
		writeConflict(w, http.StatusConflict, "feature_not_configured", err.Error())
		return p, nil, false
	}
	return p, client, true
}

type checkList struct {
	OK     bool         `json:"ok"`
	Checks []sso.Result `json:"checks"`
}

func (s *Server) handleSSOTest(w http.ResponseWriter, r *http.Request) {
	p, client, ok := s.savedProvider(w, r)
	if !ok {
		return
	}
	passed, checks := client.Test(r.Context())
	result, reason := audit.ResultSucceeded, "checks_passed"
	if !passed {
		result, reason = audit.ResultFailed, "checks_failed"
	}
	details := map[string]any{"url": p.IssuerURL}
	for _, check := range checks {
		if check.Status == "failed" {
			details["error_code"] = check.Name
		}
	}
	s.auditSSO(r.Context(), "sso.connection_tested", result, reason, "Single sign-on connection tested", details)
	writeJSON(w, http.StatusOK, checkList{passed, checks})
}

func randomValue() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func (s *Server) handleSSOTestSignIn(w http.ResponseWriter, r *http.Request) {
	p, client, ok := s.savedProvider(w, r)
	if !ok {
		return
	}
	callback := s.callbackURL()
	if callback == "" {
		writeConflict(w, http.StatusConflict, "feature_not_configured", "set auth.public_url so the provider has an address to return to")
		return
	}
	// The session route guarantees a session.
	c, refused := s.identify(r)
	if refused != nil || c.session == nil {
		refuseNotSignedIn.write(w)
		return
	}
	var values [3]string
	for i := range values {
		var err error
		if values[i], err = randomValue(); err != nil {
			s.ssoUnavailable(w, err)
			return
		}
	}
	state, nonce, verifier := values[0], values[1], values[2]
	target, err := client.AuthorizationURL(r.Context(), callback, state, nonce, verifier)
	if err != nil {
		var failure *sso.Failure
		if !errors.As(err, &failure) {
			s.ssoUnavailable(w, err)
			return
		}
		writeJSON(w, http.StatusConflict, map[string]any{"error": failure.Message, "code": "feature_not_configured"})
		return
	}
	hash := sha256.Sum256([]byte(state))
	if err := s.sso.store.CreateSSOTestAttempt(r.Context(), store.SSOTestAttempt{StateHash: hash[:], SessionID: c.session.Session.ID, Nonce: nonce,
		CodeVerifier: verifier, Revision: p.Revision, CallbackURL: callback, ExpiresAt: time.Now().Add(ssoAttemptTimeout)}); err != nil {
		s.ssoUnavailable(w, err)
		return
	}
	s.auditSSO(r.Context(), "sso.test_sign_in_started", audit.ResultSucceeded, "test_sign_in_started", "Test sign-in started", map[string]any{"url": p.IssuerURL})
	writeJSON(w, http.StatusOK, map[string]string{"authorization_url": target})
}

// handleSSOCallback finishes a test sign-in. It changes no session and creates
// no one. The user sign-in flow is not part of it yet.
func (s *Server) handleSSOCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// The code must not reach the next page through the Referer header.
	w.Header().Set("Referrer-Policy", "no-referrer")
	query := r.URL.Query()
	state := query.Get("state")
	if state == "" || len(state) > 512 || len(query.Get("code")) > 4096 {
		writeConflict(w, http.StatusBadRequest, "invalid_request", "this sign-in link is not valid")
		return
	}
	finish := func(code, check string) {
		values := url.Values{"sso_test": {"passed"}}
		if code != "" {
			values = url.Values{"error": {code}}
			if check != "" {
				values.Set("check", check)
			}
		}
		http.Redirect(w, r, ssoResultPath+"?"+values.Encode(), http.StatusSeeOther)
	}
	c, refused := s.identify(r)
	if s.sso.store == nil || refused != nil || c.session == nil || c.session.State != session.Active || !c.identity.Can(auth.PermissionManageAccess) {
		finish("sso_failed", "session")
		return
	}
	ctx := audit.WithActor(auth.WithIdentity(r.Context(), c.identity), requestActor(auth.WithIdentity(r.Context(), c.identity)))
	hash := sha256.Sum256([]byte(state))
	attempt, err := s.sso.store.TakeSSOTestAttempt(ctx, hash[:], c.session.Session.ID)
	if errors.Is(err, store.ErrNotFound) {
		finish("sso_failed", "state")
		return
	}
	if err != nil {
		s.ssoUnavailable(w, err)
		return
	}
	fail := func(code, check string) {
		s.auditSSO(ctx, "sso.test_sign_in_finished", audit.ResultFailed, "test_sign_in_failed", "Test sign-in failed", map[string]any{"error_code": check})
		finish(code, check)
	}
	if query.Has("error") {
		if query.Get("error") == "access_denied" {
			fail("sso_cancelled", "provider")
		} else {
			fail("sso_failed", "provider")
		}
		return
	}
	p, err := s.sso.store.GetSSOProvider(ctx)
	if err != nil {
		s.ssoUnavailable(w, err)
		return
	}
	if p.Revision != attempt.Revision || attempt.CallbackURL != s.callbackURL() {
		fail("sso_failed", "settings_changed")
		return
	}
	var value string
	if p.CredentialEnv != "" {
		// Read once, so the digest recorded is of the value about to be proven.
		value, _ = s.environmentSecret(p.CredentialEnv, p.IssuerURL)
	}
	client, err := s.provider(p)
	if err != nil {
		fail("sso_failed", "client_credential")
		return
	}
	identity, err := client.Exchange(ctx, attempt.CallbackURL, query.Get("code"), attempt.Nonce, attempt.CodeVerifier)
	if err != nil {
		var failure *sso.Failure
		if !errors.As(err, &failure) {
			failure = &sso.Failure{Check: "provider"}
		}
		code := "sso_failed"
		if failure.Check != sso.CheckClient && failure.Check != sso.CheckIdentity {
			code = "sso_provider_unavailable"
		}
		fail(code, failure.Check)
		return
	}
	_, err = s.sso.store.UpdateSSOProvider(ctx, func(current *store.SSOProvider) (store.SSOProvider, error) {
		if current == nil || current.Revision != attempt.Revision {
			return store.SSOProvider{}, errSSONotTested
		}
		next, now := *current, time.Now()
		next.TestedRevision, next.TestedAt, next.TestedCallback, next.TestedCredential = attempt.Revision, &now, attempt.CallbackURL, nil
		if next.CredentialEnv != "" {
			next.TestedCredential = credentialDigest(next.IssuerURL, value)
		}
		return next, nil
	})
	if errors.Is(err, errSSONotTested) {
		fail("sso_failed", "settings_changed")
		return
	}
	if err != nil {
		s.ssoUnavailable(w, err)
		return
	}
	s.auditSSO(ctx, "sso.test_sign_in_finished", audit.ResultSucceeded, "test_sign_in_succeeded", "Test sign-in succeeded",
		map[string]any{"url": identity.Issuer, "target": identity.Subject})
	finish("", "")
}
