package recommender

import (
	"context"
	"time"

	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

const BuiltInHeadroomAlgorithmID = "prometheus-headroom-v1"

type Input struct {
	Resource resource.Resource
	Evidence []plugin.MetricsSnapshot
}

type Engine interface {
	ID() string
	Recommend(ctx context.Context, input Input) ([]store.Recommendation, error)
}

type HeadroomRecommender struct {
	cfg bootstrap.RecommenderConfig
}

func New(cfg bootstrap.RecommenderConfig) *HeadroomRecommender {
	return &HeadroomRecommender{cfg: withDefaults(cfg)}
}

func (r *HeadroomRecommender) ID() string { return BuiltInHeadroomAlgorithmID }

func (r *HeadroomRecommender) Recommend(ctx context.Context, input Input) ([]store.Recommendation, error) {
	results, err := r.Evaluate(ctx, input, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	out := []store.Recommendation{}
	for _, result := range results {
		if result.Recommendation != nil {
			out = append(out, *result.Recommendation)
		}
	}
	if len(out) == 0 {
		return nil, &OutcomeError{Results: results}
	}
	return out, nil
}
func (r *HeadroomRecommender) RecommendOne(ctx context.Context, res resource.Resource, snapshot plugin.MetricsSnapshot) (store.Recommendation, error) {
	recs, err := r.Recommend(ctx, Input{Resource: res, Evidence: []plugin.MetricsSnapshot{snapshot}})
	if err != nil {
		return store.Recommendation{}, err
	}
	return recs[0], nil
}

func riskFor(res resource.Resource, reductionRatio float64) string {
	if res.Environment == resource.EnvProduction || res.Criticality == resource.CriticalityHigh || reductionRatio > 0.40 {
		return "medium"
	}
	return "low"
}

func withDefaults(cfg bootstrap.RecommenderConfig) bootstrap.RecommenderConfig {
	if cfg.ConfidenceProfile == "" {
		cfg.ConfidenceProfile = "standard"
	}
	if cfg.ActionType == "" {
		cfg.ActionType = "k8s.patch_resources"
	}
	if cfg.ResourceKind == "" {
		cfg.ResourceKind = "memory"
	}
	if cfg.MetricKey == "" {
		cfg.MetricKey = "memory_working_set_bytes_p95"
		if cfg.ResourceKind == "cpu" {
			cfg.MetricKey = "cpu_cores_p95"
		}
	}
	if cfg.CurrentRequestKey == "" {
		cfg.CurrentRequestKey = "memory_request_bytes"
		if cfg.ResourceKind == "cpu" {
			cfg.CurrentRequestKey = "cpu_request_millicores"
		}
	}
	if cfg.CurrentLimitKey == "" {
		cfg.CurrentLimitKey = "memory_limit_bytes"
		if cfg.ResourceKind == "cpu" {
			cfg.CurrentLimitKey = "cpu_limit_millicores"
		}
	}
	if cfg.HeadroomRatio == 0 {
		cfg.HeadroomRatio = 1.5
	}
	if cfg.MinReductionRatio == 0 {
		cfg.MinReductionRatio = 0.10
	}
	if cfg.MaxReductionRatio == 0 {
		cfg.MaxReductionRatio = 0.25
	}
	if cfg.LimitStrategy == "" {
		cfg.LimitStrategy = "preserve"
	}
	if cfg.MinimumRequest == 0 {
		cfg.MinimumRequest = 16 * 1024 * 1024
		if cfg.ResourceKind == "cpu" {
			cfg.MinimumRequest = 10
		}
	}
	if cfg.MinimumChange == 0 {
		cfg.MinimumChange = 1024 * 1024
		if cfg.ResourceKind == "cpu" {
			cfg.MinimumChange = 1
		}
	}
	if cfg.Rounding == 0 {
		cfg.Rounding = 1024 * 1024
		if cfg.ResourceKind == "cpu" {
			cfg.Rounding = 1
		}
	}
	return cfg
}

func evidenceIDs(snapshot plugin.MetricsSnapshot) []string {
	ids := make([]string, 0, len(snapshot.Records))
	for _, r := range snapshot.Records {
		ids = append(ids, r.ID)
	}
	return ids
}
