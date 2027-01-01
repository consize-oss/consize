package store

import (
	"errors"
	"slices"
	"time"

	"github.com/consize-oss/consize/internal/verification"
)

const RollbackDecisionVersion = "1"

// Responses a rollback decision can call for.
const (
	RollbackAutomatic = "automatic"
	RollbackManual    = "manual"
)

// What led to a rollback decision.
const (
	TriggerVerificationFailed  = "verification_failed"
	TriggerVerificationTimeout = "verification_timeout"
	TriggerReadinessLost       = "readiness_lost"
	TriggerAppliedStateLost    = "applied_state_lost"
	TriggerDeadlineExceeded    = "deadline_exceeded"
)

// How a finished job ended. None of these says anything about billing.
const (
	JobOperationallyVerified = "operationally_verified"
	JobRolledBack            = "rolled_back"
	JobRestoredUnhealthy     = "restored_unhealthy"
	JobRollbackFailed        = "rollback_failed"
	JobManualAttention       = "manual_attention"
	JobCanceled              = "canceled"
)

// RollbackDecision records the first time a forward change was judged to have
// failed, and what was to be done about it. It is written once.
type RollbackDecision struct {
	Version   string    `json:"version"`
	Response  string    `json:"response"`
	Trigger   string    `json:"trigger"`
	Reason    string    `json:"reason"`
	RunID     string    `json:"run_id,omitempty"`
	DecidedAt time.Time `json:"decided_at"`
}

// JobOutcome names how a job ended, or "" while it is still running.
func JobOutcome(job Job) string {
	switch job.State {
	case "verified":
		return JobOperationallyVerified
	case "rolled_back":
		return JobRolledBack
	case "cancelled":
		return JobCanceled
	case "manual_intervention":
		switch {
		case job.RollbackResult != nil && job.RollbackResult.Status == verification.StatusFailed:
			return JobRestoredUnhealthy
		// The captured state is back and passed; only a review is outstanding.
		case job.RollbackResult != nil && job.RollbackResult.Status == verification.StatusPassed:
			return JobManualAttention
		// An operator can start a restoration that policy left manual; once
		// started, the change can no longer be described as simply in place.
		case job.Rollback != nil && job.Rollback.Response == RollbackAutomatic, slices.ContainsFunc(job.History, restoring):
			return JobRollbackFailed
		}
		return JobManualAttention
	}
	return ""
}

func restoring(a JobAttempt) bool {
	return a.Phase == "rolling_back" || a.Phase == "rollback_verifying"
}

// validateRollbackRecord keeps the decision and the evidence that triggered it
// from being rewritten by retries, restarts or the restoration check.
func validateRollbackRecord(existing, candidate Job) error {
	if existing.Rollback == nil {
		return nil
	}
	if candidate.Rollback == nil || !sameJSON(existing.Rollback, candidate.Rollback) {
		return errors.New("a rollback decision cannot change")
	}
	if !sameJSON(existing.Result, candidate.Result) {
		return errors.New("the verification result behind a rollback decision cannot change")
	}
	return nil
}
