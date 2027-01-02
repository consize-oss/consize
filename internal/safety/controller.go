package safety

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/preflight"
	"github.com/consize-oss/consize/internal/recommender"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/internal/verification"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

type Controller struct {
	workerID                                                    string
	pollInterval, leaseDuration, heartbeatInterval, stepTimeout time.Duration
	maxAttempts, maxJobsPerTick, offset                         int

	recommendationCfg bootstrap.RecommenderConfig
	mu                sync.Mutex
	st                store.JobStore
	plugins           *plugin.Manager
	policies          *policy.Engine
	cfg               bootstrap.VerificationConfig
	now               func() time.Time
	preflightTTL      time.Duration
}

// ErrCancelled reports a submission for a recommendation whose job was already
// cancelled. A new recommendation is needed.
var ErrCancelled = errors.New("this recommendation's job was cancelled; create a new recommendation")

// ErrReviewRequired reports a submission for a proposal nobody has accepted.
var ErrReviewRequired = errors.New("accept the recommendation before executing it")

// Reconciliation is an operator-triggered, read-only observation of an
// unresolved action. Provider state and workload readiness are reported
// separately: observing the captured original state does not itself prove
// that the restored workload is healthy or complete recovery.
type Reconciliation struct {
	Job               store.Job `json:"job"`
	ObservedState     string    `json:"observed_state"`
	RestorationHealth string    `json:"restoration_health"`
	HealthMessage     string    `json:"health_message,omitempty"`
}

func New(st store.JobStore, plugins *plugin.Manager, policies *policy.Engine, cfg bootstrap.VerificationConfig, recommendationConfig ...bootstrap.RecommenderConfig) *Controller {
	var rc bootstrap.RecommenderConfig
	if len(recommendationConfig) > 0 {
		rc = recommendationConfig[0]
	}
	return &Controller{workerID: randomWorkerID(), pollInterval: 5 * time.Second, leaseDuration: time.Minute, heartbeatInterval: 5 * time.Second, stepTimeout: 20 * time.Second, maxAttempts: 8, maxJobsPerTick: 32, st: st, plugins: plugins, policies: policies, cfg: cfg, now: time.Now, recommendationCfg: rc}
}

// Submission blockers that can be known without collecting evidence.
const (
	BlockerVerification = "verification_unsupported"
	BlockerMetrics      = "metrics_unavailable"
	BlockerResourceBusy = "resource_busy"
	BlockerPlugin       = "plugin_blocked"
)

// SubmitBlockers lists why Submit would refuse any change to this resource. It
// lets a client be told before trying; Submit still enforces each itself.
func (c *Controller) SubmitBlockers(ctx context.Context, res resource.Resource, actionPluginID string) ([]string, error) {
	var out []string
	_, _, _, durationErr := durations(c.cfg)
	if _, err := verification.RuleSetFromConfig(c.cfg); err != nil || durationErr != nil {
		out = append(out, BlockerVerification)
	}
	for _, id := range []string{actionPluginID, c.cfg.MetricsPluginID} {
		if c.plugins.NewChangesBlocked(id) != nil {
			out = append(out, BlockerPlugin)
			break
		}
	}
	metrics, err := c.plugins.MetricsPlugin(c.cfg.MetricsPluginID, res.Type)
	if _, windowed := metrics.(plugin.WindowedMetricsPlugin); err != nil || !windowed {
		out = append(out, BlockerMetrics)
	}
	jobs, err := c.st.ListJobs(ctx)
	if err != nil {
		return nil, err
	}
	for _, job := range jobs {
		if job.Resource.ID == res.ID && (!store.Terminal(job.State) || job.State == "manual_intervention") {
			out = append(out, BlockerResourceBusy)
			break
		}
	}
	return out, nil
}

// ConfigurePreflight sets how long a passed preflight report stays valid.
func (c *Controller) ConfigurePreflight(cfg bootstrap.PreflightConfig) error {
	ttl, err := cfg.Duration()
	if err != nil {
		return err
	}
	c.preflightTTL = ttl
	return nil
}

// runPreflight runs the plugin's live checks and records the bound report.
func (c *Controller) runPreflight(ctx context.Context, action plugin.PreflightActionPlugin, plan plugin.ActionPlan, stage string, recommendationID int64, actor string, decision policy.Decision) (preflight.Report, preflight.Binding, error) {
	binding := preflight.Binding{RecommendationID: recommendationID, ResourceID: plan.ResourceID, Mode: policy.ModeApproved, Actor: actor, Stage: stage, PluginID: action.ID(), PluginVersion: action.Manifest().Version, PluginArtifactDigest: plan.PluginArtifactDigest, PlanDigest: digestPlan(plan), Policy: decision}
	report, err := preflight.NewRecorder(c.st).Run(ctx, binding, c.preflightTTL, c.now, func(ctx context.Context) ([]plugin.PreflightCheck, error) {
		return action.Preflight(ctx, plan)
	})
	return report, binding, err
}

// validateSubmission applies the full rule-set validation and refuses settings
// the worker does not yet apply. It runs when work is submitted, never for jobs
// already in flight: those keep the validation they started under.
func validateSubmission(cfg bootstrap.VerificationConfig) error {
	if err := verification.ValidateConfig(cfg); err != nil {
		return err
	}
	if cfg.WarmUp != "" || cfg.QueryStep != "" || cfg.ConsecutivePass > 1 || cfg.ConsecutiveFail > 1 {
		return errors.New("verification warm_up, query_step, consecutive_pass and consecutive_fail are not applied by the execution worker yet (CON-35); remove them to submit")
	}
	return nil
}

func durations(cfg bootstrap.VerificationConfig) (time.Duration, time.Duration, time.Duration, error) {
	if err := verification.ValidateChecks(cfg); err != nil {
		return 0, 0, 0, err
	}
	wait, err := time.ParseDuration(cfg.Wait)
	if err != nil || wait < 5*time.Minute {
		return 0, 0, 0, errors.New("verification wait must be at least 5m")
	}
	isolation := 30 * time.Minute
	if cfg.Isolation != "" {
		isolation, err = time.ParseDuration(cfg.Isolation)
		if err != nil || isolation < 30*time.Minute {
			return 0, 0, 0, errors.New("verification isolation must be at least 30m for rate and restart lookbacks")
		}
	}
	timeout := 10 * time.Minute
	if cfg.Timeout != "" {
		timeout, err = time.ParseDuration(cfg.Timeout)
		if err != nil || timeout < time.Minute {
			return 0, 0, 0, errors.New("verification timeout must be at least 1m")
		}
	}
	if cfg.MaxMemoryP95IncreaseRatio < 1 || cfg.MaxCPUP95IncreaseRatio < 1 || cfg.MaxRestartIncrease < 0 || math.IsNaN(cfg.MaxMemoryP95IncreaseRatio) || math.IsNaN(cfg.MaxCPUP95IncreaseRatio) || math.IsInf(cfg.MaxMemoryP95IncreaseRatio, 0) || math.IsInf(cfg.MaxCPUP95IncreaseRatio, 0) {
		return 0, 0, 0, errors.New("invalid verification thresholds")
	}
	return wait, isolation, timeout, nil
}

func (c *Controller) Submit(ctx context.Context, id int64, actor string, idempotencyKey ...string) (store.Job, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.st.Durable() {
		return store.Job{}, errors.New("execution requires a durable state store")
	}
	if err := c.st.Health(ctx); err != nil {
		return store.Job{}, err
	}
	jobs, err := c.st.ListJobs(ctx)
	if err != nil {
		return store.Job{}, err
	}
	for _, job := range jobs {
		if job.ID == id {
			if job.State == "cancelled" {
				return job, fmt.Errorf("%w: %s", ErrCancelled, job.LastError)
			}
			return job, nil
		}
	}
	if actor == "" {
		return store.Job{}, errors.New("an explicit actor is required")
	}
	if !c.cfg.Enabled {
		return store.Job{}, errors.New("metrics verification must be enabled")
	}
	if _, _, _, err := durations(c.cfg); err != nil {
		return store.Job{}, err
	}
	rec, err := c.st.GetRecommendation(ctx, id)
	if err != nil {
		return store.Job{}, err
	}
	if rec.Confidence != "medium" && rec.Confidence != "high" {
		return store.Job{}, errors.New("insufficient recommendation confidence for execution")
	}
	if !rec.Accepted() {
		return store.Job{}, ErrReviewRequired
	}
	res, err := c.st.GetResource(ctx, rec.ResourceID)
	if err != nil {
		return store.Job{}, err
	}
	if err = store.ValidateRecommendationResource(rec, res); err != nil {
		return store.Job{}, err
	}
	action, err := c.plugins.ActionPlugin(rec.PluginID, res.Type, rec.ActionType)
	if err != nil {
		return store.Job{}, err
	}
	// Checked here because plugin errors are sanitized and would hide the reason.
	for _, id := range []string{rec.PluginID, c.cfg.MetricsPluginID} {
		if err := c.plugins.NewChangesBlocked(id); err != nil {
			return store.Job{}, fmt.Errorf("%s: %w", id, err)
		}
	}
	recoverable, ok := action.(plugin.RecoverableActionPlugin)
	if !ok {
		return store.Job{}, errors.New("action plugin must implement inspection, readiness and rollback")
	}
	decision := c.policies.EvaluateRequest(ctx, PolicyRequest(rec, res, action.Manifest(), actor))
	if decision.Decision == policy.DecisionBlocked || decision.Decision == policy.DecisionRecommendOnly {
		return store.Job{}, fmt.Errorf("policy blocked execution: %s", strings.Join(decision.Reasons, "; "))
	}
	plan, err := action.Plan(ctx, plugin.ActionInput{Resource: res, ActionType: rec.ActionType, Mode: "approved", Actor: actor, Parameters: rec.Parameters})
	if err != nil {
		return store.Job{}, err
	}
	if !plan.RollbackAvailable {
		return store.Job{}, errors.New("action does not provide a recoverable original state")
	}
	plan.PluginVersion = action.Manifest().Version
	if artifact, ok := action.(plugin.ArtifactIdentity); ok {
		plan.PluginArtifactDigest = artifact.ArtifactDigest()
	}
	if plan.PluginID != action.ID() || plan.ResourceID != res.ID || plan.ActionType != rec.ActionType {
		return store.Job{}, errors.New("action plugin returned a mismatched plan")
	}
	if plan.OriginalState == nil || plan.AppliedState == nil {
		return store.Job{}, errors.New("action plan must provide original and applied registry state")
	}
	checker, ok := action.(plugin.PreflightActionPlugin)
	if !ok {
		return store.Job{}, errors.New("action plugin must implement live preflight")
	}
	report, _, err := c.runPreflight(ctx, checker, plan, preflight.StageSubmission, id, actor, decision)
	if err != nil {
		return store.Job{}, err
	}
	plan.Preflight = report.Checks
	if report.Status != preflight.StatusPassed {
		return store.Job{}, fmt.Errorf("%w (report %s)", &plugin.PreflightError{Checks: report.Checks}, report.ID)
	}
	if _, err := json.Marshal(plan); err != nil {
		return store.Job{}, fmt.Errorf("invalid action plan: %w", err)
	}
	if err := recoverable.Ready(ctx, plan); err != nil {
		return store.Job{}, fmt.Errorf("baseline workload is not healthy: %w", err)
	}
	metrics, err := c.plugins.MetricsPlugin(c.cfg.MetricsPluginID, res.Type)
	if err != nil {
		return store.Job{}, err
	}
	if _, ok := metrics.(plugin.WindowedMetricsPlugin); !ok {
		return store.Job{}, errors.New("metrics plugin must support explicit time windows")
	}
	baseline, err := metrics.ReadMetrics(ctx, res)
	if err != nil {
		return store.Job{}, err
	}
	for _, key := range verification.RequiredSignals(c.cfg) {
		if _, ok := baseline.Coverage[key]; !ok {
			return store.Job{}, errors.New("metrics plugin must supply timestamped coverage for required signals")
		}
	}
	if baseline.ResourceID != res.ID || baseline.CollectedAt.IsZero() || c.now().Sub(baseline.CollectedAt) > 2*time.Minute || baseline.CollectedAt.After(c.now().Add(time.Minute)) {
		return store.Job{}, errors.New("baseline evidence is stale or mismatched")
	}
	if rec.AlgorithmID == recommender.BuiltInHeadroomAlgorithmID {
		assessment := recommender.ConfidenceForRecommendation(c.recommendationCfg, rec, res, baseline, c.now())
		if assessment.Label == "low" {
			return store.Job{}, fmt.Errorf("recommendation history rejected: %v", assessment.Reasons)
		}
	}
	result := verification.New(c.cfg).Verify(baseline, baseline)
	if result.Status != verification.StatusPassed {
		return store.Job{}, fmt.Errorf("baseline metrics rejected: %v", result.Reasons)
	}
	if _, err := json.Marshal(baseline); err != nil {
		return store.Job{}, fmt.Errorf("invalid baseline: %w", err)
	}
	key := ""
	if len(idempotencyKey) > 0 {
		key = idempotencyKey[0]
	}
	rules, err := verification.RuleSetFromConfig(c.cfg)
	if err != nil {
		return store.Job{}, err
	}
	// The worker gates on provider readiness (Ready) throughout the window, so
	// the availability rule needs no separate workload observation here.
	rules.Availability.Enabled = false
	// Read the resource again now that the baseline is in hand: a change since
	// the recommendation was loaded means the baseline may not describe it.
	current, err := c.st.GetResource(ctx, rec.ResourceID)
	if err != nil {
		return store.Job{}, err
	}
	version, _ := res.Metadata["resource_version"].(string)
	currentVersion, _ := current.Metadata["resource_version"].(string)
	replicas, err := replicaCount(res.Metadata["replicas"])
	if err != nil {
		return store.Job{}, err
	}
	qualified, rejections := verification.New(c.cfg).QualifyBaseline(verification.BaselineInput{
		Snapshot: baseline, ResourceID: res.ID, PluginID: baseline.PluginID,
		ResourceVersion: version, CurrentResourceVersion: currentVersion,
		Replicas: replicas, Now: c.now(),
	}, rules)
	if len(rejections) > 0 {
		return store.Job{}, fmt.Errorf("baseline rejected for verification: %s: %s", rejections[0].Code, rejections[0].Message)
	}
	if key == "" {
		key = fmt.Sprintf("execute-recommendation-%d", id)
	}
	actionRecord, err := c.st.CreateAction(ctx, store.Action{
		RecommendationID: id,
		ResourceID:       res.ID,
		RemediationPath:  "direct_apply",
		PluginID:         action.ID(),
		PluginVersion:    action.Manifest().Version,
		ActionType:       rec.ActionType,
		Mode:             "approved",
		IdempotencyKey:   key,
		RequestedBy:      actor,
		ApprovedBy:       rec.Review.Actor,
		PolicyDecision:   decision,
		Parameters:       rec.Parameters,
		PlanResult:       &store.PlanResult{Plan: plan, CreatedAt: c.now()},
	})
	if err != nil {
		return store.Job{}, err
	}
	if actionRecord.Status == store.ActionRequested {
		actionRecord, err = c.st.TransitionAction(ctx, actionRecord.ID, store.ActionApproved, func(a *store.Action) error {
			a.ApprovedBy = rec.Review.Actor
			return nil
		})
		if err != nil {
			return store.Job{}, err
		}
	}
	verificationPlan, err := verification.BuildPlan(verification.PlanInput{
		ActionID: actionRecord.ID, RecommendationID: id, ResourceID: res.ID,
		BeforeState: plan.OriginalState, AfterState: plan.AppliedState,
		MetricsPluginID: baseline.PluginID, QuerySnapshot: baseline,
		PolicyID: decision.PolicyID, PolicyDecision: decision.Decision,
		Rules: rules, Baseline: qualified, Now: c.now(),
	})
	if err != nil {
		return store.Job{}, fmt.Errorf("verification plan rejected: %w", err)
	}
	dispatchID := fmt.Sprintf("action-%d", actionRecord.ID)
	authorization, err := c.authorize(rec, current, plan, decision, report, baseline, dispatchID, actor)
	if err != nil {
		return store.Job{}, err
	}
	return c.st.CreateJob(ctx, store.Job{Authorization: &authorization, VerificationPlan: &verificationPlan, PlanDigest: digestPlan(plan), DispatchID: dispatchID, ID: id, ActionID: actionRecord.ID, RecommendationID: id, Resource: res, Plan: plan, PreflightReport: &report, Baseline: baseline, Verification: c.cfg, Policy: decision, Actor: actor, Deadline: c.now().Add(10 * time.Minute)})
}

func (c *Controller) Run(ctx context.Context) error {
	ticker := time.NewTicker(c.pollInterval)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return nil
		}
		if err := c.Tick(ctx); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// SetClock replaces the controller's clock, so tests outside this package can
// drive warm-up, windows and deadlines. Call it before any work is submitted.
func (c *Controller) SetClock(now func() time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = now
}

// RecoveryBlocker reports why recover and reconcile would refuse the job before
// looking at the resource. Drift and policy are only checked by the command.
func (c *Controller) RecoveryBlocker(job store.Job) error {
	if err := c.plugins.AllCallsBlocked(job.Plan.PluginID); err != nil {
		return err
	}
	action, err := c.capturedRelease(job)
	if err != nil {
		return err
	}
	if _, ok := action.(plugin.RecoverableActionPlugin); !ok {
		return errors.New("recovery plugin unavailable")
	}
	return matchingRelease(job.Plan, action)
}

// Recover requires a new operator approval and still refuses external drift.
func (c *Controller) Recover(ctx context.Context, id int64, actor string) (out store.Job, resultErr error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if actor == "" {
		return store.Job{}, errors.New("recovery requires an explicit actor")
	}
	jobs, err := c.st.ListJobs(ctx)
	if err != nil {
		return store.Job{}, fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
	}
	for _, job := range jobs {
		if ctx.Err() != nil {
			return store.Job{}, ctx.Err()
		}
		if job.ID != id {
			continue
		}
		if job.State != "manual_intervention" {
			return store.Job{}, fmt.Errorf("only unresolved actions can be recovered: %w", ErrNotUnresolved)
		}
		claimed, err := c.st.ClaimJob(ctx, job, c.workerID, c.leaseDuration)
		if err != nil {
			return store.Job{}, storeFailure(err)
		}
		job = claimed
		defer func() {
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := c.st.ReleaseJobLease(releaseCtx, claimed, "operator_recovery"); err != nil && resultErr == nil {
				resultErr = storeFailure(err)
			}
			if resultErr == nil {
				jobs, err := c.st.ListJobs(releaseCtx)
				if err != nil {
					resultErr = storeFailure(err)
					return
				}
				for _, latest := range jobs {
					if latest.ID == claimed.ID {
						out = latest
						break
					}
				}
			}
		}()
		if err := c.plugins.AllCallsBlocked(job.Plan.PluginID); err != nil {
			return store.Job{}, fmt.Errorf("%w: %w", ErrRecoveryUnavailable, err)
		}
		action, err := c.capturedRelease(job)
		if err != nil {
			return store.Job{}, fmt.Errorf("%w: %w", ErrRecoveryUnavailable, err)
		}
		if err := matchingRelease(job.Plan, action); err != nil {
			return store.Job{}, fmt.Errorf("%w: %w", ErrRecoveryUnavailable, err)
		}
		recovery, ok := action.(plugin.RecoverableActionPlugin)
		if !ok {
			return store.Job{}, ErrRecoveryUnavailable
		}
		inspectCtx, cancelInspect := context.WithTimeout(ctx, c.stepTimeout)
		defer cancelInspect()
		state, err := recovery.Inspect(inspectCtx, job.Plan)
		if err != nil {
			return store.Job{}, fmt.Errorf("%w: %w", ErrInspectionFailed, err)
		}
		if state != plugin.StateOriginal && state != plugin.StateApplied {
			return store.Job{}, ErrExternalDrift
		}
		request, err := c.recoveryRequest(ctx, job, action.Manifest(), actor)
		if err != nil {
			return store.Job{}, err
		}
		decision := c.policies.EvaluateRequest(ctx, request)
		if decision.Decision == policy.DecisionBlocked || decision.Decision == policy.DecisionRecommendOnly {
			return store.Job{}, fmt.Errorf("%w: %s", ErrRecoveryBlocked, strings.Join(decision.Reasons, "; "))
		}
		job.Policy = decision
		job.Actor = actor
		job.RecoveryRequestedBy = actor
		job.Deadline = c.now().Add(10 * time.Minute)
		if err := c.save(ctx, job, "rollback_pending", "Operator approved retry of captured-state restoration"); err != nil {
			return store.Job{}, storeFailure(err)
		}
		job.State = "rollback_pending"
		return job, nil
	}
	return store.Job{}, store.ErrNotFound
}

// Reconcile inspects one unresolved job under a fenced lease. It never applies
// or rolls back infrastructure changes and never clears manual intervention.
func (c *Controller) Reconcile(ctx context.Context, id int64, actor string) (out Reconciliation, resultErr error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if actor == "" {
		return Reconciliation{}, errors.New("reconciliation requires an explicit actor")
	}
	if err := ctx.Err(); err != nil {
		return Reconciliation{}, err
	}
	jobs, err := c.st.ListJobs(ctx)
	if err != nil {
		return Reconciliation{}, fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
	}
	for _, candidate := range jobs {
		if candidate.ID != id {
			continue
		}
		if candidate.State != "manual_intervention" {
			return Reconciliation{}, fmt.Errorf("only unresolved actions can be reconciled: %w", ErrNotUnresolved)
		}
		job, err := c.st.ClaimJob(ctx, candidate, c.workerID, c.leaseDuration)
		if err != nil {
			return Reconciliation{}, storeFailure(err)
		}
		inspectCtx, cancelInspect := context.WithTimeout(ctx, c.stepTimeout)
		defer cancelInspect()
		defer func() {
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := c.st.ReleaseJobLease(releaseCtx, job, "operator_reconcile"); err != nil && resultErr == nil {
				resultErr = storeFailure(err)
			}
			if resultErr != nil {
				return
			}
			latestJobs, err := c.st.ListJobs(releaseCtx)
			if err != nil {
				resultErr = storeFailure(err)
				return
			}
			for _, latest := range latestJobs {
				if latest.ID == id {
					out.Job = latest
					return
				}
			}
			resultErr = store.ErrNotFound
		}()
		if err := c.plugins.AllCallsBlocked(job.Plan.PluginID); err != nil {
			return Reconciliation{}, fmt.Errorf("%w: %w", ErrRecoveryUnavailable, err)
		}
		action, err := c.capturedRelease(job)
		if err != nil {
			return Reconciliation{}, fmt.Errorf("%w: %w", ErrRecoveryUnavailable, err)
		}
		if err := matchingRelease(job.Plan, action); err != nil {
			return Reconciliation{}, fmt.Errorf("%w: %w", ErrRecoveryUnavailable, err)
		}
		recovery, ok := action.(plugin.RecoverableActionPlugin)
		if !ok {
			return Reconciliation{}, ErrRecoveryUnavailable
		}
		observed, err := recovery.Inspect(inspectCtx, job.Plan)
		if err != nil {
			return Reconciliation{}, fmt.Errorf("%w: %w", ErrInspectionFailed, err)
		}
		if observed != plugin.StateOriginal && observed != plugin.StateApplied && observed != plugin.StateDrifted {
			return Reconciliation{}, errors.New("plugin returned an unknown resource state")
		}
		out.ObservedState = observed
		out.RestorationHealth = "not_checked"
		if observed == plugin.StateOriginal {
			if err := recovery.Ready(inspectCtx, job.Plan); err != nil {
				out.RestorationHealth = "failed"
				out.HealthMessage = "provider readiness check did not pass"
			} else {
				out.RestorationHealth = "passed"
			}
		}
		return out, nil
	}
	return Reconciliation{}, store.ErrNotFound
}

func (c *Controller) Tick(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil {
		return nil
	}
	if err := c.st.Health(ctx); err != nil {
		return err
	}
	jobs, err := c.st.ListJobs(ctx)
	if err != nil {
		return err
	}
	start, processed := c.offset, 0
	for i := 0; i < len(jobs) && processed < c.maxJobsPerTick; i++ {
		index := (start + i) % len(jobs)
		candidate := jobs[index]
		c.offset = (index + 1) % len(jobs)
		if ctx.Err() != nil {
			return nil
		}
		if store.Terminal(candidate.State) || c.now().Before(candidate.NextRun) {
			continue
		}
		job, err := c.st.ClaimJob(ctx, candidate, c.workerID, c.leaseDuration)
		if errors.Is(err, store.ErrJobBusy) || errors.Is(err, store.ErrJobChanged) {
			continue
		}
		if err != nil {
			return err
		}
		processed++
		if err := c.runClaimed(ctx, job); err != nil {
			return err
		}
	}
	return nil
}

// persistContext outlives a step's deadline, so an overrun is recorded instead
// of stopping the worker. The store's lease fence still rejects a stale write.
func persistContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ctx, func() {}
	}
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}

func (c *Controller) save(ctx context.Context, job store.Job, state, message string) error {
	return c.saveAt(ctx, job, state, message, c.now().Add(5*time.Second))
}

// saveAt persists a state change and the time the job is next due.
func (c *Controller) saveAt(ctx context.Context, job store.Job, state, message string, next time.Time) error {
	ctx, cancel := persistContext(ctx)
	defer cancel()
	job.State = state
	job.LastError = ""
	denied := job.FailureCode == failureProviderDenied && (state == "cancelled" || state == "manual_intervention")
	job.FailureCode = ""
	if state == "manual_intervention" {
		job.LastError = message
		job.FailureCode = "manual_intervention"
	}
	if state == "cancelled" {
		job.LastError = message
	}
	if denied {
		job.FailureCode = failureProviderDenied
	}
	job.Attempts = 0
	job.NextRun = next
	job.Outcome = store.JobOutcome(job)
	// A run that is still collecting ends with the verification phase, so health
	// never reports a pending verification for a job that has moved on.
	if run := job.VerificationRun; run != nil && !run.State.Terminal() && state != "verifying" {
		if canceled, err := run.Cancel(c.now(), "the job left the verification phase as "+state+" before the run reached a conclusion"); err == nil {
			job.VerificationRun = &canceled
		}
	}
	return c.st.SaveJob(ctx, job, message)
}

func (c *Controller) retry(ctx context.Context, job store.Job, err error) error {
	job.Attempts++
	job.FailureCode = retryClass(err, job.State)
	job.LastError = retryMessage(job.FailureCode)
	var failure *plugin.RuntimeError
	if errors.As(err, &failure) && failure.Provider != nil {
		// Only allowlisted codes reach the history, never provider text.
		job.LastError += " (" + plugin.SafeFailureDetails(*failure.Provider).Code + ")"
	}
	job.NextRun = c.now().Add(retryDelay(job.ID, job.Attempts))
	if job.Attempts >= c.maxAttempts {
		return c.save(ctx, job, "manual_intervention", "Retry limit reached; reconcile provider state before operator recovery")
	}
	if !job.Deadline.IsZero() && !c.now().Before(job.Deadline) {
		if job.State == "verifying" || job.State == "waiting_rollout" || job.State == "applying" {
			return c.fail(ctx, job, store.TriggerDeadlineExceeded, "timeout: "+retryMessage(job.FailureCode), job.Verification.RollbackOnTimeout)
		}
		return c.save(ctx, job, "manual_intervention", "Recovery deadline exceeded: "+retryMessage(job.FailureCode))
	}
	ctx, cancel := persistContext(ctx)
	defer cancel()
	return c.st.SaveJob(ctx, job, "Retry scheduled: "+job.LastError)
}

const failureProviderDenied = "provider_denied"

// denied ends an attempt the provider refused, naming the connection and the
// identity so the grant can be fixed. There is no retry.
func (c *Controller) denied(ctx context.Context, job store.Job, state, operation, effect string, err error) error {
	identity := "unknown"
	var failure *plugin.RuntimeError
	if errors.As(err, &failure) && failure.Provider != nil {
		if name := plugin.SafeFailureDetails(*failure.Provider).Identity; name != "" {
			identity = name
		}
	}
	job.FailureCode = failureProviderDenied
	return c.save(ctx, job, state, fmt.Sprintf("Provider denied %s (connection %s, identity %s); %s", operation, job.Plan.PluginID, identity, effect))
}

// fail records the decision before any restoration starts, so retries and
// restarts find one request rather than making another.
func (c *Controller) fail(ctx context.Context, job store.Job, trigger, message string, rollback bool) error {
	if job.Rollback == nil {
		response := store.RollbackManual
		if rollback {
			response = store.RollbackAutomatic
		}
		job.Rollback = &store.RollbackDecision{Version: store.RollbackDecisionVersion, Response: response, Trigger: trigger, Reason: message, DecidedAt: c.now().UTC()}
		if job.VerificationRun != nil {
			job.Rollback.RunID = job.VerificationRun.ID
		}
	}
	if !rollback {
		return c.save(ctx, job, "manual_intervention", message+"; policy requires manual recovery")
	}
	job.Deadline = c.now().Add(10 * time.Minute)
	return c.save(ctx, job, "rollback_pending", message+"; rollback authorized by captured policy")
}

func (c *Controller) beginWindow(ctx context.Context, job store.Job, rollback bool) error {
	wait, isolation, timeout, err := durations(job.Verification)
	if err != nil {
		return c.save(ctx, job, "manual_intervention", err.Error())
	}
	job.WindowStart = c.now().Add(isolation)
	job.Deadline = job.WindowStart.Add(wait + timeout)
	state := "verifying"
	if rollback {
		state = "rollback_verifying"
	}
	next := c.now().Add(5 * time.Second)
	if !rollback && job.VerificationPlan != nil {
		// A sealed plan drives repeated observations. The run's deadline is the
		// job's deadline from here on and is never moved.
		run, err := verification.NewRun(*job.VerificationPlan, 1, job.WindowStart)
		if err != nil {
			return c.save(ctx, job, "manual_intervention", "Verification run could not start: "+err.Error())
		}
		job.VerificationRun, job.Deadline = &run, run.Deadline
	}
	return c.saveAt(ctx, job, state, "Healthy rollout confirmed; isolated metrics verification scheduled", next)
}

func matchingRelease(plan plugin.ActionPlan, action plugin.ActionPlugin) error {
	if plan.PluginVersion != "" && plan.PluginVersion != action.Manifest().Version {
		return errors.New("action plugin version changed; restore captured release before recovery")
	}
	if plan.PluginArtifactDigest != "" {
		artifact, ok := action.(plugin.ArtifactIdentity)
		if !ok || artifact.ArtifactDigest() != plan.PluginArtifactDigest {
			return errors.New("action plugin artifact changed; restore captured binary before recovery")
		}
	}
	return nil
}

func (c *Controller) capturedRelease(job store.Job) (plugin.ActionPlugin, error) {
	return c.plugins.ActionRelease(job.Plan.PluginID, job.Resource.Type, job.Plan.ActionType, job.Plan.PluginVersion, job.Plan.PluginArtifactDigest)
}

// dispatchBlocked reports why a queued plan may no longer start its change. An
// earlier release is available for recovery only.
func (c *Controller) dispatchBlocked(plan plugin.ActionPlan, resourceType string) error {
	if err := c.plugins.NewChangesBlocked(plan.PluginID); err != nil {
		return err
	}
	current, err := c.plugins.ActionPlugin(plan.PluginID, resourceType, plan.ActionType)
	if err != nil {
		return nil // The caller's own lookup reports and retries this.
	}
	return matchingRelease(plan, current)
}

func (c *Controller) step(ctx context.Context, job store.Job) error {
	if err := c.plugins.AllCallsBlocked(job.Plan.PluginID); err != nil {
		return c.save(ctx, job, "manual_intervention", err.Error()+"; then run operator recovery")
	}
	action, err := c.capturedRelease(job)
	if err != nil {
		return c.retry(ctx, job, err)
	}
	if err := matchingRelease(job.Plan, action); err != nil {
		return c.save(ctx, job, "manual_intervention", err.Error())
	}
	recovery, ok := action.(plugin.RecoverableActionPlugin)
	if !ok {
		return c.retry(ctx, job, errors.New("recovery plugin unavailable"))
	}
	state, err := recovery.Inspect(ctx, job.Plan)
	if err != nil {
		return c.retry(ctx, job, err)
	}
	if state == plugin.StateDrifted {
		return c.save(ctx, job, "manual_intervention", "External resource drift detected; no changes overwritten")
	}
	if state != plugin.StateOriginal && state != plugin.StateApplied {
		return c.save(ctx, job, "manual_intervention", "Plugin returned an unknown resource state")
	}
	// A verification run owns its own deadline and records how it ended.
	runOwnsDeadline := job.State == "verifying" && job.VerificationRun != nil
	if !runOwnsDeadline && !job.Deadline.IsZero() && !c.now().Before(job.Deadline) {
		if job.State == "prepared" {
			return c.save(ctx, job, "cancelled", "Prepared action expired before dispatch")
		}
		if job.State == "rollback_pending" || job.State == "rolling_back" || job.State == "rollback_verifying" {
			return c.save(ctx, job, "manual_intervention", "Rollback deadline exceeded; recovery requires operator attention")
		}
		return c.fail(ctx, job, store.TriggerDeadlineExceeded, "Action or verification deadline exceeded", job.Verification.RollbackOnTimeout)
	}
	switch job.State {
	case "prepared":
		job.Deadline = c.now().Add(5 * time.Minute)
		return c.save(ctx, job, "applying", "Apply intent persisted before infrastructure mutation")
	case "applying":
		if state == plugin.StateOriginal {
			if err := c.dispatchBlocked(job.Plan, job.Resource.Type); err != nil {
				return c.save(ctx, job, "cancelled", err.Error()+"; no mutation performed")
			}
			checker, ok := action.(plugin.PreflightActionPlugin)
			if !ok {
				return c.save(ctx, job, "cancelled", "Action plugin cannot perform live preflight; no mutation performed")
			}
			report, binding, err := c.runPreflight(ctx, checker, job.Plan, preflight.StageDispatch, job.RecommendationID, job.Actor, job.Policy)
			if err != nil {
				return c.retry(ctx, job, err)
			}
			recorder := preflight.NewRecorder(c.st)
			if approved := job.PreflightReport; approved != nil && approved.Expired(c.now()) {
				// The checks just repeated replace the lapsed evidence.
				if err := recorder.Expire(ctx, binding, *approved); err != nil {
					return c.retry(ctx, job, err)
				}
			}
			job.Plan.Preflight = report.Checks
			job.PreflightReport = &report
			if report.Status != preflight.StatusPassed {
				rejected := &plugin.PreflightError{Checks: report.Checks}
				return c.save(ctx, job, "cancelled", rejected.Error()+"; no mutation performed")
			}
			if err := c.revalidateDispatch(ctx, job, action); err != nil {
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return c.retry(ctx, job, ctx.Err())
				}
				message := "Dispatch prerequisites changed; refresh and approve a new recommendation"
				var unauthorized *authorizationRefusal
				if errors.As(err, &unauthorized) {
					message = unauthorized.Error() + "; accept and execute a new recommendation"
				}
				var refused *policyRefusal
				if errors.As(err, &refused) {
					job.Policy = refused.decision
					message = refused.Error() + "; refresh and approve a new recommendation"
				}
				return c.save(ctx, job, "cancelled", message)
			}
			if err := c.st.RenewJobLease(ctx, job, c.leaseDuration); err != nil {
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return c.retry(ctx, job, ctx.Err())
				}
				return err
			}
			if report.Expired(c.now()) {
				if err := recorder.Expire(ctx, binding, report); err != nil {
					return c.retry(ctx, job, err)
				}
				return c.save(ctx, job, "cancelled", "Preflight report expired before dispatch; no mutation performed")
			}
			c.extendEnvelope(&job)
			if err := c.consumeAuthorization(ctx, &job); err != nil {
				return err
			}
			result, err := action.Execute(ctx, job.Plan)
			if err != nil {
				var blocked *plugin.PreflightError
				if errors.As(err, &blocked) {
					rechecked := preflight.Build(binding, blocked.Checks, c.now(), c.preflightTTL)
					if err := recorder.Record(ctx, binding, rechecked); err != nil {
						return c.retry(ctx, job, err)
					}
					job.PreflightReport = &rechecked
					job.Plan.Preflight = rechecked.Checks
					actual, inspectErr := recovery.Inspect(ctx, job.Plan)
					if inspectErr == nil && actual == plugin.StateOriginal {
						return c.save(ctx, job, "cancelled", err.Error()+"; no mutation performed")
					}
				}
				if plugin.ProviderDenied(err) {
					return c.denied(ctx, job, "cancelled", "apply", "no change made", err)
				}
				return c.retry(ctx, job, err)
			}
			job.PluginResult = &result
		}
		observed, err := recovery.Inspect(ctx, job.Plan)
		if err != nil {
			return c.retry(ctx, job, err)
		}
		if observed != plugin.StateApplied {
			return c.retry(ctx, job, errors.New("apply did not produce the prepared target state"))
		}
		return c.save(ctx, job, "waiting_rollout", "Apply reconciled; waiting for workload readiness")
	case "waiting_rollout":
		if state != plugin.StateApplied {
			return c.fail(ctx, job, store.TriggerAppliedStateLost, "Applied state no longer present", job.Verification.RollbackOnFailure)
		}
		if err := recovery.Ready(ctx, job.Plan); err != nil {
			return c.retry(ctx, job, err)
		}
		return c.beginWindow(ctx, job, false)
	case "verifying", "rollback_verifying":
		rollback := job.State == "rollback_verifying"
		expected := plugin.StateApplied
		if rollback {
			expected = plugin.StateOriginal
		}
		if state != expected {
			return c.save(ctx, job, "manual_intervention", "Resource changed during verification")
		}
		if err := recovery.Ready(ctx, job.Plan); err != nil {
			if !rollback {
				return c.fail(ctx, job, store.TriggerReadinessLost, "Workload readiness lost: "+err.Error(), job.Verification.RollbackOnFailure)
			}
			return c.retry(ctx, job, err)
		}
		if !rollback && job.VerificationRun != nil {
			return c.observe(ctx, job)
		}
		wait, _, _, err := durations(job.Verification)
		if err != nil {
			return c.save(ctx, job, "manual_intervention", err.Error())
		}
		if c.now().Before(job.WindowStart.Add(wait)) {
			return nil
		}
		metrics, err := c.plugins.MetricsPlugin(job.Verification.MetricsPluginID, job.Resource.Type)
		if err != nil {
			return c.retry(ctx, job, err)
		}
		windowed, ok := metrics.(plugin.WindowedMetricsPlugin)
		if !ok {
			return c.retry(ctx, job, errors.New("metrics plugin cannot collect isolated window"))
		}
		after, err := windowed.ReadMetricsBetween(ctx, job.Resource, job.WindowStart, c.now())
		if err != nil {
			return c.retry(ctx, job, err)
		}
		if after.ResourceID != job.Resource.ID || after.CollectedAt.Before(job.WindowStart) {
			return c.retry(ctx, job, errors.New("verification evidence does not match resource or time window"))
		}
		for _, key := range verification.RequiredSignals(job.Verification) {
			coverage, ok := after.Coverage[key]
			if !ok || coverage.FirstSample.Before(job.WindowStart) || coverage.LastSample.After(c.now()) {
				return c.retry(ctx, job, errors.New("verification evidence lacks isolated timestamped coverage"))
			}
		}
		var result verification.Result
		if job.VerificationPlan != nil {
			plan := *job.VerificationPlan
			if err := plan.Verify(); err != nil || plan.ResourceID != job.Resource.ID || plan.ActionID != job.ActionID {
				return c.save(ctx, job, "manual_intervention", "Verification plan failed its integrity check; the result cannot be trusted")
			}
			result = verification.New(job.Verification).VerifyPlan(plan, job.Baseline, after, job.WindowStart, c.now())
		} else {
			// Jobs created before verification plans existed keep the original path.
			result = verification.New(job.Verification).Verify(job.Baseline, after)
		}
		if rollback {
			job.RollbackResult = &result
		} else {
			job.Result = &result
		}
		if result.Status == verification.StatusInconclusive {
			return c.retry(ctx, job, errors.New("verification evidence incomplete"))
		}
		if result.Status == verification.StatusFailed {
			if rollback {
				return c.save(ctx, job, "manual_intervention", fmt.Sprintf("Rollback state restored but health checks failed: %v", result.Reasons))
			}
			return c.fail(ctx, job, store.TriggerVerificationFailed, fmt.Sprintf("Health checks failed: %v", result.Reasons), job.Verification.RollbackOnFailure)
		}
		if result.RequiresReview {
			return c.save(ctx, job, "manual_intervention", fmt.Sprintf("Mandatory checks passed but advisory checks did not, and the warning policy requires review: %v", result.Reasons))
		}
		job.LastError = ""
		terminal := "verified"
		if rollback {
			terminal = "rolled_back"
			if run := job.VerificationRun; run != nil && run.Rollback.Eligible {
				restored, err := run.MarkRolledBack(c.now())
				if err != nil {
					return c.save(ctx, job, "manual_intervention", err.Error())
				}
				job.VerificationRun = &restored
			}
		}
		return c.save(ctx, job, terminal, "Resource state, readiness and isolated metrics checks passed")
	case "rollback_pending":
		return c.save(ctx, job, "rolling_back", "Rollback intent persisted before restoration")
	case "rolling_back":
		if state == plugin.StateApplied {
			if err := c.st.RenewJobLease(ctx, job, c.leaseDuration); err != nil {
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return c.retry(ctx, job, ctx.Err())
				}
				return err
			}
			// A rollback someone asked for is their change. One that
			// verification started runs whatever became of the requester.
			err := c.checkRequester(ctx, job.RecoveryRequestedBy)
			if err == nil && job.RecoveryRequestedBy != "" {
				err = c.accountsActive(ctx, job.RecoveryRequestedBy)
			}
			if err != nil {
				var unauthorized *authorizationRefusal
				if errors.As(err, &unauthorized) {
					return c.save(ctx, job, "manual_intervention", unauthorized.Error()+"; the change is still applied")
				}
				return c.retry(ctx, job, err)
			}
			c.extendEnvelope(&job)
			result, err := recovery.Rollback(ctx, job.Plan)
			if err != nil {
				if plugin.ProviderDenied(err) {
					return c.denied(ctx, job, "manual_intervention", "rollback", "the change is still applied", err)
				}
				return c.retry(ctx, job, err)
			}
			job.PluginResult = &result
		}
		observed, err := recovery.Inspect(ctx, job.Plan)
		if err != nil {
			return c.retry(ctx, job, err)
		}
		if observed != plugin.StateOriginal {
			return c.retry(ctx, job, errors.New("rollback did not restore the captured state"))
		}
		if err := recovery.Ready(ctx, job.Plan); err != nil {
			return c.retry(ctx, job, err)
		}
		return c.beginWindow(ctx, job, true)
	default:
		return c.save(ctx, job, "manual_intervention", "Unknown action state; execution stopped")
	}
}

// extendEnvelope tells the provider about the lease just renewed; the envelope
// was made when the job was claimed.
func (c *Controller) extendEnvelope(job *store.Job) {
	if job.Plan.Execution == nil {
		return
	}
	envelope := *job.Plan.Execution
	envelope.LeaseUntil = c.now().Add(c.leaseDuration)
	job.Plan.Execution = &envelope
}

// maxReplicas bounds a recorded replica count so a malformed value cannot
// overflow the baseline.
const maxReplicas = 1_000_000

// replicaCount reads the replica count recorded in resource metadata, which
// may be any integer or JSON number type. An absent value is unknown (0); a
// present value that is not a whole number in range is an error.
func replicaCount(v any) (int32, error) {
	var n float64
	switch x := v.(type) {
	case nil:
		return 0, nil
	case int:
		n = float64(x)
	case int32:
		n = float64(x)
	case int64:
		n = float64(x)
	case float64:
		n = x
	default:
		return 0, fmt.Errorf("resource replica count has unsupported type %T", v)
	}
	if math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) || n < 0 || n > maxReplicas {
		return 0, errors.New("resource replica count is not a whole number between 0 and 1000000")
	}
	return int32(n), nil
}
