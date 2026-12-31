package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/consize-oss/consize/internal/verification"
)

// validateJobVerification checks the verification plan and run carried by a job.
// existing is nil for a new job.
//
// The plan is sealed when the job is created and can never change or appear
// later: a job without one stays on the single-evaluation path for its whole
// life. A run is bound to the plan, never moves its deadline, and once it has
// ended it cannot change. A later run (for example the one that verifies a
// rollback) must be the next attempt and may only start after the previous run
// ended.
func validateJobVerification(existing *Job, candidate Job) error {
	plan, run := candidate.VerificationPlan, candidate.VerificationRun
	if plan == nil {
		if run != nil {
			return errors.New("a verification run requires a verification plan")
		}
		if existing != nil && existing.VerificationPlan != nil {
			return errors.New("the sealed verification plan cannot be removed")
		}
		return nil
	}
	if err := plan.Verify(); err != nil {
		return fmt.Errorf("verification plan: %w", err)
	}
	if plan.ActionID != candidate.ActionID || plan.RecommendationID != candidate.RecommendationID || plan.ResourceID != candidate.Resource.ID {
		return errors.New("verification plan belongs to a different action or resource")
	}
	if existing == nil {
		if run != nil {
			return errors.New("a new job cannot start with a verification run")
		}
		return nil
	}
	if existing.VerificationPlan == nil {
		return errors.New("a verification plan cannot be added to an existing job")
	}
	if existing.VerificationPlan.Digest != plan.Digest {
		return errors.New("the sealed verification plan cannot be replaced")
	}
	if run == nil {
		if existing.VerificationRun != nil {
			return errors.New("a verification run cannot be removed")
		}
		return nil
	}
	if run.PlanDigest != plan.Digest {
		return errors.New("verification run is bound to a different plan")
	}
	prev := existing.VerificationRun
	if prev == nil {
		if run.Attempt != 1 {
			return errors.New("the first verification run must be attempt 1")
		}
		return nil
	}
	if run.Attempt == prev.Attempt {
		if prev.State.Terminal() {
			if sameJSON(prev, run) {
				return nil
			}
			// The only change an ended run accepts is the record that the
			// rollback it requested completed.
			recorded := *run
			recorded.Outcome, recorded.ConcludedAt = prev.Outcome, prev.ConcludedAt
			if prev.Rollback.Eligible && prev.Outcome != verification.OutcomeRolledBack && run.Outcome == verification.OutcomeRolledBack && sameJSON(prev, &recorded) {
				return nil
			}
			return errors.New("an ended verification run cannot change")
		}
		switch {
		case run.ID != prev.ID, !run.StartedAt.Equal(prev.StartedAt), !run.WarmUpEnds.Equal(prev.WarmUpEnds), !run.MinWindowEnds.Equal(prev.MinWindowEnds), run.QueryStep != prev.QueryStep:
			return errors.New("a verification run's schedule cannot change")
		case !run.Deadline.Equal(prev.Deadline):
			return errors.New("a verification run's deadline cannot be extended")
		}
		return nil
	}
	if run.Attempt != prev.Attempt+1 || !prev.State.Terminal() {
		return errors.New("a new verification run may only follow an ended run as the next attempt")
	}
	return nil
}

func sameJSON(a, b any) bool {
	left, err1 := json.Marshal(a)
	right, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && bytes.Equal(left, right)
}
