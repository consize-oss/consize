package store

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/verification"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/jackc/pgx/v5"
)

// postgresVerifiedFixture mirrors verifiedFixture against PostgreSQL. The
// database clock decides leases, so attempts are timestamped relative to it.
func postgresVerifiedFixture(t *testing.T) (*Postgres, string, Job) {
	t.Helper()
	ctx := context.Background()
	url := postgresTestURL(t)
	st, err := OpenPostgres(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	res, err := st.UpsertResource(ctx, completeResource("attempt-resource"))
	if err != nil {
		t.Fatal(err)
	}
	rec, err := st.CreateRecommendation(ctx, Recommendation{ResourceID: res.ID, PluginID: "plugin", ActionType: "resize", AlgorithmID: "algorithm", EvidenceRefs: []string{"evidence:1"}})
	if err != nil {
		t.Fatal(err)
	}
	action, err := st.CreateAction(ctx, Action{RecommendationID: rec.ID, ResourceID: res.ID, RemediationPath: "direct_apply", PluginID: "plugin", ActionType: "resize", Mode: "approved", IdempotencyKey: "attempt-test", RequestedBy: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	rules := attemptRules()
	baseline, rejected := verification.New(bootstrap.VerificationConfig{}).QualifyBaseline(verification.BaselineInput{
		Snapshot: attemptSnapshot(res.ID, attemptT0, 100), ResourceID: res.ID, PluginID: "prometheus-metrics",
		ResourceVersion: "1", CurrentResourceVersion: "1", Replicas: 1, Now: attemptT0.Add(time.Minute),
	}, rules)
	if len(rejected) > 0 {
		t.Fatalf("%+v", rejected)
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
	job, err := st.CreateJob(ctx, Job{ID: rec.ID, ActionID: action.ID, RecommendationID: rec.ID, Resource: res, VerificationPlan: &plan, Actor: "operator", Deadline: time.Now().Add(time.Hour),
		Plan: plugin.ActionPlan{PluginID: "plugin", ResourceID: res.ID, ActionType: "resize", OriginalState: map[string]any{"size": 10}, AppliedState: map[string]any{"size": 8}}})
	if err != nil {
		t.Fatal(err)
	}
	job, err = st.ClaimJob(ctx, job, "worker-a", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	run, err := verification.NewRun(plan, 1, attemptT0)
	if err != nil {
		t.Fatal(err)
	}
	job.VerificationRun = &run
	if err = st.SaveJob(ctx, job, "run started"); err != nil {
		t.Fatal(err)
	}
	jobs, err := st.ListJobs(ctx)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("%v %v", jobs, err)
	}
	return st, url, jobs[0]
}

func countRows(t *testing.T, st *Postgres, query string, args ...any) int {
	t.Helper()
	var n int
	if err := st.pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPostgresAttemptIsAtomicQuietAndIdempotent(t *testing.T) {
	ctx := context.Background()
	st, _, job := postgresVerifiedFixture(t)
	events := countRows(t, st, `SELECT count(*) FROM action_events`)
	audits := countRows(t, st, `SELECT count(*) FROM audit_events`)
	run := *job.VerificationRun
	run.PassStreak = 1
	candidate := job
	candidate.VerificationRun = &run
	saved, err := st.RecordVerificationAttempt(ctx, candidate, validAttempt(job, 3, 100))
	if err != nil {
		t.Fatal(err)
	}
	if saved.Version != job.Version+1 || saved.VerificationRun.PassStreak != 1 || saved.Lease == nil || saved.Lease.Epoch != job.Lease.Epoch {
		t.Fatalf("%+v", saved)
	}
	if countRows(t, st, `SELECT count(*) FROM action_events`) != events || countRows(t, st, `SELECT count(*) FROM audit_events`) != audits {
		t.Fatal("an observation must not create workflow or audit events")
	}
	run.FailStreak = 9
	dup := saved
	dup.VerificationRun = &run
	if _, err = st.RecordVerificationAttempt(ctx, dup, validAttempt(saved, 3, 500)); !errors.Is(err, ErrAttemptExists) {
		t.Fatalf("err=%v", err)
	}
	jobs, _ := st.ListJobs(ctx)
	list, _ := st.ListVerificationAttempts(ctx, VerificationAttemptQuery{JobID: job.ID})
	if jobs[0].Version != saved.Version || jobs[0].VerificationRun.FailStreak != 0 || len(list) != 1 || list[0].Outcome != verification.OutcomePassed || list[0].RecordedAt.IsZero() {
		t.Fatalf("the rejected duplicate was not rolled back: %+v %+v", jobs[0].VerificationRun, list)
	}
}

func TestPostgresAttemptFencingAndConcurrency(t *testing.T) {
	ctx := context.Background()
	st, _, job := postgresVerifiedFixture(t)
	stale := job
	stale.Version--
	if _, err := st.RecordVerificationAttempt(ctx, stale, validAttempt(job, 3, 100)); !errors.Is(err, ErrJobChanged) {
		t.Fatalf("stale version: %v", err)
	}
	var won, other atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := st.RecordVerificationAttempt(ctx, job, validAttempt(job, 4, 100))
			switch {
			case err == nil:
				won.Add(1)
			case errors.Is(err, ErrAttemptExists), errors.Is(err, ErrJobChanged):
			default:
				other.Add(1)
			}
		}()
	}
	wg.Wait()
	if n := countRows(t, st, `SELECT count(*) FROM verification_attempts WHERE job_id=$1`, job.ID); won.Load() != 1 || other.Load() != 0 || n != 1 {
		t.Fatalf("won=%d other=%d rows=%d", won.Load(), other.Load(), n)
	}
}

func TestPostgresAttemptsAreAppendOnlyAndOrdered(t *testing.T) {
	ctx := context.Background()
	st, _, job := postgresVerifiedFixture(t)
	var err error
	for _, minute := range []int{6, 3, 5} {
		if job, err = st.RecordVerificationAttempt(ctx, job, validAttempt(job, minute, 100)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = st.pool.Exec(ctx, `UPDATE verification_attempts SET outcome='failed' WHERE job_id=$1`, job.ID); err == nil {
		t.Fatal("an attempt was edited")
	}
	if _, err = st.pool.Exec(ctx, `DELETE FROM verification_attempts WHERE job_id=$1`, job.ID); err == nil {
		t.Fatal("an attempt was deleted")
	}
	page, err := st.ListVerificationAttempts(ctx, VerificationAttemptQuery{JobID: job.ID, Limit: 2})
	if err != nil || len(page) != 2 || page[0].Slot != 3 || page[1].Slot != 5 {
		t.Fatalf("%v %+v", err, page)
	}
	rest, _ := st.ListVerificationAttempts(ctx, VerificationAttemptQuery{JobID: job.ID, After: &AttemptKey{RunAttempt: 1, Slot: 5}})
	if len(rest) != 1 || rest[0].Slot != 6 {
		t.Fatalf("%+v", rest)
	}
	if _, err = st.ListVerificationAttempts(ctx, VerificationAttemptQuery{JobID: 424242}); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	var one int
	if err = st.pool.QueryRow(ctx, `SELECT 1 FROM jobs WHERE id=$1 FOR UPDATE`, job.ID).Scan(&one); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
}

func TestPostgresSealedPlanAndRunRulesApply(t *testing.T) {
	ctx := context.Background()
	st, _, job := postgresVerifiedFixture(t)
	tampered := job
	plan := clone(*job.VerificationPlan)
	plan.RuleSet.Memory.MaxRatio = 9
	plan.RuleSetDigest = plan.RuleSet.Digest()
	tampered.VerificationPlan = &plan
	if err := st.SaveJob(ctx, tampered, "resealed plan"); err == nil {
		t.Fatal("a resealed plan was saved")
	}
	extended := job
	run := clone(*job.VerificationRun)
	run.Deadline = run.Deadline.Add(time.Hour)
	extended.VerificationRun = &run
	if err := st.SaveJob(ctx, extended, "extended deadline"); err == nil {
		t.Fatal("a run deadline was extended")
	}
}
