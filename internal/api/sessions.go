package api

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/store"
)

// caller is who a request acts for. Session is set only for a signed-in person.
type caller struct {
	identity auth.Identity
	session  *session.Current
}

// refusal is an answer that ends a request before its handler runs.
type refusal struct {
	status        int
	code, message string
}

func (f *refusal) write(w http.ResponseWriter) { writeConflict(w, f.status, f.code, f.message) }

var (
	refuseNotSignedIn = &refusal{http.StatusUnauthorized, "not_signed_in", "sign in to continue"}
	refuseExpired     = &refusal{http.StatusUnauthorized, "session_expired", "your session ended, sign in again"}
	refuseCSRF        = &refusal{http.StatusForbidden, "csrf_failed", "the request could not be verified, reload and try again"}
	refuseInsecure    = &refusal{http.StatusForbidden, "insecure_transport", session.ErrInsecureTransport.Error()}
	refuseNotRecent   = &refusal{http.StatusForbidden, "recent_authentication_required", "confirm your identity to make this change"}
	refuseUnavailable = &refusal{http.StatusServiceUnavailable, "unavailable", "the service is temporarily unavailable"}
)

// partialRefusals answer a session that has not finished MFA.
var partialRefusals = map[session.State]*refusal{
	session.MFARequired:          {http.StatusForbidden, string(session.MFARequired), "complete multi-factor authentication"},
	session.MFAEnrolmentRequired: {http.StatusForbidden, string(session.MFAEnrolmentRequired), "set up multi-factor authentication to continue"},
}

// identify works out who is calling. A session cookie always decides, even if
// the request also carries a bearer token, so adding one cannot skip the CSRF
// check.
func (s *Server) identify(r *http.Request) (caller, *refusal) {
	if s.auth.Enabled() && s.sessions != nil {
		token, err := session.Token(r, s.transport.Describe(r))
		if err != nil {
			return caller{}, refuseInsecure
		}
		if token != "" {
			return s.identifySession(r, token)
		}
	}
	identity, err := s.auth.Authenticate(r)
	if err != nil {
		if presented, ok := s.serviceCredential(r); ok {
			return s.identifyService(r, presented)
		}
		return caller{}, &refusal{http.StatusUnauthorized, "not_signed_in", err.Error()}
	}
	return caller{identity: identity}, nil
}

func (s *Server) identifySession(r *http.Request, token string) (caller, *refusal) {
	current, err := s.sessions.Resolve(r.Context(), token)
	switch {
	case errors.Is(err, session.ErrUnknown):
		return caller{}, refuseNotSignedIn
	case errors.Is(err, session.ErrEnded):
		return caller{}, refuseExpired
	case err != nil:
		slog.Error("session lookup failed", "error", err)
		return caller{}, refuseUnavailable
	}
	if !safeMethod(r.Method) {
		sameOrigin := s.transport.SameOrigin(s.transport.Describe(r), r.Header.Get("Origin"))
		if !sameOrigin || !session.ValidCSRF(token, r.Header.Get(session.CSRFHeader)) {
			return caller{}, refuseCSRF
		}
	}
	return caller{identity: current.Identity(), session: &current}, nil
}

func safeMethod(method string) bool { return method == http.MethodGet || method == http.MethodHead }

type signInStatus struct {
	AuthenticationEnabled bool      `json:"authentication_enabled"`
	SetupRequired         bool      `json:"setup_required"`
	SetupAllowed          bool      `json:"setup_allowed"`
	LocalSignInEnabled    bool      `json:"local_sign_in_enabled"`
	SSO                   ssoStatus `json:"sso"`
	EmailConfigured       bool      `json:"email_configured"`
	PasskeysAvailable     bool      `json:"passkeys_available"`
	// PasskeysReason says why passkeys cannot be used at this address.
	PasskeysReason   string `json:"passkeys_unavailable_reason,omitempty"`
	InstallationName string `json:"installation_name"`
}

type ssoStatus struct {
	Enabled bool `json:"enabled"`
}

// handleSignInStatus tells a signed-out page what to show.
func (s *Server) handleSignInStatus(w http.ResponseWriter, r *http.Request) {
	connection := s.transport.Describe(r)
	status := signInStatus{
		AuthenticationEnabled: s.auth.Enabled(),
		SetupAllowed:          connection.Secure || connection.Loopback,
		InstallationName:      "Consize",
	}
	if s.auth.Enabled() && s.identities != nil {
		site, reason := s.passkeySite(r)
		status.PasskeysAvailable, status.PasskeysReason = site != nil, reason
		instance, err := s.identities.GetIdentityInstance(r.Context())
		if err != nil {
			slog.Error("sign-in status unavailable", "error", err)
			refuseUnavailable.write(w)
			return
		}
		status.SetupRequired = instance.SetupCompletedAt == nil
		status.LocalSignInEnabled = instance.LocalSignInEnabled
		enabled, err := s.ssoActive(r.Context())
		if err != nil {
			slog.Error("sign-in status unavailable", "error", err)
			refuseUnavailable.write(w)
			return
		}
		status.SSO.Enabled = enabled
		// A page that is signed out only needs email for links.
		if s.mailer != nil && s.mailer.CanLink() {
			if status.EmailConfigured, err = s.mailer.CanQueue(r.Context()); err != nil {
				slog.Error("sign-in status unavailable", "error", err)
				refuseUnavailable.write(w)
				return
			}
		}
	}
	writeJSON(w, http.StatusOK, status)
}

type sessionView struct {
	State                  session.State     `json:"state"`
	Kind                   string            `json:"kind"`
	User                   userView          `json:"user"`
	Permissions            []auth.Permission `json:"permissions"`
	MFAMethods             []string          `json:"mfa_methods,omitempty"`
	AuthMethod             string            `json:"auth_method,omitempty"`
	RecoveryCodesRemaining *int              `json:"recovery_codes_remaining,omitempty"`
	// Recovered is true after a sign-in with a recovery code, until a new factor
	// is confirmed. The session can only set up that factor.
	Recovered bool `json:"recovered,omitempty"`
	// Notices are for Instance administrators: what an operator did to an
	// account with the local recovery command, until each one is dismissed.
	Notices             []noticeView `json:"notices,omitempty"`
	IdleExpiresAt       *time.Time   `json:"idle_expires_at,omitempty"`
	AbsoluteExpiresAt   *time.Time   `json:"absolute_expires_at,omitempty"`
	RecentAuthExpiresAt *time.Time   `json:"recent_auth_expires_at,omitempty"`
}

type userView struct {
	ID            string `json:"id,omitempty"`
	Username      string `json:"username,omitempty"`
	Email         string `json:"email,omitempty"`
	EmailVerified *bool  `json:"email_verified,omitempty"`
	DisplayName   string `json:"display_name"`
	Role          string `json:"role,omitempty"`
	CanApprove    *bool  `json:"can_approve,omitempty"`
}

func (s *Server) handleCurrentSession(w http.ResponseWriter, r *http.Request, c caller) {
	if c.session == nil {
		kind, name := c.identity.Kind, c.identity.Subject
		if kind == auth.KindService {
			// The contract calls every bearer credential a token.
			kind, name = auth.KindToken, c.identity.Name
		}
		writeJSON(w, http.StatusOK, sessionView{State: session.Active, Kind: kind, Permissions: c.identity.Permissions(),
			User: userView{DisplayName: name, Role: c.identity.Role}})
		return
	}
	view, err := s.personView(r, *c.session)
	if err != nil {
		slog.Error("current session unavailable", "error", err)
		refuseUnavailable.write(w)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) personView(r *http.Request, c session.Current) (sessionView, error) {
	user := c.User
	view := sessionView{State: c.State, Kind: auth.KindUser, Permissions: []auth.Permission{}, AuthMethod: c.Session.AuthMethod,
		User:          userView{DisplayName: user.DisplayName},
		IdleExpiresAt: &c.Session.IdleExpiresAt, AbsoluteExpiresAt: &c.Session.AbsoluteExpiresAt}
	if view.User.DisplayName == "" {
		view.User.DisplayName = user.Username
	}
	// Someone with only the password learns no more than the name and how to
	// finish signing in.
	if c.State == session.MFAEnrolmentRequired {
		if c.Recovered {
			codes, err := s.identities.ListUnusedRecoveryCodes(r.Context(), user.ID)
			if err != nil {
				return sessionView{}, err
			}
			remaining := len(codes)
			view.Recovered, view.RecoveryCodesRemaining = true, &remaining
		}
		return view, nil
	}
	codes, err := s.identities.ListUnusedRecoveryCodes(r.Context(), user.ID)
	if err != nil {
		return sessionView{}, err
	}
	if c.State == session.MFARequired {
		site, _ := s.passkeySite(r)
		factors, err := s.identities.ListMFAFactors(r.Context(), user.ID)
		if err != nil {
			return sessionView{}, err
		}
		view.MFAMethods = mfaMethods(factors, len(codes), site.Host())
		return view, nil
	}
	remaining, verified := len(codes), user.EmailVerifiedAt != nil
	view.RecoveryCodesRemaining = &remaining
	view.Permissions = c.Identity().Permissions()
	view.User.ID, view.User.Username, view.User.Email, view.User.Role = user.ID, user.Username, user.Email, user.Role
	view.User.EmailVerified, view.User.CanApprove = &verified, &user.CanApprove
	if until := c.RecentAuthUntil(); !until.IsZero() {
		view.RecentAuthExpiresAt = &until
	}
	if user.Role == store.RoleAdmin {
		if view.Notices, err = s.noticesFor(r, user.ID); err != nil {
			return sessionView{}, err
		}
	}
	return view, nil
}

// mfaMethods lists what can answer a sign-in here. A passkey for another address
// cannot, and neither can any passkey through a port-forward.
func mfaMethods(factors []store.MFAFactor, codes int, passkeyHost string) []string {
	confirmed := map[string]bool{}
	for _, factor := range factors {
		confirmed[factor.Type] = confirmed[factor.Type] || factor.Works(passkeyHost)
	}
	var out []string
	for _, kind := range []string{store.FactorTOTP, store.FactorPasskey} {
		if confirmed[kind] {
			out = append(out, kind)
		}
	}
	if codes > 0 {
		out = append(out, "recovery_code")
	}
	return out
}

func (s *Server) handleSignOut(w http.ResponseWriter, r *http.Request, c caller) {
	if c.session == nil {
		refuseNotSignedIn.write(w)
		return
	}
	if err := s.sessions.End(r.Context(), c.session.Session.ID, "sign_out"); err != nil {
		slog.Error("sign-out failed", "error", err)
		refuseUnavailable.write(w)
		return
	}
	// The session has already ended, so a failed audit write must not report
	// that sign-out failed.
	if s.audit != nil {
		ctx := r.Context()
		signedOut, _ := audit.Lookup(audit.EventSignedOut)
		if _, err := s.audit.Append(ctx, signedOut.Input(audit.Occurrence{
			Actor: requestActor(ctx), CorrelationID: correlationFromContext(ctx), Origin: audit.OriginFromContext(ctx),
		})); err != nil {
			slog.Error("sign-out not audited", "error", err)
		}
	}
	session.ClearCookies(w, s.transport.Describe(r))
	w.WriteHeader(http.StatusNoContent)
}
