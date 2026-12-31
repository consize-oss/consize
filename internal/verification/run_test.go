package verification

import (
	"strings"
	"testing"
	"time"
)

func runRules(pass, fail int, onTimeout bool) RuleSet {
	r := testRules()
	r.Schedule.WarmUp = 2 * time.Minute
	r.Schedule.MinWindow = 6 * time.Minute
	r.Schedule.QueryStep = time.Minute
	r.Schedule.ConsecutivePass = pass
	r.Schedule.ConsecutiveFail = fail
	r.Schedule.MaxDeadline = 20 * time.Minute
	r.Rollback = RollbackPolicy{OnFailure: true, OnTimeout: onTimeout}
	return r
}

func startRun(t *testing.T, rules RuleSet) (*Service, Plan, Run) {
	t.Helper()
	svc, plan := newPlan(t, rules)
	run, err := NewRun(plan, 1, t0)
	if err != nil {
		t.Fatal(err)
	}
	return svc, plan, run
}

// at evaluates fresh evidence collected m minutes after the run started.
func at(t *testing.T, svc *Service, plan Plan, run Run, m int, memory float64) Run {
	t.Helper()
	now := t0.Add(time.Duration(m) * time.Minute)
	ev := svc.Evaluate(plan, Observation{After: snapAt(now, memory, 1, 0), WindowStart: run.EvidenceWindowStart(), WindowEnd: now, Now: now})
	out, err := run.Observe(plan, ev, now)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRunTimeline(t *testing.T) {
	_, plan := newPlan(t, runRules(2, 1, false))
	run, err := NewRun(plan, 1, t0)
	if err != nil {
		t.Fatal(err)
	}
	if run.State != RunPending || run.Outcome != OutcomePending || !run.WarmUpEnds.Equal(t0.Add(2*time.Minute)) || !run.MinWindowEnds.Equal(t0.Add(8*time.Minute)) || !run.Deadline.Equal(t0.Add(20*time.Minute)) {
		t.Fatalf("%+v", run)
	}
	if !run.EvidenceWindowStart().Equal(run.WarmUpEnds) {
		t.Fatal("evidence must start after warm-up")
	}
	if _, err = NewRun(plan, 0, t0); err == nil {
		t.Fatal("attempt 0 accepted")
	}
	if _, err = NewRun(plan, 1, time.Time{}); err == nil {
		t.Fatal("zero start accepted")
	}
	plan.RuleSet.Memory.MaxRatio = 9
	if _, err = NewRun(plan, 1, t0); err == nil {
		t.Fatal("a tampered plan must not start a run")
	}
}

func TestWarmUpResultsAreNotCounted(t *testing.T) {
	svc, plan, run := startRun(t, runRules(1, 1, false))
	// A failing result during warm-up must not conclude the run.
	run = at(t, svc, plan, run, 1, 500)
	if run.State != RunCollecting || run.FailStreak != 0 || run.Observations[0].Counted {
		t.Fatalf("warm-up result counted: %+v", run)
	}
}

func TestPassNeedsMinimumWindowAndConsecutiveResults(t *testing.T) {
	svc, plan, run := startRun(t, runRules(2, 1, false))
	run = at(t, svc, plan, run, 3, 100)
	run = at(t, svc, plan, run, 4, 100)
	if run.State != RunCollecting || run.PassStreak != 2 {
		t.Fatalf("must keep collecting until the minimum window ends: %+v", run)
	}
	run = at(t, svc, plan, run, 8, 100)
	if run.State != RunConcluded || run.Outcome != OutcomePassed || run.Conclusion == nil || run.Rollback.Eligible {
		t.Fatalf("%+v", run)
	}
	if _, err := run.Observe(plan, *run.Conclusion, t0.Add(9*time.Minute)); err == nil {
		t.Fatal("a finished run accepted another observation")
	}
}

func TestFailureConcludesImmediatelyAndIsRollbackEligible(t *testing.T) {
	svc, plan, run := startRun(t, runRules(2, 1, false))
	run = at(t, svc, plan, run, 3, 100)
	run = at(t, svc, plan, run, 4, 200)
	if run.Outcome != OutcomeFailed || run.State != RunConcluded || !run.Rollback.Eligible || run.Rollback.Trigger == "" {
		t.Fatalf("%+v", run)
	}
	rolled, err := run.MarkRolledBack(t0.Add(5 * time.Minute))
	if err != nil || rolled.Outcome != OutcomeRolledBack || !rolled.Outcome.Terminal() {
		t.Fatalf("%v %+v", err, rolled)
	}
	if _, err = rolled.MarkRolledBack(t0.Add(6 * time.Minute)); err == nil {
		t.Fatal("rollback recorded twice")
	}
}

func TestConsecutiveFailuresAreRequiredWhenConfigured(t *testing.T) {
	svc, plan, run := startRun(t, runRules(1, 2, false))
	run = at(t, svc, plan, run, 3, 200)
	if run.State != RunCollecting || run.FailStreak != 1 {
		t.Fatalf("%+v", run)
	}
	run = at(t, svc, plan, run, 4, 100) // recovery resets the streak
	if run.FailStreak != 0 {
		t.Fatalf("%+v", run)
	}
}

func TestResultsCloserThanTheQueryStepAreNotCounted(t *testing.T) {
	svc, plan, run := startRun(t, runRules(3, 3, false))
	run = at(t, svc, plan, run, 3, 100)
	now := t0.Add(3*time.Minute + 20*time.Second)
	ev := svc.Evaluate(plan, Observation{After: snapAt(now, 100, 1, 0), WindowStart: run.EvidenceWindowStart(), WindowEnd: now, Now: now})
	run, err := run.Observe(plan, ev, now)
	if err != nil || run.PassStreak != 1 || run.Observations[1].Counted {
		t.Fatalf("polling faster than the step must not inflate streaks: %v %+v", err, run)
	}
}

func TestEvidenceGapBreaksStreaks(t *testing.T) {
	svc, plan, run := startRun(t, runRules(2, 2, false))
	run = at(t, svc, plan, run, 3, 100)
	now := t0.Add(4 * time.Minute)
	snap := snapAt(now, 100, 1, 0)
	delete(snap.Signals, "memory_working_set_bytes_p95")
	ev := svc.Evaluate(plan, Observation{After: snap, WindowStart: run.EvidenceWindowStart(), WindowEnd: now, Now: now})
	run, err := run.Observe(plan, ev, now)
	if err != nil || run.PassStreak != 0 || run.State != RunCollecting {
		t.Fatalf("missing evidence is neither a pass nor a conclusion: %v %+v", err, run)
	}
}

func TestDeadlineExpiry(t *testing.T) {
	for _, onTimeout := range []bool{false, true} {
		svc, plan, run := startRun(t, runRules(5, 5, onTimeout))
		run = at(t, svc, plan, run, 3, 100)
		expired := run.Tick(plan, t0.Add(19*time.Minute))
		if expired.State != RunCollecting {
			t.Fatal("expired before the deadline")
		}
		expired = run.Tick(plan, t0.Add(21*time.Minute))
		if expired.State != RunExpired || expired.Outcome != OutcomeExpired || expired.Rollback.Eligible != onTimeout {
			t.Fatalf("onTimeout=%v: %+v", onTimeout, expired)
		}
		if onTimeout && expired.Rollback.Trigger != "verification_timeout" {
			t.Fatal(expired.Rollback)
		}
		if again := expired.Tick(plan, t0.Add(time.Hour)); again.ConcludedAt != expired.ConcludedAt {
			t.Fatal("an ended run changed")
		}
	}
	svc, plan, run := startRun(t, runRules(1, 1, false))
	now := t0.Add(25 * time.Minute)
	ev := svc.Evaluate(plan, Observation{After: snapAt(now, 100, 1, 0), WindowStart: run.EvidenceWindowStart(), WindowEnd: now, Now: now})
	if got, err := run.Observe(plan, ev, now); err != nil || got.Outcome != OutcomeExpired {
		t.Fatalf("late evidence must not rescue an expired run: %v %+v", err, got)
	}
}

func TestCancelAndForeignEvaluations(t *testing.T) {
	svc, plan, run := startRun(t, runRules(1, 1, true))
	canceled, err := run.Cancel(t0.Add(time.Minute), "superseded")
	if err != nil || canceled.Outcome != OutcomeCanceled || canceled.Rollback.Eligible {
		t.Fatalf("%v %+v", err, canceled)
	}
	if _, err = canceled.Cancel(t0.Add(2*time.Minute), "again"); err == nil {
		t.Fatal("canceled twice")
	}
	_, other := newPlan(t, runRules(3, 3, false))
	ev := svc.Evaluate(other, observe(snapAt(t0.Add(3*time.Minute), 100, 1, 0)))
	if _, err = run.Observe(plan, ev, t0.Add(3*time.Minute)); err == nil && other.Digest != plan.Digest {
		t.Fatal("an evaluation of a different plan was accepted")
	}
	if _, err = run.MarkRolledBack(t0); err == nil {
		t.Fatal("rollback recorded for a run that has not concluded")
	}
}

func TestObservationHistoryIsBounded(t *testing.T) {
	svc, plan, run := startRun(t, runRules(10, 10, false))
	plan.RuleSet.Schedule.MaxDeadline = 1000 * time.Hour
	for i := 0; i < 100; i++ {
		run.Deadline = t0.Add(1000 * time.Hour)
		run = at(t, svc, plan, run, 3+i, 100)
	}
	if len(run.Observations) > maxRecordedObservations {
		t.Fatalf("%d", len(run.Observations))
	}
}

func TestRunDoesNotUseFinancialLanguage(t *testing.T) {
	svc, plan, run := startRun(t, runRules(2, 1, true))
	forbidden := []string{"saving", "saved", "cost", "billing", "financial", "dollar", "$", "spend", "realized", "estimated"}
	var texts []string
	collect := func(ev Evaluation) {
		texts = append(texts, ev.Statement, ev.Rollback.Reason)
		for _, c := range ev.Checks {
			texts = append(texts, c.Explanation, c.ReasonCode)
		}
	}
	for _, mem := range []float64{100, 500, -1} {
		snap := snapAt(t0.Add(3*time.Minute), mem, 1, 0)
		collect(svc.Evaluate(plan, Observation{After: snap, WindowStart: run.WarmUpEnds, WindowEnd: snap.CollectedAt, Now: snap.CollectedAt}))
	}
	delete(snapAt(t0, 1, 1, 0).Signals, "cpu_cores_p95")
	texts = append(texts, run.Tick(plan, t0.Add(time.Hour)).Reason)
	canceled, _ := run.Cancel(t0, "x")
	texts = append(texts, canceled.Rollback.Reason)
	for _, text := range texts {
		for _, word := range forbidden {
			if strings.Contains(strings.ToLower(text), word) {
				t.Errorf("operational verification text uses %q: %q", word, text)
			}
		}
	}
}

func TestRunSlotsNumberQueryStepIntervals(t *testing.T) {
	_, plan := newPlan(t, runRules(2, 1, false))
	run, err := NewRun(plan, 1, t0)
	if err != nil {
		t.Fatal(err)
	}
	if run.QueryStep != time.Minute {
		t.Fatalf("a run must carry its step so a slot never depends on a later rule change: %s", run.QueryStep)
	}
	for at, want := range map[time.Duration]int64{0: 0, 59 * time.Second: 0, time.Minute: 1, 3*time.Minute + 20*time.Second: 3, 19 * time.Minute: 19} {
		if got, ok := run.Slot(t0.Add(at)); !ok || got != want {
			t.Errorf("%s: slot %d ok=%v, want %d", at, got, ok, want)
		}
	}
	if _, ok := run.Slot(t0.Add(-time.Second)); ok {
		t.Fatal("a time before the run has no slot")
	}
	if _, ok := (Run{}).Slot(t0); ok {
		t.Fatal("a run without a step has no slots")
	}
}

func TestCollectionStatuses(t *testing.T) {
	for _, s := range []string{CollectionValid, CollectionPluginUnavailable, CollectionQueryFailed, CollectionMissingSeries, CollectionPartial, CollectionStale} {
		if !ValidCollectionStatus(s) {
			t.Errorf("%s", s)
		}
	}
	if ValidCollectionStatus("") || ValidCollectionStatus("ok") {
		t.Fatal("unknown statuses must be invalid")
	}
}
