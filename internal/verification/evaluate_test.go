package verification

import (
	"math"
	"reflect"
	"testing"
	"time"
)

func after(memory, cpu, restarts float64) Observation {
	return observe(snapAt(t0.Add(10*time.Minute), memory, cpu, restarts))
}

func TestEvaluatePassesAndStatesTheTestedWindow(t *testing.T) {
	svc, plan := newPlan(t, testRules())
	ev := svc.Evaluate(plan, after(110, 1.2, 0))
	if ev.Outcome != OutcomePassed {
		t.Fatalf("outcome %s: %v", ev.Outcome, ev.Reasons)
	}
	mem := check(t, ev, "memory_p95")
	if mem.Status != CheckPass || *mem.Baseline != 100 || *mem.Observed != 110 || mem.Unit != "bytes" || mem.ReasonCode != ReasonWithinLimits {
		t.Fatalf("memory check lacks baseline, observation, unit or reason: %+v", mem)
	}
	if len(mem.Limits) == 0 || mem.Limits[0].Value != 1.25 {
		t.Fatalf("threshold not recorded: %+v", mem.Limits)
	}
	if ev.PlanDigest != plan.Digest || ev.RuleSetVersion != RuleSetVersion || ev.Rollback.Eligible {
		t.Fatalf("evaluation is not bound to the plan: %+v", ev)
	}
	if want := plan.Digest; ev.PlanDigest != want || ev.WindowStart.IsZero() || ev.WindowEnd.IsZero() {
		t.Fatal("window and plan binding missing")
	}
}

func TestEvaluateIsDeterministic(t *testing.T) {
	svc, plan := newPlan(t, testRules())
	a := svc.Evaluate(plan, after(120, 1.4, 0))
	b := svc.Evaluate(plan, after(120, 1.4, 0))
	if !reflect.DeepEqual(a, b) {
		t.Fatal("same plan and evidence produced different results")
	}
}

func TestMemoryAndCPUBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name         string
		memory, cpu  float64
		want         Outcome
		failedCheck  string
		failedReason string
	}{
		{"exactly at memory ratio passes", 125, 1, OutcomePassed, "", ""},
		{"just above memory ratio fails", 125.0001, 1, OutcomeFailed, "memory_p95", ReasonRatioExceeded},
		{"exactly at cpu ratio passes", 100, 1.5, OutcomePassed, "", ""},
		{"just above cpu ratio fails", 100, 1.5001, OutcomeFailed, "cpu_p95", ReasonRatioExceeded},
		{"decrease passes", 40, 0.2, OutcomePassed, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, plan := newPlan(t, testRules())
			ev := svc.Evaluate(plan, after(tc.memory, tc.cpu, 0))
			if ev.Outcome != tc.want {
				t.Fatalf("outcome %s, want %s: %v", ev.Outcome, tc.want, ev.Reasons)
			}
			if tc.failedCheck != "" {
				if c := check(t, ev, tc.failedCheck); c.Status != CheckFail || c.ReasonCode != tc.failedReason {
					t.Fatalf("%+v", c)
				}
			}
		})
	}
}

func TestAbsoluteIncreaseLimitAppliesAlongsideTheRatio(t *testing.T) {
	rules := testRules()
	rules.Memory.MaxIncrease = ptr(5)
	svc, plan := newPlan(t, rules)
	ev := svc.Evaluate(plan, after(110, 1, 0)) // 1.10x is within the ratio, +10 is above +5
	c := check(t, ev, "memory_p95")
	if c.Status != CheckFail || c.ReasonCode != ReasonIncreaseExceeded || len(c.Limits) != 2 || !c.Limits[1].Exceeded || c.Limits[0].Exceeded {
		t.Fatalf("%+v", c)
	}
	if got := svc.Evaluate(plan, after(105, 1, 0)); got.Outcome != OutcomePassed {
		t.Fatalf("increase of exactly the limit must pass: %v", got.Reasons)
	}
}

func TestRestartsIgnoreTheBaselineAndRejectInvalidCounters(t *testing.T) {
	svc, plan := newPlan(t, testRules())
	if ev := svc.Evaluate(plan, after(100, 1, 1)); ev.Outcome != OutcomeFailed || check(t, ev, "restarts").ReasonCode != ReasonRestartsExceeded {
		t.Fatalf("a new restart must fail: %+v", ev)
	}
	rules := testRules()
	rules.Restarts.MaxDelta = 2
	svc, plan = newPlan(t, rules)
	if ev := svc.Evaluate(plan, after(100, 1, 2)); ev.Outcome != OutcomePassed {
		t.Fatalf("restarts at the limit pass: %v", ev.Reasons)
	}
	// A counter reset is absorbed by the rate query; a negative value means the
	// reset leaked through and must not be read as "no restarts".
	if ev := svc.Evaluate(plan, after(100, 1, -3)); ev.Outcome != OutcomeInconclusive || check(t, ev, "restarts").ReasonCode != ReasonSignalInvalid {
		t.Fatalf("negative restart delta must be inconclusive: %+v", ev)
	}
}

func TestMissingStaleAndInvalidEvidenceCannotPass(t *testing.T) {
	svc, plan := newPlan(t, testRules())
	missing := snapAt(t0.Add(10*time.Minute), 100, 1, 0)
	delete(missing.Signals, "cpu_cores_p95")
	if ev := svc.Evaluate(plan, observe(missing)); ev.Outcome == OutcomePassed || check(t, ev, "cpu_p95").Status != CheckUnavailable {
		t.Fatalf("missing signal passed: %+v", ev)
	}
	for name, value := range map[string]any{"NaN": math.NaN(), "+Inf": math.Inf(1), "negative": -1.0, "string": "x"} {
		bad := snapAt(t0.Add(10*time.Minute), 100, 1, 0)
		bad.Signals["memory_working_set_bytes_p95"] = value
		ev := svc.Evaluate(plan, observe(bad))
		if ev.Outcome == OutcomePassed {
			t.Fatalf("%s evidence passed: %+v", name, ev)
		}
	}
	stale := observe(snapAt(t0.Add(10*time.Minute), 100, 1, 0))
	stale.Now = stale.Now.Add(48 * time.Hour)
	if ev := svc.Evaluate(plan, stale); ev.Outcome == OutcomePassed {
		t.Fatalf("stale evidence passed: %+v", ev)
	}
}

func TestPartialCoverageIsInconclusiveNotFailed(t *testing.T) {
	svc, plan := newPlan(t, testRules())
	partial := snapAt(t0.Add(10*time.Minute), 100, 9, 0) // cpu would fail if it were trusted
	c := partial.Coverage["cpu_cores"]
	c.ActualPoints = 2
	partial.Coverage["cpu_cores"] = c
	ev := svc.Evaluate(plan, observe(partial))
	if ev.Outcome != OutcomeInconclusive || check(t, ev, "evidence_quality").ReasonCode != ReasonQualityBlocked {
		t.Fatalf("partial evidence must not decide the outcome: %+v", ev)
	}
	if got := check(t, ev, "cpu_p95"); got.Status != CheckInconclusive || got.ReasonCode != ReasonQualityBlocked || got.Observed != nil {
		t.Fatalf("the untrusted signal must not be compared: %+v", got)
	}
	// Trustworthy evidence of a different signal still proves a failure.
	partial.Signals["memory_working_set_bytes_p95"] = 500.0
	partial = testAttach(partial)
	if ev = svc.Evaluate(plan, observe(partial)); ev.Outcome != OutcomeFailed {
		t.Fatalf("a failure on trusted evidence must not be hidden: %s", ev.Outcome)
	}
}

func TestUnitMismatchIsInconclusive(t *testing.T) {
	svc, plan := newPlan(t, testRules())
	changed := snapAt(t0.Add(10*time.Minute), 100, 1, 0)
	for i := range changed.Records {
		if changed.Records[i].Signal == "cpu_cores_p95" {
			changed.Records[i].Unit = "millicores"
		}
	}
	if ev := svc.Evaluate(plan, observe(changed)); ev.Outcome != OutcomeInconclusive || check(t, ev, "evidence_quality").ReasonCode != ReasonUnitMismatch {
		t.Fatalf("%+v", ev)
	}
}

func TestEvidenceForAnotherResourceIsRejected(t *testing.T) {
	svc, plan := newPlan(t, testRules())
	other := snapAt(t0.Add(10*time.Minute), 100, 1, 0)
	other.ResourceID = "k8s:prod:other"
	if ev := svc.Evaluate(plan, observe(other)); ev.Outcome != OutcomeInconclusive || check(t, ev, "evidence_quality").ReasonCode != ReasonIdentityMismatch {
		t.Fatalf("%+v", ev)
	}
	before := observe(snapAt(t0.Add(-time.Hour), 100, 1, 0)) // earlier than the baseline
	before.WindowStart = t0.Add(-2 * time.Hour)
	if ev := svc.Evaluate(plan, before); ev.Outcome != OutcomeInconclusive {
		t.Fatalf("evidence that predates the baseline passed: %+v", ev)
	}
}

func TestFailureOutranksMissingEvidence(t *testing.T) {
	svc, plan := newPlan(t, testRules())
	snap := snapAt(t0.Add(10*time.Minute), 200, 1, 0)
	delete(snap.Signals, "cpu_cores_p95")
	if ev := svc.Evaluate(plan, observe(snap)); ev.Outcome != OutcomeFailed {
		t.Fatalf("a demonstrated safety failure must not be hidden by a missing signal: %s", ev.Outcome)
	}
}

func TestAdvisoryChecksNeverBlock(t *testing.T) {
	rules := testRules()
	rules.CPU.Severity = SeverityAdvisory
	svc, plan := newPlan(t, rules)
	ev := svc.Evaluate(plan, after(100, 9, 0))
	c := check(t, ev, "cpu_p95")
	if ev.Outcome != OutcomeWarning || c.Status != CheckWarn || c.ReasonCode != ReasonAdvisoryOnly || !ev.RequiresReview {
		t.Fatalf("%+v", ev)
	}
	if ev.Rollback.Eligible {
		t.Fatal("an advisory warning must not make rollback eligible")
	}
	rules.WarningPolicy = WarningComplete
	svc, plan = newPlan(t, rules)
	if ev = svc.Evaluate(plan, after(100, 9, 0)); ev.Outcome != OutcomeWarning || ev.RequiresReview {
		t.Fatalf("warning policy %q must not require review: %+v", WarningComplete, ev)
	}
	// An advisory check with missing evidence is also only a warning.
	snap := snapAt(t0.Add(10*time.Minute), 100, 1, 0)
	delete(snap.Signals, "cpu_cores_p95")
	if ev = svc.Evaluate(plan, observe(snap)); ev.Outcome != OutcomeWarning {
		t.Fatalf("%+v", ev)
	}
}

func TestMandatoryFailureBlocksEvenWhenAdvisoryPasses(t *testing.T) {
	rules := testRules()
	rules.CPU.Severity = SeverityAdvisory
	svc, plan := newPlan(t, rules)
	if ev := svc.Evaluate(plan, after(500, 1, 0)); ev.Outcome != OutcomeFailed {
		t.Fatalf("%+v", ev)
	}
}

func TestAggregationPrecedence(t *testing.T) {
	rules := testRules()
	svc, plan := newPlan(t, rules)
	fail := snapAt(t0.Add(10*time.Minute), 500, 1, 0)
	missing := snapAt(t0.Add(10*time.Minute), 100, 1, 0)
	delete(missing.Signals, "cpu_cores_p95")
	invalid := snapAt(t0.Add(10*time.Minute), 100, 1, 0)
	invalid.Signals["cpu_cores_p95"] = math.NaN()
	for name, tc := range map[string]struct {
		snap Observation
		want Outcome
	}{
		"failed":       {observe(fail), OutcomeFailed},
		"unavailable":  {observe(missing), OutcomeUnavailable},
		"inconclusive": {observe(invalid), OutcomeInconclusive},
		"passed":       {after(100, 1, 0), OutcomePassed},
	} {
		if got := svc.Evaluate(plan, tc.snap).Outcome; got != tc.want {
			t.Errorf("%s: got %s want %s", name, got, tc.want)
		}
	}
}

func TestAvailabilityAndRolloutHealth(t *testing.T) {
	rules := testRules()
	rules.Availability = AvailabilityRule{Enabled: true, MinAvailableRatio: 1, RequireRolloutSettled: true, Severity: SeverityMandatory}
	svc, plan := newPlan(t, rules)
	at := t0.Add(10 * time.Minute)
	healthy := &WorkloadObservation{ObservedAt: at, Generation: 4, ObservedGeneration: 4, DesiredReplicas: 3, UpdatedReplicas: 3, ReadyReplicas: 3, AvailableReplicas: 3}
	for name, tc := range map[string]struct {
		w      *WorkloadObservation
		want   Outcome
		reason string
	}{
		"settled":       {healthy, OutcomePassed, ReasonWithinLimits},
		"not observed":  {nil, OutcomeUnavailable, ReasonWorkloadUnseen},
		"replicas down": {&WorkloadObservation{ObservedAt: at, Generation: 4, ObservedGeneration: 4, DesiredReplicas: 3, UpdatedReplicas: 3, AvailableReplicas: 2}, OutcomeFailed, ReasonReplicasShort},
		"mid rollout":   {&WorkloadObservation{ObservedAt: at, Generation: 5, ObservedGeneration: 4, DesiredReplicas: 3, UpdatedReplicas: 3, AvailableReplicas: 3}, OutcomeFailed, ReasonRolloutIncomplete},
		"old pods":      {&WorkloadObservation{ObservedAt: at, Generation: 4, ObservedGeneration: 4, DesiredReplicas: 3, UpdatedReplicas: 1, AvailableReplicas: 3}, OutcomeFailed, ReasonRolloutIncomplete},
		"scaled to 0":   {&WorkloadObservation{ObservedAt: at, Generation: 4, ObservedGeneration: 4}, OutcomePassed, ReasonWithinLimits},
		"stale":         {&WorkloadObservation{ObservedAt: t0, Generation: 4, ObservedGeneration: 4, DesiredReplicas: 3, UpdatedReplicas: 3, AvailableReplicas: 3}, OutcomeInconclusive, ReasonSignalInvalid},
	} {
		obs := after(100, 1, 0)
		obs.Workload = tc.w
		ev := svc.Evaluate(plan, obs)
		if got := check(t, ev, "availability"); ev.Outcome != tc.want || got.ReasonCode != tc.reason {
			t.Errorf("%s: outcome %s reason %s, want %s %s", name, ev.Outcome, got.ReasonCode, tc.want, tc.reason)
		}
	}
}

func TestConfiguredSignalChecks(t *testing.T) {
	rules := testRules()
	rules.Signals = []SignalRule{
		{Signal: "latency_seconds", Statistic: "p95", Mode: "ratio", Threshold: 1.3, Severity: SeverityMandatory},
		{Signal: "error_rate", Statistic: "p95", Mode: "absolute", Threshold: 0.01, Severity: SeverityAdvisory},
	}
	svc := newService()
	snap := func(at time.Time, latency, errors float64) Observation {
		s := snapAt(at, 100, 1, 0)
		s.Signals["latency_seconds_p95"], s.Signals["error_rate_p95"] = latency, errors
		return observe(testAttach(s))
	}
	baselineSnap := snapAt(t0, 100, 1, 0)
	baselineSnap.Signals["latency_seconds_p95"], baselineSnap.Signals["error_rate_p95"] = 0.2, 0.001
	baseline, rej := svc.QualifyBaseline(BaselineInput{Snapshot: testAttach(baselineSnap), ResourceID: testResource, PluginID: testPlugin, ResourceVersion: "1", CurrentResourceVersion: "1", Now: t0.Add(time.Minute)}, rules)
	if len(rej) > 0 {
		t.Fatal(rej)
	}
	plan, err := BuildPlan(PlanInput{ActionID: 1, RecommendationID: 1, ResourceID: testResource, BeforeState: map[string]any{"a": 1}, AfterState: map[string]any{"a": 2}, MetricsPluginID: testPlugin, PolicyID: "p", PolicyDecision: "approved", Rules: rules, Baseline: baseline, Now: t0.Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	ten := t0.Add(10 * time.Minute)
	if ev := svc.Evaluate(plan, snap(ten, 0.26, 0.005)); ev.Outcome != OutcomePassed {
		t.Fatalf("%v", ev.Reasons)
	}
	if ev := svc.Evaluate(plan, snap(ten, 0.27, 0.005)); ev.Outcome != OutcomeFailed || check(t, ev, "signal:latency_seconds/p95").ReasonCode != ReasonLimitExceeded {
		t.Fatalf("ratio rule: %+v", ev)
	}
	if ev := svc.Evaluate(plan, snap(ten, 0.2, 0.02)); ev.Outcome != OutcomeWarning {
		t.Fatalf("advisory absolute rule: %+v", ev)
	}
}

func TestTamperedPlanIsInconclusive(t *testing.T) {
	svc, plan := newPlan(t, testRules())
	plan.RuleSet.Memory.MaxRatio = 10
	ev := svc.Evaluate(plan, after(900, 1, 0))
	if ev.Outcome != OutcomeInconclusive || len(ev.Checks) != 0 {
		t.Fatalf("a modified plan must not produce a conclusion: %+v", ev)
	}
}

func TestRollbackEligibilityIsAContractNotAnAction(t *testing.T) {
	svc, plan := newPlan(t, testRules())
	ev := svc.Evaluate(plan, after(500, 1, 0))
	if !ev.Rollback.Eligible || ev.Rollback.Trigger != "verification_failed" {
		t.Fatalf("%+v", ev.Rollback)
	}
	rules := testRules()
	rules.Rollback.OnFailure = false
	svc, plan = newPlan(t, rules)
	if ev = svc.Evaluate(plan, after(500, 1, 0)); ev.Rollback.Eligible || ev.Outcome != OutcomeFailed {
		t.Fatalf("rollback disabled but eligible: %+v", ev.Rollback)
	}
	svc, plan = newPlan(t, testRules())
	for _, o := range []Observation{after(100, 1, 0), observe(func() (s Snapshot) {
		s = snapAt(t0.Add(10*time.Minute), 100, 1, 0)
		delete(s.Signals, "cpu_cores_p95")
		return
	}())} {
		if got := svc.Evaluate(plan, o); got.Rollback.Eligible {
			t.Fatalf("%s must never be rollback eligible", got.Outcome)
		}
	}
}
