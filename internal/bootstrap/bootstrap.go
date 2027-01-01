package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/email"
	"github.com/consize-oss/consize/pkg/evidence/quality"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/plugin/marketplace"
	"github.com/consize-oss/consize/pkg/plugins/kubernetes"
	"github.com/consize-oss/consize/pkg/plugins/pricing"
	"github.com/consize-oss/consize/pkg/plugins/prometheus"
)

type Config struct {
	PluginInstances []plugin.InstanceConfig      `json:"plugin_instances,omitempty"`
	PluginSecretEnv map[string]string            `json:"plugin_secret_env,omitempty"`
	Discovery       DiscoveryScheduleConfig      `json:"discovery,omitempty"`
	Collection      CollectionConfig             `json:"collection,omitempty"`
	Worker          WorkerConfig                 `json:"worker,omitempty"`
	ExternalPlugins []marketplace.ExternalConfig `json:"external_plugins,omitempty"`
	AllowedOrigins  []string                     `json:"allowed_origins"`
	DatabaseURL     string                       `json:"database_url,omitempty"`
	StatePath       string                       `json:"state_path"`
	Kubernetes      KubernetesConfig             `json:"kubernetes"`
	Prometheus      PrometheusConfig             `json:"prometheus"`
	Recommender     RecommenderConfig            `json:"recommender"`
	Verification    VerificationConfig           `json:"verification"`
	Audit           AuditConfig                  `json:"audit"`
	Auth            auth.Config                  `json:"auth"`
	Email           email.Config                 `json:"email,omitzero"`
	Policy          PolicyConfig                 `json:"policy,omitempty"`
	Pricing         PricingConfig                `json:"pricing"`
	Preflight       PreflightConfig              `json:"preflight,omitempty"`
}

// PreflightConfig bounds how long a passed preflight report stays valid.
type PreflightConfig struct {
	TTL string `json:"ttl,omitempty"`
}

// Duration returns the configured lifetime, or zero for the default. A report
// must outlast one dispatch and must not outlive the job that carries it.
func (c PreflightConfig) Duration() (time.Duration, error) {
	if c.TTL == "" {
		return 0, nil
	}
	ttl, err := time.ParseDuration(c.TTL)
	if err != nil || ttl < 30*time.Second || ttl > 10*time.Minute {
		return 0, errors.New("preflight ttl must be between 30s and 10m")
	}
	return ttl, nil
}

// PolicyConfig selects a local policy file. Empty uses the built-in policy.
type PolicyConfig struct {
	Path string `json:"path,omitempty"`
}

// WorkerConfig bounds orchestration work; verification policy remains independent.
type WorkerConfig struct {
	PollInterval      string `json:"poll_interval,omitempty"`
	LeaseDuration     string `json:"lease_duration,omitempty"`
	HeartbeatInterval string `json:"heartbeat_interval,omitempty"`
	StepTimeout       string `json:"step_timeout,omitempty"`
	MaxAttempts       int    `json:"max_attempts,omitempty"`
	MaxJobsPerTick    int    `json:"max_jobs_per_tick,omitempty"`
}

type PricingConfig struct {
	Enabled          bool    `json:"enabled"`
	PluginID         string  `json:"plugin_id,omitempty"`
	Currency         string  `json:"currency"`
	Source           string  `json:"source"`
	MemoryGiBMonthly float64 `json:"memory_gib_monthly"`
	CPUCoreMonthly   float64 `json:"cpu_core_monthly"`
}

func (c PricingConfig) EffectivePluginID() string {
	if c.PluginID != "" {
		return c.PluginID
	}
	return pricing.ID
}

type KubernetesConfig struct {
	WriteAuth     *kubernetes.WriteAuthConfig     `json:"write_auth,omitempty"`
	DiscoveryAuth *kubernetes.DiscoveryAuthConfig `json:"discovery_auth,omitempty"`
	Context       string                          `json:"context,omitempty"`
	Discovery     kubernetes.DiscoveryConfig      `json:"discovery,omitempty"`
	Enabled       bool                            `json:"enabled"`
	Kubeconfig    string                          `json:"kubeconfig"`
	ClusterID     string                          `json:"cluster_id"`
	Location      string                          `json:"location"`
	// RecentChangeWindow keeps a recently rolled or scaled Deployment
	// ineligible for this long. Empty means 10m.
	RecentChangeWindow string `json:"recent_change_window,omitempty"`
}

type PrometheusConfig struct {
	SourceScrapeIntervals  map[string]string          `json:"source_scrape_intervals,omitempty"`
	SourceTimestampQueries map[string]string          `json:"source_timestamp_queries,omitempty"`
	SourceScrapeInterval   string                     `json:"source_scrape_interval,omitempty"`
	Percentile             int                        `json:"percentile,omitempty"`
	MinimumSamples         int                        `json:"minimum_samples,omitempty"`
	Mapping                prometheus.MappingConfig   `json:"mapping,omitempty"`
	Transport              prometheus.TransportConfig `json:"transport,omitempty"`
	Enabled                bool                       `json:"enabled"`
	BaseURL                string                     `json:"base_url"`
	Window                 string                     `json:"window"`
	Step                   string                     `json:"step"`
	Queries                map[string]string          `json:"queries"`
	Units                  map[string]string          `json:"units"`
}

type HeadroomBounds struct {
	MinimumRequest    int64 `json:"minimum_request,omitempty"`
	MinimumChange     int64 `json:"minimum_change,omitempty"`
	Rounding          int64 `json:"rounding,omitempty"`
	NoChangeTolerance int64 `json:"no_change_tolerance,omitempty"`
}
type RecommenderConfig struct {
	Bounds            map[string]HeadroomBounds `json:"bounds,omitempty"`
	ResourceKinds     []string                  `json:"resource_kinds,omitempty"`
	MinimumRequest    int64                     `json:"minimum_request,omitempty"`
	MinimumChange     int64                     `json:"minimum_change,omitempty"`
	Rounding          int64                     `json:"rounding,omitempty"`
	NoChangeTolerance int64                     `json:"no_change_tolerance,omitempty"`
	LimitStrategy     string                    `json:"limit_strategy,omitempty"`
	AlgorithmPluginID string                    `json:"algorithm_plugin_id,omitempty"`
	Quality           quality.Config            `json:"quality,omitempty"`
	ConfidenceProfile string                    `json:"confidence_profile,omitempty"`
	Enabled           bool                      `json:"enabled"`
	MetricsPluginID   string                    `json:"metrics_plugin_id"`
	ActionPluginID    string                    `json:"action_plugin_id"`
	ActionType        string                    `json:"action_type"`
	ResourceKind      string                    `json:"resource_kind"`
	MetricKey         string                    `json:"metric_key"`
	CurrentRequestKey string                    `json:"current_request_key"`
	CurrentLimitKey   string                    `json:"current_limit_key"`
	HeadroomRatio     float64                   `json:"headroom_ratio"`
	MinReductionRatio float64                   `json:"min_reduction_ratio"`
	MaxReductionRatio float64                   `json:"max_reduction_ratio"`
	// RecommendationTTL bounds how long a proposal stays actionable.
	RecommendationTTL string `json:"recommendation_ttl,omitempty"`
	// Evaluation schedules background evaluation runs.
	Evaluation EvaluationConfig `json:"evaluation,omitempty"`
}

type EvaluationConfig struct {
	Enabled      bool   `json:"enabled"`
	Interval     string `json:"interval,omitempty"`
	MaxResources int    `json:"max_resources,omitempty"`
}

// EvaluationSettings is the validated form of EvaluationConfig.
type EvaluationSettings struct {
	Enabled      bool
	Interval     time.Duration
	MaxResources int
}

// EvaluationSettings defaults to an hourly schedule and 100 resources a run.
func (c RecommenderConfig) EvaluationSettings() (EvaluationSettings, error) {
	out := EvaluationSettings{Enabled: c.Evaluation.Enabled, Interval: time.Hour, MaxResources: 100}
	if c.Evaluation.Interval != "" {
		value, err := time.ParseDuration(c.Evaluation.Interval)
		if err != nil || value < time.Minute || value > 24*time.Hour {
			return out, fmt.Errorf("recommender.evaluation.interval must be a duration between 1m and 24h")
		}
		out.Interval = value
	}
	if c.Evaluation.MaxResources != 0 {
		// The upper bound matches what one stored run can hold.
		if c.Evaluation.MaxResources < 1 || c.Evaluation.MaxResources > 500 {
			return out, fmt.Errorf("recommender.evaluation.max_resources must be between 1 and 500")
		}
		out.MaxResources = c.Evaluation.MaxResources
	}
	return out, nil
}

// DefaultRecommendationTTL applies when recommendation_ttl is not set.
const DefaultRecommendationTTL = 24 * time.Hour

// TTL returns the validated proposal lifetime, between one minute and 30 days.
func (c RecommenderConfig) TTL() (time.Duration, error) {
	if c.RecommendationTTL == "" {
		return DefaultRecommendationTTL, nil
	}
	value, err := time.ParseDuration(c.RecommendationTTL)
	if err != nil || value < time.Minute || value > 30*24*time.Hour {
		return 0, fmt.Errorf("recommender.recommendation_ttl must be a duration between 1m and 720h")
	}
	return value, nil
}

type VerificationConfig struct {
	Quality                   quality.Config      `json:"quality,omitempty"`
	Checks                    []VerificationCheck `json:"checks,omitempty"`
	RollbackOnFailure         bool                `json:"rollback_on_failure"`
	RollbackOnTimeout         bool                `json:"rollback_on_timeout"`
	Timeout                   string              `json:"timeout"`
	Isolation                 string              `json:"isolation"`
	Enabled                   bool                `json:"enabled"`
	MetricsPluginID           string              `json:"metrics_plugin_id"`
	Wait                      string              `json:"wait"`
	MaxRestartIncrease        float64             `json:"max_restart_increase"`
	MaxMemoryP95IncreaseRatio float64             `json:"max_memory_p95_increase_ratio"`
	MaxCPUP95IncreaseRatio    float64             `json:"max_cpu_p95_increase_ratio"`

	// Optional rule settings. Omitted values use conservative defaults; see
	// docs/reference/verification.md.
	MaxMemoryP95IncreaseBytes *float64 `json:"max_memory_p95_increase_bytes,omitempty"`
	MaxCPUP95IncreaseCores    *float64 `json:"max_cpu_p95_increase_cores,omitempty"`
	MinAvailableRatio         *float64 `json:"min_available_ratio,omitempty"`
	WarmUp                    string   `json:"warm_up,omitempty"`
	QueryStep                 string   `json:"query_step,omitempty"`
	ConsecutivePass           int      `json:"consecutive_pass,omitempty"`
	ConsecutiveFail           int      `json:"consecutive_fail,omitempty"`
	WarningPolicy             string   `json:"warning_policy,omitempty"` // complete or review
	AdvisoryChecks            []string `json:"advisory_checks,omitempty"`
}

// VerificationCheck binds a plugin signal to an explicit safety threshold.
type VerificationCheck struct {
	Unit      string  `json:"unit,omitempty"`
	Signal    string  `json:"signal"`
	Statistic string  `json:"statistic"` // p95, p99 or max
	Mode      string  `json:"mode"`      // absolute or ratio
	Threshold float64 `json:"threshold"`
}

type AuditConfig struct {
	Path string `json:"path"`
}

func RegisterConfiguredPlugins(ctx context.Context, m *plugin.Manager, cfg Config) error {
	if cfg.Recommender.ConfidenceProfile != "" && cfg.Recommender.ConfidenceProfile != "standard" && cfg.Recommender.ConfidenceProfile != "lab" {
		return fmt.Errorf("confidence_profile must be standard or lab")
	}
	for _, external := range cfg.ExternalPlugins {
		if err := marketplace.Register(m, external); err != nil {
			return fmt.Errorf("configure external plugin: %w", err)
		}
	}
	if cfg.Pricing.Enabled && cfg.Pricing.EffectivePluginID() != pricing.ID {
		return fmt.Errorf("pricing plugin_id must be %q", pricing.ID)
	}

	if err := registerInstances(ctx, m, cfg); err != nil {
		return err
	}
	return ValidateCapabilities(m, cfg)
}

func parseOptionalDuration(raw string) (time.Duration, error) {
	if raw == "" {
		return 0, nil
	}
	return time.ParseDuration(raw)
}

type CollectionConfig struct {
	Enabled        bool   `json:"enabled"`
	PluginID       string `json:"plugin_id,omitempty"`
	Interval       string `json:"interval,omitempty"`
	Window         string `json:"window,omitempty"`
	PollInterval   string `json:"poll_interval,omitempty"`
	Timeout        string `json:"timeout,omitempty"`
	Retention      string `json:"retention,omitempty"`
	MaxAttempts    int    `json:"max_attempts,omitempty"`
	MaxJobsPerTick int    `json:"max_jobs_per_tick,omitempty"`
}

type DiscoveryScheduleConfig struct {
	Enabled        bool   `json:"enabled"`
	Interval       string `json:"interval,omitempty"`
	PollInterval   string `json:"poll_interval,omitempty"`
	Timeout        string `json:"timeout,omitempty"`
	StaleAfter     string `json:"stale_after,omitempty"`
	TombstoneAfter string `json:"tombstone_after,omitempty"`
	MaxAttempts    int    `json:"max_attempts,omitempty"`
	MaxRunsPerTick int    `json:"max_runs_per_tick,omitempty"`
}
