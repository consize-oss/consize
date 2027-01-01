// Package evaluation turns qualified evidence into stored recommendations. The
// generate endpoint, evaluation runs and review rechecks all go through it.
package evaluation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/cost"
	"github.com/consize-oss/consize/internal/recommendation"
	"github.com/consize-oss/consize/internal/recommender"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

// Stable codes for why a resource could not be evaluated.
const (
	CodeDisabled         = "recommendation_disabled"
	CodeNoMetricsPlugin  = "metrics_not_configured"
	CodeUnsupported      = "resource_not_supported"
	CodeMetrics          = "metrics_unavailable"
	CodeEvaluation       = "evaluation_failed"
	CodePricing          = "pricing_failed"
	CodeAudit            = "audit_unavailable"
	CodeStore            = "store_unavailable"
	CodeEvidenceStale    = "evidence_not_qualified"
	CodeEvidenceChanged  = "evidence_changed"
	CodeLowConfidence    = "confidence_insufficient"
	CodeNotSupportedByUs = "proposal_no_longer_supported"
)

// evidenceDrift is how much more than the proposal current evidence may ask for
// before an accept is refused.
const evidenceDrift = 1.10

// Error carries a stable code with its cause.
type Error struct {
	Code  string
	Cause error
}

func (e *Error) Error() string {
	if e.Cause == nil {
		return e.Code
	}
	return e.Cause.Error()
}
func (e *Error) Unwrap() error { return e.Cause }

func failure(code string, cause error) error { return &Error{Code: code, Cause: cause} }

type Evaluator struct {
	Store   store.Store
	Plugins *plugin.Manager
	Config  *bootstrap.Config
	// TTL is the lifetime of a new proposal.
	TTL   time.Duration
	Audit *audit.Writer
}

// Result is what one evaluation of one resource produced.
type Result struct {
	Snapshot    plugin.MetricsSnapshot
	Evaluations []plugin.RecommendationEvaluation
	// Proposals are the unsaved recommendations the evaluations support.
	Proposals []store.Recommendation
}

// Assess reads current metrics and runs the algorithm. It stores nothing.
func (e *Evaluator) Assess(ctx context.Context, res resource.Resource) (Result, error) {
	var out Result
	cfg := e.Config.Recommender
	if !cfg.Enabled {
		return out, failure(CodeDisabled, errors.New("recommendation generation is disabled"))
	}
	if cfg.MetricsPluginID == "" {
		return out, failure(CodeNoMetricsPlugin, errors.New("recommender.metrics_plugin_id is not configured"))
	}
	metrics, err := e.Plugins.MetricsPlugin(cfg.MetricsPluginID, res.Type)
	if err != nil {
		return out, failure(CodeUnsupported, err)
	}
	if out.Snapshot, err = metrics.ReadMetrics(ctx, res); err != nil {
		return out, failure(CodeMetrics, err)
	}
	out.Evaluations, err = recommender.Evaluate(ctx, e.Plugins, cfg.AlgorithmPluginID, recommender.Input{Resource: res, Evidence: []plugin.MetricsSnapshot{out.Snapshot}})
	if err != nil {
		return out, failure(CodeEvaluation, err)
	}
	out.Proposals = recommender.FromEvaluation(out.Evaluations)
	return out, nil
}

// Save prices and stores the proposals, and records why others were withheld.
// A live proposal for the same change is returned rather than replaced, so that
// newer evidence alone does not discard a review.
func (e *Evaluator) Save(ctx context.Context, res resource.Resource, result Result, correlation string) ([]store.Recommendation, error) {
	if err := e.auditBlocked(ctx, res.ID, result.Evaluations, correlation); err != nil {
		return nil, failure(CodeAudit, err)
	}
	pricing := ""
	if e.Config.Pricing.Enabled {
		pricing = e.Config.Pricing.EffectivePluginID()
	}
	out := make([]store.Recommendation, 0, len(result.Proposals))
	if len(result.Proposals) == 0 {
		return out, nil
	}
	existing, err := e.Store.ListRecommendations(ctx)
	if err != nil {
		return nil, failure(CodeStore, err)
	}
	for _, rec := range result.Proposals {
		rec.ResourceID = res.ID
		rec, err := cost.Enrich(ctx, e.Plugins, pricing, res, rec)
		if err != nil {
			return nil, failure(CodePricing, err)
		}
		prepared := recommendation.Prepare(rec, res, e.TTL, time.Now())
		if i := slices.IndexFunc(existing, func(prior store.Recommendation) bool { return sameChange(prior, prepared, res, e.TTL) }); i >= 0 {
			out = append(out, existing[i])
			continue
		}
		stored, err := e.Store.CreateRecommendation(audit.WithCorrelation(ctx, correlation), prepared)
		if err != nil {
			return nil, failure(CodeStore, err)
		}
		out = append(out, stored)
	}
	return out, nil
}

// sameChange reports whether a live proposal already says what the new one does.
func sameChange(prior, next store.Recommendation, res resource.Resource, ttl time.Duration) bool {
	return recommendation.Assessable(prior.Status) && prior.ResourceID == next.ResourceID && store.StaleReason(prior, res, ttl, time.Now().UTC()) == "" &&
		prior.PluginID == next.PluginID && prior.ActionType == next.ActionType && prior.AlgorithmID == next.AlgorithmID && prior.AlgorithmVersion == next.AlgorithmVersion &&
		prior.Confidence == next.Confidence && prior.Risk == next.Risk && encoded(prior.Current) == encoded(next.Current) && encoded(prior.Proposed) == encoded(next.Proposed)
}

func encoded(value map[string]any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(raw)
}

// auditBlocked records evaluations that produced no proposal for safety reasons.
// No-op results are not blocks.
func (e *Evaluator) auditBlocked(ctx context.Context, resourceID string, evaluations []plugin.RecommendationEvaluation, correlation string) error {
	if e.Audit == nil {
		return nil
	}
	actor, ok := audit.ActorFromContext(ctx)
	if !ok {
		actor = audit.Actor{Type: "service", ID: "consize"}
	}
	for _, evaluation := range evaluations {
		if evaluation.Status != store.OutcomeBlocked && evaluation.Status != store.OutcomeInsufficient {
			continue
		}
		code := evaluation.Code
		if code == "" {
			code = "recommendation_blocked"
		}
		if _, err := e.Audit.Append(ctx, audit.Input{
			Type: "recommendation.blocked", Family: audit.FamilyRecommendation, Kind: audit.KindDecision,
			Actor: actor, Source: "evaluation", CorrelationID: correlation,
			Resource: &audit.ResourceRef{ID: resourceID},
			Result:   audit.ResultDenied, Visibility: audit.VisibilityDetail,
			ReasonCode: code, Summary: "Recommendation blocked",
			Details: map[string]any{"status": evaluation.Status, "target": evaluation.ResourceKind + ":" + evaluation.Container},
		}); err != nil {
			return err
		}
	}
	return nil
}

// Revalidate reads current evidence and refuses a proposal it no longer
// supports. The returned error is always an *Error.
func (e *Evaluator) Revalidate(ctx context.Context, rec store.Recommendation, res resource.Resource) error {
	result, err := e.Assess(ctx, res)
	if err != nil {
		return err
	}
	container, _ := rec.Proposed["container"].(string)
	kind, _ := rec.Proposed["resource"].(string)
	for _, evaluation := range result.Evaluations {
		if evaluation.Container != container || kind != "" && evaluation.ResourceKind != kind {
			continue
		}
		switch {
		case evaluation.Status == store.OutcomeInsufficient:
			return failure(CodeEvidenceStale, errors.New("current evidence does not pass the quality gates"))
		case evaluation.Code == CodeLowConfidence:
			return failure(CodeLowConfidence, errors.New("current evidence gives low confidence"))
		case evaluation.Proposal == nil:
			return failure(CodeNotSupportedByUs, fmt.Errorf("current evidence no longer supports this change: %s", evaluation.Code))
		}
		current, ok := number(evaluation.Proposal.Proposed["request"])
		accepted, known := number(rec.Proposed["request"])
		if ok && known && current > accepted*evidenceDrift {
			return failure(CodeEvidenceChanged, errors.New("current evidence asks for a larger request than proposed"))
		}
		return nil
	}
	return failure(CodeNotSupportedByUs, errors.New("current evidence has no assessment for this target"))
}

func number(value any) (float64, bool) {
	var out float64
	switch v := value.(type) {
	case float64:
		out = v
	case int64:
		out = float64(v)
	case int:
		out = float64(v)
	case interface{ Float64() (float64, error) }:
		f, err := v.Float64()
		if err != nil {
			return 0, false
		}
		out = f
	default:
		return 0, false
	}
	return out, !math.IsNaN(out) && !math.IsInf(out, 0) && out > 0
}
