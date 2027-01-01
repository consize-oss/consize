package evaluation

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/recommendation"
	"github.com/consize-oss/consize/internal/recommender"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/evidence/quality"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

const (
	leaseTTL        = 2 * time.Minute
	resourceTimeout = 30 * time.Second
	pollInterval    = 5 * time.Second
)

// ErrNotEligible reports a targeted resource that does not exist.
var ErrNotEligible = errors.New("resource not found")

// Runner executes evaluation runs and enqueues scheduled ones.
type Runner struct {
	runs      store.EvaluationRunStore
	evaluator *Evaluator
	schedule  bootstrap.EvaluationSettings
	owner     string
	now       func() time.Time
}

func NewRunner(runs store.EvaluationRunStore, evaluator *Evaluator) (*Runner, error) {
	settings, err := evaluator.Config.Recommender.EvaluationSettings()
	if err != nil {
		return nil, err
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	return &Runner{runs: runs, evaluator: evaluator, schedule: settings, owner: hex.EncodeToString(id), now: time.Now}, nil
}

// Request enqueues a manual run. No resource IDs means every eligible resource,
// up to the configured bound. The run executes in the background.
func (r *Runner) Request(ctx context.Context, actor string, resourceIDs []string) (store.EvaluationRun, error) {
	if !r.evaluator.Config.Recommender.Enabled {
		return store.EvaluationRun{}, failure(CodeDisabled, errors.New("recommendation generation is disabled"))
	}
	return r.enqueue(ctx, actor, "manual", r.now().UTC(), resourceIDs)
}

func (r *Runner) enqueue(ctx context.Context, actor, trigger string, at time.Time, resourceIDs []string) (store.EvaluationRun, error) {
	run := store.EvaluationRun{Trigger: trigger, Actor: actor, RequestedAt: at, Targeted: len(resourceIDs) > 0, Versions: r.versions()}
	if run.Targeted {
		for _, id := range resourceIDs {
			if _, err := r.evaluator.Store.GetResource(ctx, id); errors.Is(err, store.ErrNotFound) {
				return store.EvaluationRun{}, fmt.Errorf("%w: %s", ErrNotEligible, id)
			} else if err != nil {
				return store.EvaluationRun{}, err
			}
		}
		run.ResourceIDs = resourceIDs
	} else {
		resources, err := r.evaluator.Store.ListResources(ctx)
		if err != nil {
			return store.EvaluationRun{}, err
		}
		for _, res := range resources {
			if r.eligible(res) {
				run.ResourceIDs = append(run.ResourceIDs, res.ID)
			}
		}
		slices.Sort(run.ResourceIDs)
		if len(run.ResourceIDs) > r.schedule.MaxResources {
			run.ResourceIDs, run.Truncated = run.ResourceIDs[:r.schedule.MaxResources], true
		}
	}
	return r.runs.EnqueueEvaluation(ctx, run)
}

// eligible asks the plugin registry, so the runner knows nothing about providers.
func (r *Runner) eligible(res resource.Resource) bool {
	if res.LifecycleState != "" && res.LifecycleState != resource.LifecycleActive {
		return false
	}
	_, err := r.evaluator.Plugins.MetricsPlugin(r.evaluator.Config.Recommender.MetricsPluginID, res.Type)
	return err == nil
}

// versions records what the run was configured with.
func (r *Runner) versions() map[string]string {
	cfg := r.evaluator.Config.Recommender
	raw, _ := json.Marshal(cfg)
	sum := sha256.Sum256(raw)
	out := map[string]string{
		"recommender_config": hex.EncodeToString(sum[:8]),
		"confidence_model":   recommender.ConfidenceModelVersion,
		"risk_model":         recommendation.RiskVersion,
		"algorithm_plugin":   cfg.AlgorithmPluginID,
		"metrics_plugin":     cfg.MetricsPluginID,
	}
	for _, manifest := range r.evaluator.Plugins.Manifests() {
		switch manifest.ID {
		case cfg.AlgorithmPluginID:
			out["algorithm_plugin_version"] = manifest.Version
		case cfg.MetricsPluginID:
			out["metrics_plugin_version"] = manifest.Version
		}
	}
	return out
}

// Run polls for due work until ctx ends. A failed pass is retried; an
// interrupted run resumes once its lease expires.
func (r *Runner) Run(ctx context.Context) error {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		if err := r.Tick(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("recommendation evaluation pass failed", "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Tick enqueues this interval's scheduled run and executes due runs.
func (r *Runner) Tick(ctx context.Context) error {
	if r.schedule.Enabled && r.evaluator.Config.Recommender.Enabled {
		// The truncated time makes every server request the same run.
		_, err := r.enqueue(ctx, "recommendation-scheduler", "scheduled", r.now().UTC().Truncate(r.schedule.Interval), nil)
		if err != nil && !errors.Is(err, store.ErrEvaluationBusy) {
			return err
		}
	}
	due, err := r.runs.ListEvaluationRuns(ctx, true, 10)
	if err != nil {
		return err
	}
	for _, run := range due {
		err := r.execute(ctx, run.ID)
		if err != nil && !errors.Is(err, store.ErrJobBusy) && !errors.Is(err, store.ErrJobChanged) && !errors.Is(err, store.ErrLeaseLost) {
			return err
		}
	}
	return nil
}

func (r *Runner) execute(ctx context.Context, id string) error {
	run, err := r.runs.ClaimEvaluation(ctx, id, r.owner, leaseTTL)
	if err != nil || store.EvaluationTerminal(run.State) {
		return err
	}
	done := map[string]bool{}
	for _, item := range run.Items {
		done[item.ResourceID] = true
	}
	// Proposals at or below this ID existed before this attempt.
	existing, err := r.evaluator.Store.ListRecommendations(ctx)
	if err != nil {
		return err
	}
	var floor int64
	for _, rec := range existing {
		floor = max(floor, rec.ID)
	}
	ctx = audit.WithActor(ctx, audit.Actor{Type: "actor", ID: run.Actor})
	ctx = plugin.WithInvocation(ctx, plugin.InvocationIdentity{CorrelationID: run.ID, OperationID: run.ID, WorkflowID: run.ID, Actor: run.Actor})
	for _, resourceID := range run.ResourceIDs {
		if done[resourceID] {
			continue
		}
		item := r.evaluateOne(ctx, resourceID, run.ID, floor)
		// A shutdown leaves the resource unrecorded so it is evaluated again.
		if err := ctx.Err(); err != nil {
			return nil
		}
		run.Items = append(run.Items, item)
		run.Counts = count(run.Items)
		if run, err = r.runs.SaveEvaluation(ctx, run, leaseTTL); err != nil {
			return err
		}
	}
	run.Counts = count(run.Items)
	switch failed := run.Counts[store.OutcomeFailed]; {
	case failed == 0:
		run.State = store.EvaluationSucceeded
	case failed == len(run.Items):
		run.State, run.ErrorCode = store.EvaluationFailed, "all_resources_failed"
	default:
		run.State = store.EvaluationPartial
	}
	_, err = r.runs.SaveEvaluation(ctx, run, leaseTTL)
	return err
}

func count(items []store.EvaluationItem) map[string]int {
	out := map[string]int{}
	for _, item := range items {
		out[item.Outcome]++
	}
	return out
}

func (r *Runner) evaluateOne(ctx context.Context, resourceID, correlation string, floor int64) store.EvaluationItem {
	ctx, cancel := context.WithTimeout(ctx, resourceTimeout)
	defer cancel()
	item := store.EvaluationItem{ResourceID: resourceID, Codes: []string{}, RecommendationIDs: []int64{}}
	finish := func(outcome string, codes ...string) store.EvaluationItem {
		item.Outcome, item.FinishedAt = outcome, r.now().UTC()
		for _, code := range codes {
			if code != "" && !slices.Contains(item.Codes, code) {
				item.Codes = append(item.Codes, code)
			}
		}
		return item
	}
	res, err := r.evaluator.Store.GetResource(ctx, resourceID)
	if err != nil {
		return finish(store.OutcomeFailed, CodeStore)
	}
	if !r.eligible(res) {
		return finish(store.OutcomeBlocked, CodeUnsupported)
	}
	result, err := r.evaluator.Assess(ctx, res)
	if err != nil {
		var blocked *quality.BlockedError
		if errors.As(err, &blocked) {
			return finish(store.OutcomeInsufficient, CodeEvidenceStale)
		}
		return finish(store.OutcomeFailed, codeOf(err))
	}
	saved, err := r.evaluator.Save(ctx, res, result, correlation)
	if err != nil {
		return finish(store.OutcomeFailed, codeOf(err))
	}
	outcome := store.OutcomeNoChange
	for _, evaluation := range result.Evaluations {
		finish("", evaluation.Code)
		switch evaluation.Status {
		case store.OutcomeInsufficient:
			outcome = store.OutcomeInsufficient
		case store.OutcomeBlocked:
			if outcome != store.OutcomeInsufficient {
				outcome = store.OutcomeBlocked
			}
		}
	}
	for _, rec := range saved {
		item.RecommendationIDs = append(item.RecommendationIDs, rec.ID)
		if rec.ID > floor {
			outcome = store.OutcomeRecommended
		} else if outcome != store.OutcomeRecommended {
			outcome = store.OutcomeUnchanged
		}
	}
	return finish(outcome)
}

// codeOf never returns provider text, which may hold secrets.
func codeOf(err error) string {
	var failed *Error
	if errors.As(err, &failed) {
		return failed.Code
	}
	return CodeEvaluation
}
