package verification

import "testing"

func TestOutcomeClassification(t *testing.T) {
	for _, o := range []Outcome{OutcomePassed, OutcomeWarning, OutcomeFailed, OutcomeInconclusive, OutcomeUnavailable, OutcomeCanceled, OutcomeExpired, OutcomeRolledBack} {
		if !o.Valid() {
			t.Errorf("%s invalid", o)
		}
	}
	for _, o := range []Outcome{OutcomePending, OutcomeCollecting} {
		if o.Terminal() {
			t.Errorf("%s must not be terminal", o)
		}
	}
	if Outcome("saved").Valid() || Outcome("").Valid() {
		t.Fatal("unknown outcomes must be invalid")
	}
}

func TestRunStateTransitions(t *testing.T) {
	ok := map[[2]RunState]bool{
		{RunPending, RunCollecting}: true, {RunPending, RunCanceled}: true, {RunPending, RunExpired}: true, {RunCollecting, RunConcluded}: true,
		{RunCollecting, RunExpired}: true, {RunCollecting, RunCanceled}: true,
	}
	all := []RunState{RunPending, RunCollecting, RunConcluded, RunExpired, RunCanceled}
	for _, from := range all {
		for _, to := range all {
			if got := from.CanTransition(to); got != ok[[2]RunState{from, to}] {
				t.Errorf("%s -> %s = %v", from, to, got)
			}
		}
	}
	for _, s := range []RunState{RunConcluded, RunExpired, RunCanceled} {
		if !s.Terminal() {
			t.Errorf("%s should be terminal", s)
		}
	}
}

func TestPlanStateTransitions(t *testing.T) {
	if !PlanReady.CanTransition(PlanActive) || !PlanActive.CanTransition(PlanCompleted) || PlanCompleted.CanTransition(PlanActive) || PlanActive.CanTransition(PlanReady) {
		t.Fatal("unexpected plan transitions")
	}
}
