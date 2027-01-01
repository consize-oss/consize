package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/internal/verification"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

var fixtureClock = time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

func number(v float64) *float64 { return &v }

// fixtureJob is a job inside an open verification window with no observation.
func fixtureJob() store.Job {
	rules := verification.DefaultRuleSet()
	rules.MetricsPlugin = "metrics"
	at := func(minutes int) time.Time { return fixtureClock.Add(time.Duration(minutes) * time.Minute) }
	return store.Job{
		ID: 7, ActionID: 11, RecommendationID: 3, State: "verifying",
		Resource: resource.Resource{ID: "test", Name: "app", Type: resource.TypeKubernetesDeployment},
		VerificationPlan: &verification.Plan{
			Digest: "sha256:fixture", MetricsPluginID: "metrics", CreatedAt: at(-40), RuleSet: rules,
			QueryVersions: map[string]string{"memory_working_set_bytes": "v1"},
			Baseline: verification.Baseline{ResourceID: "test", PluginID: "metrics", CollectedAt: at(-40), Window: "30m", ResourceVersion: "1", Replicas: 1,
				Containers: []string{"app"}, Values: map[string]float64{"memory_working_set_bytes_p95": 100}, Units: map[string]string{"memory_working_set_bytes_p95": "bytes"}, QualityState: "valid", Digest: "sha256:baseline"},
		},
		VerificationRun: &verification.Run{State: verification.RunCollecting, Outcome: verification.OutcomeCollecting, StartedAt: at(-5), QueryStep: time.Minute, WarmUpEnds: at(-5), MinWindowEnds: at(2), Deadline: at(12)},
		NextRun:         at(1), Deadline: at(12), WindowStart: at(-5), UpdatedAt: at(0),
	}
}

func fixtureEvaluation(outcome verification.Outcome, status verification.CheckStatus, observed float64) *verification.Evaluation {
	return &verification.Evaluation{Outcome: outcome, EvaluatedAt: fixtureClock, Statement: "Memory p95 was compared with its baseline.", Checks: []verification.CheckResult{{
		ID: "memory_p95", Kind: verification.CheckMemoryP95, Severity: verification.SeverityMandatory, Status: status,
		Signal: "memory_working_set_bytes", Statistic: "p95", Unit: "bytes", Baseline: number(100), Observed: number(observed),
		Limits: []verification.Limit{{Type: "max_ratio", Value: 1.25, Exceeded: status == verification.CheckFail}}, ReasonCode: "compared", Explanation: "Observed p95 against the baseline p95.",
	}}}
}

func observed(outcome verification.Outcome, counted bool) func(*store.Job) {
	return func(j *store.Job) {
		j.VerificationRun.Observations = []verification.RunObservation{{At: fixtureClock, Outcome: outcome, Counted: counted}}
	}
}

func inState(state string) func(*store.Job) {
	return func(j *store.Job) { j.State = state }
}

func concluded(state verification.RunState, outcome verification.Outcome, check verification.CheckStatus, value float64) func(*store.Job) {
	return func(j *store.Job) {
		j.VerificationRun.State, j.VerificationRun.Outcome = state, outcome
		j.VerificationRun.Conclusion = fixtureEvaluation(outcome, check, value)
	}
}

func rolledBack(response, restoration string) func(*store.Job) {
	return func(j *store.Job) {
		concluded(verification.RunConcluded, verification.OutcomeFailed, verification.CheckFail, 200)(j)
		j.State = "manual_intervention"
		j.Rollback = &store.RollbackDecision{Version: "v1", Response: response, Trigger: store.TriggerVerificationFailed, Reason: "memory p95 exceeded its limit", DecidedAt: fixtureClock}
		if restoration != "" {
			j.RollbackResult = &verification.Result{Status: restoration, CheckedAt: fixtureClock}
		}
	}
}

var phaseCases = []struct {
	phase  string
	mutate []func(*store.Job)
}{
	{PhaseQueued, []func(*store.Job){inState("prepared"), noRun}},
	{PhaseApplying, []func(*store.Job){inState("applying"), noRun}},
	{PhaseWaitingForRollout, []func(*store.Job){inState("waiting_rollout"), noRun}},
	{PhaseWarmUp, []func(*store.Job){func(j *store.Job) { j.VerificationRun.WarmUpEnds = fixtureClock.Add(time.Minute) }}},
	{PhaseScheduled, nil},
	{PhaseCollecting, []func(*store.Job){observed(verification.OutcomeUnavailable, false)}},
	{PhasePassingSoFar, []func(*store.Job){observed(verification.OutcomePassed, true)}},
	{PhaseWarningSoFar, []func(*store.Job){observed(verification.OutcomeWarning, true)}},
	{PhaseFailingSoFar, []func(*store.Job){observed(verification.OutcomeFailed, true)}},
	{PhaseInconclusive, []func(*store.Job){observed(verification.OutcomeInconclusive, true)}},
	{PhaseOperationallyVerified, []func(*store.Job){concluded(verification.RunConcluded, verification.OutcomePassed, verification.CheckPass, 101), inState("verified")}},
	{PhaseWarning, []func(*store.Job){concluded(verification.RunConcluded, verification.OutcomeWarning, verification.CheckWarn, 130), inState("manual_intervention")}},
	{PhaseFailed, []func(*store.Job){concluded(verification.RunConcluded, verification.OutcomeFailed, verification.CheckFail, 200), inState("manual_intervention")}},
	{PhaseRollbackRequested, []func(*store.Job){concluded(verification.RunConcluded, verification.OutcomeFailed, verification.CheckFail, 200), inState("rollback_pending")}},
	{PhaseRollingBack, []func(*store.Job){inState("rolling_back"), noRun}},
	{PhaseVerifyingRestoration, []func(*store.Job){inState("rollback_verifying"), noRun}},
	{PhaseRestored, []func(*store.Job){concluded(verification.RunConcluded, verification.OutcomeRolledBack, verification.CheckFail, 200), inState("rolled_back")}},
	{PhaseRestoredUnhealthy, []func(*store.Job){rolledBack(store.RollbackAutomatic, verification.StatusFailed)}},
	{PhaseRollbackFailed, []func(*store.Job){rolledBack(store.RollbackAutomatic, "")}},
	{PhaseManualAttention, []func(*store.Job){inState("manual_intervention"), noRun}},
	{PhaseCanceled, []func(*store.Job){inState("cancelled"), noRun}},
}

func noRun(j *store.Job) { j.VerificationRun = nil }

func phaseJob(i int) store.Job {
	job := fixtureJob()
	for _, mutate := range phaseCases[i].mutate {
		mutate(&job)
	}
	// Jobs past dispatch carry the claim that shows the change was applied.
	if job.State != "prepared" && job.State != "applying" && job.State != "cancelled" {
		job.History = []store.JobAttempt{{Phase: "waiting_rollout", StartedAt: job.UpdatedAt, FinishedAt: job.UpdatedAt}}
	}
	if job.State == "manual_intervention" {
		job.LastError = "Operator attention is required"
	}
	return job
}

func TestVerificationFixtures(t *testing.T) {
	may := func(role string) bool { return auth.Satisfies(auth.RoleAdmin, role) }
	views := map[string]VerificationView{}
	for i, c := range phaseCases {
		view := buildVerificationView(phaseJob(i), nil, fixtureClock, may, false)
		if view.Phase != c.phase {
			t.Errorf("case %d: phase %s, want %s", i, view.Phase, c.phase)
		}
		// Only work the worker still has is worth polling.
		if view.Active != (view.PollAfterSeconds > 0) {
			t.Errorf("%s: active %t but poll %d", c.phase, view.Active, view.PollAfterSeconds)
		}
		// The literal plan is not sealed; a real one verifies.
		view.PlanIntact = true
		views[c.phase] = view
	}
	health := map[string]VerificationHealth{}
	for name, jobs := range map[string][]store.Job{
		"idle":     nil,
		"healthy":  {phaseJob(4)},
		"degraded": {phaseJob(18)},
	} {
		h := verificationHealth(jobs, fixtureClock)
		h.Status = name
		health[name] = h
	}
	attempts := VerificationAttemptList{Attempts: []VerificationAttemptView{attemptView(store.VerificationAttempt{
		JobID: 7, RunAttempt: 1, Slot: 2, CollectedAt: fixtureClock, Collection: "valid", Outcome: verification.OutcomeFailed, Counted: true,
		Evaluation: fixtureEvaluation(verification.OutcomeFailed, verification.CheckFail, 200),
	})}}
	list := VerificationList{Verifications: []VerificationSummary{summarizeVerification(phaseJob(6), fixtureClock)}, HasMore: true, NextCursor: "7"}
	checkFixtures(t, "../../ui/lib/fixtures/verification.ts",
		fixtureExport{"verificationList", `components["schemas"]["VerificationList"]`, list},
		fixtureExport{"verificationAttempts", `components["schemas"]["VerificationAttemptList"]`, attempts},
		fixtureExport{"verificationOutcomes", `components["schemas"]["VerificationOutcomes"]`, countChanges([]store.Job{phaseJob(10), phaseJob(16), phaseJob(18)})},
		fixtureExport{"verificationViews", `Record<string, components["schemas"]["Verification"]>`, views},
		fixtureExport{"verificationHealth", `Record<string, components["schemas"]["VerificationHealth"]>`, health},
	)
}

func TestVerificationCommandsFollowRoleStateAndLease(t *testing.T) {
	as := func(role string) func(string) bool {
		return func(required string) bool { return auth.Satisfies(role, required) }
	}
	queued := phaseJob(0)
	leased := phaseJob(0)
	leased.Lease = &store.JobLease{Owner: "w", Until: fixtureClock.Add(time.Minute)}
	unresolved := phaseJob(19)
	for _, c := range []struct {
		name string
		job  store.Job
		role string
		want map[string]string
	}{
		{"viewer", queued, auth.RoleViewer, map[string]string{"cancel": "permission_denied", "reconcile": "permission_denied", "recover": "permission_denied"}},
		{"operator", queued, auth.RoleOperator, map[string]string{"cancel": "allowed", "reconcile": "not_unresolved", "recover": "permission_denied"}},
		{"leased", leased, auth.RoleAdmin, map[string]string{"cancel": "worker_busy", "reconcile": "not_unresolved", "recover": "not_unresolved"}},
		{"unresolved", unresolved, auth.RoleOperator, map[string]string{"cancel": "already_dispatched", "reconcile": "allowed", "recover": "permission_denied"}},
		{"unresolved admin", unresolved, auth.RoleAdmin, map[string]string{"cancel": "already_dispatched", "reconcile": "allowed", "recover": "allowed"}},
		{"unknown role", unresolved, "owner", map[string]string{"cancel": "permission_denied", "reconcile": "permission_denied", "recover": "permission_denied"}},
	} {
		got := commandReasons(VerificationView{Commands: verificationCommands(c.job, fixtureClock, as(c.role), false)})
		for name, want := range c.want {
			if got[name] != want {
				t.Errorf("%s %s: %s, want %s", c.name, name, got[name], want)
			}
		}
	}
}

func TestVerificationHealthTellsIdleFromStalled(t *testing.T) {
	if h := verificationHealth(nil, fixtureClock); h.Pending != 0 || len(h.Problems) != 0 {
		t.Fatalf("idle: %+v", h)
	}
	open := phaseJob(4)
	late := open.VerificationRun.Deadline.Add(overdueGrace)
	open.UpdatedAt = late
	if h := verificationHealth([]store.Job{open}, late); h.Overdue != 0 || h.Pending != 1 || h.Verifying != 1 {
		t.Fatalf("within grace: %+v", h)
	}
	h := verificationHealth([]store.Job{open}, late.Add(time.Second))
	if h.Overdue != 1 || len(h.Problems) != 1 || h.Problems[0] != "overdue_work" || h.OldestPendingAt == nil {
		t.Fatalf("stalled: %+v", h)
	}
	// Expired runs are inconclusive, failed ones failed, canceled ones neither.
	expired, failed, canceled := phaseJob(4), phaseJob(12), phaseJob(4)
	expired.VerificationRun.State = verification.RunExpired
	canceled.VerificationRun.State = verification.RunCanceled
	h = verificationHealth([]store.Job{expired, failed, canceled}, fixtureClock)
	if h.RunsEnded != 2 || h.RunsFailed != 1 || h.RunsInconclusive != 1 || h.FailureRate != 50 || h.InconclusiveRate != 50 {
		t.Fatalf("rates: %+v", h)
	}
}

func TestVerificationOutcomesByScopeAndWindow(t *testing.T) {
	server, st, _ := apiFixture(t)
	verified, restored, elsewhere := phaseJob(10), phaseJob(16), phaseJob(16)
	verified.Resource.Environment, restored.Resource.Environment, elsewhere.Resource.Environment = "development", "development", "production"
	verified.History[0].FinishedAt = fixtureClock.Add(-48 * time.Hour)
	// An operator read later must not move the outcome into today's window.
	verified.History = append(verified.History, store.JobAttempt{Phase: "manual_intervention", StartedAt: fixtureClock, FinishedAt: fixtureClock})
	server.st = jobList{Memory: st, jobs: []store.Job{verified, restored, elsewhere}}
	for query, want := range map[string][3]int{
		"":                            {3, 1, 2},
		"?environment=development":    {2, 1, 1},
		"?environment=production":     {1, 0, 1},
		"?environment=staging":        {0, 0, 0},
		"?since=2027-01-01T00:00:00Z": {2, 0, 2},
		"?until=2027-01-01T00:00:00Z": {1, 1, 0},
		"?since=2027-01-01T12:00:00Z&environment=development": {1, 0, 1},
		"?until=2027-01-01T12:00:00Z&environment=development": {1, 1, 0},
	} {
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/verifications/outcomes"+query, nil))
		var got VerificationOutcomes
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", query, w.Code, w.Body)
		}
		if [3]int{got.CompletedChanges, got.VerifiedChanges, got.RolledBackChanges} != want {
			t.Errorf("%s: %+v, want %v", query, got, want)
		}
	}
	for _, query := range []string{"?since=yesterday", "?since=2027-01-02T00:00:00Z&until=2027-01-01T00:00:00Z", "?namespace=a", "?environment="} {
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/verifications/outcomes"+query, nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", query, w.Code)
		}
	}
}

// jobList serves fixed jobs in place of the stored ones.
type jobList struct {
	*store.Memory
	jobs []store.Job
}

func (l jobList) ListJobs(context.Context) ([]store.Job, error) { return slices.Clone(l.jobs), nil }

func TestRecoveryThatDoesNotFinishIsAFailedRollback(t *testing.T) {
	// Policy left the rollback manual, then an operator started one.
	job := phaseJob(12)
	job.Rollback = &store.RollbackDecision{Response: store.RollbackManual}
	if got := verificationPhase(job, fixtureClock); got != PhaseFailed {
		t.Fatalf("before recovery: %s", got)
	}
	job.History = append(job.History, store.JobAttempt{Phase: "rolling_back"})
	if got := verificationPhase(job, fixtureClock); got != PhaseRollbackFailed {
		t.Fatalf("after recovery: %s", got)
	}
}

func TestNeverAppliedChangeIsNotARollback(t *testing.T) {
	job := phaseJob(16)
	job.History = []store.JobAttempt{{Phase: "applying"}, {Phase: "rolling_back"}}
	if s := countChanges([]store.Job{job}); s.CompletedChanges != 0 {
		t.Fatalf("counted a change that never happened: %+v", s)
	}
	job.PluginResult = &plugin.ActionResult{}
	if s := countChanges([]store.Job{job}); s.RolledBackChanges != 1 {
		t.Fatalf("applied change not counted: %+v", s)
	}
}

func TestUncertainAndReviewedOutcomes(t *testing.T) {
	// The write was sent but nothing came back: possibly in place.
	lost := phaseJob(19)
	consumed := fixtureClock
	lost.History = []store.JobAttempt{{Phase: "applying"}}
	lost.Authorization = &store.Authorization{ConsumedAt: &consumed}
	if s := countChanges([]store.Job{lost}); s.UnresolvedChanges != 1 {
		t.Fatalf("lost acknowledgement: %+v", s)
	}
	// A failed rollback of a change that was never made is not a change.
	never := phaseJob(18)
	never.History = []store.JobAttempt{{Phase: "applying"}, {Phase: "rolling_back"}}
	if s := countChanges([]store.Job{never}); s.CompletedChanges != 0 {
		t.Fatalf("never applied: %+v", s)
	}
	// Restored and passing, but held for review.
	reviewed := phaseJob(18)
	reviewed.RollbackResult = &verification.Result{Status: verification.StatusPassed, RequiresReview: true}
	if s := countChanges([]store.Job{reviewed}); s.RolledBackChanges != 1 || s.RollbackFailedChanges != 0 {
		t.Fatalf("reviewed restoration: %+v", s)
	}
	if got := verificationPhase(reviewed, fixtureClock); got != PhaseManualAttention {
		t.Fatal("a passing restoration was reported as failed")
	}
	// A warning held for review is not a fault; a failed change is.
	if h := verificationHealth([]store.Job{phaseJob(11)}, fixtureClock); len(h.Problems) != 0 || h.ManualAttention != 1 {
		t.Fatalf("warning review: %+v", h)
	}
	if h := verificationHealth([]store.Job{phaseJob(12)}, fixtureClock); len(h.Problems) != 1 || h.Problems[0] != "unhealthy_changes" {
		t.Fatalf("failed change: %+v", h)
	}
}

func TestWorkerThatStopsIsOverdueBeforeTheDeadline(t *testing.T) {
	job := phaseJob(4)
	job.NextRun, job.UpdatedAt = fixtureClock, fixtureClock
	now := fixtureClock.Add(overdueGrace + time.Second)
	if !jobOverdue(job, now) {
		t.Fatal("untouched due job is not overdue")
	}
	job.UpdatedAt = now
	if jobOverdue(job, now) {
		t.Fatal("a job the worker just visited is overdue")
	}
}

func TestRestorationScheduleAndUnusablePlugin(t *testing.T) {
	job := phaseJob(15)
	job.Verification.Wait = "5m"
	may := func(string) bool { return true }
	view := buildVerificationView(job, nil, fixtureClock, may, false)
	if view.Schedule == nil || !view.Schedule.Deadline.Equal(job.Deadline) || !view.Schedule.MinWindowEnds.Equal(job.WindowStart.Add(5*time.Minute)) {
		t.Fatalf("restoration schedule: %+v", view.Schedule)
	}
	reasons := commandReasons(buildVerificationView(phaseJob(19), nil, fixtureClock, may, true))
	if reasons["recover"] != "plugin_unavailable" || reasons["reconcile"] != "plugin_unavailable" {
		t.Fatalf("commands: %v", reasons)
	}
}

// Rates come from jobs that applied a change, however many events each made.
func TestStatsCountEachCompletedChangeOnce(t *testing.T) {
	warned := phaseJob(10)
	warned.VerificationRun.Outcome = verification.OutcomeWarning
	jobs := []store.Job{phaseJob(10), warned, phaseJob(16), phaseJob(17), phaseJob(18), phaseJob(19), phaseJob(20), phaseJob(4)}
	events := []store.ActionEvent{{RecommendationID: 3, Result: "executing"}, {RecommendationID: 3, Result: "verifying"}, {RecommendationID: 3, Result: "rolled_back"}}
	s := stats(nil, events, jobs)
	// Verified, warned, restored, restored unhealthy, rollback failed and unresolved.
	if s.CompletedChanges != 6 || s.VerifiedChanges != 1 || s.RolledBackChanges != 2 || s.RollbackRate != float64(2)/6*100 || s.ExecutedActions != 1 {
		t.Fatalf("stats: %+v", s)
	}
}
