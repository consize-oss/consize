package api

import (
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
)

// needs maps each method a route serves to the permission it requires.
type needs map[string]auth.Permission

// route is one API path. It is public, open to any session, or declares a
// permission for every method it serves; validateRoutes refuses anything else
// at startup.
type route struct {
	pattern string
	needs   needs
	public  bool
	handler http.HandlerFunc
	// orSession marks a public route whose handler also serves requests that
	// need a session, and checks those itself.
	orSession bool
	// session serves one method to a signed-in person, whatever their role.
	session *sessionRoute
	// signedIn refuses tokens and the local caller: only a person's session
	// may use the route.
	signedIn bool
	// recent lists the methods that need recent authentication.
	recent []string
	// person serves a signedIn route in place of handler, with who is calling.
	person personHandler
}

type personHandler func(http.ResponseWriter, *http.Request, caller)

type sessionRoute struct {
	method  string
	handler func(http.ResponseWriter, *http.Request, caller)
	// partial also admits a session that has not finished MFA, and a caller
	// without a session. Only the session operations use it.
	partial bool
	// recent needs the person to have confirmed their identity recently.
	recent bool
	// states lists the session states the route admits, for the routes that
	// manage MFA. Empty means a fully signed-in session only. It has no effect
	// with partial, which admits every state.
	states []session.State
	// also serves more methods on the same path, each with its own rules.
	also []sessionRoute
}

// forMethod returns the rules for a method, or nil if the path does not serve it.
func (sr *sessionRoute) forMethod(method string) *sessionRoute {
	if sr == nil {
		return nil
	}
	if sr.method == method {
		return sr
	}
	for i := range sr.also {
		if sr.also[i].method == method {
			return &sr.also[i]
		}
	}
	return nil
}

// all lists the route and the methods served with it.
func (sr *sessionRoute) all() []*sessionRoute {
	out := []*sessionRoute{sr}
	for i := range sr.also {
		out = append(out, &sr.also[i])
	}
	return out
}

// Sessions that are still setting up MFA may reach the routes that do it.
var (
	enrolling = []session.State{session.MFAEnrolmentRequired, session.Active}
	challenge = []session.State{session.MFARequired}
)

func get(p auth.Permission) needs  { return needs{http.MethodGet: p} }
func post(p auth.Permission) needs { return needs{http.MethodPost: p} }

// routes is the complete API. A handler is reachable only from here. Checks
// are instance-wide: no permission is limited to an environment or resource.
func (s *Server) routes() []route {
	const (
		read         = auth.PermissionRead
		discover     = auth.PermissionRunDiscovery
		review       = auth.PermissionReviewRecommendations
		change       = auth.PermissionRequestChanges
		recovery     = auth.PermissionRecoverChanges
		policies     = auth.PermissionManagePolicies
		integrations = auth.PermissionManageIntegrations
		access       = auth.PermissionManageAccess
	)
	readOnly := func(h http.HandlerFunc) http.HandlerFunc { return method(http.MethodGet, h) }
	write := func(h http.HandlerFunc) http.HandlerFunc { return method(http.MethodPost, h) }
	return []route{
		{pattern: "/api/health", public: true, handler: s.handleHealth},
		{pattern: "/api/auth/status", public: true, handler: readOnly(s.handleSignInStatus)},
		{pattern: "/api/auth/session", session: &sessionRoute{method: http.MethodGet, handler: s.handleCurrentSession, partial: true}},
		{pattern: "/api/auth/sign-out", session: &sessionRoute{method: http.MethodPost, handler: s.handleSignOut, partial: true}},
		{pattern: "/api/auth/setup/verify", public: true, handler: write(s.handleVerifySetup)},
		{pattern: "/api/auth/setup", public: true, handler: write(s.handleSetup)},
		{pattern: "/api/auth/sign-in", public: true, handler: write(s.handleSignIn)},
		{pattern: "/api/auth/password-reset/complete", public: true, handler: write(s.handleCompletePasswordReset)},
		{pattern: "/api/auth/notices/{id}/dismiss", session: &sessionRoute{method: http.MethodPost, handler: s.handleDismissNotice}},
		{pattern: "/api/auth/reauthenticate", session: &sessionRoute{method: http.MethodPost, handler: s.handleReauthenticate, states: enrolling}},
		{pattern: "/api/auth/reauthenticate/passkey-options", session: &sessionRoute{method: http.MethodPost, handler: s.startPasskeyUse(store.PasskeyConfirm)}},
		{pattern: "/api/auth/mfa/factors", session: &sessionRoute{method: http.MethodGet, handler: s.handleListFactors, states: enrolling}},
		{pattern: "/api/auth/mfa/totp", session: &sessionRoute{method: http.MethodPost, handler: s.handleStartTOTP, states: enrolling, recent: true}},
		{pattern: "/api/auth/mfa/totp/confirm", session: &sessionRoute{method: http.MethodPost, handler: s.handleConfirmTOTP, states: enrolling, recent: true}},
		{pattern: "/api/auth/mfa/passkeys/options", session: &sessionRoute{method: http.MethodPost, handler: s.handleStartPasskey, states: enrolling, recent: true}},
		{pattern: "/api/auth/mfa/passkeys", session: &sessionRoute{method: http.MethodPost, handler: s.handleRegisterPasskey, states: enrolling, recent: true}},
		{pattern: "/api/auth/mfa/factors/{id}", session: &sessionRoute{method: http.MethodPatch, handler: s.handleRenameFactor,
			also: []sessionRoute{{method: http.MethodDelete, handler: s.handleRemoveFactor, recent: true}}}},
		{pattern: "/api/auth/mfa/recovery-codes", session: &sessionRoute{method: http.MethodPost, handler: s.handleNewRecoveryCodes, recent: true}},
		{pattern: "/api/auth/mfa/challenge/passkey-options", session: &sessionRoute{method: http.MethodPost, handler: s.startPasskeyUse(store.PasskeySignIn), states: challenge}},
		{pattern: "/api/auth/mfa/challenge", session: &sessionRoute{method: http.MethodPost, handler: s.handleChallenge, states: challenge}},
		{pattern: "/api/auth/mfa/recovery", session: &sessionRoute{method: http.MethodPost, handler: s.handleRecoveryCode, states: challenge}},
		{pattern: "/api/account/password", session: &sessionRoute{method: http.MethodPost, handler: s.handleChangePassword, recent: true}},
		{pattern: "/api/account/sso-link", session: &sessionRoute{method: http.MethodDelete, handler: s.handleUnlinkSSO, recent: true}},
		{pattern: "/api/account/profile", session: &sessionRoute{method: http.MethodPatch, handler: s.handleProfile}},
		{pattern: "/api/account/sessions", session: &sessionRoute{method: http.MethodGet, handler: s.handleOwnSessions}},
		{pattern: "/api/account/sessions/{session_id}", session: &sessionRoute{method: http.MethodDelete, handler: s.handleRevokeOwnSession}},
		{pattern: "/api/account/revoke-other-sessions", session: &sessionRoute{method: http.MethodPost, handler: s.handleRevokeOtherSessions}},
		{pattern: "/api/users", needs: get(access), person: s.handleUserList, signedIn: true},
		{pattern: "/api/users/{user_id}", needs: needs{http.MethodGet: access, http.MethodPatch: access}, person: s.handleUser, signedIn: true, recent: []string{http.MethodPatch}},
		{pattern: "/api/users/{user_id}/disable", needs: post(access), person: s.handleDisableUser, signedIn: true, recent: []string{http.MethodPost}},
		{pattern: "/api/users/{user_id}/enable", needs: post(access), person: s.handleEnableUser, signedIn: true, recent: []string{http.MethodPost}},
		{pattern: "/api/users/{user_id}/sessions", needs: get(access), person: s.handleUserSessions, signedIn: true},
		{pattern: "/api/users/{user_id}/sessions/{session_id}", needs: needs{http.MethodDelete: access}, person: s.handleRevokeUserSession, signedIn: true, recent: []string{http.MethodDelete}},
		{pattern: "/api/users/{user_id}/revoke-sessions", needs: post(access), person: s.handleRevokeUserSessions, signedIn: true, recent: []string{http.MethodPost}},
		{pattern: "/api/users/{user_id}/reset-mfa", needs: post(access), person: s.handleResetMFA, signedIn: true, recent: []string{http.MethodPost}},
		{pattern: "/api/users/{user_id}/password-reset", needs: needs{http.MethodPost: access, http.MethodDelete: access}, person: s.handleResetLink, signedIn: true, recent: []string{http.MethodPost, http.MethodDelete}},
		{pattern: "/api/service-credentials", needs: needs{http.MethodGet: access, http.MethodPost: access}, signedIn: true, recent: []string{http.MethodPost}, handler: s.handleServiceCredentials},
		{pattern: "/api/service-credentials/{id}/rotate", needs: post(access), signedIn: true, recent: []string{http.MethodPost}, handler: write(s.handleRotateServiceCredential)},
		{pattern: "/api/service-credentials/{id}/revoke", needs: post(access), signedIn: true, recent: []string{http.MethodPost}, handler: write(s.handleRevokeServiceCredential)},
		// The provider redirects the browser here; the handler identifies it.
		{pattern: "/api/auth/sso/start", public: true, orSession: true, handler: write(s.handleSSOStart)},
		{pattern: "/api/auth/sso/callback", public: true, handler: readOnly(s.handleSSOCallback)},
		{pattern: "/api/settings/email", needs: needs{http.MethodGet: access, http.MethodPut: access}, handler: s.handleEmailSettings,
			signedIn: true, recent: []string{http.MethodPut}},
		{pattern: "/api/settings/email/test", needs: post(access), handler: write(s.handleTestEmail), signedIn: true, recent: []string{http.MethodPost}},
		{pattern: "/api/settings/sso", needs: needs{http.MethodGet: access, http.MethodPut: access}, handler: s.handleSSOSettings,
			signedIn: true, recent: []string{http.MethodPut}},
		{pattern: "/api/settings/sso/test", needs: post(access), handler: write(s.handleSSOTest), signedIn: true, recent: []string{http.MethodPost}},
		{pattern: "/api/settings/sso/test-sign-in", needs: post(access), handler: write(s.handleSSOTestSignIn), signedIn: true, recent: []string{http.MethodPost}},
		{pattern: "/api/settings/sso/group-mappings", needs: needs{http.MethodGet: access, http.MethodPost: access}, handler: s.handleGroupMappings,
			signedIn: true, recent: []string{http.MethodPost}},
		{pattern: "/api/settings/sso/group-mappings/{id}", needs: needs{http.MethodPut: access, http.MethodDelete: access}, handler: s.handleGroupMapping,
			signedIn: true, recent: []string{http.MethodPut, http.MethodDelete}},
		{pattern: "/api/settings/sign-in", needs: needs{http.MethodGet: access, http.MethodPut: access}, handler: s.handleSignInSettings,
			signedIn: true, recent: []string{http.MethodPut}},
		{pattern: "/api/dashboard", needs: get(read), handler: s.handleDashboard},
		{pattern: "/api/resources", needs: needs{http.MethodGet: read, http.MethodPost: integrations}, handler: s.handleResources},
		{pattern: "/api/resources/inventory", needs: get(read), handler: s.handleInventory},
		{pattern: "/api/plugins", needs: get(read), handler: s.handlePlugins},

		{pattern: "/api/onboarding", needs: get(integrations), handler: readOnly(s.handleOnboarding)},
		{pattern: "/api/discovery", needs: post(discover), handler: s.handleDiscovery},
		{pattern: "/api/discovery/runs", needs: needs{http.MethodGet: discover, http.MethodPost: discover}, handler: s.handleDiscoveryRuns},
		{pattern: "/api/evidence/collections", needs: needs{http.MethodGet: discover, http.MethodPost: discover}, handler: s.handleCollections},
		// Assessing quality queries the metrics provider, so it is a task and not a read.
		{pattern: "/api/evidence/quality", needs: get(discover), handler: s.handleEvidenceQuality},

		{pattern: "/api/recommendations", needs: get(read), handler: s.handleRecommendationList},
		{pattern: "/api/recommendations/generate", needs: post(review), handler: s.handleGenerateRecommendation},
		{pattern: "/api/recommendations/{id}", needs: get(read), handler: readOnly(s.handleRecommendationDetail)},
		{pattern: "/api/recommendations/{id}/accept", needs: post(review), handler: write(s.handleAccept)},
		{pattern: "/api/recommendations/{id}/reject", needs: post(review), handler: write(s.handleReject)},
		{pattern: "/api/recommendations/{id}/regenerate", needs: post(review), handler: write(s.handleRegenerate)},
		{pattern: "/api/evaluation-runs", needs: needs{http.MethodGet: read, http.MethodPost: review}, handler: s.handleEvaluationRuns},
		{pattern: "/api/evaluation-runs/{id}", needs: get(read), handler: readOnly(s.handleEvaluationRun)},

		{pattern: "/api/recommendations/{id}/safety", needs: get(read), handler: readOnly(s.handleSafety)},
		{pattern: "/api/recommendations/{id}/evaluate", needs: post(review), handler: write(s.handleEvaluate)},
		{pattern: "/api/recommendations/{id}/preflight", needs: post(review), handler: write(s.handlePreflightStart)},
		{pattern: "/api/recommendations/{id}/preflights", needs: get(read), handler: readOnly(s.handlePreflightList)},
		{pattern: "/api/preflights/{id}", needs: get(read), handler: readOnly(s.handlePreflight)},
		{pattern: "/api/preflights/{id}/cancel", needs: post(review), handler: write(s.handlePreflightCancel)},

		// A plan is a dry run. Only execute starts a change; the last three
		// stop, settle or undo one that was already started.
		{pattern: "/api/recommendations/{id}/plan", needs: post(review), handler: s.recommendationAction("plan")},
		{pattern: "/api/recommendations/{id}/execute", needs: post(change), handler: s.recommendationAction("execute")},
		{pattern: "/api/recommendations/{id}/cancel", needs: post(recovery), handler: s.recommendationAction("cancel")},
		{pattern: "/api/recommendations/{id}/recover", needs: post(recovery), handler: s.recommendationAction("recover")},
		{pattern: "/api/recommendations/{id}/reconcile", needs: post(recovery), handler: s.recommendationAction("reconcile")},

		{pattern: "/api/policies", needs: get(read), handler: readOnly(s.handlePolicies)},
		{pattern: "/api/policies/{id}", needs: get(read), handler: readOnly(s.handlePolicy)},
		{pattern: "/api/policies/validate", needs: post(policies), handler: write(s.handlePolicyValidate)},
		{pattern: "/api/policies/reload", needs: post(policies), handler: write(s.handlePolicyReload)},

		{pattern: "/api/actions", needs: get(read), handler: s.handleActions},
		{pattern: "/api/action-records", needs: get(read), handler: s.handleActionRecords},
		{pattern: "/api/jobs", needs: get(read), handler: s.handleJobs},
		{pattern: "/api/jobs/health", needs: get(read), handler: readOnly(s.handleJobHealth)},
		{pattern: "/api/jobs/{id}", needs: get(read), handler: readOnly(s.handleJob)},
		{pattern: "/api/jobs/{id}/timeline", needs: get(read), handler: readOnly(s.handleJobTimeline)},
		{pattern: "/api/verifications", needs: get(read), handler: readOnly(s.handleVerifications)},
		{pattern: "/api/verifications/outcomes", needs: get(read), handler: readOnly(s.handleVerificationOutcomes)},
		{pattern: "/api/verifications/health", needs: get(read), handler: readOnly(s.handleVerificationHealth)},
		{pattern: "/api/verifications/{id}", needs: get(read), handler: readOnly(s.handleVerification)},
		{pattern: "/api/verifications/{id}/attempts", needs: get(read), handler: readOnly(s.handleVerificationAttempts)},
		{pattern: "/api/audit", needs: get(read), handler: s.handleAudit},
		{pattern: "/api/audit/export", needs: get(read), handler: s.handleAuditExport},
		{pattern: "/api/audit/health", needs: get(read), handler: s.handleAuditHealth},
		{pattern: "/api/audit/integrity", needs: get(read), handler: s.handleAuditIntegrity},
	}
}

// validateRoutes refuses a route table that leaves access undecided.
func validateRoutes(routes []route) error {
	seen := map[string]bool{}
	for _, rt := range routes {
		if rt.session != nil {
			if rt.pattern == "" || rt.public || len(rt.needs) > 0 || rt.handler != nil || rt.person != nil || seen[rt.pattern] {
				return fmt.Errorf("route %q for a session must declare only that", rt.pattern)
			}
			methods := map[string]bool{}
			for _, sr := range rt.session.all() {
				if sr.method == "" || sr.handler == nil || sr.partial && (sr.recent || len(sr.states) > 0) || methods[sr.method] || len(sr.also) > 0 && sr != rt.session {
					return fmt.Errorf("route %q for a session must declare only that", rt.pattern)
				}
				methods[sr.method] = true
			}
			seen[rt.pattern] = true
			continue
		}
		switch {
		case rt.pattern == "" || (rt.handler == nil) == (rt.person == nil):
			return fmt.Errorf("route %q needs a pattern and a handler", rt.pattern)
		case seen[rt.pattern]:
			return fmt.Errorf("route %s is declared twice", rt.pattern)
		case rt.public && (len(rt.needs) > 0 || rt.person != nil):
			return fmt.Errorf("route %s is public and also declares permissions", rt.pattern)
		case !rt.public && len(rt.needs) == 0:
			return fmt.Errorf("route %s declares no permission and is not marked public", rt.pattern)
		}
		seen[rt.pattern] = true
		for _, verb := range rt.recent {
			if rt.needs[verb] == "" || !rt.signedIn {
				return fmt.Errorf("route %s %s needs recent authentication and so a permission and a session", verb, rt.pattern)
			}
		}
		if rt.orSession && !rt.public {
			return fmt.Errorf("route %s takes a session for some requests and so must be public", rt.pattern)
		}
		if rt.person != nil && !rt.signedIn {
			return fmt.Errorf("route %s passes on the caller and so must need a person", rt.pattern)
		}
		if rt.signedIn && rt.public {
			return fmt.Errorf("route %s is public and also needs a session", rt.pattern)
		}
		for verb, permission := range rt.needs {
			if !permission.Valid() {
				return fmt.Errorf("route %s %s has unknown permission %q", verb, rt.pattern, permission)
			}
			if verb != http.MethodGet && permission == auth.PermissionRead {
				return fmt.Errorf("route %s %s can change state and must need more than %q", verb, rt.pattern, permission)
			}
		}
	}
	return nil
}

// protect identifies the caller, then checks what the route declares for this
// method. Identity comes only from the credential. Only a partial session
// route admits a session that has not finished MFA.
func (s *Server) protect(rt route) http.HandlerFunc {
	methods := make([]string, 0, len(rt.needs))
	for verb := range rt.needs {
		methods = append(methods, verb)
	}
	if rt.session != nil {
		for _, sr := range rt.session.all() {
			methods = append(methods, sr.method)
		}
	}
	slices.Sort(methods)
	allow := strings.Join(methods, ", ")
	return s.withCORS(func(w http.ResponseWriter, r *http.Request) {
		// A signed-in page must not be readable from a cache after sign-out.
		w.Header().Set("Cache-Control", "no-store")
		c, refused := s.identify(r)
		if refused != nil {
			refused.write(w)
			return
		}
		identity := c.identity
		// The rules of the method asked for. For a method the path does not
		// serve, the first method's rules decide who is told it is unavailable.
		gate := rt.session.forMethod(r.Method)
		if gate == nil {
			gate = rt.session
		}
		if c.session != nil {
			if refused := gateState(gate, c.session.State); refused != nil {
				refused.write(w)
				return
			}
		}
		ctx := audit.WithOrigin(auth.WithIdentity(r.Context(), identity), s.requestOrigin(r))
		actor := requestActor(ctx)
		if c.session != nil {
			// The ID is the identity. The label is only for reading the history.
			actor.Display = c.session.User.DisplayName
			if actor.Display == "" {
				actor.Display = c.session.User.Username
			}
		}
		ctx = audit.WithActor(ctx, actor)
		if !slices.Contains(methods, r.Method) {
			w.Header().Set("Allow", allow)
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if sr := gate; sr != nil {
			if !sr.partial && c.session == nil {
				refuseNotSignedIn.write(w)
				return
			}
			if sr.recent && !s.sessions.Recent(*c.session) {
				refuseNotRecent.write(w)
				return
			}
			sr.handler(w, r.WithContext(audit.WithActor(ctx, requestActor(ctx))), c)
			return
		}
		permission := rt.needs[r.Method]
		if !identity.Can(permission) {
			s.recordDenial(r.WithContext(ctx), rt.pattern, permission)
			writeConflict(w, http.StatusForbidden, "permission_denied", fmt.Sprintf("the %s permission is required", permission))
			return
		}
		if rt.signedIn && c.session == nil {
			writeConflict(w, http.StatusUnauthorized, "not_signed_in", "sign in as an administrator to use this")
			return
		}
		if slices.Contains(rt.recent, r.Method) && !s.sessions.Recent(*c.session) {
			refuseNotRecent.write(w)
			return
		}
		if rt.person != nil {
			rt.person(w, r.WithContext(audit.WithActor(ctx, requestActor(ctx))), c)
			return
		}
		ctx = plugin.WithInvocation(ctx, plugin.InvocationIdentity{CorrelationID: correlationFromContext(ctx), Actor: identity.Subject})
		rt.handler(w, r.WithContext(audit.WithActor(ctx, requestActor(ctx))))
	})
}

// gateState decides whether a session in this state may reach a route. Only a
// session operation marked partial admits every state; an MFA route admits the
// states it lists; everything else needs a fully signed-in session.
func gateState(rule *sessionRoute, state session.State) *refusal {
	switch {
	case rule != nil && rule.partial:
		return nil
	case rule != nil && len(rule.states) > 0:
		if slices.Contains(rule.states, state) {
			return nil
		}
		if state == session.Active {
			return refuseNoChallenge
		}
	case state == session.Active:
		return nil
	}
	return partialRefusals[state]
}

// recordDenial keeps a refused request in the audit history. The request stays
// refused if the event cannot be stored.
func (s *Server) recordDenial(r *http.Request, pattern string, permission auth.Permission) {
	ctx := r.Context()
	if s.audit == nil {
		slog.Error("permission denial not audited", "error", "no audit store")
		return
	}
	denied, _ := audit.Lookup(audit.EventAccessDenied)
	_, err := s.audit.Append(ctx, denied.Input(audit.Occurrence{
		Actor: requestActor(ctx), CorrelationID: correlationFromContext(ctx), Origin: audit.OriginFromContext(ctx),
		// The pattern, not the path, so no caller-supplied text is stored.
		Details: map[string]any{"operation": r.Method + " " + pattern, "permissions": []any{string(permission)}, "http_status": http.StatusForbidden},
	}))
	if err != nil {
		slog.Error("permission denial not audited", "error", err)
	}
}
