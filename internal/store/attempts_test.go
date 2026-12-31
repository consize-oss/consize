package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/testevidence"
	"github.com/consize-oss/consize/internal/verification"
	"github.com/consize-oss/consize/pkg/plugin"
)

var attemptT0 = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

func attemptSnapshot(resourceID string, at time.Time, memory float64) plugin.MetricsSnapshot {
	return testevidence.Attach(plugin.MetricsSnapshot{
		PluginID: "prometheus-metrics", ResourceID: resourceID, Source: "prometheus", Window: "5m", CollectedAt: at,
		Signals: map[string]any{
			"memory_working_set_bytes_points": 10, "cpu_cores_points": 10, "restarts_30m_points": 10,
			"memory_working_set_bytes_p95": memory, "cpu_cores_p95": 1.0, "restarts_30m_max": 0.0,
		},
	})
}

func attemptRules() verification.RuleSet {
	r := verification.DefaultRuleSet()
	r.Availability.Enabled = false
	r.Schedule.WarmUp = 2 * time.Minute
	r.Schedule.MinWindow = 6 * time.Minute
	r.Schedule.MaxDeadline = 20 * time.Minute
	return r
}

// verifiedFixture creates a durable job that carries a sealed verification plan
// and is owned by a worker, with the store clock fixed.
func verifiedFixture(t *testing.T, path string) (*Memory, Job, verification.Plan, *time.Time) {
	t.Helper()
	ctx := context.Background()
	st, err := OpenDurable(path)
	if err != nil {
		t.Fatal(err)
	}
	now := attemptT0
	st.now = func() time.Time { return now }
	res, err := st.UpsertResource(ctx, completeResource("resource-1"))
	if err != nil {
		t.Fatal(err)
	}
	rec, err := st.CreateRecommendation(ctx, Recommendation{ResourceID: res.ID, PluginID: "plugin", ActionType: "resize", AlgorithmID: "algorithm", AlgorithmVersion: "1", EvidenceRefs: []string{"evidence:1"}, Confidence: "medium"})
	if err != nil {
		t.Fatal(err)
	}
	action, err := st.CreateAction(ctx, Action{RecommendationID: rec.ID, ResourceID: res.ID, RemediationPath: "direct_apply", PluginID: "plugin", PluginVersion: "1", ActionType: "resize", Mode: "approved", IdempotencyKey: "workflow-1", RequestedBy: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	rules := attemptRules()
	baseline, rejected := verification.New(bootstrap.VerificationConfig{}).QualifyBaseline(verification.BaselineInput{
		Snapshot: attemptSnapshot(res.ID, attemptT0, 100), ResourceID: res.ID, PluginID: "prometheus-metrics",
		ResourceVersion: "1", CurrentResourceVersion: "1", Replicas: 1, Now: attemptT0.Add(time.Minute),
	}, rules)
	if len(rejected) > 0 {
		t.Fatalf("baseline rejected: %+v", rejected)
	}
	plan, err := verification.BuildPlan(verification.PlanInput{
		ActionID: action.ID, RecommendationID: rec.ID, ResourceID: res.ID,
		BeforeState: map[string]any{"size": 10}, AfterState: map[string]any{"size": 8},
		MetricsPluginID: "prometheus-metrics", QuerySnapshot: attemptSnapshot(res.ID, attemptT0, 100),
		PolicyID: "policy", PolicyDecision: "approved", Rules: rules, Baseline: baseline, Now: attemptT0,
	})
	if err != nil {
		t.Fatal(err)
	}
	job, err := st.CreateJob(ctx, Job{
		ID: rec.ID, ActionID: action.ID, RecommendationID: rec.ID, Resource: res, VerificationPlan: &plan, Actor: "operator", Deadline: attemptT0.Add(time.Hour),
		Plan: plugin.ActionPlan{PluginID: "plugin", ResourceID: res.ID, ActionType: "resize", Summary: "resize", Diff: map[string]any{}, OriginalState: map[string]any{"size": 10}, AppliedState: map[string]any{"size": 8}},
	})
	if err != nil {
		t.Fatal(err)
	}
	job, err = st.ClaimJob(ctx, job, "worker-a", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return st, job, plan, &now
}

func startRun(t *testing.T, st *Memory, job Job, plan verification.Plan) Job {
	t.Helper()
	run, err := verification.NewRun(plan, 1, attemptT0)
	if err != nil {
		t.Fatal(err)
	}
	job.VerificationRun = &run
	if err = st.SaveJob(context.Background(), job, "run started"); err != nil {
		t.Fatal(err)
	}
	return reload(t, st, job.ID)
}

func reload(t *testing.T, st *Memory, id int64) Job {
	t.Helper()
	jobs, err := st.ListJobs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range jobs {
		if j.ID == id {
			return j
		}
	}
	t.Fatal("job missing")
	return Job{}
}

func validAttempt(job Job, minute int, memory float64) VerificationAttempt {
	at := attemptT0.Add(time.Duration(minute) * time.Minute)
	run, plan := job.VerificationRun, job.VerificationPlan
	slot, _ := run.Slot(at)
	svc := verification.New(bootstrap.VerificationConfig{})
	snap := attemptSnapshot(job.Resource.ID, at, memory)
	ev := svc.Evaluate(*plan, verification.Observation{After: snap, WindowStart: run.WarmUpEnds, WindowEnd: at, Now: at})
	return VerificationAttempt{
		JobID: job.ID, ActionID: job.ActionID, RunID: run.ID, RunAttempt: run.Attempt, Slot: slot, PlanDigest: plan.Digest,
		WorkerEpoch: job.Lease.Epoch, CollectedAt: at, Collection: verification.CollectionValid, Outcome: ev.Outcome,
		Counted: !at.Before(run.WarmUpEnds), QueryVersions: verification.QueryVersions(snap), Evaluation: &ev, Evidence: &snap,
	}
}

func TestAttemptIsRecordedAtomicallyAndQuietly(t *testing.T) {
	ctx := context.Background()
	st, job, plan, _ := verifiedFixture(t, filepath.Join(t.TempDir(), "state.json"))
	defer st.Close()
	job = startRun(t, st, job, plan)
	events, audits := len(st.actions), len(st.auditEvents)
	a := validAttempt(job, 3, 100)
	run := *job.VerificationRun
	run.PassStreak = 1
	job.VerificationRun = &run
	job.NextRun = attemptT0.Add(4 * time.Minute)
	saved, err := st.RecordVerificationAttempt(ctx, job, a)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Version != job.Version+1 || saved.VerificationRun.PassStreak != 1 || !saved.NextRun.Equal(job.NextRun) || saved.Lease == nil {
		t.Fatalf("job update was not applied with its fencing intact: %+v", saved)
	}
	if len(st.actions) != events || len(st.auditEvents) != audits {
		t.Fatal("an observation must not create workflow or audit events")
	}
	list, err := st.ListVerificationAttempts(ctx, VerificationAttemptQuery{JobID: job.ID})
	if err != nil || len(list) != 1 || list[0].Slot != 3 || list[0].RecordedAt.IsZero() || list[0].Evaluation == nil || list[0].Evidence == nil {
		t.Fatalf("%v %+v", err, list)
	}
}

func TestDuplicateSlotChangesNothing(t *testing.T) {
	ctx := context.Background()
	st, job, plan, _ := verifiedFixture(t, filepath.Join(t.TempDir(), "state.json"))
	defer st.Close()
	job = startRun(t, st, job, plan)
	first, err := st.RecordVerificationAttempt(ctx, job, validAttempt(job, 3, 100))
	if err != nil {
		t.Fatal(err)
	}
	dup := validAttempt(first, 3, 500) // same slot, different (failing) evidence
	run := *first.VerificationRun
	run.FailStreak = 7
	first.VerificationRun = &run
	if _, err = st.RecordVerificationAttempt(ctx, first, dup); !errors.Is(err, ErrAttemptExists) {
		t.Fatalf("err=%v", err)
	}
	after := reload(t, st, job.ID)
	list, _ := st.ListVerificationAttempts(ctx, VerificationAttemptQuery{JobID: job.ID})
	if after.Version != first.Version || after.VerificationRun.FailStreak != 0 || len(list) != 1 || list[0].Outcome != verification.OutcomePassed {
		t.Fatalf("a rejected duplicate leaked into the job or the history: %+v %+v", after.VerificationRun, list)
	}
}

func TestAttemptRequiresTheOwningWorkerAndCurrentVersion(t *testing.T) {
	ctx := context.Background()
	st, job, plan, now := verifiedFixture(t, filepath.Join(t.TempDir(), "state.json"))
	defer st.Close()
	job = startRun(t, st, job, plan)
	stale := job
	stale.Version--
	if _, err := st.RecordVerificationAttempt(ctx, stale, validAttempt(job, 3, 100)); !errors.Is(err, ErrJobChanged) {
		t.Fatalf("stale version: %v", err)
	}
	*now = attemptT0.Add(6 * time.Minute) // lease (5m) expired
	if _, err := st.RecordVerificationAttempt(ctx, job, validAttempt(job, 3, 100)); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expired owner: %v", err)
	}
	taken, err := st.ClaimJob(ctx, job, "worker-b", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.RecordVerificationAttempt(ctx, job, validAttempt(job, 3, 100)); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("replaced owner: %v", err)
	}
	if list, _ := st.ListVerificationAttempts(ctx, VerificationAttemptQuery{JobID: job.ID}); len(list) != 0 {
		t.Fatalf("a fenced-out worker wrote history: %+v", list)
	}
	if _, err = st.RecordVerificationAttempt(ctx, taken, validAttempt(taken, 12, 100)); err != nil {
		t.Fatalf("new owner: %v", err)
	}
}

func TestAttemptValidation(t *testing.T) {
	ctx := context.Background()
	st, job, plan, _ := verifiedFixture(t, filepath.Join(t.TempDir(), "state.json"))
	defer st.Close()
	job = startRun(t, st, job, plan)
	good := validAttempt(job, 3, 100)
	mutations := map[string]func(*VerificationAttempt){
		"other job":        func(a *VerificationAttempt) { a.JobID = 99 },
		"other action":     func(a *VerificationAttempt) { a.ActionID = 99 },
		"other plan":       func(a *VerificationAttempt) { a.PlanDigest = "x" },
		"other run":        func(a *VerificationAttempt) { a.RunID = "x" },
		"wrong fence":      func(a *VerificationAttempt) { a.WorkerEpoch = 99 },
		"no time":          func(a *VerificationAttempt) { a.CollectedAt = time.Time{} },
		"before run":       func(a *VerificationAttempt) { a.CollectedAt = attemptT0.Add(-time.Minute) },
		"slot mismatch":    func(a *VerificationAttempt) { a.Slot = 7 },
		"unknown outcome":  func(a *VerificationAttempt) { a.Outcome = "saved" },
		"unknown source":   func(a *VerificationAttempt) { a.Collection = "magic" },
		"outcome mismatch": func(a *VerificationAttempt) { a.Outcome = verification.OutcomeFailed },
		"no evaluation":    func(a *VerificationAttempt) { a.Evaluation = nil },
		"failed pass": func(a *VerificationAttempt) {
			a.Collection, a.Evaluation, a.Outcome = verification.CollectionQueryFailed, nil, verification.OutcomePassed
		},
		"failed with eval": func(a *VerificationAttempt) {
			a.Collection, a.Outcome = verification.CollectionQueryFailed, verification.OutcomeUnavailable
		},
		"too large": func(a *VerificationAttempt) { a.Note = strings.Repeat("x", maxAttemptBytes) },
	}
	for name, mutate := range mutations {
		a := validAttempt(job, 3, 100)
		mutate(&a)
		if _, err := st.RecordVerificationAttempt(ctx, job, a); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// A failed collection is a legitimate attempt, recorded as unavailable.
	failed := good
	failed.Collection, failed.Evaluation, failed.Evidence, failed.Outcome, failed.Counted = verification.CollectionPluginUnavailable, nil, nil, verification.OutcomeUnavailable, true
	if _, err := st.RecordVerificationAttempt(ctx, job, failed); err != nil {
		t.Fatalf("failed collection: %v", err)
	}
	wrongState := reload(t, st, job.ID)
	wrongState.State = "applying"
	if _, err := st.RecordVerificationAttempt(ctx, wrongState, validAttempt(wrongState, 4, 100)); err == nil {
		t.Fatal("recording an attempt changed the job state")
	}
}

func TestAttemptsAreOrderedPagedAndSurviveRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.json")
	st, job, plan, _ := verifiedFixture(t, path)
	job = startRun(t, st, job, plan)
	for _, minute := range []int{5, 3, 4, 8} { // written out of order
		var err error
		if job, err = st.RecordVerificationAttempt(ctx, job, validAttempt(job, minute, 100)); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := OpenDurable(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	page, err := st.ListVerificationAttempts(ctx, VerificationAttemptQuery{JobID: job.ID, Limit: 3})
	if err != nil || len(page) != 3 || page[0].Slot != 3 || page[1].Slot != 4 || page[2].Slot != 5 {
		t.Fatalf("%v %+v", err, page)
	}
	rest, _ := st.ListVerificationAttempts(ctx, VerificationAttemptQuery{JobID: job.ID, After: &AttemptKey{RunAttempt: 1, Slot: 5}})
	if len(rest) != 1 || rest[0].Slot != 8 {
		t.Fatalf("%+v", rest)
	}
	if none, _ := st.ListVerificationAttempts(ctx, VerificationAttemptQuery{JobID: job.ID, RunAttempt: 2}); len(none) != 0 {
		t.Fatalf("%+v", none)
	}
	if _, err = st.ListVerificationAttempts(ctx, VerificationAttemptQuery{JobID: 999}); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestConcurrentWritersRecordOneAttemptPerSlot(t *testing.T) {
	ctx := context.Background()
	st, job, plan, _ := verifiedFixture(t, filepath.Join(t.TempDir(), "state.json"))
	defer st.Close()
	job = startRun(t, st, job, plan)
	var won, exists, other atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := st.RecordVerificationAttempt(ctx, job, validAttempt(job, 3, 100))
			switch {
			case err == nil:
				won.Add(1)
			case errors.Is(err, ErrAttemptExists), errors.Is(err, ErrJobChanged):
				exists.Add(1)
			default:
				other.Add(1)
			}
		}()
	}
	wg.Wait()
	list, _ := st.ListVerificationAttempts(ctx, VerificationAttemptQuery{JobID: job.ID})
	if won.Load() != 1 || other.Load() != 0 || len(list) != 1 {
		t.Fatalf("won=%d exists=%d other=%d recorded=%d", won.Load(), exists.Load(), other.Load(), len(list))
	}
}

func TestAttemptLimitIsAnErrorNotTrimming(t *testing.T) {
	ctx := context.Background()
	st, job, plan, _ := verifiedFixture(t, filepath.Join(t.TempDir(), "state.json"))
	defer st.Close()
	job = startRun(t, st, job, plan)
	st.attempts[job.ID] = make([]VerificationAttempt, MaxVerificationAttempts)
	for i := range st.attempts[job.ID] {
		st.attempts[job.ID][i] = VerificationAttempt{RunAttempt: 9, Slot: int64(i)}
	}
	if _, err := st.RecordVerificationAttempt(ctx, job, validAttempt(job, 3, 100)); !errors.Is(err, ErrAttemptLimit) {
		t.Fatalf("err=%v", err)
	}
	if len(st.attempts[job.ID]) != MaxVerificationAttempts {
		t.Fatal("history was trimmed")
	}
}

func TestSealedPlanCannotChangeAppearOrDisappear(t *testing.T) {
	ctx := context.Background()
	st, job, plan, _ := verifiedFixture(t, filepath.Join(t.TempDir(), "state.json"))
	defer st.Close()
	save := func(mutate func(*Job)) error {
		j := reload(t, st, job.ID)
		mutate(&j)
		return st.SaveJob(ctx, j, "attempted change")
	}
	for name, mutate := range map[string]func(*Job){
		"removed": func(j *Job) { j.VerificationPlan = nil },
		"resealed with limits": func(j *Job) {
			p := clone(*j.VerificationPlan)
			p.RuleSet.Memory.MaxRatio = 9
			p.RuleSetDigest = p.RuleSet.Digest()
			j.VerificationPlan = &p
		},
		"edited in place": func(j *Job) { p := clone(*j.VerificationPlan); p.RuleSet.Memory.MaxRatio = 9; j.VerificationPlan = &p },
		"other action":    func(j *Job) { p := clone(*j.VerificationPlan); p.ActionID = 77; j.VerificationPlan = &p },
	} {
		if err := save(mutate); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if err := save(func(j *Job) {}); err != nil {
		t.Fatalf("an unchanged plan must save: %v", err)
	}
	// A job that never had a plan cannot gain one mid-flight.
	legacy, _, _, legacyJob := persistedWorkflow(t, filepath.Join(t.TempDir(), "legacy.json"))
	defer legacy.Close()
	claimed, err := legacy.ClaimJob(ctx, legacyJob, "w", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	claimed.VerificationPlan = &plan
	if err = legacy.SaveJob(ctx, claimed, "late plan"); err == nil {
		t.Fatal("a plan was added to a job created without one")
	}
	bad := clone(plan)
	bad.RuleSet.Memory.MaxRatio = 9
	fresh := Job{ID: 1, ActionID: 1, RecommendationID: 1, VerificationPlan: &bad}
	if err = validateJobVerification(nil, fresh); err == nil {
		t.Fatal("a tampered plan was accepted at creation")
	}
}

func TestRunCannotMoveItsDeadlineOrChangeAfterItEnds(t *testing.T) {
	ctx := context.Background()
	st, job, plan, _ := verifiedFixture(t, filepath.Join(t.TempDir(), "state.json"))
	defer st.Close()
	job = startRun(t, st, job, plan)
	save := func(mutate func(*verification.Run)) error {
		j := reload(t, st, job.ID)
		run := clone(*j.VerificationRun)
		mutate(&run)
		j.VerificationRun = &run
		return st.SaveJob(ctx, j, "run change")
	}
	for name, mutate := range map[string]func(*verification.Run){
		"deadline extended": func(r *verification.Run) { r.Deadline = r.Deadline.Add(time.Hour) },
		"start moved":       func(r *verification.Run) { r.StartedAt = r.StartedAt.Add(time.Minute) },
		"other plan":        func(r *verification.Run) { r.PlanDigest = "x" },
		"skipped attempt":   func(r *verification.Run) { r.Attempt = 3 },
	} {
		if err := save(mutate); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if err := save(func(r *verification.Run) { r.PassStreak = 2 }); err != nil {
		t.Fatalf("progress must save: %v", err)
	}
	if err := save(func(r *verification.Run) {
		r.State, r.Outcome = verification.RunConcluded, verification.OutcomeFailed
		r.Rollback.Eligible = true
	}); err != nil {
		t.Fatalf("conclusion must save: %v", err)
	}
	if err := save(func(r *verification.Run) { r.Outcome = verification.OutcomePassed }); err == nil {
		t.Fatal("an ended run changed its outcome")
	}
	if err := save(func(r *verification.Run) { r.Outcome = verification.OutcomeRolledBack }); err != nil {
		t.Fatalf("recording the completed rollback must save: %v", err)
	}
	if err := save(func(r *verification.Run) { r.Outcome = verification.OutcomeFailed }); err == nil {
		t.Fatal("a rolled-back run was reopened")
	}
	// The next attempt may follow an ended run, and only that.
	next := func(attempt int) error {
		j := reload(t, st, job.ID)
		r := clone(*j.VerificationRun)
		r.Attempt = attempt
		j.VerificationRun = &r
		return st.SaveJob(ctx, j, "second run")
	}
	if err := next(3); err == nil {
		t.Fatal("skipped an attempt")
	}
	if err := next(2); err != nil {
		t.Fatalf("next attempt: %v", err)
	}
}

func TestRunRequiresAPlan(t *testing.T) {
	legacy, _, _, job := persistedWorkflow(t, filepath.Join(t.TempDir(), "legacy.json"))
	defer legacy.Close()
	claimed, err := legacy.ClaimJob(context.Background(), job, "w", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	claimed.VerificationRun = &verification.Run{PlanDigest: "x", Attempt: 1}
	if err = legacy.SaveJob(context.Background(), claimed, "run without plan"); err == nil {
		t.Fatal("a run without a plan was accepted")
	}
}

func TestStateMigratesToDurableAttempts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, _, _, _ := persistedWorkflow(t, path)
	st.Close()
	state := readDiskState(t, path)
	state.Version, state.Attempts = 10, nil
	if n := len(state.Migrations); n > 0 && state.Migrations[n-1].ToVersion == 11 {
		state.Migrations = state.Migrations[:n-1]
	}
	writeDiskState(t, path, state)
	reopened, err := OpenDurable(path)
	if err != nil {
		t.Fatalf("a version 10 state must open: %v", err)
	}
	defer reopened.Close()
	diagnostics := reopened.StorageDiagnostics(context.Background())
	if diagnostics.LoadedVersion != 10 || diagnostics.CurrentVersion != currentStateVersion || diagnostics.MigrationStatus != MigrationApplied {
		t.Fatalf("%+v", diagnostics)
	}
	if reopened.attempts == nil {
		t.Fatal("attempts not initialized")
	}
}

func TestCorruptDurableAttemptsAreRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, _, _, job := persistedWorkflow(t, path)
	st.Close()
	state := readDiskState(t, path)
	state.Attempts[job.ID] = []VerificationAttempt{{JobID: job.ID, ActionID: job.ActionID, PlanDigest: "d", RunAttempt: 1, Slot: 1, Collection: verification.CollectionValid, Outcome: verification.OutcomePassed}, {JobID: job.ID, ActionID: job.ActionID, PlanDigest: "d", RunAttempt: 1, Slot: 1, Collection: verification.CollectionValid, Outcome: verification.OutcomePassed}}
	writeDiskState(t, path, state)
	if _, err := OpenDurable(path); err == nil {
		t.Fatal("duplicate slots were loaded")
	}
	state.Attempts = map[int64][]VerificationAttempt{4242: {{JobID: 4242}}}
	writeDiskState(t, path, state)
	if _, err := OpenDurable(path); err == nil {
		t.Fatal("attempts for an unknown job were loaded")
	}
}
