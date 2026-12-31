package verification

import (
	"errors"
	"fmt"
	"time"
)

const maxRecordedObservations = 64

// RunObservation is the bounded history of what a run saw. Every attempt is
// kept so a conclusion can be traced back to the evaluations behind it.
type RunObservation struct {
	At      time.Time `json:"at"`
	Outcome Outcome   `json:"outcome"`
	Counted bool      `json:"counted"`
	Note    string    `json:"note,omitempty"`
}

// Run is one verification attempt against a sealed plan. It owns the timing
// rules: warm-up, minimum window, consecutive results and the deadline. All
// methods take the current time so behavior is testable and deterministic.
type Run struct {
	ModelVersion  string             `json:"model_version"`
	ID            string             `json:"id"`
	PlanDigest    string             `json:"plan_digest"`
	Attempt       int                `json:"attempt"`
	State         RunState           `json:"state"`
	Outcome       Outcome            `json:"outcome"`
	StartedAt     time.Time          `json:"started_at"`
	QueryStep     time.Duration      `json:"query_step"`
	WarmUpEnds    time.Time          `json:"warm_up_ends"`
	MinWindowEnds time.Time          `json:"min_window_ends"`
	Deadline      time.Time          `json:"deadline"`
	PassStreak    int                `json:"pass_streak"`
	FailStreak    int                `json:"fail_streak"`
	LastCounted   time.Time          `json:"last_counted,omitempty"`
	Observations  []RunObservation   `json:"observations,omitempty"`
	LastFailure   *Evaluation        `json:"last_failure,omitempty"`
	Conclusion    *Evaluation        `json:"conclusion,omitempty"`
	Rollback      RollbackAssessment `json:"rollback"`
	Reason        string             `json:"reason,omitempty"`
	ConcludedAt   time.Time          `json:"concluded_at,omitempty"`
}

// NewRun starts attempt number attempt of a plan. start is when the applied
// change began to serve traffic (for example, once the rollout settled).
func NewRun(plan Plan, attempt int, start time.Time) (Run, error) {
	if err := plan.Verify(); err != nil {
		return Run{}, err
	}
	if attempt < 1 {
		return Run{}, errors.New("run attempt must be at least 1")
	}
	if start.IsZero() {
		return Run{}, errors.New("run start time is required")
	}
	sc := plan.RuleSet.Schedule
	start = start.UTC()
	return Run{
		ModelVersion:  ModelVersion,
		ID:            fmt.Sprintf("%.16s-%d", plan.Digest, attempt),
		PlanDigest:    plan.Digest,
		Attempt:       attempt,
		State:         RunPending,
		Outcome:       OutcomePending,
		StartedAt:     start,
		QueryStep:     sc.QueryStep,
		WarmUpEnds:    start.Add(sc.WarmUp),
		MinWindowEnds: start.Add(sc.WarmUp + sc.MinWindow),
		Deadline:      start.Add(sc.MaxDeadline),
	}, nil
}

// EvidenceWindowStart is where evidence for this run must begin. Samples taken
// during warm-up are excluded because a restarting workload is not
// representative.
func (r Run) EvidenceWindowStart() time.Time { return r.WarmUpEnds }

// Observe records one evaluation and returns the updated run. The run
// concludes when the failure streak or the pass streak (after the minimum
// window) is reached, or expires when the deadline passes first.
//
// All timing uses the evaluation's own time, not the caller's clock: an
// evaluation is accepted only if it is current (within one query step of now),
// is counted only if its evidence began after warm-up, and a result that is not
// at least one query step newer than the last counted one is not counted, so a
// replayed evaluation cannot add to a streak.
func (r Run) Observe(plan Plan, ev Evaluation, now time.Time) (Run, error) {
	if r.State.Terminal() {
		return Run{}, fmt.Errorf("run %s already ended as %s", r.ID, r.Outcome)
	}
	if plan.Digest != r.PlanDigest || ev.PlanDigest != r.PlanDigest {
		return Run{}, errors.New("evaluation does not belong to this run's plan")
	}
	if now.After(r.Deadline) {
		return r.expire(plan, now), nil
	}
	sc := plan.RuleSet.Schedule
	at := ev.EvaluatedAt
	if at.IsZero() {
		return Run{}, errors.New("evaluation has no evaluation time")
	}
	if d := now.Sub(at); d < -sc.QueryStep || d > sc.QueryStep {
		return Run{}, fmt.Errorf("evaluation was made at %s, which is not current at %s", at.Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	}
	if r.State == RunPending {
		r.State = RunCollecting
	}
	r.Outcome = OutcomeCollecting
	note := ""
	counted := true
	switch {
	case at.Before(r.WarmUpEnds) || ev.WindowStart.Before(r.WarmUpEnds):
		counted, note = false, "evidence is not from after warm-up: result not counted"
	case !r.LastCounted.IsZero() && at.Sub(r.LastCounted) < sc.QueryStep:
		counted, note = false, "less than one query step after the previous counted result: not counted"
	}
	if counted {
		r.LastCounted = at.UTC()
		switch ev.Outcome {
		case OutcomePassed, OutcomeWarning:
			r.PassStreak++
			r.FailStreak = 0
		case OutcomeFailed:
			r.FailStreak++
			r.PassStreak = 0
			failure := ev
			r.LastFailure = &failure
		default:
			// A gap in evidence is not a recovery: it breaks the pass streak
			// but keeps the failure streak, so alternating failures and gaps
			// still conclude as failed.
			r.PassStreak = 0
		}
	}
	r.record(RunObservation{At: at.UTC(), Outcome: ev.Outcome, Counted: counted, Note: note})
	switch {
	case counted && r.FailStreak >= sc.ConsecutiveFail && r.LastFailure != nil:
		return r.conclude(*r.LastFailure, now, "mandatory safety checks failed on consecutive evaluations"), nil
	case counted && r.PassStreak >= sc.ConsecutivePass && !at.Before(r.MinWindowEnds):
		return r.conclude(ev, now, "required consecutive passing evaluations reached after the minimum window"), nil
	}
	return r, nil
}

// Tick expires the run if its deadline has passed. Call it when no evidence
// could be evaluated so a stalled run still ends.
func (r Run) Tick(plan Plan, now time.Time) Run {
	if r.State.Terminal() || !now.After(r.Deadline) {
		return r
	}
	return r.expire(plan, now)
}

// Cancel ends a run that is no longer needed, for example because the action
// was rolled back or superseded.
func (r Run) Cancel(now time.Time, reason string) (Run, error) {
	if !r.State.CanTransition(RunCanceled) {
		return Run{}, fmt.Errorf("run %s cannot be canceled from %s", r.ID, r.State)
	}
	r.State, r.Outcome, r.Reason, r.ConcludedAt = RunCanceled, OutcomeCanceled, reason, now.UTC()
	r.Rollback = RollbackAssessment{Reason: "the run was canceled; no conclusion about the workload was reached"}
	return r, nil
}

// MarkRolledBack records that a rollback triggered by this run completed.
func (r Run) MarkRolledBack(now time.Time) (Run, error) {
	if !r.State.Terminal() || !r.Rollback.Eligible || r.Outcome == OutcomeRolledBack {
		return Run{}, fmt.Errorf("run %s is not awaiting a rollback", r.ID)
	}
	r.Outcome, r.ConcludedAt = OutcomeRolledBack, now.UTC()
	return r, nil
}

func (r Run) conclude(ev Evaluation, now time.Time, reason string) Run {
	r.State, r.Outcome, r.Reason, r.ConcludedAt = RunConcluded, ev.Outcome, reason, now.UTC()
	conclusion := ev
	r.Conclusion = &conclusion
	r.Rollback = ev.Rollback
	return r
}

func (r Run) expire(plan Plan, now time.Time) Run {
	r.State, r.Outcome, r.ConcludedAt = RunExpired, OutcomeExpired, now.UTC()
	r.Reason = "the deadline passed before a conclusion could be reached"
	r.Rollback = RollbackAssessment{Reason: "the run expired; rollback on timeout is not enabled"}
	if plan.RuleSet.Rollback.OnTimeout {
		r.Rollback = RollbackAssessment{Eligible: true, Trigger: "verification_timeout", Reason: "the deadline passed without a conclusion and rollback on timeout is enabled"}
	}
	return r
}

func (r *Run) record(o RunObservation) {
	r.Observations = append(r.Observations, o)
	if n := len(r.Observations); n > maxRecordedObservations {
		r.Observations = append([]RunObservation(nil), r.Observations[n-maxRecordedObservations:]...)
	}
}
