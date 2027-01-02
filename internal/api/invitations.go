package api

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/email"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/store"
)

// Invitations (CON-116). An Instance administrator invites a person by email
// address and role. The link carries one secret, in its fragment. The person
// sets a password or signs in through the provider; nothing they send can
// change the role or the address.

const (
	// invitePage is the page an invitation link opens. The token is in the
	// fragment, which a browser does not send to a server or in a Referer.
	invitePage         = "/invite"
	invitationLifetime = 24 * time.Hour
	installationName   = "Consize"
)

var (
	refuseInvitationPending    = &refusal{http.StatusConflict, "invitation_pending", "this address already has an invitation; send it again or cancel it"}
	refuseInvitationNotPending = &refusal{http.StatusConflict, "invitation_not_pending", "the invitation is no longer pending"}
	refuseAddressTaken         = &refusal{http.StatusConflict, "identifier_taken", "this address already has an account"}
	refuseInvitationNotFound   = &refusal{http.StatusNotFound, "not_found", "there is no such invitation"}
	refuseInviterAccess        = &refusal{http.StatusForbidden, "permission_denied", "only an active administrator can invite people"}
	refuseNoInvitationLink     = &refusal{http.StatusConflict, "feature_not_configured", "invitation links need auth.public_url, or open Consize from the computer it runs on"}
	refuseSignedIn             = &refusal{http.StatusConflict, "already_signed_in", "sign out before you accept an invitation"}
	refuseLinkExpired          = &refusal{http.StatusGone, "token_expired", "this invitation has expired; ask for a new one"}
	refuseLinkUsed             = &refusal{http.StatusGone, "token_used", "this invitation has already been used"}
	refuseLinkCancelled        = &refusal{http.StatusGone, "token_cancelled", "this invitation was cancelled or replaced; ask for a new one"}
)

// invitationView is one invitation as an administrator sees it. It never holds
// the link, or anything that could rebuild it.
type invitationView struct {
	ID         string    `json:"id"`
	Email      string    `json:"email"`
	Role       string    `json:"role"`
	CanApprove bool      `json:"can_approve"`
	Status     string    `json:"status"`
	InvitedBy  string    `json:"invited_by"`
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	Delivery   string    `json:"delivery"`
}

type invitationIssued struct {
	Invitation     invitationView `json:"invitation"`
	InvitationLink string         `json:"invitation_link,omitempty"`
	Warnings       []string       `json:"warnings,omitempty"`
}

// Warnings that go with a link the administrator must deliver.
const warningLocalAddressOnly = "local_address_only"

func viewInvitation(i store.Invitation, now time.Time) invitationView {
	view := invitationView{ID: i.ID, Email: i.Email, Role: i.Role, CanApprove: i.CanApprove, InvitedBy: i.InvitedBy,
		CreatedAt: i.CreatedAt.UTC(), ExpiresAt: i.ExpiresAt.UTC(), Status: "pending", Delivery: "not_configured"}
	switch {
	case i.Status == store.InvitationAccepted:
		view.Status = "accepted"
	case i.Status == store.InvitationRevoked:
		view.Status = "cancelled"
	case !i.ExpiresAt.After(now):
		view.Status = "expired"
	}
	switch {
	case i.Delivery == store.DeliveryFailed || i.Delivery == store.DeliveryEmail && i.MessageFailed:
		view.Delivery = "failed"
	case i.Delivery == store.DeliveryEmail:
		// The message is queued, or the mail server has taken it. Neither says it arrived.
		view.Delivery = "sent"
	}
	return view
}

func (s *Server) invitationStore(w http.ResponseWriter) bool {
	if s.identities == nil || s.sessions == nil || !s.auth.Enabled() {
		refuseNoAccounts.write(w)
		return false
	}
	return true
}

// invitationByEmail reports whether Consize can send an invitation itself: a
// mail server is set up, it can store the message, and links have an https
// address.
func (s *Server) canEmailInvitations(r *http.Request) (bool, error) {
	if s.mailer == nil || !s.mailer.CanLink() {
		return false, nil
	}
	return s.mailer.CanQueue(r.Context())
}

// handLink builds the link an administrator delivers themselves. It uses the
// configured public address, or else the computer's own address when the
// administrator is on that computer. It never trusts a Host header from
// elsewhere. local is true when only this computer can open the link.
func (s *Server) handLink(r *http.Request, token string) (link string, local, ok bool) {
	origin := s.transport.PublicOrigin()
	if origin == "" {
		connection := s.transport.Describe(r)
		if !connection.Loopback || connection.Host == "" {
			return "", false, false
		}
		origin = "http://" + connection.Host
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" {
		return "", false, false
	}
	host := parsed.Hostname()
	local = host == "localhost" || net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback()
	return origin + invitePage + "#" + url.Values{"token": {token}}.Encode(), local, true
}

var roleLabels = map[string]string{store.RoleViewer: "a viewer", store.RoleOperator: "an operator", store.RoleAdmin: "an administrator"}

// issue puts a new link where the person can find it: in a message that Consize
// queues, or in the response for the administrator to deliver.
func (s *Server) issue(w http.ResponseWriter, r *http.Request, status int, invitation store.Invitation, secret string, byEmail bool) {
	ctx, now := r.Context(), s.now()
	out := invitationIssued{}
	if byEmail {
		link, err := s.mailer.Link(invitePage, url.Values{"token": {secret}}.Encode())
		if err == nil {
			err = s.mailer.Queue(ctx, "invitation-"+invitation.TokenID, email.PurposeInvitation, invitation.Email, email.Content{
				Subject:     "You are invited to join " + installationName,
				Lines:       []string{"An administrator invited you to join " + installationName + " as " + roleLabels[invitation.Role] + ".", "Open the link to choose a password, or to sign in with your organization's single sign-on."},
				ButtonLabel: "Accept the invitation",
				Link:        link,
				Expires:     invitation.ExpiresAt,
				Unexpected:  "If you did not expect this invitation, ignore this message. Nothing happens until someone opens the link.",
			})
		}
		if err != nil {
			// The invitation exists and no one holds its link. Say so, and let the
			// administrator send it again.
			slog.Warn("invitation message not queued", "error", err)
			if markErr := s.identities.MarkInvitationDeliveryFailed(ctx, invitation.ID, invitation.TokenID); markErr != nil {
				slog.Error("failed delivery not recorded", "error", markErr)
			}
			invitation.Delivery = store.DeliveryFailed
		}
	} else {
		link, local, _ := s.handLink(r, secret)
		out.InvitationLink = link
		if local {
			out.Warnings = []string{warningLocalAddressOnly}
		}
	}
	out.Invitation = viewInvitation(invitation, now)
	writeJSON(w, status, out)
}

// deliveryPlan decides, before anything changes, how a new link will be
// delivered, so that an impossible plan is refused while the old link still works.
func (s *Server) deliveryPlan(w http.ResponseWriter, r *http.Request) (byEmail, ok bool) {
	byEmail, err := s.canEmailInvitations(r)
	if err != nil {
		slog.Error("email state unavailable", "error", err)
		refuseUnavailable.write(w)
		return false, false
	}
	if !byEmail {
		if _, _, possible := s.handLink(r, "x"); !possible {
			refuseNoInvitationLink.write(w)
			return false, false
		}
	}
	return byEmail, true
}

func deliveryName(byEmail bool) string {
	if byEmail {
		return store.DeliveryEmail
	}
	return store.DeliveryNotConfigured
}

func (s *Server) writeInvitationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrIdentityNotFound):
		refuseInvitationNotFound.write(w)
	case errors.Is(err, store.ErrInvitationUnavailable):
		refuseInvitationNotPending.write(w)
	case errors.Is(err, store.ErrInvitationPending):
		refuseInvitationPending.write(w)
	case errors.Is(err, store.ErrIdentifierTaken):
		refuseAddressTaken.write(w)
	case errors.Is(err, store.ErrInviterNotAuthorized):
		refuseInviterAccess.write(w)
	case errors.Is(err, store.ErrInvalidIdentityInput), errors.Is(err, store.ErrInvalidIdentifier):
		refuseInvalidRequest.write(w)
	default:
		slog.Error("invitation change failed", "error", err)
		refuseUnavailable.write(w)
	}
}

func (s *Server) handleInvitations(w http.ResponseWriter, r *http.Request) {
	if !s.invitationStore(w) {
		return
	}
	if r.Method == http.MethodGet {
		s.listInvitations(w, r)
		return
	}
	var in struct {
		Email      string `json:"email"`
		Role       string `json:"role"`
		CanApprove bool   `json:"can_approve"`
	}
	if !decodeAccess(w, r, &in) {
		return
	}
	var problems []violation
	address := strings.TrimSpace(in.Email)
	if _, _, err := store.NormalizeEmail(address); err != nil || utf8.RuneCountInString(address) > maxIdentifierLength {
		problems = append(problems, violation{"email", "enter a valid email address"})
	}
	switch in.Role {
	case store.RoleViewer, store.RoleOperator, store.RoleAdmin:
		if in.CanApprove && in.Role == store.RoleViewer {
			problems = append(problems, violation{"can_approve", "a viewer cannot approve changes"})
		}
	default:
		problems = append(problems, violation{"role", "choose viewer, operator or admin"})
	}
	if len(problems) > 0 {
		writeViolations(w, problems...)
		return
	}
	identity, _ := auth.FromContext(r.Context())
	// Nobody can give more than they hold. Only an administrator holds access
	// management, and it covers every role. The store checks again against the
	// inviter's current record.
	if identity.Kind != auth.KindUser || !identity.Can(auth.PermissionManageAccess) {
		refuseInviterAccess.write(w)
		return
	}
	byEmail, ok := s.deliveryPlan(w, r)
	if !ok {
		return
	}
	secret, hash, err := store.NewOneTimeSecret()
	if err != nil {
		s.writeInvitationError(w, err)
		return
	}
	invitation, err := s.identities.CreateInvitation(r.Context(), store.NewInvitation{Email: address, Role: in.Role, CanApprove: in.CanApprove,
		InvitedBy: identity.Subject, TokenHash: hash, ExpiresAt: s.now().Add(invitationLifetime), Delivery: deliveryName(byEmail)})
	if err != nil {
		s.writeInvitationError(w, err)
		return
	}
	s.issue(w, r, http.StatusCreated, invitation, secret, byEmail)
}

func (s *Server) handleResendInvitation(w http.ResponseWriter, r *http.Request) {
	if !s.invitationStore(w) {
		return
	}
	byEmail, ok := s.deliveryPlan(w, r)
	if !ok {
		return
	}
	secret, hash, err := store.NewOneTimeSecret()
	if err != nil {
		s.writeInvitationError(w, err)
		return
	}
	invitation, err := s.identities.ResendInvitation(r.Context(), store.ResendInvitation{ID: r.PathValue("id"), TokenHash: hash,
		ExpiresAt: s.now().Add(invitationLifetime), Delivery: deliveryName(byEmail)})
	if err != nil {
		s.writeInvitationError(w, err)
		return
	}
	s.issue(w, r, http.StatusOK, invitation, secret, byEmail)
}

func (s *Server) handleCancelInvitation(w http.ResponseWriter, r *http.Request) {
	if !s.invitationStore(w) {
		return
	}
	if _, err := s.identities.RevokeInvitation(r.Context(), r.PathValue("id")); err != nil {
		s.writeInvitationError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// A cursor names the last invitation of a page. It holds nothing secret.
func encodeInvitationCursor(i store.Invitation) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(i.CreatedAt.UnixMicro(), 10) + "|" + i.ID))
}

func decodeInvitationCursor(value string) (*store.InvitationCursor, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return nil, false
	}
	micros, id, found := strings.Cut(string(raw), "|")
	at, err := strconv.ParseInt(micros, 10, 64)
	if !found || err != nil || len(id) != 36 || strings.Trim(id, "0123456789abcdef-") != "" {
		return nil, false
	}
	return &store.InvitationCursor{CreatedAt: time.UnixMicro(at).UTC(), ID: id}, true
}

func (s *Server) listInvitations(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	limit := 50
	if value := query.Get("limit"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 200 {
			refuseInvalidRequest.write(w)
			return
		}
		limit = n
	}
	status := query.Get("status")
	switch status {
	case "", "pending", "accepted", "expired", "cancelled":
	default:
		refuseInvalidRequest.write(w)
		return
	}
	request := store.InvitationQuery{Status: status, Limit: limit}
	if value := query.Get("cursor"); value != "" {
		cursor, ok := decodeInvitationCursor(value)
		if !ok {
			refuseInvalidRequest.write(w)
			return
		}
		request.After = cursor
	}
	page, err := s.identities.ListInvitations(r.Context(), request)
	if err != nil {
		s.writeInvitationError(w, err)
		return
	}
	now := s.now()
	out := struct {
		Invitations []invitationView `json:"invitations"`
		NextCursor  string           `json:"next_cursor,omitempty"`
		HasMore     bool             `json:"has_more"`
	}{Invitations: make([]invitationView, 0, len(page.Invitations)), HasMore: page.HasMore}
	for _, invitation := range page.Invitations {
		out.Invitations = append(out.Invitations, viewInvitation(invitation, now))
	}
	if page.HasMore && len(page.Invitations) > 0 {
		out.NextCursor = encodeInvitationCursor(page.Invitations[len(page.Invitations)-1])
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- the person who was invited ----

// validInvitationToken is the shape of a link's secret. A value that cannot be
// one is refused without touching the database.
func validInvitationToken(token string) bool {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	return err == nil && len(raw) == 32
}

// signedInAlready is true when the browser holds a session that is still good.
// Someone signed in as another person must sign out before joining.
func (s *Server) signedInAlready(r *http.Request) bool {
	token, err := session.Token(r, s.transport.Describe(r))
	if err != nil || token == "" {
		return false
	}
	_, err = s.sessions.Resolve(r.Context(), token)
	return err == nil
}

// refuseLinkState answers for a link that cannot be used. Only someone who
// holds the secret sees which state it is in.
func refuseLinkState(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, store.ErrSingleUseInvalid):
		refuseBadLink.write(w)
	case errors.Is(err, store.ErrInvitationExpired):
		refuseLinkExpired.write(w)
	case errors.Is(err, store.ErrInvitationUsed):
		refuseLinkUsed.write(w)
	case errors.Is(err, store.ErrInvitationCancelled), errors.Is(err, store.ErrInvitationUnavailable):
		refuseLinkCancelled.write(w)
	default:
		return false
	}
	return true
}

// linkFailure names why a link was refused, for the audit history.
func linkFailure(err error) string {
	switch {
	case errors.Is(err, store.ErrInvitationExpired):
		return "expired"
	case errors.Is(err, store.ErrInvitationUsed):
		return "already_used"
	case errors.Is(err, store.ErrInvitationCancelled), errors.Is(err, store.ErrInvitationUnavailable):
		return "cancelled"
	case errors.Is(err, store.ErrSingleUseInvalid):
		return "unknown_link"
	case errors.Is(err, store.ErrInvitationIdentity):
		return "identity_mismatch"
	case errors.Is(err, store.ErrExternalIdentityLinked):
		return "identity_already_linked"
	case errors.Is(err, store.ErrIdentifierTaken):
		return "username_taken"
	}
	return "error"
}

// recordInvitationFailure keeps a refused use of a real invitation. A link that
// matches nothing is not recorded: anyone can send those, and they name no
// invitation to attach the event to. The attempt limits slow them down.
func (s *Server) recordInvitationFailure(r *http.Request, reason, method string) {
	if reason == "unknown_link" {
		return
	}
	err := s.recordSignIn(r, audit.EventInvitationFailed, reason, audit.Actor{Type: "anonymous", ID: "anonymous"}, map[string]any{"method": method})
	if err != nil {
		slog.Error("failed invitation not audited", "error", err)
	}
}

// joinMethods lists how this instance lets an invited person join now.
func (s *Server) joinMethods(r *http.Request) ([]string, error) {
	instance, err := s.identities.GetIdentityInstance(r.Context())
	if err != nil {
		return nil, err
	}
	methods := []string{}
	if instance.LocalSignInEnabled {
		methods = append(methods, "password")
	}
	if s.sso.store != nil {
		provider, err := s.sso.store.GetSSOProvider(r.Context())
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if err == nil && s.active(provider) {
			methods = append(methods, "oidc")
		}
	}
	return methods, nil
}

func (s *Server) handleInspectInvitation(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if !s.invitationStore(w) {
		return
	}
	var in struct {
		Token string `json:"token"`
	}
	if !s.decodePublic(w, r, &in) {
		return
	}
	if !validInvitationToken(in.Token) {
		refuseBadLink.write(w)
		return
	}
	digest := store.HashOneTimeSecret(in.Token)
	try, ok := s.beginAttempt(w, r, s.limits.Link(hex.EncodeToString(digest), s.source(r)))
	if !ok {
		return
	}
	invitation, err := s.identities.InspectInvitation(r.Context(), digest)
	if err != nil {
		if !refuseLinkState(w, err) {
			try.dropped()
			slog.Error("invitation unavailable", "error", err)
			refuseUnavailable.write(w)
		}
		return
	}
	// A real link: what follows is not a guess at it.
	try.succeeded()
	methods, err := s.joinMethods(r)
	if err != nil {
		slog.Error("invitation unavailable", "error", err)
		refuseUnavailable.write(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"installation_name": installationName,
		"email":             invitation.Email,
		"role":              invitation.Role,
		"can_approve":       invitation.CanApprove,
		"expires_at":        invitation.ExpiresAt.UTC(),
		// A password sign-in asks for a second factor from these people. A
		// provider's own sign-in carries the provider's.
		"mfa_required": session.NeedsMFA(store.User{Role: invitation.Role, CanApprove: invitation.CanApprove}),
		"join_methods": methods,
	})
}

func (s *Server) handleAcceptInvitation(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if !s.invitationStore(w) {
		return
	}
	var in struct {
		Token       string `json:"token"`
		Username    string `json:"username"`
		DisplayName string `json:"display_name"`
		Password    string `json:"password"`
	}
	if !s.decodePublic(w, r, &in) {
		return
	}
	if !validInvitationToken(in.Token) {
		refuseBadLink.write(w)
		return
	}
	if s.signedInAlready(r) {
		refuseSignedIn.write(w)
		return
	}
	digest := store.HashOneTimeSecret(in.Token)
	try, ok := s.beginAttempt(w, r, s.limits.Link(hex.EncodeToString(digest), s.source(r)))
	if !ok {
		return
	}
	ctx := audit.WithOrigin(r.Context(), s.requestOrigin(r))
	unavailable := func(err error) {
		try.dropped()
		slog.Error("invitation unavailable", "error", err)
		refuseUnavailable.write(w)
	}
	// Look first, without using the link: the checks below need the invited
	// address, and a mistake in the form must not spend it.
	invitation, err := s.identities.InspectInvitation(ctx, digest)
	if err != nil {
		if refuseLinkState(w, err) {
			s.recordInvitationFailure(r, linkFailure(err), "local")
			return
		}
		unavailable(err)
		return
	}
	try.succeeded()
	instance, err := s.identities.GetIdentityInstance(ctx)
	if err != nil {
		unavailable(err)
		return
	}
	if !instance.LocalSignInEnabled {
		refuseNoLocalSignIn.write(w)
		return
	}
	problems := accountProblems(in.Username, invitation.Email, in.Password)
	if name := strings.TrimSpace(in.DisplayName); in.DisplayName != "" && (name == "" || utf8.RuneCountInString(name) > 128) {
		problems = append(problems, violation{"display_name", "use 1 to 128 characters"})
	}
	if len(problems) > 0 {
		writeViolations(w, problems...)
		return
	}
	hash, err := s.hasher.Hash(ctx, in.Password)
	if err != nil {
		unavailable(err)
		return
	}
	user, err := s.identities.AcceptInvitation(ctx, store.AcceptInvitationInput{TokenHash: digest, Username: in.Username,
		DisplayName: strings.TrimSpace(in.DisplayName), PasswordHash: hash})
	switch {
	case err == nil:
	case errors.Is(err, store.ErrIdentifierTaken):
		// The invitation is still good; only the username has to change.
		writeConflict(w, http.StatusConflict, "identifier_taken", "this username is already in use")
		return
	case refuseLinkState(w, err):
		s.recordInvitationFailure(r, linkFailure(err), "local")
		return
	default:
		unavailable(err)
		return
	}
	credential, err := s.identities.GetPasswordCredential(ctx, user.ID)
	if err != nil {
		slog.Error("new account has no password", "error", err)
		refuseUnavailable.write(w)
		return
	}
	token, current, err := s.sessions.StartWithPassword(ctx, user.ID, credential.ChangedAt)
	if err != nil {
		// The account exists, and signing in with the password works.
		slog.Error("session not started after invitation", "error", err)
		refuseUnavailable.write(w)
		return
	}
	// Access is given only if the sign-in is on record.
	err = s.recordSignIn(r, audit.EventSignInSucceeded, string(current.State), audit.Actor{Type: audit.ActorPerson, ID: user.ID}, map[string]any{"method": "local"})
	var view sessionView
	if err == nil {
		view, err = s.personView(r, current)
	}
	if err == nil {
		err = session.SetCookies(w, s.transport.Describe(r), token)
	}
	if err != nil {
		if endErr := s.sessions.End(ctx, current.Session.ID, "sign_in_failed"); endErr != nil {
			slog.Error("unfinished sign-in not ended", "error", endErr)
		}
		slog.Error("sign-in after invitation failed", "error", err)
		refuseUnavailable.write(w)
		return
	}
	writeJSON(w, http.StatusCreated, view)
}

// ssoInvitationStart checks the link before a person is sent to the provider,
// so that a dead link is refused here and not after a sign-in.
func (s *Server) ssoInvitationStart(w http.ResponseWriter, r *http.Request, token string) ([]byte, bool) {
	if !validInvitationToken(token) {
		refuseBadLink.write(w)
		return nil, false
	}
	if s.signedInAlready(r) {
		refuseSignedIn.write(w)
		return nil, false
	}
	digest := store.HashOneTimeSecret(token)
	try, ok := s.beginAttempt(w, r, s.limits.Link(hex.EncodeToString(digest), s.source(r)))
	if !ok {
		return nil, false
	}
	if _, err := s.identities.InspectInvitation(r.Context(), digest); err != nil {
		if refuseLinkState(w, err) {
			s.recordInvitationFailure(r, linkFailure(err), "sso")
			return nil, false
		}
		try.dropped()
		slog.Error("invitation unavailable", "error", err)
		refuseUnavailable.write(w)
		return nil, false
	}
	try.succeeded()
	return digest, true
}

// invitationRedirect sends the browser back to the sign-in page after the
// provider, because the link's secret is not kept anywhere to return to, with a fixed code and never text from the provider.
func (s *Server) invitationRedirect(w http.ResponseWriter, r *http.Request, check string) {
	http.Redirect(w, r, ssoSignInPath+"?"+url.Values{"error": {"sso_failed"}, "check": {check}}.Encode(), http.StatusSeeOther)
}
