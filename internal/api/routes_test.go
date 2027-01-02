package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/auth"
)

// routePermissions pins who may call each served operation. Changing it is a
// security decision.
var parameterName = regexp.MustCompile(`\{[^}]+\}`)

var routePermissions = []string{
	"GET /api/health public",
	"GET /api/auth/status public",
	"GET /api/auth/sso/callback public",
	"POST /api/auth/sso/start public-or-session",
	"GET /api/settings/email access.manage",
	"PUT /api/settings/email access.manage recent",
	"POST /api/settings/email/test access.manage recent",
	"GET /api/settings/sso access.manage",
	"PUT /api/settings/sso access.manage recent",
	"POST /api/settings/sso/test access.manage recent",
	"POST /api/settings/sso/test-sign-in access.manage recent",
	"GET /api/settings/sso/group-mappings access.manage",
	"POST /api/settings/sso/group-mappings access.manage recent",
	"PUT /api/settings/sso/group-mappings/{id} access.manage recent",
	"DELETE /api/settings/sso/group-mappings/{id} access.manage recent",
	"GET /api/settings/sign-in access.manage",
	"PUT /api/settings/sign-in access.manage recent",
	"DELETE /api/account/sso-link signed-in recent",
	"GET /api/auth/session session-or-bearer",
	"POST /api/auth/sign-out any-session",
	"POST /api/auth/sign-in public",
	"POST /api/auth/password-reset/complete public",
	"POST /api/auth/notices/{id}/dismiss signed-in",
	"POST /api/auth/setup public",
	"POST /api/auth/setup/verify public",
	"POST /api/auth/reauthenticate mfa-enrolment",
	"GET /api/auth/mfa/factors mfa-enrolment",
	"POST /api/auth/mfa/totp mfa-enrolment recent",
	"POST /api/auth/mfa/totp/confirm mfa-enrolment recent",
	"PATCH /api/auth/mfa/factors/{id} signed-in",
	"DELETE /api/auth/mfa/factors/{id} signed-in recent",
	"POST /api/auth/mfa/recovery-codes signed-in recent",
	"POST /api/auth/mfa/challenge mfa-challenge",
	"POST /api/auth/mfa/recovery mfa-challenge",
	"POST /api/account/password signed-in recent",
	"PATCH /api/account/profile signed-in",
	"GET /api/account/sessions signed-in",
	"DELETE /api/account/sessions/{id} signed-in",
	"POST /api/account/revoke-other-sessions signed-in",
	"GET /api/users access.manage",
	"GET /api/users/{id} access.manage",
	"PATCH /api/users/{id} access.manage recent",
	"POST /api/users/{id}/disable access.manage recent",
	"POST /api/users/{id}/enable access.manage recent",
	"GET /api/users/{id}/sessions access.manage",
	"DELETE /api/users/{id}/sessions/{id} access.manage recent",
	"POST /api/users/{id}/revoke-sessions access.manage recent",
	"POST /api/users/{id}/reset-mfa access.manage recent",
	"POST /api/users/{id}/password-reset access.manage recent",
	"DELETE /api/users/{id}/password-reset access.manage recent",
	"GET /api/service-credentials access.manage",
	"POST /api/service-credentials access.manage recent",
	"POST /api/service-credentials/{id}/rotate access.manage recent",
	"POST /api/service-credentials/{id}/revoke access.manage recent",
	"POST /api/auth/mfa/passkeys/options mfa-enrolment recent",
	"POST /api/auth/mfa/passkeys mfa-enrolment recent",
	"POST /api/auth/mfa/challenge/passkey-options mfa-challenge",
	"POST /api/auth/reauthenticate/passkey-options signed-in",
	"GET /api/dashboard read",
	"GET /api/resources read",
	"POST /api/resources integrations.manage",
	"GET /api/resources/inventory read",
	"GET /api/plugins read",
	"GET /api/onboarding integrations.manage",
	"POST /api/discovery discovery.run",
	"GET /api/discovery/runs discovery.run",
	"POST /api/discovery/runs discovery.run",
	"GET /api/evidence/collections discovery.run",
	"POST /api/evidence/collections discovery.run",
	"GET /api/evidence/quality discovery.run",
	"GET /api/recommendations read",
	"POST /api/recommendations/generate recommendations.review",
	"GET /api/recommendations/{id} read",
	"POST /api/recommendations/{id}/accept recommendations.review",
	"POST /api/recommendations/{id}/reject recommendations.review",
	"POST /api/recommendations/{id}/regenerate recommendations.review",
	"GET /api/recommendations/{id}/safety read",
	"POST /api/recommendations/{id}/evaluate recommendations.review",
	"POST /api/recommendations/{id}/preflight recommendations.review",
	"GET /api/recommendations/{id}/preflights read",
	"POST /api/recommendations/{id}/plan recommendations.review",
	"POST /api/recommendations/{id}/execute changes.request",
	"POST /api/recommendations/{id}/cancel changes.recover",
	"POST /api/recommendations/{id}/recover changes.recover",
	"POST /api/recommendations/{id}/reconcile changes.recover",
	"GET /api/evaluation-runs read",
	"POST /api/evaluation-runs recommendations.review",
	"GET /api/evaluation-runs/{id} read",
	"GET /api/preflights/{id} read",
	"POST /api/preflights/{id}/cancel recommendations.review",
	"GET /api/policies read",
	"GET /api/policies/{id} read",
	"POST /api/policies/validate policies.manage",
	"POST /api/policies/reload policies.manage",
	"GET /api/actions read",
	"GET /api/action-records read",
	"GET /api/jobs read",
	"GET /api/jobs/health read",
	"GET /api/jobs/{id} read",
	"GET /api/jobs/{id}/timeline read",
	"GET /api/verifications read",
	"GET /api/verifications/outcomes read",
	"GET /api/verifications/health read",
	"GET /api/verifications/{id} read",
	"GET /api/verifications/{id}/attempts read",
	"GET /api/audit read",
	"GET /api/audit/export read",
	"GET /api/audit/health read",
	"GET /api/audit/integrity read",
}

func sorted(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return out
}

func TestEveryRouteDeclaresItsPinnedPermission(t *testing.T) {
	s, _, _ := apiFixture(t)
	var got []string
	for _, rt := range s.routes() {
		if rt.public {
			verb := http.MethodGet
			w := httptest.NewRecorder()
			if rt.handler(w, httptest.NewRequest(verb, rt.pattern, nil)); w.Code == http.StatusMethodNotAllowed {
				verb = http.MethodPost
			}
			level := " public"
			if rt.orSession {
				level += "-or-session"
			}
			got = append(got, verb+" "+rt.pattern+level)
		}
		if rt.session != nil {
			for _, sr := range rt.session.all() {
				level := "any-session"
				if sr.method == http.MethodGet {
					level = "session-or-bearer"
				}
				if !sr.partial {
					level = "signed-in"
				}
				switch {
				case slices.Equal(sr.states, enrolling):
					level = "mfa-enrolment"
				case slices.Equal(sr.states, challenge):
					level = "mfa-challenge"
				}
				if sr.recent {
					level += " recent"
				}
				got = append(got, sr.method+" "+parameterName.ReplaceAllString(rt.pattern, "{id}")+" "+level)
			}
		}
		for verb, permission := range rt.needs {
			entry := verb + " " + parameterName.ReplaceAllString(rt.pattern, "{id}") + " " + string(permission)
			if slices.Contains(rt.recent, verb) {
				entry += " recent"
			}
			got = append(got, entry)
		}
	}
	if got, want := sorted(got), sorted(routePermissions); !slices.Equal(got, want) {
		t.Fatalf("route permissions changed\ngot:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestContractStatesTheServedPermissions(t *testing.T) {
	_, operations := loadContract(t)
	var got []string
	for _, o := range operations {
		if !o.planned() {
			access, _ := o.spec["x-consize-access"].(string)
			if o.spec["x-consize-recent-authentication"] == true {
				access += " recent"
			}
			got = append(got, o.method+" "+parameterName.ReplaceAllString(o.path, "{id}")+" "+access)
		}
	}
	if got, want := sorted(got), sorted(routePermissions); !slices.Equal(got, want) {
		t.Fatalf("openapi.yaml and the routes disagree\ngot:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestUndeclaredRoutesAreRefused(t *testing.T) {
	ok := func(http.ResponseWriter, *http.Request) {}
	for name, rt := range map[string]route{
		"no permission":      {pattern: "/a", handler: ok},
		"empty permission":   {pattern: "/a", needs: get(""), handler: ok},
		"unknown permission": {pattern: "/a", needs: get("everything"), handler: ok},
		"read-only write":    {pattern: "/a", needs: post(auth.PermissionRead), handler: ok},
		"public and guarded": {pattern: "/a", needs: get(auth.PermissionRead), public: true, handler: ok},
		"guarded for some":   {pattern: "/a", needs: get(auth.PermissionRead), orSession: true, handler: ok},
		"no handler":         {pattern: "/a", needs: get(auth.PermissionRead)},
	} {
		if validateRoutes([]route{rt}) == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	twice := route{pattern: "/a", public: true, handler: ok}
	if validateRoutes([]route{twice, twice}) == nil {
		t.Error("a duplicate route was accepted")
	}
}

var principals = []struct {
	name     string
	token    auth.TokenConfig
	expected []auth.Permission
}{
	{"viewer", auth.TokenConfig{Role: auth.RoleViewer}, []auth.Permission{"read"}},
	{"operator", auth.TokenConfig{Role: auth.RoleOperator}, []auth.Permission{"read", "discovery.run", "recommendations.review", "changes.request", "changes.recover"}},
	{"approver", auth.TokenConfig{Role: auth.RoleOperator, CanApprove: true}, []auth.Permission{"read", "discovery.run", "recommendations.review", "changes.request", "changes.approve", "changes.recover"}},
	{"admin", auth.TokenConfig{Role: auth.RoleAdmin}, []auth.Permission{"read", "discovery.run", "recommendations.review", "changes.approve", "changes.recover", "policies.manage", "integrations.manage", "access.manage"}},
}

func bearer(name string) string { return name + "-token-at-least-24-characters" }

func withPrincipals(t *testing.T, s *Server) {
	t.Helper()
	var callers []auth.TokenConfig
	for _, p := range principals {
		env := "CON86_" + strings.ToUpper(p.name)
		t.Setenv(env, bearer(p.name))
		p.token.Subject, p.token.TokenEnv = p.name, env
		callers = append(callers, p.token)
	}
	var err error
	if s.auth, err = auth.New(auth.Config{Enabled: true, Tokens: callers}); err != nil {
		t.Fatal(err)
	}
}

// Every route and method against every caller. Handlers are replaced, so this
// tests only who gets through.
func TestPermissionMatrix(t *testing.T) {
	s, _, _ := apiFixture(t)
	withPrincipals(t, s)
	for _, rt := range s.routes() {
		if rt.public || rt.session != nil {
			continue
		}
		reached := false
		rt.handler = func(w http.ResponseWriter, _ *http.Request) { reached = true; w.WriteHeader(http.StatusNoContent) }
		handler := s.protect(rt)
		call := func(verb, token string) int {
			reached = false
			r := httptest.NewRequest(verb, strings.ReplaceAll(rt.pattern, "{id}", "1"), nil)
			if token != "" {
				r.Header.Set("Authorization", "Bearer "+token)
			}
			w := httptest.NewRecorder()
			handler(w, r)
			return w.Code
		}
		for _, verb := range []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE"} {
			if code := call(verb, ""); code != 401 || reached {
				t.Errorf("anonymous %s %s: %d", verb, rt.pattern, code)
			}
			if code := call(verb, "not-a-configured-token-value"); code != 401 || reached {
				t.Errorf("unknown token %s %s: %d", verb, rt.pattern, code)
			}
			permission, served := rt.needs[verb]
			for _, p := range principals {
				want := 403
				if !served {
					want = 405
				} else if slices.Contains(p.expected, permission) {
					want = 204
					// A token with the permission is still not a person.
					if rt.signedIn {
						want = 401
					}
				}
				if code := call(verb, bearer(p.name)); code != want || reached != (want == 204) {
					t.Errorf("%s %s %s: %d, want %d", p.name, verb, rt.pattern, code, want)
				}
			}
		}
	}
}

func TestAdministratorCannotExecuteAndTheDenialIsAudited(t *testing.T) {
	s, st, _ := apiFixture(t)
	withPrincipals(t, s)
	w := serve(t, s, "POST", "/api/recommendations/1/execute", `{"mode":"approved"}`, "Authorization", "Bearer "+bearer("admin"))
	var body Conflict
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != 403 || body.Code != "permission_denied" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if jobs, _ := st.ListJobs(context.Background()); len(jobs) != 0 {
		t.Fatal("a refused request queued a change")
	}
	page, err := st.QueryAuditEvents(context.Background(), audit.Query{Family: string(audit.FamilyAuthorization), Limit: 10})
	if err != nil || len(page.Events) != 1 {
		t.Fatalf("denials recorded: %+v %v", page.Events, err)
	}
	event := page.Events[0]
	if event.Actor.ID != "admin" || event.Result != audit.ResultDenied || event.Details["operation"] != "POST /api/recommendations/{id}/execute" {
		t.Fatalf("event = %+v", event)
	}
	if raw, _ := json.Marshal(event); !strings.Contains(string(raw), "changes.request") || strings.Contains(string(raw), bearer("admin")) {
		t.Fatalf("event = %s", raw)
	}
}

// The caller cannot name who they are or what they may do.
func TestClientSuppliedIdentityIsIgnored(t *testing.T) {
	s, st, _ := apiFixture(t)
	withPrincipals(t, s)
	headers := []string{"Authorization", "Bearer " + bearer("viewer"), "X-Role", "admin", "X-Consize-Role", "operator", "X-Forwarded-User", "admin", "X-Actor", "admin"}
	if w := serve(t, s, "POST", "/api/recommendations/1/execute?role=operator&actor=operator&can_approve=true", `{"mode":"approved","role":"operator","actor":"operator"}`, headers...); w.Code != 403 {
		t.Fatalf("viewer: %d %s", w.Code, w.Body)
	}
	page, err := st.QueryAuditEvents(context.Background(), audit.Query{Family: string(audit.FamilyAuthorization), Limit: 10})
	if err != nil || len(page.Events) != 1 || page.Events[0].Actor.ID != "viewer" {
		t.Fatalf("%+v %v", page.Events, err)
	}
}

// A spelling of a path must not reach an operation under another one's permission.
func TestPathSpellingsDoNotChangeThePermission(t *testing.T) {
	s, _, _ := apiFixture(t)
	withPrincipals(t, s)
	for _, path := range []string{"/api/recommendations/1/execute/", "/api/recommendations/1%2Fexecute", "/api/recommendations/1/execute%2F", "//api/recommendations/1/execute", "/api/recommendations/1/plan/../execute", "/api/recommendations/1/plan%2F..%2Fexecute", "/api/recommendations/1/EXECUTE"} {
		r := httptest.NewRequest("POST", path, strings.NewReader(`{"mode":"approved"}`))
		r.Header.Set("Authorization", "Bearer "+bearer("admin"))
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code < 300 {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
}
