package api

import (
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/password"
	"github.com/consize-oss/consize/internal/store"
)

var (
	refuseNoAccounts    = &refusal{http.StatusConflict, "feature_not_configured", "accounts need authentication turned on and PostgreSQL"}
	refuseSetupComplete = &refusal{http.StatusConflict, "setup_complete", "setup is already complete"}
	refuseBadLink       = &refusal{http.StatusBadRequest, "token_invalid", "this link or token is not valid"}
	refuseOldLink       = &refusal{http.StatusGone, "token_expired", "this link or token has expired"}
)

// readSetup decodes a setup request and refuses it once setup is complete.
// Completion is its own stored state, so removing people does not reopen it.
func (s *Server) readSetup(w http.ResponseWriter, r *http.Request, into any) bool {
	if !s.auth.Enabled() || s.sessions == nil {
		refuseNoAccounts.write(w)
		return false
	}
	if !s.decodePublic(w, r, into) {
		return false
	}
	instance, err := s.identities.GetIdentityInstance(r.Context())
	if err != nil {
		slog.Error("setup unavailable", "error", err)
		refuseUnavailable.write(w)
		return false
	}
	if instance.SetupCompletedAt != nil {
		refuseSetupComplete.write(w)
		return false
	}
	return true
}

// liveSetupToken finds a token that could still be used. Someone without a
// real token learns only that theirs is not valid.
func (s *Server) liveSetupToken(w http.ResponseWriter, r *http.Request, value string) (store.OneTimeToken, bool) {
	try, ok := s.beginAttempt(w, r, s.limits.Setup(s.source(r)))
	if !ok {
		return store.OneTimeToken{}, false
	}
	refuse := func(f *refusal) (store.OneTimeToken, bool) {
		s.recordRejectedSetup(r, f.code)
		f.write(w)
		return store.OneTimeToken{}, false
	}
	if raw, err := base64.RawURLEncoding.DecodeString(value); err != nil || len(raw) != 32 {
		refuseBadLink.write(w)
		return store.OneTimeToken{}, false
	}
	found, err := s.identities.GetOneTimeToken(r.Context(), store.PurposeSetup, store.HashOneTimeSecret(value))
	switch {
	case errors.Is(err, store.ErrIdentityNotFound):
		return refuse(refuseBadLink)
	case err != nil:
		try.dropped()
		slog.Error("setup unavailable", "error", err)
		refuseUnavailable.write(w)
		return store.OneTimeToken{}, false
	case found.UsedAt != nil:
		// Only finishing setup uses a setup token, so another request just did.
		try.dropped()
		refuseSetupComplete.write(w)
		return store.OneTimeToken{}, false
	case found.RevokedAt != nil:
		return refuse(refuseBadLink)
	case !found.ExpiresAt.After(s.now()):
		return refuse(refuseOldLink)
	}
	try.succeeded()
	return found, true
}

// recordRejectedSetup never changes the answer: the token stays rejected even
// if the event cannot be stored.
func (s *Server) recordRejectedSetup(r *http.Request, reason string) {
	if s.audit == nil {
		slog.Error("rejected setup token not audited", "error", "no audit store")
		return
	}
	rejected, _ := audit.Lookup(audit.EventSetupCodeRejected)
	if _, err := s.audit.Append(r.Context(), rejected.Input(audit.Occurrence{
		Actor:         audit.Actor{Type: "anonymous", ID: "anonymous"},
		CorrelationID: correlationFromContext(r.Context()), Reason: reason, Origin: s.requestOrigin(r),
	})); err != nil {
		slog.Error("rejected setup token not audited", "error", err)
	}
}

func (s *Server) handleVerifySetup(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
	}
	if !s.readSetup(w, r, &in) {
		return
	}
	if found, ok := s.liveSetupToken(w, r, in.Token); ok {
		writeJSON(w, http.StatusOK, struct {
			ExpiresAt time.Time `json:"expires_at"`
		}{found.ExpiresAt.UTC()})
	}
}

type setupResult struct {
	Username              string `json:"username"`
	VerificationEmailSent bool   `json:"verification_email_sent"`
}

// handleSetup creates the first administrator. It gives no session: the person
// signs in next and must set up MFA before anything else.
func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token    string `json:"token"`
		Username string `json:"username"`
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if !s.readSetup(w, r, &in) {
		return
	}
	// The token comes first, so nobody without one can use the field checks or
	// make the server hash passwords.
	if _, ok := s.liveSetupToken(w, r, in.Token); !ok {
		return
	}
	if problems := accountProblems(in.Username, in.Email, in.Password); len(problems) > 0 {
		writeViolations(w, problems...)
		return
	}
	ctx := audit.WithOrigin(r.Context(), s.requestOrigin(r))
	fail := func(err error) {
		slog.Error("setup unavailable", "error", err)
		refuseUnavailable.write(w)
	}
	hash, err := s.hasher.Hash(ctx, in.Password)
	if err != nil {
		fail(err)
		return
	}
	digest := store.HashOneTimeSecret(in.Token)
	user, err := s.identities.CreateFirstAdministrator(ctx, store.FirstAdministrator{SetupTokenHash: digest,
		Username: in.Username, Email: in.Email, PasswordHash: hash})
	switch {
	case errors.Is(err, store.ErrSetupCompleted):
		refuseSetupComplete.write(w)
	case errors.Is(err, store.ErrSingleUseInvalid):
		// It stopped being valid since the check above; say why.
		if _, ok := s.liveSetupToken(w, r, in.Token); ok {
			refuseBadLink.write(w)
		}
	case errors.Is(err, store.ErrIdentifierTaken):
		writeViolations(w, violation{Field: "username", Message: "this username or email address is already in use"})
	case err != nil:
		fail(err)
	default:
		// No email is sent until CON-105 adds it, so the address stays unverified.
		writeJSON(w, http.StatusCreated, setupResult{Username: user.Username})
	}
}

// accountProblems checks the fields of a new account.
func accountProblems(username, email, phrase string) []violation {
	var out []violation
	if _, _, err := store.NormalizeUsername(username); err != nil {
		out = append(out, violation{Field: "username", Message: "use 3 to 64 letters, digits, dots, underscores or hyphens, starting with a letter or digit"})
	}
	if _, _, err := store.NormalizeEmail(email); err != nil || utf8.RuneCountInString(email) > maxIdentifierLength {
		out = append(out, violation{Field: "email", Message: "enter a valid email address"})
	}
	if problem := password.Check(phrase, username, email); problem != "" {
		out = append(out, violation{Field: "password", Message: problem})
	}
	return out
}

func writeViolations(w http.ResponseWriter, problems ...violation) {
	writeJSON(w, http.StatusUnprocessableEntity, validationError{Error: "some fields need attention", Code: "validation_failed", Violations: problems})
}
