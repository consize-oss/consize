package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/kubetest"
	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/preflight"
	"github.com/consize-oss/consize/internal/safety"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
	k8splugin "github.com/consize-oss/consize/pkg/plugins/kubernetes"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func serve(t *testing.T, s *Server, method, path, body string, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	s.Handler().ServeHTTP(w, r)
	return w
}

func decode[T any](t *testing.T, w *httptest.ResponseRecorder, status int) T {
	t.Helper()
	var out T
	if w.Code != status {
		t.Fatalf("status %d, want %d: %s", w.Code, status, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func safetyMode(t *testing.T, s *Server, mode string) SafetyMode {
	t.Helper()
	view := decode[SafetyView](t, serve(t, s, "GET", "/api/recommendations/1/safety", ""), 200)
	i := slices.IndexFunc(view.Modes, func(m SafetyMode) bool { return m.Mode == mode })
	if i < 0 {
		t.Fatalf("mode %s missing", mode)
	}
	return view.Modes[i]
}

func startPreflight(t *testing.T, s *Server, mode string, headers ...string) preflight.Operation {
	t.Helper()
	started := decode[preflight.Operation](t, serve(t, s, "POST", "/api/recommendations/1/preflight", `{"mode":"`+mode+`"}`, headers...), 202)
	s.preflights.Wait()
	return decode[preflight.Operation](t, serve(t, s, "GET", "/api/preflights/"+started.ID, ""), 200)
}

func TestPreflightOperationReportsAndCorrelates(t *testing.T) {
	s, st, client := apiFixture(t)
	for _, mode := range safetyModes {
		got := safetyMode(t, s, mode)
		if !got.Available || got.Preflight.State != PreflightNotRun {
			t.Fatalf("%s before: %+v", mode, got)
		}
	}
	client.ClearActions()
	operation := startPreflight(t, s, "approved", "X-Request-ID", "con27-correlation")
	if operation.Status != preflight.OperationCompleted || operation.Report == nil {
		t.Fatalf("operation: %+v", operation)
	}
	report := operation.Report
	if report.ID != operation.ID || report.Status != preflight.StatusPassed || report.Stage != preflight.StageOnDemand || report.PlanDigest == "" || len(report.Checks) == 0 {
		t.Fatalf("report: %+v", report)
	}
	for _, action := range client.Actions() {
		if kubetest.Stored(action) {
			t.Fatalf("preflight changed the cluster: %v", action)
		}
	}
	page, err := st.QueryAuditEvents(context.Background(), audit.Query{CorrelationID: "con27-correlation", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	types := map[string]bool{}
	for _, e := range page.Events {
		if e.Workflow.PreflightID == operation.ID {
			types[e.Type] = true
		}
	}
	if !types["preflight.requested"] || !types["preflight.started"] || !types["preflight.passed"] {
		t.Fatalf("audit chain: %v", types)
	}
	if got := safetyMode(t, s, "approved").Preflight; got.State != PreflightPassed && got.State != PreflightWarning {
		t.Fatalf("view: %+v", got)
	}
	if got := safetyMode(t, s, "dry_run").Preflight.State; got != PreflightNotRun {
		t.Fatalf("an approved report must not describe dry run: %s", got)
	}
	list := decode[PreflightList](t, serve(t, s, "GET", "/api/recommendations/1/preflights", ""), 200)
	if len(list.Operations) != 1 {
		t.Fatalf("history: %+v", list)
	}

	// A restart reads the same history.
	restarted, err := NewServer(st, s.plugins, s.policies, s.cfg)
	if err != nil {
		t.Fatal(err)
	}
	again := decode[preflight.Operation](t, serve(t, restarted, "GET", "/api/preflights/"+operation.ID, ""), 200)
	if again.Status != preflight.OperationCompleted || again.Report == nil || again.RecommendationID != 1 || again.Mode != "approved" {
		t.Fatalf("after restart: %+v", again)
	}
	decode[Conflict](t, serve(t, restarted, "POST", "/api/preflights/"+operation.ID+"/cancel", ""), 409)
	decode[map[string]string](t, serve(t, s, "GET", "/api/preflights/preflight-missing", ""), 404)
}

func TestSafetyViewMarksChangedInputsStale(t *testing.T) {
	s, st, _ := apiFixture(t)
	view := decode[SafetyView](t, serve(t, s, "GET", "/api/recommendations/1/safety", ""), 200)
	startPreflight(t, s, "dry_run")
	res, err := st.GetResource(context.Background(), "test")
	if err != nil {
		t.Fatal(err)
	}
	res.Criticality = "high"
	if _, err := st.UpsertResource(context.Background(), res); err != nil {
		t.Fatal(err)
	}
	got := safetyMode(t, s, "dry_run").Preflight
	if got.State != PreflightStale || !slices.Contains(got.StaleReasons, "inputs_changed") {
		t.Fatalf("stale: %+v", got)
	}
	body := `{"mode":"dry_run","expected_revision":"` + view.Revision + `"}`
	conflict := decode[Conflict](t, serve(t, s, "POST", "/api/recommendations/1/preflight", body), 409)
	if conflict.Code != "revision_conflict" || conflict.Revision == "" || conflict.Revision == view.Revision {
		t.Fatalf("conflict: %+v", conflict)
	}
}

func TestOnDemandReportDoesNotAuthorizeExecution(t *testing.T) {
	s, st, client := apiFixture(t)
	if got := startPreflight(t, s, "approved"); got.Report == nil || got.Report.Status != preflight.StatusPassed {
		t.Fatalf("preflight: %+v", got)
	}
	dep, err := client.AppsV1().Deployments("test").Get(context.Background(), "app", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dep.Status.UnavailableReplicas, dep.Status.ReadyReplicas, dep.Status.AvailableReplicas = 1, 0, 0
	if _, err := client.AppsV1().Deployments("test").UpdateStatus(context.Background(), dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	w := serve(t, s, "POST", "/api/recommendations/1/execute", `{"mode":"approved"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("execution reused an earlier report: %d %s", w.Code, w.Body)
	}
	jobs, err := st.ListJobs(context.Background())
	if err != nil || len(jobs) != 0 {
		t.Fatalf("jobs: %v %v", jobs, err)
	}
	if got := startPreflight(t, s, "approved"); got.Report == nil || got.Report.Status != preflight.StatusBlocked {
		t.Fatalf("rollout: %+v", got)
	}
	if got := safetyMode(t, s, "approved").Preflight.State; got != PreflightBlocked {
		t.Fatalf("state: %s", got)
	}
}

func TestSafetyRefusals(t *testing.T) {
	s, st, _ := apiFixture(t)
	decode[Conflict](t, serve(t, s, "POST", "/api/recommendations/1/preflight", `{"mode":"auto"}`), 409)
	for _, body := range []string{``, `{}`, `{"mode":"force"}`, `{"mode":"dry_run","plan":{}}`, `{"mode":"dry_run"}{}`} {
		if w := serve(t, s, "POST", "/api/recommendations/1/preflight", body); w.Code != 400 {
			t.Fatalf("%q: %d %s", body, w.Code, w.Body)
		}
	}
	if w := serve(t, s, "GET", "/api/recommendations/99/safety", ""); w.Code != 404 {
		t.Fatalf("missing: %d", w.Code)
	}
	rec, err := st.GetRecommendation(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	rec.PluginID, rec.ID, rec.EvidenceRefs = "absent", 0, []string{"metrics:test:other"}
	rec.AlgorithmID = "other-algorithm"
	other, err := st.CreateRecommendation(context.Background(), rec)
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/recommendations/" + jsonNumber(other) + "/"
	view := decode[SafetyView](t, serve(t, s, "GET", path+"safety", ""), 200)
	for _, m := range view.Modes {
		if m.Available || !slices.Contains(m.ReasonCodes, "action_plugin_unavailable") || m.Preflight.State != PreflightUnavailable || m.Policy.State != PolicyDenied {
			t.Fatalf("missing capability: %+v", m)
		}
	}
	decode[Conflict](t, serve(t, s, "POST", path+"preflight", `{"mode":"dry_run"}`), 409)
}

func jsonNumber(rec store.Recommendation) string {
	data, _ := json.Marshal(rec.ID)
	return string(data)
}

func TestSafetyRoutesEnforceRoles(t *testing.T) {
	s, _, _ := apiFixture(t)
	readerBearer, operatorBearer := strings.Repeat("r", 40), strings.Repeat("o", 40)
	t.Setenv("CON27_VIEWER", readerBearer)
	t.Setenv("CON27_OPERATOR", operatorBearer)
	var err error
	s.auth, err = auth.New(auth.Config{Enabled: true, Tokens: []auth.TokenConfig{{Subject: "reader", Role: auth.RoleViewer, TokenEnv: "CON27_VIEWER"}, {Subject: "operator", Role: auth.RoleOperator, TokenEnv: "CON27_OPERATOR"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		method, path, bearer string
		status               int
	}{
		{"GET", "/api/policies", "", 401},
		{"GET", "/api/policies", readerBearer, 200},
		{"GET", "/api/recommendations/1/safety", readerBearer, 200},
		{"POST", "/api/recommendations/1/evaluate", readerBearer, 403},
		{"POST", "/api/recommendations/1/preflight", readerBearer, 403},
		{"POST", "/api/preflights/x/cancel", readerBearer, 403},
		{"POST", "/api/recommendations/1/evaluate", operatorBearer, 200},
		{"POST", "/api/policies/validate", operatorBearer, 403},
		{"POST", "/api/policies/reload", operatorBearer, 403},
		{"POST", "/api/recommendations/1/safety", operatorBearer, 405},
		{"OPTIONS", "/api/preflights/x", "", 204},
	} {
		headers := []string{}
		if c.bearer != "" {
			headers = []string{"Authorization", "Bearer " + c.bearer}
		}
		if w := serve(t, s, c.method, c.path, "", headers...); w.Code != c.status {
			t.Errorf("%s %s: %d %s", c.method, c.path, w.Code, w.Body)
		}
	}
}

func TestPolicyValidateAndReload(t *testing.T) {
	s, st, _ := apiFixture(t)
	builtin := decode[PolicyList](t, serve(t, s, "GET", "/api/policies", ""), 200)
	if len(builtin.Policies) != 1 || builtin.Policies[0].Source != policy.SourceBuiltin || builtin.Health.ReloadSupported || len(builtin.Health.ActionPlugins) != 1 || !builtin.Health.ActionPlugins[0].Preflight {
		t.Fatalf("builtin: %+v", builtin)
	}
	decode[Conflict](t, serve(t, s, "POST", "/api/policies/reload", ""), 409)

	allow := `{"schema_version":1,"policies":[{"id":"a","version":"1.0.0","enabled":true,"effect":"allow"}]}`
	deny := `{"schema_version":1,"policies":[{"id":"d","version":"1.0.0","enabled":true,"effect":"deny","selectors":{"owners":["nobody"]}}]}`
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, []byte(allow), 0600); err != nil {
		t.Fatal(err)
	}
	engine, err := policy.Open(context.Background(), path, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.policies = engine
	before := engine.Digest()
	checked := decode[PolicyValidation](t, serve(t, s, "POST", "/api/policies/validate", deny), 200)
	if !checked.Valid || checked.Rules != 1 || len(checked.Warnings) == 0 || engine.Digest() != before {
		t.Fatalf("validate: %+v", checked)
	}
	if got := decode[PolicyValidation](t, serve(t, s, "POST", "/api/policies/validate", `{`), 200); got.Valid || got.Error == "" {
		t.Fatalf("invalid: %+v", got)
	}
	decode[policy.Summary](t, serve(t, s, "GET", "/api/policies/"+policy.FilePolicyID, ""), 200)
	startPreflight(t, s, "dry_run")

	if err := os.WriteFile(path, []byte(deny), 0600); err != nil {
		t.Fatal(err)
	}
	reloaded := decode[policy.Summary](t, serve(t, s, "POST", "/api/policies/reload", ""), 200)
	if reloaded.ConfigDigest == before {
		t.Fatal("digest did not change")
	}
	if got := safetyMode(t, s, "dry_run").Preflight; got.State != PreflightStale || !slices.Contains(got.StaleReasons, "policy_changed") {
		t.Fatalf("policy change: %+v", got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	refused := decode[Conflict](t, serve(t, s, "POST", "/api/policies/reload", ""), 422)
	if strings.Contains(refused.Error, path) || engine.Digest() != reloaded.ConfigDigest {
		t.Fatalf("refused reload: %+v", refused)
	}
	page, err := st.QueryAuditEvents(context.Background(), audit.Query{Family: string(audit.FamilyPolicy), Limit: 20})
	if err != nil || len(page.Events) != 2 {
		t.Fatalf("reload audit: %v %v", page.Events, err)
	}
}

func TestSafetyViewReportsWhatSubmissionWouldRefuse(t *testing.T) {
	s, _, _ := apiFixture(t)
	if w := serve(t, s, "POST", "/api/recommendations/1/execute", `{"mode":"approved"}`); w.Code != http.StatusAccepted {
		t.Fatalf("execute: %d %s", w.Code, w.Body)
	}
	got := safetyMode(t, s, "approved")
	if got.Available || !slices.Contains(got.ReasonCodes, safety.BlockerResourceBusy) {
		t.Fatalf("busy resource offered: %+v", got)
	}

	cfg := s.cfg.Verification
	cfg.WarmUp = "48h"
	other, st, _ := apiFixture(t)
	changed := other.cfg
	changed.Verification = cfg
	configured, err := NewServer(st, other.plugins, other.policies, changed)
	if err != nil {
		t.Fatal(err)
	}
	got = safetyMode(t, configured, "approved")
	if got.Available || !slices.Contains(got.ReasonCodes, safety.BlockerVerification) {
		t.Fatalf("unsupported verification offered: %+v", got)
	}
}

type revokedPlugin struct{ *k8splugin.Plugin }

func (revokedPlugin) NewChangesBlocked() error { return errors.New("release revoked") }
func (revokedPlugin) AllCallsBlocked() error   { return nil }

func TestSafetyViewReportsBlockedPlugin(t *testing.T) {
	s, _, client := apiFixture(t)
	manager := plugin.NewManager()
	if err := manager.RegisterAction(revokedPlugin{k8splugin.NewWithPatcher(k8splugin.NewK8sPatcherFromClient(client))}); err != nil {
		t.Fatal(err)
	}
	if err := manager.RegisterMetrics(apiMetrics{}); err != nil {
		t.Fatal(err)
	}
	blocked, err := NewServer(s.st, manager, s.policies, s.cfg)
	if err != nil {
		t.Fatal(err)
	}
	got := safetyMode(t, blocked, "approved")
	if got.Available || !slices.Contains(got.ReasonCodes, safety.BlockerPlugin) {
		t.Fatalf("revoked plugin offered: %+v", got)
	}
}
