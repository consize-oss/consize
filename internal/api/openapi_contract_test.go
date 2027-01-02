package api

import (
	"os"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestOpenAPITracksImplementedRoutes(t *testing.T) {
	raw, err := os.ReadFile("../../openapi/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := yaml.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	paths := document["paths"].(map[string]any)
	var got []string
	for path, value := range paths {
		operations := value.(map[string]any)
		for method, operation := range operations {
			if method == "parameters" {
				continue
			}
			// Planned operations are checked in openapi_access_test.go.
			if operation.(map[string]any)["x-consize-status"] == "planned" {
				continue
			}
			got = append(got, strings.ToUpper(method)+" "+path)
		}
	}
	sort.Strings(got)
	want := []string{
		"GET /api/auth/status", "GET /api/auth/session", "POST /api/auth/sign-out",
		"POST /api/auth/sso/start", "POST /api/auth/sign-in", "POST /api/auth/setup", "POST /api/auth/setup/verify", "POST /api/auth/reauthenticate", "POST /api/account/password",
		"POST /api/auth/password-reset/complete", "PATCH /api/account/profile", "GET /api/account/sessions",
		"DELETE /api/account/sessions/{session_id}", "POST /api/account/revoke-other-sessions",
		"GET /api/users", "GET /api/users/{user_id}", "PATCH /api/users/{user_id}", "POST /api/users/{user_id}/disable",
		"POST /api/users/{user_id}/enable", "GET /api/users/{user_id}/sessions", "DELETE /api/users/{user_id}/sessions/{session_id}",
		"POST /api/users/{user_id}/revoke-sessions", "POST /api/users/{user_id}/password-reset", "POST /api/users/{user_id}/reset-mfa", "DELETE /api/users/{user_id}/password-reset", "POST /api/auth/notices/{notice_id}/dismiss",
		"GET /api/service-credentials", "POST /api/service-credentials", "POST /api/service-credentials/{credential_id}/rotate", "POST /api/service-credentials/{credential_id}/revoke",
		"GET /api/auth/mfa/factors", "POST /api/auth/mfa/totp", "POST /api/auth/mfa/totp/confirm", "PATCH /api/auth/mfa/factors/{factor_id}",
		"DELETE /api/auth/mfa/factors/{factor_id}", "POST /api/auth/mfa/recovery-codes", "POST /api/auth/mfa/challenge", "POST /api/auth/mfa/challenge/passkey-options", "POST /api/auth/mfa/passkeys", "POST /api/auth/mfa/passkeys/options", "POST /api/auth/reauthenticate/passkey-options", "POST /api/auth/mfa/recovery",
		"GET /api/auth/sso/callback", "GET /api/settings/sso", "PUT /api/settings/sso", "POST /api/settings/sso/test", "POST /api/settings/sso/test-sign-in",
		"DELETE /api/account/sso-link", "GET /api/settings/sso/group-mappings", "POST /api/settings/sso/group-mappings", "PUT /api/settings/sso/group-mappings/{mapping_id}",
		"DELETE /api/settings/sso/group-mappings/{mapping_id}", "GET /api/settings/sign-in", "PUT /api/settings/sign-in",
		"GET /api/settings/email", "PUT /api/settings/email", "POST /api/settings/email/test",
		"GET /api/action-records", "GET /api/actions", "GET /api/audit", "GET /api/audit/export",
		"GET /api/audit/health", "GET /api/audit/integrity", "GET /api/dashboard", "GET /api/health", "GET /api/jobs", "GET /api/jobs/health", "GET /api/jobs/{job_id}", "GET /api/jobs/{job_id}/timeline",
		"GET /api/verifications", "GET /api/verifications/health", "GET /api/verifications/outcomes", "GET /api/verifications/{job_id}", "GET /api/verifications/{job_id}/attempts",
		"GET /api/discovery/runs", "POST /api/discovery/runs", "GET /api/evidence/collections", "POST /api/evidence/collections", "GET /api/evidence/quality", "GET /api/onboarding", "GET /api/plugins", "GET /api/resources", "GET /api/resources/inventory", "POST /api/discovery",
		"POST /api/recommendations/generate", "POST /api/recommendations/{recommendation_id}/execute",
		"POST /api/recommendations/{recommendation_id}/plan", "POST /api/recommendations/{recommendation_id}/recover", "POST /api/recommendations/{recommendation_id}/reconcile",
		"POST /api/resources", "POST /api/recommendations/{recommendation_id}/cancel", "GET /api/recommendations",
		"GET /api/policies", "GET /api/policies/{policy_id}", "POST /api/policies/validate", "POST /api/policies/reload",
		"GET /api/recommendations/{recommendation_id}/safety", "POST /api/recommendations/{recommendation_id}/evaluate",
		"POST /api/recommendations/{recommendation_id}/preflight", "GET /api/recommendations/{recommendation_id}/preflights",
		"GET /api/preflights/{preflight_id}", "POST /api/preflights/{preflight_id}/cancel",
		"GET /api/recommendations/{recommendation_id}", "POST /api/recommendations/{recommendation_id}/accept",
		"POST /api/recommendations/{recommendation_id}/reject", "POST /api/recommendations/{recommendation_id}/regenerate",
		"GET /api/evaluation-runs", "POST /api/evaluation-runs", "GET /api/evaluation-runs/{run_id}",
	}
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("OpenAPI routes do not match implemented API routes\ngot:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestOpenAPIDeclaresRequestCorrelation(t *testing.T) {
	raw, err := os.ReadFile("../../openapi/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "X-Request-ID") || !strings.Contains(string(raw), "RequestId:") {
		t.Fatal("OpenAPI must declare the response correlation header")
	}
}
