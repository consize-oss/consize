package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"unicode/utf8"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/mfa"
	"github.com/consize-oss/consize/internal/password"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/store"
)

var (
	refuseInvalidRequest = &refusal{http.StatusBadRequest, "invalid_request", "the request is not valid"}
	// Every failed sign-in gets this answer, whatever the cause.
	refuseCredentials   = &refusal{http.StatusUnauthorized, "invalid_credentials", "the username, email or password is not correct"}
	refuseNoLocalSignIn = &refusal{http.StatusConflict, "feature_not_configured", "password sign-in is not available"}
)

const maxIdentifierLength = 254

// noUser stands in for a person who does not exist, so looking up their
// password does the same work.
const noUser = "00000000-0000-0000-0000-000000000000"

// decodeAccess reads a JSON request body. Requiring the JSON media type keeps
// out plain HTML forms from other sites.
func decodeAccess(w http.ResponseWriter, r *http.Request, into any) bool {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err == nil && media == "application/json" {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err == nil && decodeStrict(body, into) {
			return true
		}
	}
	refuseInvalidRequest.write(w)
	return false
}

// decodePublic reads a request made before sign-in. It must come from Consize's
// own page over a connection that cannot be read, so another site cannot sign
// a browser in to its own account or reach setup through a rebound DNS name.
func (s *Server) decodePublic(w http.ResponseWriter, r *http.Request, into any) bool {
	connection := s.transport.Describe(r)
	if !connection.Secure && !connection.Loopback {
		refuseInsecure.write(w)
		return false
	}
	if !s.transport.SameOrigin(connection, r.Header.Get("Origin")) {
		refuseCSRF.write(w)
		return false
	}
	return decodeAccess(w, r, into)
}

// validPasswordField is the limit on any submitted password. The full policy
// applies only to a new one.
func validPasswordField(value string) bool {
	return value != "" && utf8.RuneCountInString(value) <= password.MaxLength
}

// checkPassword compares a password with the stored one. A person without a
// password, or no person at all, costs the same hashing and never matches.
func (s *Server) checkPassword(ctx context.Context, userID, value string) (store.PasswordCredential, bool, error) {
	credential, err := s.identities.GetPasswordCredential(ctx, userID)
	if err != nil && !errors.Is(err, store.ErrIdentityNotFound) {
		return store.PasswordCredential{}, false, err
	}
	ok, err := s.hasher.Verify(ctx, credential.Hash, value)
	return credential, ok, err
}

func (s *Server) handleSignIn(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.auth.Enabled() || s.sessions == nil {
		refuseNoLocalSignIn.write(w)
		return
	}
	var in struct {
		Identifier string `json:"identifier"`
		Password   string `json:"password"`
	}
	if !s.decodePublic(w, r, &in) {
		return
	}
	if in.Identifier == "" || utf8.RuneCountInString(in.Identifier) > maxIdentifierLength || !validPasswordField(in.Password) {
		refuseInvalidRequest.write(w)
		return
	}
	ctx := r.Context()
	fail := func(err error) {
		slog.Error("sign-in unavailable", "error", err)
		refuseUnavailable.write(w)
	}
	instance, err := s.identities.GetIdentityInstance(ctx)
	if err != nil {
		fail(err)
		return
	}
	// With local sign-in off, only someone an operator has allowed for a short
	// time may use it. While nobody is allowed, it is refused before anything
	// else, as it always was.
	exception := false
	if !instance.LocalSignInEnabled {
		active, err := s.identities.LocalSignInExceptionsActive(ctx)
		if err != nil {
			fail(err)
			return
		}
		if !active {
			refuseNoLocalSignIn.write(w)
			return
		}
		exception = true
	}
	// Counted before the account is looked up, so an unknown one is treated
	// the same way.
	try, ok := s.beginAttempt(w, r, s.limits.SignIn(store.AttemptIdentifier(in.Identifier), s.source(r)))
	if !ok {
		return
	}
	fail = func(err error) {
		try.dropped()
		slog.Error("sign-in unavailable", "error", err)
		refuseUnavailable.write(w)
	}
	user, err := s.identities.FindUser(ctx, in.Identifier)
	known := err == nil
	if errors.Is(err, store.ErrIdentityNotFound) {
		user.ID = noUser
	} else if err != nil {
		fail(err)
		return
	}
	credential, correct, err := s.checkPassword(ctx, user.ID, in.Password)
	if err != nil {
		fail(err)
		return
	}
	refuse := func(reason string) {
		details := map[string]any{}
		if known {
			details["target_user_id"] = user.ID
		}
		if err := s.recordSignIn(r, audit.EventSignInFailed, reason, audit.Actor{Type: "anonymous", ID: "anonymous"}, details); err != nil {
			slog.Error("failed sign-in not audited", "error", err)
		}
		refuseCredentials.write(w)
	}
	switch {
	case !known:
		refuse("unknown_account")
		return
	case credential.Hash == "":
		refuse("no_password")
		return
	case !correct:
		refuse("wrong_password")
		return
	case user.Status != store.UserActive:
		refuse("account_disabled")
		return
	}
	if exception {
		// Answered like a wrong password, so the page does not say which
		// accounts an operator has allowed.
		allowed, err := s.identities.LocalSignInAllowed(ctx, user.ID)
		if err != nil {
			fail(err)
			return
		}
		if !allowed {
			refuse("local_sign_in_off")
			return
		}
	}
	token, current, err := s.sessions.StartWithPassword(ctx, user.ID, credential.ChangedAt)
	switch {
	case errors.Is(err, store.ErrCredentialChanged):
		refuse("wrong_password")
		return
	case errors.Is(err, store.ErrIdentityNotFound):
		refuse("account_disabled")
		return
	case err != nil:
		fail(err)
		return
	}
	// Access is given only if the sign-in is on record.
	err = s.recordSignIn(r, audit.EventSignInSucceeded, string(current.State), audit.Actor{Type: audit.ActorPerson, ID: user.ID}, map[string]any{"method": "local"})
	var view sessionView
	if err == nil {
		view, err = s.personView(r, current)
	}
	if err != nil {
		if endErr := s.sessions.End(ctx, current.Session.ID, "sign_in_failed"); endErr != nil {
			slog.Error("unfinished sign-in not ended", "error", endErr)
		}
		fail(err)
		return
	}
	try.succeeded()
	s.upgradePassword(ctx, credential, in.Password)
	connection := s.transport.Describe(r)
	s.endReplacedSession(r, connection)
	s.giveSession(w, connection, token, view)
}

// recordSignIn uses the audit catalogue, which keeps failed attempts visible to
// administrators only. It must never be given what a person typed.
func (s *Server) recordSignIn(r *http.Request, eventType, reason string, actor audit.Actor, details map[string]any) error {
	if s.audit == nil {
		return errors.New("no audit store")
	}
	spec, ok := audit.Lookup(eventType)
	if !ok {
		return fmt.Errorf("unknown audit event %q", eventType)
	}
	_, err := s.audit.Append(r.Context(), spec.Input(audit.Occurrence{
		Actor: actor, CorrelationID: correlationFromContext(r.Context()), Reason: reason, Details: details, Origin: s.requestOrigin(r),
	}))
	return err
}

// upgradePassword stores a stronger hash when the settings have been raised.
// The person is signed in either way.
func (s *Server) upgradePassword(ctx context.Context, credential store.PasswordCredential, value string) {
	if !s.hasher.Outdated(credential.Hash) {
		return
	}
	hash, err := s.hasher.Hash(ctx, value)
	if err == nil {
		err = s.identities.UpgradePasswordHash(ctx, credential.UserID, credential.Hash, hash)
	}
	if err != nil {
		slog.Error("password hash not upgraded", "error", err)
	}
}

// endReplacedSession ends the session this browser held before, because its
// cookie is about to be overwritten.
func (s *Server) endReplacedSession(r *http.Request, connection session.Connection) {
	token, err := session.Token(r, connection)
	if err != nil || token == "" {
		return
	}
	previous, err := s.sessions.Resolve(r.Context(), token)
	if err == nil {
		err = s.sessions.End(r.Context(), previous.Session.ID, "replaced")
	}
	if err != nil && !errors.Is(err, session.ErrUnknown) && !errors.Is(err, session.ErrEnded) {
		slog.Error("replaced session not ended", "error", err)
	}
}

func (s *Server) giveSession(w http.ResponseWriter, connection session.Connection, token string, view sessionView) {
	if err := session.SetCookies(w, connection, token); err != nil {
		refuseInsecure.write(w)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// handleReauthenticate opens the recent-authentication window again. A person
// with a second factor proves the password and a code together. The password
// alone is enough only for someone with no factor, and for a session that was
// opened with a recovery code, where the second factor is the thing that was lost.
func (s *Server) handleReauthenticate(w http.ResponseWriter, r *http.Request, c caller) {
	var in struct {
		Method     string          `json:"method"`
		Password   string          `json:"password"`
		Code       string          `json:"code"`
		Credential json.RawMessage `json:"credential"`
	}
	if !decodeAccess(w, r, &in) {
		return
	}
	if in.Method == "passkey" && present(in.Credential) && in.Password == "" && in.Code == "" {
		s.reauthenticateWithPasskey(w, r, c, in.Credential)
		return
	}
	ctx, user := r.Context(), c.session.User
	fail := func(err error) {
		slog.Error("reauthentication unavailable", "error", err)
		refuseUnavailable.write(w)
	}
	withCode := in.Method == "totp"
	valid := (in.Method == "password" && in.Code == "") || (withCode && mfa.ValidFormat(in.Code))
	if !valid || present(in.Credential) || !validPasswordField(in.Password) {
		refuseInvalidRequest.write(w)
		return
	}
	factors, err := s.identities.ListMFAFactors(ctx, user.ID)
	if err != nil {
		fail(err)
		return
	}
	enrolled := confirmedFactors(factors)
	switch {
	case withCode && len(enrolled) == 0:
		refuseInvalidRequest.write(w)
		return
	case !withCode && len(enrolled) > 0 && !c.session.Recovered:
		partialRefusals[session.MFARequired].write(w)
		return
	}
	connection := s.transport.Describe(r)
	held, err := session.Token(r, connection)
	if err != nil {
		refuseInsecure.write(w)
		return
	}
	// A password guess and, with it, a code guess are counted before either is
	// checked. The code limits are the ones for every second-factor attempt.
	rules := s.limits.Confirm(user.ID, c.session.Session.ID)
	if withCode {
		rules = append(rules, s.limits.MFA(user.ID, c.session.Session.ID)...)
	}
	try, ok := s.beginAttempt(w, r, rules)
	if !ok {
		return
	}
	_, correct, err := s.checkPassword(ctx, user.ID, in.Password)
	if err != nil {
		try.dropped()
		fail(err)
		return
	}
	if !correct {
		s.refusePassword(w, r, "session.reauthentication_failed", "Identity not confirmed")
		return
	}
	if withCode {
		if _, err := s.identities.UseTOTP(ctx, user.ID, store.TOTPVerify{Code: in.Code}); s.codeError(w, r, c, "totp", err, try) {
			return
		}
	}
	try.succeeded()
	method := "password"
	if withCode {
		method = "totp"
	}
	s.finishReauthentication(w, r, connection, held, method)
}

// finishReauthentication opens the recent window and replaces the cookie.
func (s *Server) finishReauthentication(w http.ResponseWriter, r *http.Request, connection session.Connection, held, method string) {
	ctx := r.Context()
	token, err := s.sessions.Reauthenticated(ctx, held)
	if errors.Is(err, session.ErrUnknown) || errors.Is(err, session.ErrEnded) {
		refuseExpired.write(w)
		return
	}
	if errors.Is(err, session.ErrMFAIncomplete) {
		partialRefusals[session.MFARequired].write(w)
		return
	}
	var view sessionView
	if err == nil {
		view, err = s.newSessionView(r, token)
	}
	if err != nil {
		slog.Error("reauthentication unavailable", "error", err)
		refuseUnavailable.write(w)
		return
	}
	s.logSecurity(ctx, "session.reauthenticated", audit.ResultSucceeded, method, "Identity confirmed")
	s.giveSession(w, connection, token, view)
}

type violation struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

type validationError struct {
	Error      string      `json:"error"`
	Code       string      `json:"code"`
	Violations []violation `json:"violations"`
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request, c caller) {
	var in struct {
		Current string `json:"current_password"`
		New     string `json:"new_password"`
	}
	if !decodeAccess(w, r, &in) {
		return
	}
	// A new password that is too long gets the field message below.
	if !validPasswordField(in.Current) || in.New == "" {
		refuseInvalidRequest.write(w)
		return
	}
	ctx, user := r.Context(), c.session.User
	fail := func(err error) {
		slog.Error("password change unavailable", "error", err)
		refuseUnavailable.write(w)
	}
	instance, err := s.identities.GetIdentityInstance(ctx)
	if err != nil {
		fail(err)
		return
	}
	credential, err := s.identities.GetPasswordCredential(ctx, user.ID)
	if !instance.LocalSignInEnabled || errors.Is(err, store.ErrIdentityNotFound) {
		refuseNoLocalSignIn.write(w)
		return
	}
	if err != nil {
		fail(err)
		return
	}
	if problem := password.Check(in.New, user.Username, user.Email); problem != "" {
		writeViolations(w, violation{Field: "new_password", Message: problem})
		return
	}
	try, ok := s.beginAttempt(w, r, s.limits.Confirm(user.ID, c.session.Session.ID))
	if !ok {
		return
	}
	correct, err := s.hasher.Verify(ctx, credential.Hash, in.Current)
	if err != nil || correct {
		defer try.settle(correct)
	}
	if err != nil {
		fail(err)
		return
	}
	if !correct {
		s.refusePassword(w, r, "account.password_change_failed", "Password change refused")
		return
	}
	hash, err := s.hasher.Hash(ctx, in.New)
	if err != nil {
		fail(err)
		return
	}
	connection := s.transport.Describe(r)
	held, err := session.Token(r, connection)
	if err != nil {
		refuseInsecure.write(w)
		return
	}
	token, err := s.sessions.ChangePassword(ctx, held, hash, credential.ChangedAt)
	switch {
	case errors.Is(err, store.ErrCredentialChanged):
		s.refusePassword(w, r, "account.password_change_failed", "Password change refused")
		return
	case errors.Is(err, session.ErrUnknown), errors.Is(err, session.ErrEnded):
		refuseExpired.write(w)
		return
	case err != nil:
		fail(err)
		return
	}
	s.logSecurity(ctx, "account.password_changed", audit.ResultSucceeded, "password_changed", "Password changed and other sessions ended")
	if err := session.SetCookies(w, connection, token); err != nil {
		refuseInsecure.write(w)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// refusePassword answers a signed-in person who gave the wrong password.
func (s *Server) refusePassword(w http.ResponseWriter, r *http.Request, event, summary string) {
	s.logSecurity(r.Context(), event, audit.ResultDenied, "wrong_password", summary)
	refuseCredentials.write(w)
}

// logSecurity records what the signed-in person did. The change has already
// happened or been refused, so a failed write is logged and not returned.
func (s *Server) logSecurity(ctx context.Context, event string, result audit.Result, reason, summary string) {
	if err := s.recordSecurity(ctx, event, result, reason, summary, requestActor(ctx), nil); err != nil {
		slog.Error("security event not audited", "event", event, "error", err)
	}
}

// recordSecurity must never be given what a person typed.
func (s *Server) recordSecurity(ctx context.Context, event string, result audit.Result, reason, summary string, actor audit.Actor, details map[string]any) error {
	if s.audit == nil {
		return errors.New("no audit store")
	}
	severity := audit.SeverityInfo
	if result != audit.ResultSucceeded {
		severity = audit.SeverityWarning
	}
	_, err := s.audit.Append(ctx, audit.Input{
		Type: event, Family: audit.FamilySecurity, Kind: audit.KindOutcome,
		Actor: actor, Source: "api", CorrelationID: correlationFromContext(ctx),
		Result: result, Severity: severity, Visibility: audit.VisibilitySummary,
		ReasonCode: reason, Summary: summary, Details: details,
	})
	return err
}
