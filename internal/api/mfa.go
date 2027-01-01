package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/mfa"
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
}

func viewFactor(f store.MFAFactor) factorView {
	return factorView{ID: f.ID, Type: f.Type, Label: f.Label, CreatedAt: f.CreatedAt, LastUsedAt: f.LastUsedAt}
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

// writeThrottled answers a person who has tried too many codes.
func writeThrottled(w http.ResponseWriter, wait time.Duration, message string) {
	seconds := int(wait.Round(time.Second) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	writeConflict(w, http.StatusTooManyRequests, "rate_limited", message)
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

// reserveAttempt counts a second-factor attempt before the code is looked at.
// It answers the request itself and returns false when the attempt is not allowed.
//
// Two limits apply, both in the database so they hold across requests and
// servers: a few tries per sign-in, after which the session ends, and a larger
// number per person over all their sign-ins. A later rate limiter may add
// stricter rules in front of these; these stay as the floor.
func (s *Server) reserveAttempt(w http.ResponseWriter, r *http.Request, c caller, method string) bool {
	ctx := r.Context()
	wait, err := s.identities.ReserveMFAAttempt(ctx, c.session.User.ID, c.session.Session.ID)
	switch {
	case err == nil:
		return true
	case errors.Is(err, store.ErrMFAThrottled):
		s.logEvent(ctx, audit.EventSignInRateLimited, "mfa_person_limit", map[string]any{"method": method})
		writeThrottled(w, wait, "too many codes were tried, wait before trying again")
	case errors.Is(err, store.ErrMFAAttemptsExhausted):
		s.logEvent(ctx, audit.EventSignInRateLimited, "mfa_session_limit", map[string]any{"method": method})
		session.ClearCookies(w, s.transport.Describe(r))
		writeThrottled(w, time.Second, "too many codes were tried, sign in again")
	case errors.Is(err, store.ErrIdentityNotFound):
		refuseExpired.write(w)
	default:
		unavailable(w, "second-factor attempt not counted", err)
	}
	return false
}

// giveBack returns the attempt that a correct code used.
func (s *Server) giveBack(ctx context.Context, userID string) {
	if err := s.identities.SettleMFAAttempt(ctx, userID); err != nil {
		slog.Error("second-factor attempt not returned", "error", err)
	}
}

// rejectCode answers a code that was not accepted.
func (s *Server) rejectCode(w http.ResponseWriter, r *http.Request, method, reason string) {
	s.logEvent(r.Context(), audit.EventSignInMFAFailed, reason, map[string]any{"method": method})
	refuseMFACode.write(w)
}

// codeError turns what the store says about a code into an answer. It returns
// true if the request has been answered.
func (s *Server) codeError(w http.ResponseWriter, r *http.Request, method string, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, store.ErrCodeRejected), errors.Is(err, store.ErrRecoveryCodeUsed):
		s.rejectCode(w, r, method, "wrong_code")
	case errors.Is(err, store.ErrKeyMissing), errors.Is(err, store.ErrKeyWrong):
		// Not the person's mistake, and not something to tell them in detail.
		unavailable(w, "the identity secret key does not open the stored second factors", err)
	default:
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
		out.Factors = append(out.Factors, viewFactor(f))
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
	if !s.reserveAttempt(w, r, c, "totp") {
		return
	}
	codes, hashes, err := newRecoverySet()
	if err != nil {
		unavailable(w, "no random source for recovery codes", err)
		return
	}
	factor, first, err := s.identities.ConfirmTOTPEnrolment(ctx, store.ConfirmTOTP{
		UserID: user.ID, FactorID: in.EnrolmentID, Code: in.Code, Label: in.Label, RecoveryCodes: hashes, KeepSessionID: c.session.Session.ID,
	})
	switch {
	case errors.Is(err, store.ErrIdentityNotFound):
		writeValidation(w, "enrolment_id", "this setup was not found or has expired, start again")
		return
	case errors.Is(err, store.ErrTooManyFactors):
		writeValidation(w, "factors", "this account already has the most factors allowed, remove one first")
		return
	case errors.Is(err, store.ErrInvalidIdentityInput):
		writeValidation(w, "label", "the name cannot be used")
		return
	case s.codeError(w, r, "totp", err):
		return
	}
	s.giveBack(ctx, user.ID)
	token, err := s.sessions.EnrolmentConfirmed(ctx, held)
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
	}{Factor: viewFactor(factor), Session: view}
	if first {
		// Shown once, with the first factor. Nothing keeps a copy.
		result.RecoveryCodes = codes
	}
	if err := session.SetCookies(w, connection, token); err != nil {
		refuseInsecure.write(w)
		return
	}
	writeJSON(w, http.StatusOK, result)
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
		writeJSON(w, http.StatusOK, viewFactor(factor))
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
		Method     string         `json:"method"`
		Code       string         `json:"code"`
		Credential map[string]any `json:"credential"`
	}
	if !decodeAccess(w, r, &in) {
		return
	}
	// Passkeys are added by their own work; until then only TOTP is answered.
	if in.Method != "totp" || in.Credential != nil || !mfa.ValidFormat(in.Code) {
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
	if !s.reserveAttempt(w, r, c, "totp") {
		return
	}
	if _, err := s.identities.UseTOTP(ctx, user.ID, store.TOTPVerify{Code: in.Code}); s.codeError(w, r, "totp", err) {
		return
	}
	s.giveBack(ctx, user.ID)
	// Access is given only if the sign-in is on record.
	if err := s.recordEvent(ctx, audit.EventSignInSucceeded, requestActor(ctx), "totp", map[string]any{"method": "totp"}); err != nil {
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
	if !s.reserveAttempt(w, r, c, "recovery_code") {
		return
	}
	stored, err := s.identities.ListUnusedRecoveryCodes(ctx, user.ID)
	if err != nil {
		unavailable(w, "recovery codes unavailable", err)
		return
	}
	candidates := make([]mfa.Candidate, len(stored))
	for i, code := range stored {
		candidates[i] = mfa.Candidate{ID: code.ID, Salt: code.Salt, Hash: code.Hash}
	}
	id, matched := mfa.MatchRecoveryCode(in.Code, candidates)
	if !matched {
		s.rejectCode(w, r, "recovery_code", "wrong_code")
		return
	}
	// One statement uses the code up, so of two requests with the same code only
	// one gets past here. The store records the use in the same transaction.
	if err := s.identities.UseRecoveryCode(ctx, id); s.codeError(w, r, "recovery_code", err) {
		return
	}
	s.giveBack(ctx, user.ID)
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
