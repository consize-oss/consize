package api

import (
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"time"
	"unicode/utf8"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/email"
	"github.com/consize-oss/consize/internal/password"
	"github.com/consize-oss/consize/internal/store"
)

// Lifetimes set in ADR 0005.
const (
	verificationLinkLifetime = time.Hour
	resetLinkLifetime        = 30 * time.Minute
	// The pages the links open. The token travels in the fragment, which a
	// browser does not send to a server.
	verifyPage = "/verify-email"
	resetPage  = "/reset-password"
)

var (
	refuseNoLinks = &refusal{http.StatusConflict, "feature_not_configured", "email links are not available"}
	linkRefusals  = map[error]*refusal{
		store.ErrLinkInvalid: refuseBadLink,
		store.ErrLinkExpired: {http.StatusGone, "token_expired", "this link has expired; ask for a new one"},
		store.ErrLinkUsed:    {http.StatusGone, "token_used", "this link has already been used"},
	}
)

// canSendLinks reports whether a message with a link can be queued now. It
// writes the refusal when not.
func (s *Server) canSendLinks(w http.ResponseWriter, r *http.Request) bool {
	if s.emailLinks == nil || s.sessions == nil || !s.mailer.CanLink() {
		refuseNoLinks.write(w)
		return false
	}
	ready, err := s.mailer.CanQueue(r.Context())
	if err != nil {
		slog.Error("email unavailable", "error", err)
		refuseUnavailable.write(w)
		return false
	}
	if !ready {
		refuseNoLinks.write(w)
	}
	return ready
}

// sendLink issues a link for the account and queues the message that holds it.
func (s *Server) sendLink(ctx context.Context, purpose, userID string) error {
	secret, hash, err := store.NewOneTimeSecret()
	if err != nil {
		return err
	}
	page, lifetime := verifyPage, verificationLinkLifetime
	content := email.Content{Subject: "Verify your email address",
		Lines:       []string{"Confirm that this address belongs to your Consize account."},
		ButtonLabel: "Verify address",
		Unexpected:  "If you did not expect this, you can ignore it."}
	if purpose == store.PurposeReset {
		page, lifetime = resetPage, resetLinkLifetime
		content = email.Content{Subject: "Reset your password",
			Lines:       []string{"Someone asked to reset the password of your Consize account."},
			ButtonLabel: "Choose a new password",
			Unexpected:  "If you did not ask for this, ignore it. Your password has not changed."}
	}
	if content.Link, err = s.mailer.Link(page, url.Values{"token": {secret}}.Encode()); err != nil {
		return err
	}
	user, token, err := s.emailLinks.IssueEmailLink(ctx, purpose, userID, hash, lifetime)
	if err != nil {
		return err
	}
	content.Expires = token.ExpiresAt
	return s.mailer.Queue(ctx, purpose+"-"+token.ID, purpose, user.Email, content)
}

func (s *Server) handleSendVerification(w http.ResponseWriter, r *http.Request, c caller) {
	if !s.canSendLinks(w, r) {
		return
	}
	user := c.session.User
	if user.Email == "" || user.EmailVerifiedAt != nil {
		writeConflict(w, http.StatusConflict, "feature_not_configured", "there is no unverified address on this account")
		return
	}
	// Every request counts, because each can send a message.
	if _, ok := s.beginAttempt(w, r, s.limits.OwnEmail(user.ID, s.source(r))); !ok {
		return
	}
	if err := s.sendLink(r.Context(), store.PurposeEmailVerification, user.ID); err != nil {
		slog.Error("verification email not queued", "error", err)
		refuseUnavailable.write(w)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) handleResetRequest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var in struct {
		Identifier string `json:"identifier"`
	}
	if !s.canSendLinks(w, r) || !s.decodePublic(w, r, &in) {
		return
	}
	if in.Identifier == "" || utf8.RuneCountInString(in.Identifier) > maxIdentifierLength {
		refuseInvalidRequest.write(w)
		return
	}
	instance, err := s.identities.GetIdentityInstance(r.Context())
	if err != nil {
		slog.Error("password reset unavailable", "error", err)
		refuseUnavailable.write(w)
		return
	}
	if !instance.LocalSignInEnabled {
		refuseNoLocalSignIn.write(w)
		return
	}
	// Counted before the account is looked up, so an unknown one is treated the
	// same way.
	if _, ok := s.beginAttempt(w, r, s.limits.Email(store.AttemptIdentifier(in.Identifier), s.source(r))); !ok {
		return
	}
	// The lookup and the sending happen after the response, so its time says
	// nothing about the account. A full queue is refused for everyone alike.
	select {
	case s.resetSlots <- struct{}{}:
	default:
		refuseUnavailable.write(w)
		return
	}
	ctx := audit.WithOrigin(context.WithoutCancel(r.Context()), s.requestOrigin(r))
	ctx = audit.WithActor(ctx, audit.Actor{Type: "anonymous", ID: "anonymous"})
	s.background.Add(1)
	go func() {
		defer func() { <-s.resetSlots; s.background.Done() }()
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		user, err := s.identities.FindUser(ctx, in.Identifier)
		if err == nil {
			err = s.sendLink(ctx, store.PurposeReset, user.ID)
		}
		if err != nil && !errors.Is(err, store.ErrIdentityNotFound) {
			slog.Error("password reset email not queued", "error", err)
		}
	}()
	w.WriteHeader(http.StatusAccepted)
}

// openLink reads a token, applies the link limits and says who it is for.
func (s *Server) openLink(w http.ResponseWriter, r *http.Request, purpose, value string) (store.User, []byte, *attempt, bool) {
	if value == "" || len(value) > 512 {
		refuseInvalidRequest.write(w)
		return store.User{}, nil, nil, false
	}
	hash := store.HashOneTimeSecret(value)
	try, ok := s.beginAttempt(w, r, s.limits.Link(hex.EncodeToString(hash), s.source(r)))
	if !ok {
		return store.User{}, nil, nil, false
	}
	user, err := s.emailLinks.CheckEmailLink(r.Context(), purpose, hash)
	if err != nil {
		s.refuseLink(w, try, err)
		return store.User{}, nil, nil, false
	}
	return user, hash, try, true
}

// refuseLink answers a failed use of a link. A bad link stays counted.
func (s *Server) refuseLink(w http.ResponseWriter, try *attempt, err error) {
	for known, refused := range linkRefusals {
		if errors.Is(err, known) {
			refused.write(w)
			return
		}
	}
	try.dropped()
	slog.Error("email link unavailable", "error", err)
	refuseUnavailable.write(w)
}

func (s *Server) handleVerifyEmail(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.emailLinks == nil || s.sessions == nil {
		refuseBadLink.write(w)
		return
	}
	var in struct {
		Token string `json:"token"`
	}
	if !s.decodePublic(w, r, &in) {
		return
	}
	_, hash, try, ok := s.openLink(w, r, store.PurposeEmailVerification, in.Token)
	if !ok {
		return
	}
	if err := s.emailLinks.VerifyEmailWithLink(audit.WithOrigin(r.Context(), s.requestOrigin(r)), hash); err != nil {
		s.refuseLink(w, try, err)
		return
	}
	try.succeeded()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleResetComplete(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.emailLinks == nil || s.sessions == nil {
		refuseBadLink.write(w)
		return
	}
	var in struct {
		Token string `json:"token"`
		New   string `json:"new_password"`
	}
	if !s.decodePublic(w, r, &in) {
		return
	}
	if in.New == "" {
		refuseInvalidRequest.write(w)
		return
	}
	ctx := audit.WithOrigin(r.Context(), s.requestOrigin(r))
	fail := func(err error) {
		slog.Error("password reset unavailable", "error", err)
		refuseUnavailable.write(w)
	}
	instance, err := s.identities.GetIdentityInstance(ctx)
	if err != nil {
		fail(err)
		return
	}
	if !instance.LocalSignInEnabled {
		refuseNoLocalSignIn.write(w)
		return
	}
	user, hash, try, ok := s.openLink(w, r, store.PurposeReset, in.Token)
	if !ok {
		return
	}
	if problem := password.Check(in.New, user.Username, user.Email); problem != "" {
		// The link is good, so nothing was guessed.
		try.dropped()
		writeViolations(w, violation{Field: "new_password", Message: problem})
		return
	}
	hashed, err := s.hasher.Hash(ctx, in.New)
	if err != nil {
		try.dropped()
		fail(err)
		return
	}
	user, err = s.emailLinks.ResetPasswordWithLink(ctx, hash, hashed)
	if err != nil {
		s.refuseLink(w, try, err)
		return
	}
	try.succeeded()
	// The password has changed whether or not the notice can be sent.
	if err := s.mailer.Queue(context.WithoutCancel(ctx), "reset-done-"+hex.EncodeToString(hash[:16]), "security_notice", user.Email, email.Content{
		Subject:    "Your password was reset",
		Lines:      []string{"The password of your Consize account was reset, and you were signed out everywhere."},
		Unexpected: "If this was not you, tell your Consize administrator now.",
	}); err != nil && !errors.Is(err, email.ErrNotConfigured) {
		slog.Error("password reset notice not queued", "error", err)
	}
	w.WriteHeader(http.StatusNoContent)
}
