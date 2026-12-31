package verification

import "time"

// ModelVersion identifies the persisted verification contract. Changing the
// meaning of a field or a rule requires a new version so earlier plans stay
// reproducible.
const ModelVersion = "consize.verification/v1"

// Outcome is the operational conclusion of a verification run. It describes
// operational health checks over a tested window and nothing else.
type Outcome string

const (
	OutcomePending      Outcome = "pending"
	OutcomeCollecting   Outcome = "collecting"
	OutcomePassed       Outcome = "passed"
	OutcomeWarning      Outcome = "warning"
	OutcomeFailed       Outcome = "failed"
	OutcomeInconclusive Outcome = "inconclusive"
	OutcomeUnavailable  Outcome = "unavailable"
	OutcomeCanceled     Outcome = "canceled"
	OutcomeExpired      Outcome = "expired"
	OutcomeRolledBack   Outcome = "rolled_back"
)

// Terminal reports whether no further evaluation can change the outcome.
func (o Outcome) Terminal() bool {
	switch o {
	case OutcomePassed, OutcomeWarning, OutcomeFailed, OutcomeCanceled, OutcomeExpired, OutcomeRolledBack:
		return true
	}
	return false
}

// Valid reports whether the outcome is part of the contract.
func (o Outcome) Valid() bool {
	switch o {
	case OutcomePending, OutcomeCollecting, OutcomePassed, OutcomeWarning, OutcomeFailed, OutcomeInconclusive, OutcomeUnavailable, OutcomeCanceled, OutcomeExpired, OutcomeRolledBack:
		return true
	}
	return false
}

// PlanState is the lifecycle of the immutable plan, independent of run state.
type PlanState string

const (
	PlanReady     PlanState = "ready"
	PlanActive    PlanState = "active"
	PlanCompleted PlanState = "completed"
	PlanCanceled  PlanState = "canceled"
	PlanExpired   PlanState = "expired"
)

var planTransitions = map[PlanState][]PlanState{
	PlanReady:  {PlanActive, PlanCanceled, PlanExpired},
	PlanActive: {PlanCompleted, PlanCanceled, PlanExpired},
}

// CanTransition reports whether the plan may move to next.
func (s PlanState) CanTransition(next PlanState) bool { return allowed(planTransitions[s], next) }

// RunState is the lifecycle of one verification attempt.
type RunState string

const (
	RunPending    RunState = "pending"
	RunCollecting RunState = "collecting"
	RunConcluded  RunState = "concluded"
	RunCanceled   RunState = "canceled"
	RunExpired    RunState = "expired"
)

var runTransitions = map[RunState][]RunState{
	RunPending:    {RunCollecting, RunCanceled, RunExpired},
	RunCollecting: {RunConcluded, RunCanceled, RunExpired},
}

// CanTransition reports whether the run may move to next.
func (s RunState) CanTransition(next RunState) bool { return allowed(runTransitions[s], next) }

// Terminal reports whether the run can no longer change.
func (s RunState) Terminal() bool { return s == RunConcluded || s == RunCanceled || s == RunExpired }

func allowed[T comparable](set []T, next T) bool {
	for _, candidate := range set {
		if candidate == next {
			return true
		}
	}
	return false
}

// Severity decides whether a check can block verification.
type Severity string

const (
	SeverityMandatory Severity = "mandatory"
	SeverityAdvisory  Severity = "advisory"
)

// CheckKind names a built-in rule.
type CheckKind string

const (
	CheckMemoryP95       CheckKind = "memory_p95"
	CheckCPUP95          CheckKind = "cpu_p95"
	CheckRestarts        CheckKind = "restarts"
	CheckAvailability    CheckKind = "availability"
	CheckEvidenceQuality CheckKind = "evidence_quality"
	CheckSignal          CheckKind = "signal"
)

// CheckStatus is the result of one check. A missing or unusable measurement is
// never a pass and never zero.
type CheckStatus string

const (
	CheckPass         CheckStatus = "pass"
	CheckFail         CheckStatus = "fail"
	CheckWarn         CheckStatus = "warn"
	CheckInconclusive CheckStatus = "inconclusive"
	CheckUnavailable  CheckStatus = "unavailable"
)

// Reason codes are stable identifiers; explanations are for people.
const (
	ReasonWithinLimits      = "within_limits"
	ReasonRatioExceeded     = "ratio_exceeded"
	ReasonIncreaseExceeded  = "absolute_increase_exceeded"
	ReasonLimitExceeded     = "limit_exceeded"
	ReasonRestartsExceeded  = "restarts_exceeded"
	ReasonSignalMissing     = "signal_missing"
	ReasonSignalInvalid     = "signal_invalid"
	ReasonUnitMismatch      = "unit_mismatch"
	ReasonQualityBlocked    = "evidence_quality_blocked"
	ReasonIdentityMismatch  = "identity_mismatch"
	ReasonBaselineRejected  = "baseline_rejected"
	ReasonWorkloadUnseen    = "workload_not_observed"
	ReasonReplicasShort     = "replicas_unavailable"
	ReasonRolloutIncomplete = "rollout_incomplete"
	ReasonAdvisoryOnly      = "advisory_check_not_passing"
	ReasonQueryChanged      = "query_changed"
)

// Limit records one threshold applied by a check and whether it was exceeded.
type Limit struct {
	Type     string  `json:"type"`
	Value    float64 `json:"value"`
	Exceeded bool    `json:"exceeded"`
}

// CheckResult preserves everything needed to reproduce a decision.
type CheckResult struct {
	ID          string      `json:"id"`
	Kind        CheckKind   `json:"kind"`
	Severity    Severity    `json:"severity"`
	Status      CheckStatus `json:"status"`
	Signal      string      `json:"signal,omitempty"`
	Statistic   string      `json:"statistic,omitempty"`
	Unit        string      `json:"unit,omitempty"`
	Baseline    *float64    `json:"baseline,omitempty"`
	Observed    *float64    `json:"observed,omitempty"`
	Limits      []Limit     `json:"limits,omitempty"`
	Quality     string      `json:"quality,omitempty"`
	ReasonCode  string      `json:"reason_code"`
	Explanation string      `json:"explanation"`
}

// RollbackAssessment is a result contract. Verification never mutates a
// provider; the execution layer decides what to do with this assessment.
type RollbackAssessment struct {
	Eligible bool   `json:"eligible"`
	Trigger  string `json:"trigger,omitempty"`
	Reason   string `json:"reason"`
}

// Evaluation is the deterministic result of applying a plan to evidence.
type Evaluation struct {
	ModelVersion   string             `json:"model_version"`
	PlanDigest     string             `json:"plan_digest"`
	RuleSetVersion string             `json:"rule_set_version"`
	Outcome        Outcome            `json:"outcome"`
	Checks         []CheckResult      `json:"checks"`
	Reasons        []string           `json:"reasons"`
	RequiresReview bool               `json:"requires_review,omitempty"`
	Rollback       RollbackAssessment `json:"rollback"`
	WindowStart    time.Time          `json:"window_start"`
	WindowEnd      time.Time          `json:"window_end"`
	EvaluatedAt    time.Time          `json:"evaluated_at"`
	Statement      string             `json:"statement"`
}
