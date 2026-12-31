package verification

import (
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/pkg/evidence"
)

func TestResealedPlanWithUnsafeRulesIsRefused(t *testing.T) {
	svc, plan := newPlan(t, testRules())
	plan.RuleSet.Memory.MaxRatio = 1e9
	plan.RuleSetDigest = plan.RuleSet.Digest()
	plan.Digest = plan.computeDigest()
	if plan.Verify() == nil {
		t.Fatal("a plan carrying limits configuration would refuse must not verify")
	}
	after := snapAt(t0.Add(3*time.Minute), 100000, 1, 0)
	ev := svc.Evaluate(plan, Observation{After: after, WindowStart: t0.Add(2 * time.Minute), WindowEnd: after.CollectedAt, Now: after.CollectedAt})
	if ev.Outcome == OutcomePassed {
		t.Fatal("a 1000x growth passed against a resealed plan")
	}
}

func TestChangedQueryIsNotComparable(t *testing.T) {
	svc, plan := newPlan(t, testRules())
	after := snapAt(t0.Add(3*time.Minute), 100, 1, 0)
	for i := range after.Records {
		r := after.Records[i]
		r.Query = "vector(0)"
		resealed, err := evidence.Seal(r)
		if err != nil {
			t.Fatal(err)
		}
		after.Records[i] = resealed
	}
	ev := svc.Evaluate(plan, Observation{After: after, WindowStart: t0.Add(2 * time.Minute), WindowEnd: after.CollectedAt, Now: after.CollectedAt})
	if ev.Outcome != OutcomeInconclusive || check(t, ev, "evidence_quality").ReasonCode != ReasonQueryChanged {
		t.Fatalf("a different query must block comparison: %s %+v", ev.Outcome, ev.Checks)
	}
}

func TestQueryIdentityPrefersThePluginsStableDigest(t *testing.T) {
	a, b := snapAt(t0, 100, 1, 0), snapAt(t0, 100, 1, 0)
	for i := range a.Records {
		a.Records[i].Query = "rate(x[5m])"
		b.Records[i].Query = "rate(x[1h])" // same definition, different range text
		a.Records[i].Extensions = map[string]string{"query_digest": "d1"}
		b.Records[i].Extensions = map[string]string{"query_digest": "d1"}
	}
	for k, v := range QueryVersions(a) {
		if QueryVersions(b)[k] != v {
			t.Fatalf("%s: range text must not change the identity", k)
		}
	}
}

func TestReplayedOrEarlyEvaluationsAreNotCounted(t *testing.T) {
	svc, plan, run := startRun(t, runRules(3, 1, false))
	early := snapAt(t0.Add(30*time.Second), 100, 1, 0)
	ev := svc.Evaluate(plan, Observation{After: early, WindowStart: t0, WindowEnd: early.CollectedAt, Now: early.CollectedAt})
	if _, err := run.Observe(plan, ev, t0.Add(3*time.Minute)); err == nil {
		t.Fatal("an evaluation made minutes ago was accepted as current")
	}
	now := t0.Add(3 * time.Minute)
	snap := snapAt(now, 100, 1, 0)
	ev = svc.Evaluate(plan, Observation{After: snap, WindowStart: run.WarmUpEnds, WindowEnd: now, Now: now})
	run, _ = run.Observe(plan, ev, now)
	for i := 0; i < 5; i++ {
		replay, err := run.Observe(plan, ev, now.Add(time.Duration(i)*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		run = replay
	}
	if run.PassStreak != 1 || run.State != RunCollecting {
		t.Fatalf("replaying one evaluation built a streak: %+v", run)
	}
	inWarmUp := snapAt(t0.Add(time.Minute), 100, 1, 0)
	ev = svc.Evaluate(plan, Observation{After: inWarmUp, WindowStart: t0, WindowEnd: inWarmUp.CollectedAt, Now: inWarmUp.CollectedAt})
	fresh, _ := newRun(t, plan)
	got, err := fresh.Observe(plan, ev, t0.Add(time.Minute))
	if err != nil || got.PassStreak != 0 || got.Observations[0].Counted {
		t.Fatalf("evidence from warm-up was counted: %v %+v", err, got)
	}
}

func newRun(t *testing.T, plan Plan) (Run, error) {
	t.Helper()
	r, err := NewRun(plan, 1, t0)
	return r, err
}

func TestFailuresAlternatingWithGapsStillConclude(t *testing.T) {
	svc, plan, run := startRun(t, runRules(1, 2, true))
	for m := 3; m < 8; m++ {
		now := t0.Add(time.Duration(m) * time.Minute)
		snap := snapAt(now, 500, 1, 0)
		if m%2 == 0 {
			delete(snap.Signals, "memory_working_set_bytes_p95")
		}
		ev := svc.Evaluate(plan, Observation{After: snap, WindowStart: run.WarmUpEnds, WindowEnd: now, Now: now})
		run, _ = run.Observe(plan, ev, now)
		if run.State.Terminal() {
			if run.Outcome != OutcomeFailed || !run.Rollback.Eligible || run.Conclusion.Outcome != OutcomeFailed {
				t.Fatalf("a failure streak must conclude as failed and rollback-eligible: %+v", run)
			}
			return
		}
	}
	t.Fatal("alternating failures and gaps never concluded")
}

func TestGapAfterFailureNeverMakesAPass(t *testing.T) {
	svc, plan, run := startRun(t, runRules(1, 5, false))
	now := t0.Add(3 * time.Minute)
	bad := snapAt(now, 500, 1, 0)
	ev := svc.Evaluate(plan, Observation{After: bad, WindowStart: run.WarmUpEnds, WindowEnd: now, Now: now})
	run, _ = run.Observe(plan, ev, now)
	now = t0.Add(4 * time.Minute)
	gap := snapAt(now, 100, 1, 0)
	delete(gap.Signals, "cpu_cores_p95")
	ev = svc.Evaluate(plan, Observation{After: gap, WindowStart: run.WarmUpEnds, WindowEnd: now, Now: now})
	run, _ = run.Observe(plan, ev, now)
	if run.PassStreak != 0 || run.FailStreak != 1 {
		t.Fatalf("%+v", run)
	}
}

func TestVerifyPlanUsesThePlansRulesAndRequiresReviewOnWarnings(t *testing.T) {
	rules := testRules()
	rules.CPU.Severity = SeverityAdvisory
	svc, plan := newPlan(t, rules)
	now := t0.Add(10 * time.Minute)
	after := snapAt(now, 100, 9, 0)
	got := svc.VerifyPlan(plan, snapAt(t0, 100, 1, 0), after, t0.Add(2*time.Minute), now)
	if got.Outcome != OutcomeWarning || got.Status != StatusPassed || !got.RequiresReview {
		t.Fatalf("%+v", got)
	}
	// The service's own configuration cannot loosen a sealed plan.
	loose := New(bootstrap.VerificationConfig{MaxMemoryP95IncreaseRatio: 100})
	heavy := snapAt(now, 500, 1, 0)
	if r := loose.VerifyPlan(plan, snapAt(t0, 100, 1, 0), heavy, t0.Add(2*time.Minute), now); r.Status != StatusFailed {
		t.Fatalf("plan rules must govern: %+v", r)
	}
	plan.RuleSet.Memory.MaxRatio = 1.01
	if r := svc.VerifyPlan(plan, snapAt(t0, 100, 1, 0), after, t0.Add(2*time.Minute), now); r.Status != StatusInconclusive {
		t.Fatalf("a modified plan must not produce a verdict: %+v", r)
	}
}

func TestLegacyConfiguredBoundsStillAccepted(t *testing.T) {
	if _, err := RuleSetFromConfig(bootstrap.VerificationConfig{MaxMemoryP95IncreaseRatio: 50, MaxCPUP95IncreaseRatio: 20, MaxRestartIncrease: 500, Wait: "48h", Timeout: "1h"}); err != nil {
		t.Fatalf("settings that were valid before the rule engine must stay valid: %v", err)
	}
}
