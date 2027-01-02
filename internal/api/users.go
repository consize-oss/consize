package api

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/password"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/store"
	"github.com/google/uuid"
)

const (
	defaultPageLimit = 50
	maxPageLimit     = 200
	maxReasonLength  = 500
)

var (
	refuseOwnAccount   = &refusal{http.StatusConflict, "own_account_change", "you cannot make this change to your own account"}
	refuseNoSuchRecord = &refusal{http.StatusNotFound, "not_found", "not found"}
	directoryRefusals  = []struct {
		err     error
		refusal *refusal
	}{
		{store.ErrIdentityNotFound, refuseNoSuchRecord},
		{store.ErrLastAdministrator, &refusal{http.StatusConflict, "last_administrator", store.ErrLastAdministrator.Error()}},
		{store.ErrVersionConflict, &refusal{http.StatusConflict, "version_conflict", "the account changed since you opened it, reload and try again"}},
		{store.ErrUserDisabled, &refusal{http.StatusConflict, "user_disabled", "the account is disabled"}},
		{store.ErrNoLocalSignIn, &refusal{http.StatusConflict, "no_local_password", "the account does not sign in with a password"}},
		{store.ErrSingleUseInvalid, refuseBadLink},
		{store.ErrLinkExpired, &refusal{http.StatusGone, "token_expired", "the link has expired"}},
		{store.ErrLinkUsed, &refusal{http.StatusGone, "token_used", "the link was already used"}},
	}
)

// refuseDirectory answers a failed directory operation. An error it does not
// know is logged and reported as unavailable.
func refuseDirectory(w http.ResponseWriter, operation string, err error) {
	for _, known := range directoryRefusals {
		if errors.Is(err, known.err) {
			known.refusal.write(w)
			return
		}
	}
	if errors.Is(err, store.ErrInvalidIdentityInput) {
		refuseInvalidRequest.write(w)
		return
	}
	slog.Error(operation+" unavailable", "error", err)
	refuseUnavailable.write(w)
}

func invalidField(w http.ResponseWriter, field, message string) {
	writeJSON(w, http.StatusUnprocessableEntity, validationError{Error: "some fields need attention", Code: "validation_failed",
		Violations: []violation{{Field: field, Message: message}}})
}

// pathID accepts only the canonical form of a record ID. The database also
// reads other spellings, which would slip past a comparison with your own ID.
func pathID(w http.ResponseWriter, r *http.Request, name string) (string, bool) {
	value := r.PathValue(name)
	id, err := uuid.Parse(value)
	if err != nil || !strings.EqualFold(id.String(), value) {
		refuseNoSuchRecord.write(w)
		return "", false
	}
	return id.String(), true
}

func pageLimit(w http.ResponseWriter, r *http.Request) (int, bool) {
	value := r.URL.Query().Get("limit")
	if value == "" {
		return defaultPageLimit, true
	}
	limit, err := strconv.Atoi(value)
	if err != nil || limit < 1 || limit > maxPageLimit {
		refuseInvalidRequest.write(w)
		return 0, false
	}
	return limit, true
}

func encodeCursor(v any) string {
	data, _ := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(data)
}

func decodeCursor(value string, into any) bool {
	data, err := base64.RawURLEncoding.DecodeString(value)
	return err == nil && len(data) < 1024 && json.Unmarshal(data, into) == nil
}

type directoryUserView struct {
	ID             string     `json:"id"`
	Username       string     `json:"username"`
	Email          string     `json:"email"`
	EmailVerified  bool       `json:"email_verified"`
	DisplayName    string     `json:"display_name"`
	Role           string     `json:"role"`
	CanApprove     bool       `json:"can_approve"`
	Status         string     `json:"status"`
	SignInMethods  []string   `json:"sign_in_methods"`
	MFAEnrolled    bool       `json:"mfa_enrolled"`
	LastSignInAt   *time.Time `json:"last_sign_in_at,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	ActiveSessions int        `json:"active_sessions"`
	Version        int64      `json:"version"`
}

func viewUser(u store.DirectoryUser) directoryUserView {
	return directoryUserView{ID: u.ID, Username: u.Username, Email: u.Email, EmailVerified: u.EmailVerifiedAt != nil,
		DisplayName: u.DisplayName, Role: u.Role, CanApprove: u.CanApprove, Status: u.Status, SignInMethods: u.SignInMethods,
		MFAEnrolled: u.MFAEnrolled, LastSignInAt: u.LastSignInAt, CreatedAt: u.CreatedAt, ActiveSessions: u.ActiveSessions, Version: u.Version}
}

func (s *Server) handleUserList(w http.ResponseWriter, r *http.Request, _ caller) {
	if s.directory == nil {
		refuseNoAccounts.write(w)
		return
	}
	limit, ok := pageLimit(w, r)
	if !ok {
		return
	}
	values := r.URL.Query()
	query := store.UserQuery{Search: values.Get("q"), Role: values.Get("role"), Status: values.Get("status"),
		SignInMethod: values.Get("sign_in_method"), Limit: limit}
	oneOf := func(value string, allowed ...string) bool { return value == "" || slices.Contains(allowed, value) }
	if !utf8.ValidString(query.Search) || strings.ContainsRune(query.Search, 0) || utf8.RuneCountInString(query.Search) > maxIdentifierLength ||
		!oneOf(query.Role, store.RoleViewer, store.RoleOperator, store.RoleAdmin) ||
		!oneOf(query.Status, store.UserActive, store.UserDisabled) ||
		!oneOf(query.SignInMethod, store.AuthLocal, store.AuthOIDC) ||
		!oneOf(values.Get("mfa_enrolled"), "true", "false") {
		refuseInvalidRequest.write(w)
		return
	}
	if value := values.Get("mfa_enrolled"); value != "" {
		enrolled := value == "true"
		query.MFAEnrolled = &enrolled
	}
	if value := values.Get("cursor"); value != "" {
		if !decodeCursor(value, &query.After) || !utf8.ValidString(query.After) || strings.ContainsRune(query.After, 0) {
			refuseInvalidRequest.write(w)
			return
		}
	}
	users, more, err := s.directory.ListDirectory(r.Context(), query)
	if err != nil {
		refuseDirectory(w, "user list", err)
		return
	}
	page := struct {
		Users      []directoryUserView `json:"users"`
		NextCursor string              `json:"next_cursor,omitempty"`
		HasMore    bool                `json:"has_more"`
	}{Users: []directoryUserView{}, HasMore: more}
	for _, user := range users {
		page.Users = append(page.Users, viewUser(user))
	}
	if more {
		page.NextCursor = encodeCursor(users[len(users)-1].UsernameNormalized)
	}
	writeJSON(w, http.StatusOK, page)
}

// targetUser reads the account an administrator operation names.
func (s *Server) targetUser(w http.ResponseWriter, r *http.Request) (string, bool) {
	if s.directory == nil {
		refuseNoAccounts.write(w)
		return "", false
	}
	return pathID(w, r, "user_id")
}

// otherUser is targetUser for an operation nobody may perform on themselves.
func (s *Server) otherUser(w http.ResponseWriter, r *http.Request, c caller) (string, bool) {
	id, ok := s.targetUser(w, r)
	if ok && strings.EqualFold(id, c.identity.Subject) {
		refuseOwnAccount.write(w)
		return "", false
	}
	return id, ok
}

func (s *Server) writeUser(w http.ResponseWriter, r *http.Request, id string) {
	user, err := s.directory.GetDirectoryUser(r.Context(), id)
	if err != nil {
		refuseDirectory(w, "user", err)
		return
	}
	writeJSON(w, http.StatusOK, viewUser(user))
}

func (s *Server) handleUser(w http.ResponseWriter, r *http.Request, c caller) {
	if r.Method == http.MethodGet {
		if id, ok := s.targetUser(w, r); ok {
			s.writeUser(w, r, id)
		}
		return
	}
	id, ok := s.otherUser(w, r, c)
	if !ok {
		return
	}
	var in struct {
		Role       *string `json:"role"`
		CanApprove *bool   `json:"can_approve"`
		Version    int64   `json:"version"`
	}
	if !decodeAccess(w, r, &in) {
		return
	}
	if in.Version < 1 || in.Role == nil && in.CanApprove == nil {
		refuseInvalidRequest.write(w)
		return
	}
	if in.Role != nil && !slices.Contains([]string{store.RoleViewer, store.RoleOperator, store.RoleAdmin}, *in.Role) {
		invalidField(w, "role", "choose viewer, operator or admin")
		return
	}
	err := s.directory.ChangeUserAccess(r.Context(), id, store.AccessChange{Role: in.Role, CanApprove: in.CanApprove, Version: in.Version})
	if errors.Is(err, store.ErrInvalidIdentityInput) {
		invalidField(w, "can_approve", "a viewer cannot approve changes")
		return
	}
	if err != nil {
		refuseDirectory(w, "access change", err)
		return
	}
	s.writeUser(w, r, id)
}

func (s *Server) handleDisableUser(w http.ResponseWriter, r *http.Request, c caller) {
	id, ok := s.otherUser(w, r, c)
	if !ok {
		return
	}
	if _, err := s.directory.DisableUser(r.Context(), id); err != nil {
		refuseDirectory(w, "disable user", err)
		return
	}
	s.writeUser(w, r, id)
}

func (s *Server) handleEnableUser(w http.ResponseWriter, r *http.Request, c caller) {
	id, ok := s.otherUser(w, r, c)
	if !ok {
		return
	}
	if err := s.directory.EnableUser(r.Context(), id); err != nil {
		refuseDirectory(w, "enable user", err)
		return
	}
	s.writeUser(w, r, id)
}

// existingUser is targetUser for an operation that would otherwise succeed
// silently for an account that does not exist.
func (s *Server) existingUser(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, ok := s.targetUser(w, r)
	if !ok {
		return "", false
	}
	if _, err := s.directory.GetDirectoryUser(r.Context(), id); err != nil {
		refuseDirectory(w, "user", err)
		return "", false
	}
	return id, true
}

func (s *Server) handleRevokeUserSessions(w http.ResponseWriter, r *http.Request, c caller) {
	id, ok := s.existingUser(w, r)
	if !ok {
		return
	}
	if _, err := s.directory.RevokeUserSessions(r.Context(), id, "revoked_by_administrator"); err != nil {
		refuseDirectory(w, "session revocation", err)
		return
	}
	if strings.EqualFold(id, c.identity.Subject) {
		s.clearCookies(w, r)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleUserSessions(w http.ResponseWriter, r *http.Request, c caller) {
	if id, ok := s.existingUser(w, r); ok {
		s.writeSessions(w, r, id, c)
	}
}

func (s *Server) handleRevokeUserSession(w http.ResponseWriter, r *http.Request, c caller) {
	id, ok := s.targetUser(w, r)
	if !ok {
		return
	}
	s.revokeSession(w, r, id, "revoked_by_administrator", c)
}

func (s *Server) writeSessions(w http.ResponseWriter, r *http.Request, userID string, c caller) {
	limit, ok := pageLimit(w, r)
	if !ok {
		return
	}
	var after *store.SessionCursor
	if value := r.URL.Query().Get("cursor"); value != "" {
		after = &store.SessionCursor{}
		if !decodeCursor(value, after) || uuid.Validate(after.ID) != nil {
			refuseInvalidRequest.write(w)
			return
		}
	}
	sessions, more, err := s.directory.ListUserSessions(r.Context(), userID, after, limit)
	if err != nil {
		refuseDirectory(w, "session list", err)
		return
	}
	type view struct {
		ID         string    `json:"id"`
		Current    bool      `json:"current"`
		AuthMethod string    `json:"auth_method"`
		Device     string    `json:"device,omitempty"`
		CreatedAt  time.Time `json:"created_at"`
		LastSeenAt time.Time `json:"last_seen_at"`
	}
	page := struct {
		Sessions   []view `json:"sessions"`
		NextCursor string `json:"next_cursor,omitempty"`
		HasMore    bool   `json:"has_more"`
	}{Sessions: []view{}, HasMore: more}
	for _, item := range sessions {
		page.Sessions = append(page.Sessions, view{ID: item.ID, Current: c.session != nil && item.ID == c.session.Session.ID,
			AuthMethod: item.AuthMethod, Device: item.Browser, CreatedAt: item.CreatedAt, LastSeenAt: item.LastSeenAt})
	}
	if more {
		last := sessions[len(sessions)-1]
		page.NextCursor = encodeCursor(store.SessionCursor{CreatedAt: last.CreatedAt, ID: last.ID})
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) revokeSession(w http.ResponseWriter, r *http.Request, userID, reason string, c caller) {
	sessionID, ok := pathID(w, r, "session_id")
	if !ok {
		return
	}
	if err := s.directory.RevokeUserSession(r.Context(), userID, sessionID, reason); err != nil {
		refuseDirectory(w, "session revocation", err)
		return
	}
	if c.session != nil && sessionID == c.session.Session.ID {
		s.clearCookies(w, r)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) clearCookies(w http.ResponseWriter, r *http.Request) {
	session.ClearCookies(w, s.transport.Describe(r))
}

func (s *Server) handleOwnSessions(w http.ResponseWriter, r *http.Request, c caller) {
	if s.directory == nil {
		refuseNoAccounts.write(w)
		return
	}
	s.writeSessions(w, r, c.session.User.ID, c)
}

func (s *Server) handleRevokeOwnSession(w http.ResponseWriter, r *http.Request, c caller) {
	if s.directory == nil {
		refuseNoAccounts.write(w)
		return
	}
	s.revokeSession(w, r, c.session.User.ID, "revoked_by_owner", c)
}

func (s *Server) handleRevokeOtherSessions(w http.ResponseWriter, r *http.Request, c caller) {
	if s.directory == nil {
		refuseNoAccounts.write(w)
		return
	}
	ctx := r.Context()
	count, err := s.directory.RevokeOtherSessions(ctx, c.session.User.ID, c.session.Session.ID, "revoked_by_owner")
	if err != nil {
		refuseDirectory(w, "session revocation", err)
		return
	}
	if count > 0 {
		revoked, _ := audit.Lookup(audit.EventSessionRevoked)
		if s.audit != nil {
			if _, err := s.audit.Append(ctx, revoked.Input(audit.Occurrence{Actor: requestActor(ctx), CorrelationID: correlationFromContext(ctx), Origin: audit.OriginFromContext(ctx),
				Details: map[string]any{"target_user_id": c.session.User.ID, "reason": "revoked_by_owner", "count": count}})); err != nil {
				slog.Error("session revocation not audited", "error", err)
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleProfile(w http.ResponseWriter, r *http.Request, c caller) {
	if s.directory == nil {
		refuseNoAccounts.write(w)
		return
	}
	var in struct {
		DisplayName *string `json:"display_name"`
	}
	if !decodeAccess(w, r, &in) {
		return
	}
	if in.DisplayName == nil {
		refuseInvalidRequest.write(w)
		return
	}
	name := strings.TrimSpace(*in.DisplayName)
	if !utf8.ValidString(name) || len(name) > 128 || strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		invalidField(w, "display_name", "use up to 128 bytes of text without control characters")
		return
	}
	if err := s.directory.SetDisplayName(r.Context(), c.session.User.ID, name); err != nil {
		refuseDirectory(w, "profile change", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleResetLink makes or cancels a one-time link an administrator hands to a
// person who lost their password. The link is returned once and never stored.
// decodeReason reads why an administrator is resetting someone's credential.
func decodeReason(w http.ResponseWriter, r *http.Request) (string, bool) {
	var in struct {
		Reason string `json:"reason"`
	}
	if !decodeAccess(w, r, &in) {
		return "", false
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" || !utf8.ValidString(reason) || len(reason) > maxReasonLength || strings.ContainsRune(reason, 0) {
		invalidField(w, "reason", "say why, in up to 500 bytes")
		return "", false
	}
	return reason, true
}

func (s *Server) handleResetMFA(w http.ResponseWriter, r *http.Request, c caller) {
	id, ok := s.otherUser(w, r, c)
	if !ok {
		return
	}
	reason, ok := decodeReason(w, r)
	if !ok {
		return
	}
	if err := s.directory.ResetMFA(r.Context(), store.MFAReset{UserID: id, ResetBy: c.identity.Subject, Reason: reason}); err != nil {
		refuseDirectory(w, "mfa reset", err)
		return
	}
	s.notify(r.Context(), id, "Your two-factor authentication was reset",
		"An administrator removed the second factors and recovery codes on your Consize account and signed you out.",
		"You will set up a new factor the next time you sign in.")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleResetLink(w http.ResponseWriter, r *http.Request, c caller) {
	id, ok := s.otherUser(w, r, c)
	if !ok {
		return
	}
	if r.Method == http.MethodDelete {
		if err := s.directory.CancelResetLinks(r.Context(), id); err != nil {
			refuseDirectory(w, "reset link cancellation", err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	reason, ok := decodeReason(w, r)
	if !ok {
		return
	}
	instance, err := s.identities.GetIdentityInstance(r.Context())
	if err != nil {
		refuseDirectory(w, "reset link", err)
		return
	}
	if !instance.LocalSignInEnabled {
		writeConflict(w, http.StatusConflict, "no_local_password", "password sign-in is turned off")
		return
	}
	if _, ok := s.beginAttempt(w, r, s.limits.ResetLink(c.identity.Subject)); !ok {
		return
	}
	token, hash, err := store.NewOneTimeSecret()
	if err != nil {
		refuseDirectory(w, "reset link", err)
		return
	}
	expires, err := s.directory.CreateResetLink(r.Context(), store.ResetLink{UserID: id, CreatedBy: c.identity.Subject, Reason: reason, Hash: hash})
	if err != nil {
		refuseDirectory(w, "reset link", err)
		return
	}
	// The token is in the fragment, which browsers do not send to servers or
	// in a referrer.
	s.notify(r.Context(), id, "A password reset link was created",
		"An administrator created a link that can set a new password on your Consize account.",
		"Your password has not changed. The administrator will pass the link to you.")
	writeJSON(w, http.StatusCreated, struct {
		URL       string    `json:"url"`
		ExpiresAt time.Time `json:"expires_at"`
	}{strings.TrimRight(s.cfg.Auth.PublicURL, "/") + "/reset-password#token=" + token, expires})
}

// handleCompletePasswordReset is public: the link is the proof. It signs nobody
// in, and MFA still applies to the next sign-in.
func (s *Server) handleCompletePasswordReset(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if !s.auth.Enabled() || s.directory == nil {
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
	if in.Token == "" || len(in.Token) > 512 || in.Password == "" {
		refuseInvalidRequest.write(w)
		return
	}
	ctx := r.Context()
	instance, err := s.identities.GetIdentityInstance(ctx)
	if err != nil {
		refuseDirectory(w, "password reset", err)
		return
	}
	if !instance.LocalSignInEnabled {
		refuseNoLocalSignIn.write(w)
		return
	}
	tokenHash := store.HashOneTimeSecret(in.Token)
	try, ok := s.beginAttempt(w, r, s.limits.Link(hex.EncodeToString(tokenHash), s.source(r)))
	if !ok {
		return
	}
	// The link is checked first, so nothing is hashed for a caller without one.
	user, err := s.directory.CheckResetToken(ctx, tokenHash)
	if err != nil {
		// Only a link that does not work stays counted.
		if !errors.Is(err, store.ErrSingleUseInvalid) && !errors.Is(err, store.ErrLinkExpired) && !errors.Is(err, store.ErrLinkUsed) {
			try.dropped()
		}
		refuseDirectory(w, "password reset", err)
		return
	}
	// The link is real, so nothing was guessed.
	defer try.succeeded()
	if problem := password.Check(in.Password, user.Username, user.Email); problem != "" {
		invalidField(w, "password", problem)
		return
	}
	hash, err := s.hasher.Hash(ctx, in.Password)
	if err != nil {
		refuseDirectory(w, "password reset", err)
		return
	}
	if err := s.directory.CompletePasswordReset(ctx, tokenHash, hash); err != nil {
		refuseDirectory(w, "password reset", err)
		return
	}
	s.notify(ctx, user.ID, "Your password was reset",
		"The password on your Consize account was set with a reset link, and every session was ended.")
	w.WriteHeader(http.StatusNoContent)
}
