package safety

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/internal/verification"
	"github.com/consize-oss/consize/pkg/plugin"
)

// firstObservation is when a run first has a full query step of evidence.
func firstObservation(run verification.Run) time.Time {
	return run.WarmUpEnds.Add(run.QueryStep)
}

// guardInterval is how often a verifying job is claimed to re-inspect the
// resource and its readiness. Drift or lost readiness must not wait for the
// next observation, so the cadence is the same as before runs existed; an
// interval that already holds an observation is skipped without collecting.
const guardInterval = 5 * time.Second

// Fixed, provider-free messages for each way a collection can fail.
func collectionMessage(status string) string {
	switch status {
	case verification.CollectionPluginUnavailable:
		return "Metrics plugin unavailable; observation recorded as unavailable"
	case verification.CollectionQueryFailed:
		return "Metrics query failed; observation recorded as unavailable"
	case verification.CollectionMissingSeries:
		return "Metrics source returned no series for a required signal; observation recorded as unavailable"
	case verification.CollectionPartial:
		return "Metrics evidence is incomplete for the isolated window; observation recorded as inconclusive"
	case verification.CollectionStale:
		return "Metrics evidence is stale; observation recorded as inconclusive"
	}
	return ""
}

// observe takes at most one observation of a verification run per claim. It
// collects, records the attempt together with the run and the next due time in
// one write, and finishes the job only when the run has ended. A crash between
// recording a conclusion and moving the job on is repaired by the next claim,
// which finds the ended run and completes the transition.
func (c *Controller) observe(ctx context.Context, job store.Job) error {
	plan := *job.VerificationPlan
	if err := plan.Verify(); err != nil || plan.ResourceID != job.Resource.ID || plan.ActionID != job.ActionID {
		return c.save(ctx, job, "manual_intervention", "Verification plan failed its integrity check; the result cannot be trusted")
	}
	run := *job.VerificationRun
	if run.State.Terminal() {
		return c.finishRun(ctx, job, run)
	}
	now := c.now()
	if now.After(run.Deadline) {
		return c.finishRun(ctx, job, run.Tick(plan, now))
	}
	if now.Before(firstObservation(run)) {
		return nil
	}
	if n := len(run.Observations); n > 0 {
		last, _ := run.Slot(run.Observations[n-1].At)
		if current, _ := run.Slot(now); current <= last {
			return nil // this interval already holds an observation
		}
	}

	windowStart := run.EvidenceWindowStart()
	after, status, err := c.collect(ctx, job, windowStart)
	if err != nil {
		return err
	}
	evalNow := c.now()
	if status == verification.CollectionValid {
		status, _ = verification.ClassifyCollection(plan, after, windowStart, evalNow)
	}
	var ev verification.Evaluation
	var result *verification.Result
	if status == verification.CollectionValid {
		r, e := verification.New(job.Verification).EvaluatePlan(plan, job.Baseline, after, windowStart, evalNow)
		ev, result = e, &r
	} else {
		ev = verification.CollectionEvaluation(plan, status, windowStart, evalNow)
	}
	next, err := run.Observe(plan, ev, evalNow)
	if err != nil {
		return c.save(ctx, job, "manual_intervention", "Verification run rejected an observation: "+err.Error())
	}
	if next.State == verification.RunExpired {
		return c.finishRun(ctx, job, next) // the deadline passed while collecting
	}
	slot, _ := next.Slot(evalNow)
	seen := next.Observations[len(next.Observations)-1]
	attempt := store.VerificationAttempt{
		JobID: job.ID, ActionID: job.ActionID, RunID: next.ID, RunAttempt: next.Attempt, Slot: slot,
		PlanDigest: plan.Digest, WorkerEpoch: job.Lease.Epoch, CollectedAt: evalNow,
		Collection: status, Outcome: ev.Outcome, Counted: seen.Counted, Note: seen.Note,
		QueryVersions: verification.QueryVersions(after),
	}
	if status == verification.CollectionValid {
		attempt.Evaluation = &ev
	}
	if status != verification.CollectionPluginUnavailable && status != verification.CollectionQueryFailed {
		attempt.Evidence = &after
	}
	job.VerificationRun = &next
	job.NextRun = c.now().Add(guardInterval)
	if result != nil {
		job.Result = result
		job.Attempts, job.FailureCode, job.LastError = 0, "", ""
	} else {
		job.FailureCode, job.LastError = status, collectionMessage(status)
	}
	saved, err := c.st.RecordVerificationAttempt(ctx, job, attempt)
	switch {
	case errors.Is(err, store.ErrAttemptExists):
		return nil // another worker already recorded this interval
	case errors.Is(err, store.ErrAttemptLimit):
		return c.save(ctx, job, "manual_intervention", "Verification attempt limit reached; the history is complete and needs operator review")
	case err != nil:
		return err
	}
	slog.Info("verification observation", "worker_id", c.workerID, "job_id", job.ID, "action_id", job.ActionID, "run_id", next.ID, "slot", slot, "collection", status, "outcome", ev.Outcome, "counted", seen.Counted, "pass_streak", next.PassStreak, "fail_streak", next.FailStreak)
	if next.State.Terminal() {
		return c.finishRun(ctx, saved, next)
	}
	return nil
}

// collect reads the post-action evidence. Only a cancelled step is returned as
// an error, because nothing was observed; every other failure is an unavailable
// observation and is recorded, never treated as a pass or retried silently.
func (c *Controller) collect(ctx context.Context, job store.Job, windowStart time.Time) (plugin.MetricsSnapshot, string, error) {
	metrics, err := c.plugins.MetricsPlugin(job.Verification.MetricsPluginID, job.Resource.Type)
	if err != nil {
		return plugin.MetricsSnapshot{}, verification.CollectionPluginUnavailable, nil
	}
	windowed, ok := metrics.(plugin.WindowedMetricsPlugin)
	if !ok {
		return plugin.MetricsSnapshot{}, verification.CollectionPluginUnavailable, nil
	}
	after, err := windowed.ReadMetricsBetween(ctx, job.Resource, windowStart, c.now())
	if err != nil {
		if ctx.Err() != nil {
			return plugin.MetricsSnapshot{}, "", ctx.Err()
		}
		return plugin.MetricsSnapshot{}, verification.CollectionQueryFailed, nil
	}
	return after, verification.CollectionValid, nil
}

// finishRun moves the job on once its run has ended.
func (c *Controller) finishRun(ctx context.Context, job store.Job, run verification.Run) error {
	job.VerificationRun = &run
	switch run.Outcome {
	case verification.OutcomePassed, verification.OutcomeWarning:
		if run.Conclusion != nil && run.Conclusion.RequiresReview {
			return c.save(ctx, job, "manual_intervention", fmt.Sprintf("Mandatory checks passed but advisory checks did not, and the warning policy requires review: %v", run.Conclusion.Reasons))
		}
		return c.save(ctx, job, "verified", fmt.Sprintf("Resource state, readiness and isolated metrics checks passed on %d consecutive observations", run.PassStreak))
	case verification.OutcomeFailed:
		reasons := []string{}
		if run.Conclusion != nil {
			reasons = run.Conclusion.Reasons
		}
		return c.fail(ctx, job, store.TriggerVerificationFailed, fmt.Sprintf("Health checks failed: %v", reasons), run.Rollback.Eligible)
	case verification.OutcomeExpired:
		return c.fail(ctx, job, store.TriggerVerificationTimeout, "Verification deadline passed before a conclusion could be reached", run.Rollback.Eligible)
	}
	return c.save(ctx, job, "manual_intervention", "Verification run ended without a usable conclusion: "+string(run.Outcome))
}
