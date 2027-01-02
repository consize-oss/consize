package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/mfa"
	"github.com/consize-oss/consize/internal/passkey"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/store"
)

const (
	// totpIssuer is the name an authenticator app shows above the account.
	totpIssuer = "Consize"
	// maxFactorLabel is the longest name a person can give a factor.
	maxFactorLabel = 128
)

var (
	// A wrong, used, expired or unknown code all get this answer, so the reply
	// never says which part was wrong.
	refuseMFACode       = &refusal{http.StatusUnauthorized, "mfa_code_invalid", "the code is not correct"}
	refuseNoChallenge   = &refusal{http.StatusForbidden, "permission_denied", "multi-factor sign-in is not in progress for this session"}
	refuseLastFactor    = &refusal{http.StatusConflict, "last_factor_required", "a person with this role must keep at least one second factor"}
	refuseNoSuchFactor  = &refusal{http.StatusNotFound, "not_found", "no such factor"}
	refuseNoFactorToUse = partialRefusals[session.MFAEnrolmentRequired]
)

type factorView struct {
	ID         string     `json:"id"`
	Type       string     `json:"type"`
	Label      string     `json:"label"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	// Usable is false for a passkey that belongs to another address.
	Usable bool `json:"usable"`
}

func (s *Server) viewFactor(f store.MFAFactor) factorView {
	return factorView{ID: f.ID, Type: f.Type, Label: f.Label, CreatedAt: f.CreatedAt, LastUsedAt: f.LastUsedAt, Usable: f.Works(s.passkeys.Host())}
}

// confirmedFactors are the factors that can answer a sign-in. One that was
// started and never confirmed is not listed and does not count.
func confirmedFactors(factors []store.MFAFactor) []store.MFAFactor {
	var out []store.MFAFactor
	for _, f := range factors {
		if f.ConfirmedAt != nil {
			out = append(out, f)
		}
	}
	return out
}

// unavailable logs a failure and answers with the generic refusal. The detail
// stays in the log and never reaches the caller.
func unavailable(w http.ResponseWriter, what string, err error) {
	slog.Error(what, "error", err)
	refuseUnavailable.write(w)
}

// recordEvent writes a catalogued event. It returns the error, so a caller that
// must not grant access without the record can stop.
func (s *Server) recordEvent(ctx context.Context, event string, actor audit.Actor, reason string, details map[string]any) error {
	if s.audit == nil {
		return errors.New("no audit store")
	}
	spec, ok := audit.Lookup(event)
	if !ok {
		return errors.New("unknown audit event " + event)
	}
	_, err := s.audit.Append(ctx, spec.Input(audit.Occurrence{
		Actor: actor, CorrelationID: correlationFromContext(ctx), Reason: reason, Details: details, Origin: audit.OriginFromContext(ctx),
	}))
	return err
}

// logEvent records what has already happened or been refused, so a failed write
// is logged and not returned.
func (s *Server) logEvent(ctx context.Context, event, reason string, details map[string]any) {
	if err := s.recordEvent(ctx, event, requestActor(ctx), reason, details); err != nil {
		slog.Error("security event not audited", "event", event, "error", err)
	}
}

// beginCodeAttempt counts a second-factor attempt before the code is looked at,
// or answers the request. The limits are CON-94's, in docs/engineering/attempt-limits.md.
func (s *Server) beginCodeAttempt(w http.ResponseWriter, r *http.Request, c caller) (*attempt, bool) {
	return s.beginAttempt(w, r, s.limits.MFA(c.session.User.ID, c.session.Session.ID))
}

// rejectCode answers a code that was not accepted. The attempt stays counted.
// A sign-in that has used the last attempt its rules allow is ended, so that the
// person starts again from the password.
func (s *Server) rejectCode(w http.ResponseWriter, r *http.Request, c caller, method, reason string, try *attempt) {
	ctx := r.Context()
	s.logEvent(ctx, audit.EventSignInMFAFailed, reason, map[string]any{"method": method})
	if try.last && c.session.State == session.MFARequired {
		if err := s.sessions.End(ctx, c.session.Session.ID, "mfa_attempts"); err != nil {
			slog.Error("sign-in not ended after its last attempt", "error", err)
		}
	}
	if method == "passkey" {
		refusePasskey.write(w)
		return
	}
	refuseMFACode.write(w)
}

// codeError turns what the store says about a code into an answer. It returns
// true if the request has been answered. Only a code that was wrong stays counted.
func (s *Server) codeError(w http.ResponseWriter, r *http.Request, c caller, method string, err error, try *attempt) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, store.ErrCodeRejected), errors.Is(err, store.ErrRecoveryCodeUsed):
		s.rejectCode(w, r, c, method, "wrong_code", try)
	case errors.Is(err, store.ErrKeyMissing), errors.Is(err, store.ErrKeyWrong):
		// Not the person's mistake, and not something to tell them in detail.
		try.dropped()
		unavailable(w, "the identity secret key does not open the stored second factors", err)
	default:
		try.dropped()
		unavailable(w, "second factor check failed", err)
	}
	return true
}

// newSessionView is the session a person holds after the token changed.
func (s *Server) newSessionView(r *http.Request, token string) (sessionView, error) {
	current, err := s.sessions.Resolve(r.Context(), token)
	if err != nil {
		return sessionView{}, err
	}
	return s.personView(r, current)
}

// rotationError answers a failed change of token, true if it did.
func rotationError(w http.ResponseWriter, what string, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, session.ErrUnknown), errors.Is(err, session.ErrEnded):
		refuseExpired.write(w)
	default:
		unavailable(w, what, err)
	}
	return true
}

func (s *Server) handleListFactors(w http.ResponseWriter, r *http.Request, c caller) {
	ctx, user := r.Context(), c.session.User
	factors, err := s.identities.ListMFAFactors(ctx, user.ID)
	var codes []store.RecoveryCode
	if err == nil {
		codes, err = s.identities.ListUnusedRecoveryCodes(ctx, user.ID)
	}
	if err != nil {
		unavailable(w, "factors unavailable", err)
		return
	}
	out := struct {
		Factors                []factorView `json:"factors"`
		RecoveryCodesRemaining int          `json:"recovery_codes_remaining"`
		MFARequired            bool         `json:"mfa_required"`
	}{Factors: []factorView{}, RecoveryCodesRemaining: len(codes), MFARequired: session.NeedsMFA(user)}
	for _, f := range confirmedFactors(factors) {
		out.Factors = append(out.Factors, s.viewFactor(f))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleStartTOTP(w http.ResponseWriter, r *http.Request, c caller) {
	ctx, user := r.Context(), c.session.User
	secret, err := mfa.NewSecret()
	if err != nil {
		unavailable(w, "no random source for a TOTP secret", err)
		return
	}
	factor, err := s.identities.StartTOTPEnrolment(ctx, user.ID, secret)
	switch {
	case errors.Is(err, store.ErrTooManyFactors):
		writeValidation(w, "factors", "this account already has the most factors allowed, remove one first")
		return
	case errors.Is(err, store.ErrKeyMissing):
		unavailable(w, "TOTP cannot be set up because no identity secret key is configured", err)
		return
	case err != nil:
		unavailable(w, "TOTP enrolment not started", err)
		return
	}
	// The secret and the QR value leave the server here and nowhere else.
	writeJSON(w, http.StatusCreated, struct {
		EnrolmentID string `json:"enrolment_id"`
		Secret      string `json:"secret"`
		OTPAuthURI  string `json:"otpauth_uri"`
	}{factor.ID, mfa.EncodeSecret(secret), mfa.ProvisioningURI(totpIssuer, mfa.Account(user.Username), secret)})
}

func writeValidation(w http.ResponseWriter, field, message string) {
	writeJSON(w, http.StatusUnprocessableEntity, validationError{Error: "some fields need attention", Code: "validation_failed",
		Violations: []violation{{Field: field, Message: message}}})
}

func (s *Server) handleConfirmTOTP(w http.ResponseWriter, r *http.Request, c caller) {
	var in struct {
		EnrolmentID string `json:"enrolment_id"`
		Code        string `json:"code"`
		Label       string `json:"label"`
	}
	if !decodeAccess(w, r, &in) {
		return
	}
	if in.EnrolmentID == "" || len(in.EnrolmentID) > 64 || !mfa.ValidFormat(in.Code) {
		refuseInvalidRequest.write(w)
		return
	}
	if n := utf8.RuneCountInString(in.Label); n < 1 || n > maxFactorLabel {
		writeValidation(w, "label", "give the factor a name of 1 to 128 characters")
		return
	}
	ctx, user := r.Context(), c.session.User
	connection := s.transport.Describe(r)
	held, err := session.Token(r, connection)
	if err != nil {
		refuseInsecure.write(w)
		return
	}
	try, ok := s.beginCodeAttempt(w, r, c)
	if !ok {
		return
	}
	codes, hashes, err := newRecoverySet()
	if err != nil {
		try.dropped()
		unavailable(w, "no random source for recovery codes", err)
		return
	}
	factor, first, err := s.identities.ConfirmTOTPEnrolment(ctx, store.ConfirmTOTP{
		UserID: user.ID, FactorID: in.EnrolmentID, Code: in.Code, Label: in.Label, RecoveryCodes: hashes, KeepSessionID: c.session.Session.ID,
	})
	switch {
	case errors.Is(err, store.ErrIdentityNotFound):
		try.dropped()
		writeValidation(w, "enrolment_id", "this setup was not found or has expired, start again")
		return
	case errors.Is(err, store.ErrTooManyFactors):
		try.dropped()
		writeValidation(w, "factors", "this account already has the most factors allowed, remove one first")
		return
	case errors.Is(err, store.ErrInvalidIdentityInput):
		try.dropped()
		writeValidation(w, "label", "the name cannot be used")
		return
	case s.codeError(w, r, c, "totp", err, try):
		return
	}
	try.succeeded()
	if !first {
		codes = nil
	}
	s.finishEnrolment(w, r, connection, held, http.StatusOK, factor, codes)
}

// finishEnrolment opens the session after a factor was added. Recovery codes
// come with the first factor only, and nothing keeps a copy.
func (s *Server) finishEnrolment(w http.ResponseWriter, r *http.Request, connection session.Connection, held string, status int, factor store.MFAFactor, codes []string) {
	token, err := s.sessions.EnrolmentConfirmed(r.Context(), held)
	if rotationError(w, "session not updated after a factor was confirmed", err) {
		return
	}
	view, err := s.newSessionView(r, token)
	if err != nil {
		unavailable(w, "session unavailable after a factor was confirmed", err)
		return
	}
	result := struct {
		Factor        factorView  `json:"factor"`
		Session       sessionView `json:"session"`
		RecoveryCodes []string    `json:"recovery_codes,omitempty"`
	}{Factor: s.viewFactor(factor), Session: view, RecoveryCodes: codes}
	if err := session.SetCookies(w, connection, token); err != nil {
		refuseInsecure.write(w)
		return
	}
	writeJSON(w, status, result)
}

// newRecoverySet makes a set of codes and the hashes that are stored for them.
func newRecoverySet() ([]string, []store.RecoveryCodeHash, error) {
	codes, hashes, err := mfa.NewRecoverySet(mfa.RecoveryCodeCount)
	if err != nil {
		return nil, nil, err
	}
	out := make([]store.RecoveryCodeHash, len(hashes))
	for i, h := range hashes {
		out[i] = store.RecoveryCodeHash{Salt: h.Salt, Hash: h.Hash}
	}
	return codes, out, nil
}

func (s *Server) handleRenameFactor(w http.ResponseWriter, r *http.Request, c caller) {
	var in struct {
		Label string `json:"label"`
	}
	if !decodeAccess(w, r, &in) {
		return
	}
	if n := utf8.RuneCountInString(in.Label); n < 1 || n > maxFactorLabel {
		writeValidation(w, "label", "give the factor a name of 1 to 128 characters")
		return
	}
	factor, err := s.identities.RenameMFAFactor(r.Context(), c.session.User.ID, r.PathValue("id"), in.Label)
	switch {
	case errors.Is(err, store.ErrIdentityNotFound):
		refuseNoSuchFactor.write(w)
	case errors.Is(err, store.ErrInvalidIdentityInput):
		writeValidation(w, "label", "the name cannot be used")
	case err != nil:
		unavailable(w, "factor not renamed", err)
	default:
		writeJSON(w, http.StatusOK, s.viewFactor(factor))
	}
}

func (s *Server) handleRemoveFactor(w http.ResponseWriter, r *http.Request, c caller) {
	ctx := r.Context()
	err := s.identities.RemoveMFAFactor(ctx, c.session.User.ID, r.PathValue("id"), c.session.Session.ID)
	switch {
	case errors.Is(err, store.ErrIdentityNotFound):
		refuseNoSuchFactor.write(w)
	case errors.Is(err, store.ErrLastFactor):
		s.logEvent(ctx, audit.EventAccessDenied, "last_factor", map[string]any{"operation": "remove_mfa_factor"})
		refuseLastFactor.write(w)
	case err != nil:
		unavailable(w, "factor not removed", err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) handleNewRecoveryCodes(w http.ResponseWriter, r *http.Request, c caller) {
	ctx, user := r.Context(), c.session.User
	factors, err := s.identities.ListMFAFactors(ctx, user.ID)
	if err != nil {
		unavailable(w, "factors unavailable", err)
		return
	}
	// Codes stand in for a factor, so there must be one to stand in for.
	if len(confirmedFactors(factors)) == 0 {
		refuseNoFactorToUse.write(w)
		return
	}
	codes, hashes, err := newRecoverySet()
	if err != nil {
		unavailable(w, "no random source for recovery codes", err)
		return
	}
	if _, err := s.identities.ReplaceRecoveryCodes(ctx, user.ID, hashes); err != nil {
		unavailable(w, "recovery codes not replaced", err)
		return
	}
	writeJSON(w, http.StatusCreated, struct {
		RecoveryCodes []string `json:"recovery_codes"`
	}{codes})
}

func (s *Server) handleChallenge(w http.ResponseWriter, r *http.Request, c caller) {
	var in struct {
		Method     string          `json:"method"`
		Code       string          `json:"code"`
		Credential json.RawMessage `json:"credential"`
	}
	if !decodeAccess(w, r, &in) {
		return
	}
	withPasskey := in.Method == "passkey"
	valid := in.Method == "totp" && !present(in.Credential) && mfa.ValidFormat(in.Code) || withPasskey && present(in.Credential) && in.Code == ""
	if !valid {
		refuseInvalidRequest.write(w)
		return
	}
	var site *passkey.Site
	if withPasskey {
		var ok bool
		if site, ok = s.needPasskeySite(w, r); !ok {
			return
		}
	}
	ctx, user := r.Context(), c.session.User
	connection := s.transport.Describe(r)
	held, err := session.Token(r, connection)
	if err != nil {
		refuseInsecure.write(w)
		return
	}
	try, ok := s.beginCodeAttempt(w, r, c)
	if !ok {
		return
	}
	if withPasskey {
		if !s.checkPasskey(w, r, c, site, store.PasskeySignIn, in.Credential, try) {
			return
		}
	} else if _, err := s.identities.UseTOTP(ctx, user.ID, store.TOTPVerify{Code: in.Code}); s.codeError(w, r, c, "totp", err, try) {
		return
	}
	try.succeeded()
	// Access is given only if the sign-in is on record.
	if err := s.recordEvent(ctx, audit.EventSignInSucceeded, requestActor(ctx), in.Method, map[string]any{"method": in.Method}); err != nil {
		unavailable(w, "second factor not audited", err)
		return
	}
	token, err := s.sessions.CompleteMFA(ctx, held)
	if rotationError(w, "session not completed after the second factor", err) {
		return
	}
	s.finishSession(w, r, connection, token)
}

// finishSession sends the new token and the session it opens.
func (s *Server) finishSession(w http.ResponseWriter, r *http.Request, connection session.Connection, token string) {
	view, err := s.newSessionView(r, token)
	if err != nil {
		unavailable(w, "session unavailable", err)
		return
	}
	s.giveSession(w, connection, token, view)
}

func (s *Server) handleRecoveryCode(w http.ResponseWriter, r *http.Request, c caller) {
	var in struct {
		Code string `json:"code"`
	}
	if !decodeAccess(w, r, &in) {
		return
	}
	if n := len(in.Code); n < 8 || n > 64 {
		refuseInvalidRequest.write(w)
		return
	}
	ctx, user := r.Context(), c.session.User
	connection := s.transport.Describe(r)
	held, err := session.Token(r, connection)
	if err != nil {
		refuseInsecure.write(w)
		return
	}
	// The password was checked to reach this session, so a recovery code is
	// only ever accepted after the password.
	try, ok := s.beginCodeAttempt(w, r, c)
	if !ok {
		return
	}
	stored, err := s.identities.ListUnusedRecoveryCodes(ctx, user.ID)
	if err != nil {
		try.dropped()
		unavailable(w, "recovery codes unavailable", err)
		return
	}
	candidates := make([]mfa.Candidate, len(stored))
	for i, code := range stored {
		candidates[i] = mfa.Candidate{ID: code.ID, Salt: code.Salt, Hash: code.Hash}
	}
	id, matched := mfa.MatchRecoveryCode(in.Code, candidates)
	if !matched {
		s.rejectCode(w, r, c, "recovery_code", "wrong_code", try)
		return
	}
	// One statement uses the code up, so of two requests with the same code only
	// one gets past here. The store records the use in the same transaction.
	if err := s.identities.UseRecoveryCode(ctx, id); s.codeError(w, r, c, "recovery_code", err, try) {
		return
	}
	try.succeeded()
	if err := s.recordEvent(ctx, audit.EventSignInSucceeded, requestActor(ctx), "recovery_code", map[string]any{"method": "recovery_code"}); err != nil {
		unavailable(w, "recovery sign-in not audited", err)
		return
	}
	token, err := s.sessions.RecoveryUsed(ctx, held)
	if rotationError(w, "session not updated after a recovery code", err) {
		return
	}
	s.finishSession(w, r, connection, token)
}
