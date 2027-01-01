package safety

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/recommender"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/internal/testevidence"
	"github.com/consize-oss/consize/internal/verification"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

type testAction struct {
	preflightBlocked                bool
	preflightHangs, blockInExecute  bool
	state                           string
	applies, rollbacks              int
	lostAck, rollbackError, unready bool
	onPreflight                     func()
	executeError                    error
	executeLease, rollbackLease     time.Time
}

func (a *testAction) ID() string { return "test-action" }
func (a *testAction) Manifest() plugin.Manifest {
	return plugin.Manifest{ID: a.ID(), Category: plugin.CategoryAction, SupportedResourceTypes: []string{"test.resource"}, SupportedActionTypes: []string{"resize"}, Capabilities: []string{plugin.CapabilityActionPlan, plugin.CapabilityActionExecute}, CanMutateInfrastructure: true, RequiresApproval: true}
}
func (a *testAction) Health(context.Context) plugin.Health { return plugin.Health{Status: "healthy"} }
func (a *testAction) Preflight(ctx context.Context, _ plugin.ActionPlan) ([]plugin.PreflightCheck, error) {
	if a.onPreflight != nil {
		a.onPreflight()
	}
	if a.preflightHangs {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if a.preflightBlocked {
		return []plugin.PreflightCheck{{ID: "test", Status: "blocked", Message: "Controller conflict"}}, nil
	}
	return []plugin.PreflightCheck{{ID: "test", Status: "passed", Message: "Test resource preflight passed"}}, nil
}

func TestQueuedActionRechecksPreflightBeforeMutation(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	h.action.preflightBlocked = true
	h.tick(t)
	h.tick(t)
	if job := h.job(t); job.State != "cancelled" || h.action.applies != 0 || h.action.rollbacks != 0 {
		t.Fatalf("unsafe queued action: %+v", job)
	}
}

// Checks before a write take time, so the provider must see the renewed lease
// rather than the one from when the job was claimed.
func TestProviderReceivesRenewedLease(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	h.action.onPreflight = func() { h.now = h.now.Add(10 * time.Second) }
	for i := 0; i < 4 && h.action.applies == 0; i++ {
		h.tick(t)
	}
	if want := h.now.Add(h.c.leaseDuration); !h.action.executeLease.Equal(want) {
		t.Fatalf("lease until %s, want %s", h.action.executeLease, want)
	}
}

func TestRetryRecordsOnlyTheSafeProviderCode(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	h.action.executeError = &plugin.RuntimeError{Code: plugin.FailureInvalidRequest, Provider: &plugin.FailureDetails{Code: "server"}}
	for i := 0; i < 4 && h.job(t).LastError == ""; i++ {
		h.tick(t)
	}
	if job := h.job(t); job.FailureCode != "unknown_outcome" || !strings.HasSuffix(job.LastError, "(server)") {
		t.Fatalf("%q %q", job.FailureCode, job.LastError)
	}
}

func TestProviderDenialEndsTheAttempt(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	h.action.executeError = &plugin.RuntimeError{Code: plugin.FailureInvalidRequest, Provider: &plugin.FailureDetails{Code: "forbidden", Identity: "writer-context"}}
	for range 8 {
		h.tick(t)
	}
	job := h.job(t)
	if job.State != "cancelled" || job.FailureCode != "provider_denied" || h.action.applies != 1 {
		t.Fatalf("%s %q after %d applies", job.State, job.FailureCode, h.action.applies)
	}
	if want := "Provider denied apply (connection test-action, identity writer-context); no change made"; job.LastError != want {
		t.Fatalf("%q", job.LastError)
	}
}

func TestBlockedPreflightDoesNotQueueJob(t *testing.T) {
	h := newHarness(t)
	h.action.preflightBlocked = true
	if _, err := h.c.Submit(h.ctx, h.id, "operator"); err == nil {
		t.Fatal("unsafe submission allowed")
	}
	jobs, err := h.st.ListJobs(h.ctx)
	if err != nil || len(jobs) != 0 {
		t.Fatal("unsafe submission created job")
	}
}
func (a *testAction) Plan(context.Context, plugin.ActionInput) (plugin.ActionPlan, error) {
	return plugin.ActionPlan{PluginID: a.ID(), ResourceID: "test", ActionType: "resize", OriginalState: map[string]any{"size": 100}, AppliedState: map[string]any{"size": 75}, RollbackAvailable: true, Diff: map[string]any{"original": 100, "target": 75}}, nil
}
func (a *testAction) Execute(_ context.Context, plan plugin.ActionPlan) (plugin.ActionResult, error) {
	if a.blockInExecute {
		return plugin.ActionResult{}, &plugin.PreflightError{Checks: []plugin.PreflightCheck{{ID: "test", Status: "blocked", Message: "Appeared during apply"}}}
	}
	if plan.Execution != nil {
		a.executeLease = plan.Execution.LeaseUntil
	}
	a.applies++
	if a.executeError != nil {
		return plugin.ActionResult{}, a.executeError
	}
	a.state = plugin.StateApplied
	if a.lostAck {
		a.lostAck = false
		return plugin.ActionResult{}, errors.New("response lost after apply")
	}
	return plugin.ActionResult{PluginID: a.ID(), ResourceID: plan.ResourceID, ActionType: plan.ActionType, Applied: true}, nil
}
func (a *testAction) Inspect(context.Context, plugin.ActionPlan) (string, error) { return a.state, nil }
func (a *testAction) Rollback(_ context.Context, plan plugin.ActionPlan) (plugin.ActionResult, error) {
	if plan.Execution != nil {
		a.rollbackLease = plan.Execution.LeaseUntil
	}
	a.rollbacks++
	if a.rollbackError {
		return plugin.ActionResult{}, errors.New("provider unavailable")
	}
	a.state = plugin.StateOriginal
	return plugin.ActionResult{PluginID: a.ID(), ResourceID: plan.ResourceID, ActionType: plan.ActionType, Applied: true}, nil
}
func (a *testAction) Ready(context.Context, plugin.ActionPlan) error {
	if a.unready {
		return errors.New("unhealthy")
	}
	return nil
}

type testMetrics struct {
	now             *time.Time
	action          *testAction
	failed, missing bool
	// persists keeps the failure after the original state is restored.
	persists bool
	// read, when set, shapes each post-action read; it may return an error.
	read func(start, end time.Time, s plugin.MetricsSnapshot) (plugin.MetricsSnapshot, error)
}

func (m *testMetrics) ID() string { return "test-metrics" }
func (m *testMetrics) Manifest() plugin.Manifest {
	return plugin.Manifest{ID: m.ID(), Category: plugin.CategoryMetrics, SupportedResourceTypes: []string{"test.resource"}, Capabilities: []string{plugin.CapabilityMetricsRead}}
}
func (m *testMetrics) Health(context.Context) plugin.Health { return plugin.Health{Status: "healthy"} }
func (m *testMetrics) ReadMetrics(context.Context, resource.Resource) (plugin.MetricsSnapshot, error) {
	return m.snapshot(100), nil
}
func (m *testMetrics) ReadMetricsBetween(_ context.Context, _ resource.Resource, start time.Time, end time.Time) (plugin.MetricsSnapshot, error) {
	s := m.snapshot(100)
	if m.action.state == plugin.StateApplied || m.persists {
		if m.failed {
			s = m.snapshot(200)
		}
		if m.missing {
			delete(s.Signals, "cpu_cores_p95")
		}
	}
	for key, coverage := range s.Coverage {
		coverage.FirstSample = start
		coverage.LastSample = end
		coverage.Step = end.Sub(start) / 20
		coverage.MaxGap = coverage.Step
		coverage.ExpectedPoints = int(end.Sub(start)/coverage.Step) + 1
		coverage.ActualPoints = coverage.ExpectedPoints
		s.Coverage[key] = coverage
	}
	s.Window = end.Sub(start).String()
	s.CollectedAt = end
	if m.read != nil && m.action.state == plugin.StateApplied {
		var err error
		if s, err = m.read(start, end, s); err != nil {
			return plugin.MetricsSnapshot{}, err
		}
	}
	return testevidence.Attach(s), nil
}
func (m *testMetrics) snapshot(memory float64) plugin.MetricsSnapshot {
	coverage := map[string]plugin.MetricCoverage{}
	for _, key := range []string{"memory_working_set_bytes", "cpu_cores", "restarts_30m"} {
		coverage[key] = plugin.MetricCoverage{FirstSample: m.now.Add(-10 * time.Minute), LastSample: *m.now, ExpectedPoints: 21, ActualPoints: 21, Step: 30 * time.Second, MaxGap: 30 * time.Second}
	}
	return testevidence.Attach(plugin.MetricsSnapshot{Window: "10m", Coverage: coverage, PluginID: m.ID(), ResourceID: "test", CollectedAt: *m.now, Signals: map[string]any{"memory_working_set_bytes_p95": memory, "cpu_cores_p95": 1.0, "restarts_30m_max": 0.0, "memory_working_set_bytes_points": 20, "cpu_cores_points": 20, "restarts_30m_points": 20}})
}

type harness struct {
	ctx     context.Context
	path    string
	st      *store.Memory
	c       *Controller
	plugins *plugin.Manager
	action  *testAction
	metrics *testMetrics
	now     time.Time
	id      int64
}

func TestSubmissionReassessesLegacyConfidence(t *testing.T) {
	h := newHarness(t)
	rec, err := h.st.CreateRecommendation(h.ctx, store.Recommendation{ResourceID: "test", PluginID: h.action.ID(), ActionType: "resize", AlgorithmID: recommender.BuiltInHeadroomAlgorithmID, EvidenceRefs: []string{"metrics:test:baseline"}, Confidence: "high"})
	if err != nil {
		t.Fatal(err)
	}
	accept(t, h.st, rec.ID)
	h.c.recommendationCfg = bootstrap.RecommenderConfig{MetricsPluginID: h.metrics.ID(), ConfidenceProfile: "lab"}
	if _, err = h.c.Submit(h.ctx, rec.ID, "operator"); err == nil {
		t.Fatal("legacy high label bypassed fresh history assessment")
	}
	jobs, err := h.st.ListJobs(h.ctx)
	if err != nil || len(jobs) != 0 || h.action.applies != 0 {
		t.Fatalf("rejected evidence created work: %v %v", jobs, err)
	}
}

// accept records the review that execution requires.
func accept(t *testing.T, st store.Store, id int64) {
	t.Helper()
	if _, err := st.ReviewRecommendation(context.Background(), id, store.ReviewInput{Decision: store.ReviewAccepted, Actor: "operator"}); err != nil {
		t.Fatal(err)
	}
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{ctx: context.Background(), path: filepath.Join(t.TempDir(), "state.json"), now: time.Now().UTC()}
	var err error
	h.st, err = store.OpenDurable(h.path)
	if err != nil {
		t.Fatal(err)
	}
	h.action = &testAction{state: plugin.StateOriginal}
	h.metrics = &testMetrics{now: &h.now, action: h.action}
	h.plugins = plugin.NewManager()
	if err = h.plugins.RegisterAction(h.action); err != nil {
		t.Fatal(err)
	}
	if err = h.plugins.RegisterMetrics(h.metrics); err != nil {
		t.Fatal(err)
	}
	_, err = h.st.UpsertResource(h.ctx, resource.Resource{
		ID: "test", Type: "test.resource", Provider: "test-provider",
		ProviderResourceID: "resources/test", Name: "test", Account: "test-account", Region: "local",
		Environment: resource.EnvDevelopment, Owner: "team", Criticality: resource.CriticalityLow,
		CurrentState: map[string]any{"size": 100},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := h.st.CreateRecommendation(h.ctx, store.Recommendation{ResourceID: "test", PluginID: h.action.ID(), ActionType: "resize", AlgorithmID: "test-algorithm", EvidenceRefs: []string{"metrics:test:baseline"}, Confidence: "medium"})
	if err != nil {
		t.Fatal(err)
	}
	accept(t, h.st, rec.ID)
	h.id = rec.ID
	h.rebuild()
	t.Cleanup(func() { h.st.Close() })
	return h
}
func (h *harness) rebuild() {
	h.c = New(h.st, h.plugins, policy.NewEngine(), bootstrap.VerificationConfig{Enabled: true, MetricsPluginID: h.metrics.ID(), Wait: "5m", Timeout: "1m", RollbackOnFailure: true, RollbackOnTimeout: true, MaxMemoryP95IncreaseRatio: 1.25, MaxCPUP95IncreaseRatio: 1.5})
	h.c.now = func() time.Time { return h.now }
}
func (h *harness) submit(t *testing.T) {
	t.Helper()
	if _, err := h.c.Submit(h.ctx, h.id, "operator"); err != nil {
		t.Fatal(err)
	}
}
func (h *harness) job(t *testing.T) store.Job {
	t.Helper()
	jobs, err := h.st.ListJobs(h.ctx)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs: %v %v", jobs, err)
	}
	return jobs[0]
}
func (h *harness) tick(t *testing.T) {
	t.Helper()
	h.now = h.now.Add(6 * time.Second)
	if err := h.c.Tick(h.ctx); err != nil {
		t.Fatal(err)
	}
}
func (h *harness) toWindow(t *testing.T) {
	t.Helper()
	for i := 0; i < 10; i++ {
		job := h.job(t)
		if job.State == "verifying" || job.State == "rollback_verifying" {
			return
		}
		h.tick(t)
	}
	t.Fatal("did not reach verification")
}
func (h *harness) observe(t *testing.T) {
	job := h.job(t)
	h.now = job.WindowStart.Add(5*time.Minute + time.Second)
	if err := h.c.Tick(h.ctx); err != nil {
		t.Fatal(err)
	}
}

func TestRestartResumesWithoutReapplying(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	h.toWindow(t)
	if err := h.st.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	h.st, err = store.OpenDurable(h.path)
	if err != nil {
		t.Fatal(err)
	}
	h.rebuild()
	h.observe(t)
	if job := h.job(t); job.State != "verified" || h.action.applies != 1 || job.Result == nil {
		t.Fatalf("restart result: %#v applies=%d", job, h.action.applies)
	}
}

func TestFailedVerificationRollsBackAndVerifiesRestoration(t *testing.T) {
	h := newHarness(t)
	h.metrics.failed = true
	h.submit(t)
	h.toWindow(t)
	h.observe(t)
	if h.job(t).State != "rollback_pending" {
		t.Fatal("failure did not authorize rollback")
	}
	h.action.onPreflight = nil
	h.toWindow(t)
	if want := h.now.Add(h.c.leaseDuration); !h.action.rollbackLease.Equal(want) {
		t.Fatalf("rollback lease until %s, want %s", h.action.rollbackLease, want)
	}
	h.observe(t)
	if job := h.job(t); job.State != "rolled_back" || h.action.rollbacks != 1 || h.action.state != plugin.StateOriginal {
		t.Fatalf("rollback: %#v", job)
	}
	job := h.job(t)
	if job.Outcome != store.JobRolledBack || job.Rollback.Response != store.RollbackAutomatic || job.Rollback.Trigger != store.TriggerVerificationFailed {
		t.Fatalf("outcome=%s decision=%+v", job.Outcome, job.Rollback)
	}
	// The failure that caused the rollback survives the check of the restore.
	if job.Result.Status != verification.StatusFailed || job.RollbackResult == nil || job.RollbackResult.Status != verification.StatusPassed {
		t.Fatalf("forward=%+v restore=%+v", job.Result, job.RollbackResult)
	}
	if job.VerificationRun.Outcome != verification.OutcomeRolledBack {
		t.Fatalf("run outcome=%s", job.VerificationRun.Outcome)
	}
}

func TestLostApplyAcknowledgementDoesNotDuplicateMutation(t *testing.T) {
	h := newHarness(t)
	h.action.lostAck = true
	h.submit(t)
	h.toWindow(t)
	h.observe(t)
	if h.action.applies != 1 || h.job(t).State != "verified" {
		t.Fatal("lost acknowledgement duplicated apply")
	}
}

func TestMissingEvidenceTimesOutIntoRollback(t *testing.T) {
	h := newHarness(t)
	h.metrics.missing = true
	h.submit(t)
	h.toWindow(t)
	h.observe(t)
	if h.job(t).State != "verifying" {
		t.Fatal("missing metrics should retry")
	}
	h.now = h.job(t).Deadline.Add(time.Second)
	if err := h.c.Tick(h.ctx); err != nil {
		t.Fatal(err)
	}
	if h.job(t).State != "rollback_pending" {
		t.Fatal("timeout did not authorize rollback")
	}
	h.toWindow(t)
	h.observe(t)
	if h.job(t).State != "rolled_back" {
		t.Fatal("timeout recovery failed")
	}
}

func TestDriftStopsWithoutRollbackOverwrite(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	h.toWindow(t)
	h.action.state = plugin.StateDrifted
	h.tick(t)
	if h.job(t).State != "manual_intervention" || h.action.rollbacks != 0 {
		t.Fatal("drift was overwritten")
	}
}

func TestRollbackFailureRequiresManualIntervention(t *testing.T) {
	h := newHarness(t)
	h.metrics.failed = true
	h.action.rollbackError = true
	h.submit(t)
	h.toWindow(t)
	h.observe(t)
	h.tick(t)
	h.tick(t)
	h.now = h.job(t).Deadline.Add(time.Second)
	if err := h.c.Tick(h.ctx); err != nil {
		t.Fatal(err)
	}
	if h.job(t).State != "manual_intervention" {
		t.Fatal("rollback failure was reported as success")
	}
}

func TestDuplicateSubmissionReturnsSameJob(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	h.submit(t)
	h.toWindow(t)
	if h.action.applies != 1 {
		t.Fatal("duplicate action applied")
	}
}

func TestRollbackPolicyIsCapturedAtSubmission(t *testing.T) {
	h := newHarness(t)
	h.metrics.failed = true
	h.c.cfg.RollbackOnFailure = false
	h.submit(t)
	h.c.cfg.RollbackOnFailure = true
	h.toWindow(t)
	h.observe(t)
	if h.job(t).State != "manual_intervention" || h.action.rollbacks != 0 {
		t.Fatal("captured policy was ignored")
	}
}

func TestExplicitRecoveryCanResumeAfterProviderReturns(t *testing.T) {
	h := newHarness(t)
	h.metrics.failed = true
	h.c.cfg.RollbackOnFailure = false
	h.submit(t)
	h.toWindow(t)
	h.observe(t)
	if h.job(t).State != "manual_intervention" {
		t.Fatal("expected manual recovery")
	}
	if _, err := h.c.Recover(h.ctx, h.id, "operator"); err != nil {
		t.Fatal(err)
	}
	h.toWindow(t)
	h.observe(t)
	if h.job(t).State != "rolled_back" {
		t.Fatal("operator-approved recovery failed")
	}
}

func TestExplicitRecoveryStillRejectsDrift(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	h.toWindow(t)
	h.action.state = plugin.StateDrifted
	h.tick(t)
	if _, err := h.c.Recover(h.ctx, h.id, "operator"); err == nil {
		t.Fatal("manual recovery bypassed drift guard")
	}
}

func TestTargetedReconciliationReportsRestorationSeparatelyFromHealth(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	h.toWindow(t)
	h.action.state = plugin.StateDrifted
	h.tick(t)
	if h.job(t).State != "manual_intervention" {
		t.Fatal("expected unresolved drift")
	}

	h.action.state = plugin.StateOriginal
	h.action.unready = true
	result, err := h.c.Reconcile(h.ctx, h.id, "operator")
	if err != nil {
		t.Fatal(err)
	}
	if result.ObservedState != plugin.StateOriginal || result.RestorationHealth != "failed" || result.HealthMessage == "" {
		t.Fatalf("restored state and failed health were conflated: %+v", result)
	}
	if result.Job.State != "manual_intervention" || h.action.applies != 1 || h.action.rollbacks != 0 {
		t.Fatalf("reconciliation changed action state or mutated infrastructure: %+v applies=%d rollbacks=%d", result, h.action.applies, h.action.rollbacks)
	}
	if result.Job.Lease != nil {
		t.Fatal("reconciliation did not release its worker lease")
	}

	h.action.unready = false
	result, err = h.c.Reconcile(h.ctx, h.id, "operator")
	if err != nil || result.RestorationHealth != "passed" {
		t.Fatalf("healthy restored state was not reported: %+v err=%v", result, err)
	}
	if h.job(t).State != "manual_intervention" {
		t.Fatal("read-only reconciliation cleared the manual recovery state")
	}
}

func TestTargetedReconciliationHonorsOtherWorkerLeaseAndResourceLock(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	h.toWindow(t)
	h.action.state = plugin.StateDrifted
	h.tick(t)
	job := h.job(t)
	if job.State != "manual_intervention" {
		t.Fatal("expected unresolved drift")
	}
	claimed, err := h.st.ClaimJob(h.ctx, job, "other-worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.c.Reconcile(h.ctx, h.id, "operator"); !errors.Is(err, store.ErrJobBusy) {
		t.Fatalf("reconciliation bypassed an active worker lease: %v", err)
	}
	if err := h.st.ReleaseJobLease(h.ctx, claimed, "test"); err != nil {
		t.Fatal(err)
	}
	rec, err := h.st.CreateRecommendation(h.ctx, store.Recommendation{ResourceID: "test", PluginID: h.action.ID(), ActionType: "resize", AlgorithmID: "test-algorithm", EvidenceRefs: []string{"metrics:test:baseline"}, Confidence: "medium"})
	if err != nil {
		t.Fatal(err)
	}
	accept(t, h.st, rec.ID)
	if _, err := h.c.Submit(h.ctx, rec.ID, "operator"); err == nil {
		t.Fatal("unresolved action released its resource lock")
	}
}

func TestStorageFailurePreventsMutation(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	h.st.Close()
	if err := h.c.Tick(h.ctx); err == nil {
		t.Fatal("closed store allowed execution")
	}
	if h.action.applies != 0 {
		t.Fatal("infrastructure changed with unavailable storage")
	}
}

func TestActiveActionReservesResourceAcrossRecommendations(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	rec, err := h.st.CreateRecommendation(h.ctx, store.Recommendation{ResourceID: "test", PluginID: h.action.ID(), ActionType: "resize", AlgorithmID: "test-algorithm", EvidenceRefs: []string{"metrics:test:baseline"}, Confidence: "medium"})
	if err != nil {
		t.Fatal(err)
	}
	accept(t, h.st, rec.ID)
	if _, err := h.c.Submit(h.ctx, rec.ID, "operator"); err == nil {
		t.Fatal("two active actions reserved same resource")
	}
}

func TestRestartBetweenApplyAndAcknowledgementReconcilesIntent(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	h.tick(t)
	if h.job(t).State != "applying" {
		t.Fatal("apply intent not persisted")
	}
	if _, err := h.action.Execute(h.ctx, h.job(t).Plan); err != nil {
		t.Fatal(err)
	}
	h.st.Close()
	var err error
	h.st, err = store.OpenDurable(h.path)
	if err != nil {
		t.Fatal(err)
	}
	h.rebuild()
	h.toWindow(t)
	h.observe(t)
	if h.action.applies != 1 || h.job(t).State != "verified" {
		t.Fatal("crash recovery duplicated apply")
	}
}

func TestRestartBetweenRollbackAndAcknowledgementReconcilesRestoration(t *testing.T) {
	h := newHarness(t)
	h.metrics.failed = true
	h.submit(t)
	h.toWindow(t)
	h.observe(t)
	h.tick(t)
	if h.job(t).State != "rolling_back" {
		t.Fatal("rollback intent not persisted")
	}
	if _, err := h.action.Rollback(h.ctx, h.job(t).Plan); err != nil {
		t.Fatal(err)
	}
	h.st.Close()
	var err error
	h.st, err = store.OpenDurable(h.path)
	if err != nil {
		t.Fatal(err)
	}
	h.rebuild()
	h.toWindow(t)
	h.observe(t)
	if h.action.rollbacks != 1 || h.job(t).State != "rolled_back" {
		t.Fatal("crash recovery duplicated rollback")
	}
}

func TestPolicyReloadInvalidatesPendingDispatch(t *testing.T) {
	h := newHarness(t)
	path := filepath.Join(t.TempDir(), "policy.json")
	write := func(version string) {
		body := `{"schema_version":1,"policies":[{"id":"allow","version":"` + version + `","enabled":true,"effect":"allow"}]}`
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("1.0.0")
	policies, err := policy.Open(h.ctx, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.c.policies = policies
	h.submit(t)
	write("1.1.0")
	if err := policies.Reload(h.ctx); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		h.tick(t)
	}
	if h.action.applies != 0 || h.job(t).State == "verifying" {
		t.Fatalf("stale policy decision was applied: %s", h.job(t).State)
	}
	if _, err := h.c.Submit(h.ctx, h.id, "operator"); !errors.Is(err, ErrCancelled) {
		t.Fatal("resubmitting a cancelled recommendation succeeded:", err)
	}
	if !strings.Contains(h.job(t).LastError, "policy") {
		t.Fatalf("cancellation does not say why: %q", h.job(t).LastError)
	}
}

func TestFreezeAddedAfterApplyStopsRecovery(t *testing.T) {
	h := newHarness(t)
	path := filepath.Join(t.TempDir(), "policy.json")
	body := `{"schema_version":1,"policies":[{"id":"allow","version":"1.0.0","enabled":true,"effect":"allow"},{"id":"freeze","version":"1.0.0","enabled":true,"effect":"deny","selectors":{"labels":{"change-freeze":"true"}}}]}`
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	policies, err := policy.Open(h.ctx, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.c.policies = policies
	h.metrics.failed = true
	h.c.cfg.RollbackOnFailure = false
	h.submit(t)
	h.toWindow(t)
	h.observe(t)
	res, err := h.st.GetResource(h.ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	res.Labels = map[string]string{"change-freeze": "true"}
	res.ObservedAt = res.ObservedAt.Add(time.Minute)
	if _, err := h.st.UpsertResource(h.ctx, res); err != nil {
		t.Fatal(err)
	}
	if _, err := h.c.Recover(h.ctx, h.id, "operator"); err == nil || !strings.Contains(err.Error(), "freeze") {
		t.Fatal("frozen resource was recovered:", err)
	}
}
