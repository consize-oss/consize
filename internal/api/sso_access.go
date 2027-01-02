package api

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/sso"
	"github.com/consize-oss/consize/internal/store"
)

// ---- connecting an account ----

// linkingSession is the session that starts to connect its account. The route
// is public for sign-in, so the checks of a signed-in route are made here.
func (s *Server) linkingSession(w http.ResponseWriter, r *http.Request) (string, bool) {
	c, refused := s.identify(r)
	switch {
	case refused != nil:
		refused.write(w)
	case c.session == nil:
		refuseNotSignedIn.write(w)
	case c.session.State != session.Active:
		partialRefusals[c.session.State].write(w)
	case !s.sessions.Recent(*c.session):
		refuseNotRecent.write(w)
	default:
		return c.session.Session.ID, true
	}
	return "", false
}

// finishLink sends the browser back to the page that started, with the result.
// The store records a connection; one that fails is recorded here.
func (s *Server) finishLink(w http.ResponseWriter, r *http.Request, returnTo, code, check string) {
	values := url.Values{"sso_link": {"connected"}}
	if code != "" {
		values = url.Values{"error": {code}, "check": {check}}
		actor := audit.Actor{Type: "anonymous", ID: "anonymous"}
		if c, refused := s.identify(r); refused == nil && c.session != nil {
			actor = requestActor(auth.WithIdentity(r.Context(), c.identity))
		}
		if err := s.recordSignIn(r, audit.EventSSOSignInDenied, check, actor, map[string]any{"method": "sso", "operation": "link"}); err != nil {
			slog.Error("failed connection to single sign-on not audited", "error", err)
		}
	}
	// returnTo was checked to be a path on this site. It can have its own query.
	target, err := url.Parse(returnTo)
	if err != nil || target.Host != "" || target.Scheme != "" {
		target = &url.URL{Path: "/"}
	}
	query := target.Query()
	for _, key := range []string{"sso_link", "error", "check"} {
		query.Del(key)
	}
	for key, value := range values {
		query[key] = value
	}
	target.RawQuery = query.Encode()
	http.Redirect(w, r, target.String(), http.StatusSeeOther)
}

// completeSSOLink connects the verified identity to the person who started. It
// must be the same session, still signed in.
func (s *Server) completeSSOLink(w http.ResponseWriter, r *http.Request, attempt store.SSOSignInAttempt, identity sso.Identity) {
	c, refused := s.identify(r)
	if refused != nil || c.session == nil || c.session.State != session.Active || c.session.Session.ID != attempt.LinkSessionID {
		s.finishLink(w, r, attempt.ReturnTo, "sso_failed", "session")
		return
	}
	// The provider was asked to check the person again. If it says it did not,
	// whoever sits at this browser may not be the owner of that identity.
	if !identity.AuthenticatedAt.IsZero() && identity.AuthenticatedAt.Before(attempt.ExpiresAt.Add(-ssoAttemptTimeout-time.Minute)) {
		s.finishLink(w, r, attempt.ReturnTo, "sso_failed", "not_fresh")
		return
	}
	ctx := audit.WithOrigin(auth.WithIdentity(r.Context(), c.identity), s.requestOrigin(r))
	ctx = audit.WithCorrelation(audit.WithActor(ctx, requestActor(ctx)), correlationFromContext(ctx))
	err := s.sso.store.LinkSSO(ctx, c.session.User.ID, identity.Issuer, identity.Subject, attempt.Revision)
	check := ""
	switch {
	case err == nil:
		s.finishLink(w, r, attempt.ReturnTo, "", "")
		return
	case errors.Is(err, store.ErrSSOChanged):
		check = store.RefusedSettingsChanged
	case errors.Is(err, store.ErrAccountHasLink):
		check = "already_connected"
	case errors.Is(err, store.ErrExternalIdentityLinked):
		check = "already_linked"
	default:
		s.ssoUnavailable(w, err)
		return
	}
	s.finishLink(w, r, attempt.ReturnTo, "sso_failed", check)
}

func (s *Server) handleUnlinkSSO(w http.ResponseWriter, r *http.Request, c caller) {
	if s.sso.store == nil {
		refuseUnavailable.write(w)
		return
	}
	err := s.sso.store.UnlinkSSO(r.Context(), c.session.User.ID)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, store.ErrIdentityNotFound):
		writeConflict(w, http.StatusNotFound, "not_found", "your account is not connected to single sign-on")
	case errors.Is(err, store.ErrLastSignInMethod):
		writeConflict(w, http.StatusConflict, "last_sign_in_method", "single sign-on is your only way to sign in")
	default:
		s.ssoUnavailable(w, err)
	}
}

// ---- group mappings ----

type mappingInput struct {
	Group      string `json:"group"`
	Role       string `json:"role"`
	CanApprove bool   `json:"can_approve"`
}

type mappingView struct {
	ID          string         `json:"id"`
	Group       string         `json:"group"`
	Role        string         `json:"role"`
	CanApprove  bool           `json:"can_approve"`
	MemberCount int            `json:"member_count"`
	Members     []store.Person `json:"members"`
}

func people(list []store.Person) []store.Person {
	if list == nil {
		return []store.Person{}
	}
	return list
}

func viewMapping(m store.GroupMapping) mappingView {
	return mappingView{m.ID, m.Group, m.Role, m.CanApprove, m.MemberCount, people(m.Members)}
}

func (s *Server) readMapping(w http.ResponseWriter, r *http.Request) (store.GroupMappingInput, bool) {
	var in mappingInput
	if !decodeAccess(w, r, &in) {
		return store.GroupMappingInput{}, false
	}
	var out []violation
	// Names are compared exactly, so nothing is trimmed on the person's behalf.
	if in.Group == "" || !printable(in.Group, 256) || strings.TrimSpace(in.Group) != in.Group || !utf8.ValidString(in.Group) {
		out = append(out, violation{"group", "enter the group exactly as the provider sends it, up to 256 characters"})
	}
	if in.Role != auth.RoleViewer && in.Role != auth.RoleOperator && in.Role != auth.RoleAdmin {
		out = append(out, violation{"role", "choose viewer, operator or admin"})
	}
	if in.CanApprove && in.Role == auth.RoleViewer {
		out = append(out, violation{"can_approve", "a viewer cannot approve changes; choose the operator role"})
	}
	if len(out) > 0 {
		writeJSON(w, http.StatusUnprocessableEntity, validationError{"check the highlighted settings", "validation_failed", out})
		return store.GroupMappingInput{}, false
	}
	return store.GroupMappingInput{Group: in.Group, Role: in.Role, CanApprove: in.CanApprove}, true
}

func (s *Server) mappingFailed(w http.ResponseWriter, err error) {
	invalid := func(message string) {
		writeJSON(w, http.StatusUnprocessableEntity, validationError{"check the highlighted settings", "validation_failed", []violation{{"group", message}}})
	}
	switch {
	case errors.Is(err, store.ErrIdentityNotFound):
		writeConflict(w, http.StatusNotFound, "not_found", "there is no such mapping")
	case errors.Is(err, store.ErrGroupMapped):
		invalid("this group already has a mapping")
	case errors.Is(err, store.ErrTooManyMappings):
		invalid("the limit of 200 mappings is reached")
	case errors.Is(err, store.ErrLastAdministrator):
		writeConflict(w, http.StatusConflict, "last_administrator", "no administrator could sign in after this change")
	case errors.Is(err, store.ErrOwnAccountChange):
		writeConflict(w, http.StatusConflict, "own_account_change", "this would reduce your own access; ask another administrator")
	default:
		s.ssoUnavailable(w, err)
	}
}

func (s *Server) handleGroupMappings(w http.ResponseWriter, r *http.Request) {
	if s.sso.store == nil {
		refuseUnavailable.write(w)
		return
	}
	if r.Method == http.MethodPost {
		in, ok := s.readMapping(w, r)
		if !ok {
			return
		}
		created, err := s.sso.store.CreateGroupMapping(r.Context(), in)
		if errors.Is(err, store.ErrIdentityNotFound) {
			writeConflict(w, http.StatusConflict, "feature_not_configured", "save the single sign-on settings first")
			return
		}
		if err != nil {
			s.mappingFailed(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, viewMapping(created))
		return
	}
	mappings, err := s.sso.store.ListGroupMappings(r.Context())
	if err != nil {
		s.ssoUnavailable(w, err)
		return
	}
	view := struct {
		Mappings []mappingView `json:"mappings"`
	}{[]mappingView{}}
	for _, m := range mappings {
		view.Mappings = append(view.Mappings, viewMapping(m))
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleGroupMapping(w http.ResponseWriter, r *http.Request) {
	if s.sso.store == nil {
		refuseUnavailable.write(w)
		return
	}
	identity, _ := auth.FromContext(r.Context())
	if r.Method == http.MethodDelete {
		if err := s.sso.store.DeleteGroupMapping(r.Context(), r.PathValue("id"), identity.Subject); err != nil {
			s.mappingFailed(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	in, ok := s.readMapping(w, r)
	if !ok {
		return
	}
	updated, err := s.sso.store.UpdateGroupMapping(r.Context(), r.PathValue("id"), in, identity.Subject)
	if err != nil {
		s.mappingFailed(w, err)
		return
	}
	writeJSON(w, http.StatusOK, viewMapping(updated))
}

// ---- local sign-in ----

type signInSettingsView struct {
	LocalSignInEnabled bool           `json:"local_sign_in_enabled"`
	SSOVerified        bool           `json:"sso_verified"`
	WithoutSSO         int            `json:"people_without_sso"`
	People             []store.Person `json:"people"`
}

func (s *Server) handleSignInSettings(w http.ResponseWriter, r *http.Request) {
	if s.sso.store == nil {
		refuseUnavailable.write(w)
		return
	}
	// The provider also has to work at this address, which only the server knows.
	offered, err := s.ssoActive(r.Context())
	if err != nil {
		s.ssoUnavailable(w, err)
		return
	}
	var settings store.LocalSignIn
	if r.Method == http.MethodPut {
		var in struct {
			Enabled *bool `json:"local_sign_in_enabled"`
		}
		if !decodeAccess(w, r, &in) {
			return
		}
		if in.Enabled == nil {
			writeJSON(w, http.StatusUnprocessableEntity, validationError{"check the highlighted settings", "validation_failed",
				[]violation{{"local_sign_in_enabled", "say whether local sign-in is enabled"}}})
			return
		}
		err = store.ErrSignInGuard
		if *in.Enabled || offered {
			settings, err = s.sso.store.SetLocalSignIn(r.Context(), *in.Enabled)
		}
		switch {
		case errors.Is(err, store.ErrSignInGuard):
			writeConflict(w, http.StatusConflict, "sso_not_verified", "an administrator must sign in with single sign-on within the hour before local sign-in is turned off")
			return
		case errors.Is(err, store.ErrLastAdministrator):
			writeConflict(w, http.StatusConflict, "last_administrator", "no active administrator is connected to single sign-on")
			return
		}
	} else {
		settings, err = s.sso.store.GetLocalSignIn(r.Context())
	}
	if err != nil {
		slog.Error("sign-in settings request failed", "error", err)
		refuseUnavailable.write(w)
		return
	}
	writeJSON(w, http.StatusOK, signInSettingsView{settings.Enabled, settings.Verified && offered, settings.WithoutSSO, people(settings.People)})
}
