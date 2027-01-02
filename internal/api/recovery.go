package api

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/password"
	"github.com/consize-oss/consize/internal/store"
)

// handleCompletePasswordReset spends a one-time reset value and sets a new
// password. The operator's recovery command is the only thing that issues one
// today; CON-105 adds the emailed request. It gives no session: the person
// signs in next, and still meets their second factor, or must set one up.
func (s *Server) handleCompletePasswordReset(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.auth.Enabled() || s.sessions == nil {
		refuseNoAccounts.write(w)
		return
	}
	var in struct {
		Token    string `json:"token"`
		Password string `json:"password"`
	}
	if !s.decodePublic(w, r, &in) {
		return
	}
	// The same check as for any token: a value that cannot be one is refused
	// without touching the database.
	if raw, err := base64.RawURLEncoding.DecodeString(in.Token); err != nil || len(raw) != 32 || !validPasswordField(in.Password) {
		refuseBadLink.write(w)
		return
	}
	digest := store.HashOneTimeSecret(in.Token)
	try, ok := s.beginAttempt(w, r, s.limits.Link(hex.EncodeToString(digest), s.source(r)))
	if !ok {
		return
	}
	ctx := audit.WithOrigin(r.Context(), s.requestOrigin(r))
	fail := func(err error) {
		try.dropped()
		slog.Error("password reset unavailable", "error", err)
		refuseUnavailable.write(w)
	}
	found, err := s.identities.GetOneTimeToken(ctx, store.PurposeReset, digest)
	switch {
	case errors.Is(err, store.ErrIdentityNotFound):
		refuseBadLink.write(w)
		return
	case err != nil:
		fail(err)
		return
	case found.UsedAt != nil || found.RevokedAt != nil:
		refuseBadLink.write(w)
		return
	case !found.ExpiresAt.After(s.now()):
		refuseOldLink.write(w)
		return
	}
	// A valid value: what follows is not a guess at it.
	try.succeeded()
	user, err := s.identities.GetUser(ctx, found.UserID)
	if err != nil {
		slog.Error("password reset unavailable", "error", err)
		refuseUnavailable.write(w)
		return
	}
	if problem := password.Check(in.Password, user.Username, user.Email); problem != "" {
		writeViolations(w, violation{Field: "password", Message: problem})
		return
	}
	hash, err := s.hasher.Hash(ctx, in.Password)
	if err != nil {
		slog.Error("password reset unavailable", "error", err)
		refuseUnavailable.write(w)
		return
	}
	reset, err := s.identities.CompletePasswordReset(ctx, digest, hash)
	switch {
	case errors.Is(err, store.ErrSingleUseInvalid):
		refuseBadLink.write(w)
	case err != nil:
		slog.Error("password reset unavailable", "error", err)
		refuseUnavailable.write(w)
	default:
		s.notify(ctx, reset.ID, "Your password was reset",
			"The password on your Consize account was set with a reset link, and every session was ended.")
		w.WriteHeader(http.StatusNoContent)
	}
}

var refuseNoNotice = &refusal{http.StatusNotFound, "not_found", "no such notice"}

// noticeView is shown to an Instance administrator after a recovery. It says
// which account was restored and what was done, never the reason or a value.
type noticeView struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	Account   string    `json:"account"`
	Actions   []string  `json:"actions"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Server) noticesFor(r *http.Request, userID string) ([]noticeView, error) {
	notices, err := s.identities.ListAdministratorNotices(r.Context(), userID)
	if err != nil {
		return nil, err
	}
	out := make([]noticeView, 0, len(notices))
	for _, n := range notices {
		out = append(out, noticeView{ID: n.ID, Kind: n.Kind, Account: n.SubjectUsername, Actions: n.Actions, CreatedAt: n.CreatedAt.UTC()})
	}
	return out, nil
}

// handleDismissNotice hides one notice from the administrator who dismisses it.
func (s *Server) handleDismissNotice(w http.ResponseWriter, r *http.Request, c caller) {
	id := r.PathValue("id")
	if id == "" || len(id) > 64 || c.session == nil || c.session.User.Role != store.RoleAdmin {
		refuseNoNotice.write(w)
		return
	}
	if err := s.identities.DismissAdministratorNotice(r.Context(), c.session.User.ID, id); err != nil {
		slog.Error("notice not dismissed", "error", err)
		refuseUnavailable.write(w)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
