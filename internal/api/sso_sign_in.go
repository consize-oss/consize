package api

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/sso"
	"github.com/consize-oss/consize/internal/store"
)

const (
	// The cookie ties an attempt to the browser that started it. One value
	// serves every tab; each attempt still has its own state.
	ssoBindingCookie       = "consize_sso"
	ssoBindingSecureCookie = "__Host-consize_sso"
	// ssoSignInPath is where the browser lands when sign-in fails.
	ssoSignInPath = "/sign-in"
)

// returnPath is a path on this site, as the contract defines it: never another
// host, and no backslash or control character that a browser might reread.
var returnPath = regexp.MustCompile(`^/([\x21-\x2E\x30-\x5B\x5D-\x7E][\x21-\x5B\x5D-\x7E]*)?$`)

func bindingCookieName(c session.Connection) string {
	if c.Secure {
		return ssoBindingSecureCookie
	}
	return ssoBindingCookie
}

// bindingValue is the browser's cookie, or "" if it has none worth keeping.
func bindingValue(r *http.Request, c session.Connection) string {
	item, err := r.Cookie(bindingCookieName(c))
	if err != nil {
		return ""
	}
	if raw, err := base64.RawURLEncoding.DecodeString(item.Value); err != nil || len(raw) != 32 {
		return ""
	}
	return item.Value
}

func (s *Server) handleSSOStart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.auth.Enabled() || s.sessions == nil || s.sso.store == nil {
		writeConflict(w, http.StatusConflict, "feature_not_configured", "single sign-on needs authentication and PostgreSQL")
		return
	}
	var in struct {
		Purpose  string `json:"purpose"`
		ReturnTo string `json:"return_to"`
	}
	if !s.decodePublic(w, r, &in) {
		return
	}
	if in.ReturnTo == "" {
		in.ReturnTo = "/"
	}
	if in.Purpose != "sign_in" || len(in.ReturnTo) > 512 || !returnPath.MatchString(in.ReturnTo) {
		refuseInvalidRequest.write(w)
		return
	}
	// Every start counts: it is unauthenticated and stores a row.
	if _, ok := s.beginAttempt(w, r, s.limits.SSOStart(s.source(r))); !ok {
		return
	}
	notOffered := func() {
		writeConflict(w, http.StatusConflict, "feature_not_configured", "single sign-on is not enabled")
	}
	p, err := s.sso.store.GetSSOProvider(r.Context())
	if errors.Is(err, store.ErrNotFound) {
		notOffered()
		return
	}
	if err != nil {
		s.ssoUnavailable(w, err)
		return
	}
	if !s.active(p) {
		notOffered()
		return
	}
	client, err := s.provider(p)
	if err != nil {
		s.ssoUnavailable(w, err)
		return
	}
	connection := s.transport.Describe(r)
	binding := bindingValue(r, connection)
	var values [4]string
	for i := range values {
		if values[i], err = randomValue(); err != nil {
			s.ssoUnavailable(w, err)
			return
		}
	}
	state, nonce, verifier := values[0], values[1], values[2]
	if binding == "" {
		binding = values[3]
	}
	callback := s.callbackURL()
	target, err := client.AuthorizationURL(r.Context(), callback, state, nonce, verifier)
	if err != nil {
		slog.Warn("single sign-on provider unavailable", "error", err)
		writeConflict(w, http.StatusServiceUnavailable, "sso_provider_unavailable", "the sign-in provider could not be reached; try again")
		return
	}
	stateHash, bindingHash := sha256.Sum256([]byte(state)), sha256.Sum256([]byte(binding))
	err = s.sso.store.CreateSSOSignInAttempt(r.Context(), store.SSOSignInAttempt{StateHash: stateHash[:], BindingHash: bindingHash[:], Nonce: nonce,
		CodeVerifier: verifier, Revision: p.Revision, CallbackURL: callback, ReturnTo: in.ReturnTo, ExpiresAt: time.Now().Add(ssoAttemptTimeout)})
	if err != nil {
		s.ssoUnavailable(w, err)
		return
	}
	// Lax, so the cookie comes back on the provider's redirect.
	http.SetCookie(w, &http.Cookie{Name: bindingCookieName(connection), Value: binding, Path: "/", MaxAge: int(ssoAttemptTimeout.Seconds()),
		HttpOnly: true, Secure: connection.Secure, SameSite: http.SameSiteLaxMode})
	writeJSON(w, http.StatusOK, map[string]string{"authorization_url": target})
}

// completeSSOSignIn finishes a sign-in this browser started. It reports false,
// writing nothing, when the state belongs to no such attempt.
func (s *Server) completeSSOSignIn(w http.ResponseWriter, r *http.Request, state string) bool {
	if s.sso.store == nil || s.sessions == nil || !s.auth.Enabled() {
		return false
	}
	connection := s.transport.Describe(r)
	binding := bindingValue(r, connection)
	if binding == "" || !connection.Secure && !connection.Loopback {
		return false
	}
	ctx := audit.WithOrigin(r.Context(), s.requestOrigin(r))
	stateHash, bindingHash := sha256.Sum256([]byte(state)), sha256.Sum256([]byte(binding))
	attempt, err := s.sso.store.TakeSSOSignInAttempt(ctx, stateHash[:], bindingHash[:])
	if errors.Is(err, store.ErrNotFound) {
		return false
	}
	if err != nil {
		s.ssoUnavailable(w, err)
		return true
	}
	// fail records why and sends a fixed code. Provider text is never passed on.
	// A person the provider verified, but who may not come in, is "denied".
	fail := func(code, check string, details map[string]any) {
		event := audit.EventSignInFailed
		if check == "not_linked" || check == "account" {
			event = audit.EventSSOSignInDenied
		}
		if details == nil {
			details = map[string]any{}
		}
		details["method"] = "sso"
		if err := s.recordSignIn(r, event, check, audit.Actor{Type: "anonymous", ID: "anonymous"}, details); err != nil {
			slog.Error("failed sign-in not audited", "error", err)
		}
		http.Redirect(w, r, ssoSignInPath+"?"+url.Values{"error": {code}, "check": {check}}.Encode(), http.StatusSeeOther)
	}
	query := r.URL.Query()
	if query.Has("error") {
		code := "sso_failed"
		if query.Get("error") == "access_denied" {
			code = "sso_cancelled"
		}
		fail(code, "provider", nil)
		return true
	}
	p, err := s.sso.store.GetSSOProvider(ctx)
	if err != nil {
		s.ssoUnavailable(w, err)
		return true
	}
	if p.Revision != attempt.Revision || attempt.CallbackURL != s.callbackURL() || !s.active(p) {
		fail("sso_failed", "settings_changed", nil)
		return true
	}
	client, err := s.provider(p)
	if err != nil {
		fail("sso_failed", "client_credential", nil)
		return true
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
		fail(code, failure.Check, nil)
		return true
	}
	// Only the verified issuer and subject identify an account. Nobody is
	// created or linked here.
	link, err := s.identities.FindExternalIdentity(ctx, identity.Issuer, identity.Subject)
	if errors.Is(err, store.ErrIdentityNotFound) {
		fail("sso_failed", "not_linked", nil)
		return true
	}
	if err != nil {
		s.ssoUnavailable(w, err)
		return true
	}
	token, current, err := s.sessions.Start(ctx, link.UserID, store.AuthOIDC)
	if errors.Is(err, store.ErrIdentityNotFound) {
		fail("sso_failed", "account", map[string]any{"target_user_id": link.UserID})
		return true
	}
	if err != nil {
		s.ssoUnavailable(w, err)
		return true
	}
	// Access is given only if the sign-in is on record.
	if err = s.recordSignIn(r, audit.EventSignInSucceeded, string(current.State), audit.Actor{Type: audit.ActorPerson, ID: link.UserID}, map[string]any{"method": "sso"}); err == nil {
		s.endReplacedSession(r, connection)
		err = session.SetCookies(w, connection, token)
	}
	if err != nil {
		if endErr := s.sessions.End(ctx, current.Session.ID, "sign_in_failed"); endErr != nil {
			slog.Error("unfinished sign-in not ended", "error", endErr)
		}
		s.ssoUnavailable(w, err)
		return true
	}
	if identity.VerifiedEmail != "" && s.emailLinks != nil {
		// The person is signed in whether or not this is recorded.
		if err := s.emailLinks.VerifyEmailFromProvider(ctx, link.UserID, identity.VerifiedEmail); err != nil {
			slog.Error("verified address not recorded", "error", err)
		}
	}
	// A redirect, so the code does not stay in the address bar or history.
	http.Redirect(w, r, attempt.ReturnTo, http.StatusSeeOther)
	return true
}
