package verification

import (
	"fmt"
	"math"
	"time"

	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/pkg/evidence/quality"
	"github.com/consize-oss/consize/pkg/plugin"
)

const (
	StatusPassed       = "passed"
	StatusFailed       = "failed"
	StatusInconclusive = "inconclusive"
)

type Result struct {
	Status  string   `json:"status"`
	Reasons []string `json:"reasons"`
	// Outcome and the fields below carry the per-check detail behind Status.
	Outcome        Outcome                `json:"outcome,omitempty"`
	Checks         []CheckResult          `json:"checks,omitempty"`
	Statement      string                 `json:"statement,omitempty"`
	Rollback       *RollbackAssessment    `json:"rollback,omitempty"`
	RuleSetVersion string                 `json:"rule_set_version,omitempty"`
	RequiresReview bool                   `json:"requires_review,omitempty"`
	Before         plugin.MetricsSnapshot `json:"before"`
	After          plugin.MetricsSnapshot `json:"after"`
	CheckedAt      time.Time              `json:"checked_at"`
	Quality        []quality.Assessment   `json:"quality,omitempty"`
	Thresholds     map[string]any         `json:"thresholds"`
}

type Service struct {
	cfg bootstrap.VerificationConfig
}

func New(cfg bootstrap.VerificationConfig) *Service {
	return &Service{cfg: withDefaults(cfg)}
}

func ValidateChecks(cfg bootstrap.VerificationConfig) error {
	seen := map[string]bool{}
	for _, check := range cfg.Checks {
		if check.Signal == "" || seen[check.Signal] || (check.Statistic != "p95" && check.Statistic != "p99" && check.Statistic != "max") || (check.Mode != "absolute" && check.Mode != "ratio") || math.IsNaN(check.Threshold) || math.IsInf(check.Threshold, 0) || check.Threshold < 0 || (check.Mode == "ratio" && check.Threshold < 1) {
			return fmt.Errorf("invalid or duplicate verification check: %q", check.Signal)
		}
		seen[check.Signal] = true
	}
	return nil
}

func RequiredSignals(cfg bootstrap.VerificationConfig) []string {
	keys := []string{"memory_working_set_bytes", "cpu_cores", "restarts_30m"}
	seen := map[string]bool{}
	for _, key := range keys {
		seen[key] = true
	}
	for _, check := range cfg.Checks {
		if !seen[check.Signal] {
			keys = append(keys, check.Signal)
			seen[check.Signal] = true
		}
	}
	return keys
}

func (s *Service) Verify(before, after plugin.MetricsSnapshot) (result Result) {
	defer func() {
		result.Quality = []quality.Assessment{s.AssessQuality(before, before.CollectedAt), s.AssessQuality(after, after.CollectedAt)}
	}()
	inconclusive := func(reason string) Result {
		return Result{Status: StatusInconclusive, Outcome: OutcomeInconclusive, Reasons: []string{reason}, Before: before, After: after, CheckedAt: time.Now().UTC()}
	}
	if before.ResourceID != after.ResourceID || before.PluginID != after.PluginID || after.CollectedAt.Before(before.CollectedAt) {
		return inconclusive("baseline and after evidence identities or chronology differ")
	}
	if err := ValidateChecks(s.cfg); err != nil {
		return inconclusive(err.Error())
	}
	rules, err := RuleSetFromConfig(s.cfg)
	if err != nil {
		return inconclusive(err.Error())
	}
	// The snapshot comparison path receives an unqualified baseline, so its
	// evidence quality is gated here. Plans built with BuildPlan qualify the
	// baseline when they are created.
	var blocked []string
	for _, dimension := range s.AssessQuality(before, before.CollectedAt).Dimensions {
		if dimension.Mandatory && dimension.Status != "pass" {
			blocked = append(blocked, "baseline "+dimension.Signal+": "+dimension.Code+": "+dimension.Message)
		}
	}
	if len(blocked) > 0 {
		r := inconclusive(blocked[0])
		r.Reasons = blocked
		return r
	}
	// Workload readiness is gated separately by the execution worker, so the
	// availability rule is not evaluated on this path.
	rules.Availability.Enabled = false
	plan := adHocPlan(before, rules)
	ev := s.Evaluate(plan, Observation{After: after, WindowStart: before.CollectedAt, WindowEnd: after.CollectedAt, Now: after.CollectedAt})
	return s.resultFrom(ev, rules, before, after)
}

// VerifyPlan evaluates post-action evidence against a sealed plan, using the
// rules and baseline the plan was created with. The window starts at
// windowStart and the evidence must have been collected by now.
func (s *Service) VerifyPlan(plan Plan, before, after plugin.MetricsSnapshot, windowStart, now time.Time) Result {
	result, _ := s.EvaluatePlan(plan, before, after, windowStart, now)
	return result
}

// EvaluatePlan is VerifyPlan that also returns the evaluation behind the
// result, which a run needs to count the observation.
func (s *Service) EvaluatePlan(plan Plan, before, after plugin.MetricsSnapshot, windowStart, now time.Time) (Result, Evaluation) {
	ev := s.Evaluate(plan, Observation{After: after, WindowStart: windowStart, WindowEnd: now, Now: now})
	r := s.resultFrom(ev, plan.RuleSet, before, after)
	r.Quality = []quality.Assessment{s.AssessQuality(before, before.CollectedAt), s.AssessQuality(after, now)}
	return r, ev
}

func (s *Service) resultFrom(ev Evaluation, rules RuleSet, before, after plugin.MetricsSnapshot) Result {
	return Result{
		Status:         legacyStatus(ev.Outcome),
		Outcome:        ev.Outcome,
		Reasons:        ev.Reasons,
		Before:         before,
		After:          after,
		CheckedAt:      time.Now().UTC(),
		Checks:         ev.Checks,
		Statement:      ev.Statement,
		Rollback:       &ev.Rollback,
		RuleSetVersion: ev.RuleSetVersion,
		RequiresReview: ev.RequiresReview,
		Thresholds: map[string]any{
			"checks":                        s.cfg.Checks,
			"max_memory_p95_increase_ratio": rules.Memory.MaxRatio,
			"max_cpu_p95_increase_ratio":    rules.CPU.MaxRatio,
			"max_restart_increase":          rules.Restarts.MaxDelta,
		},
	}
}

// legacyStatus maps the richer outcome onto the three statuses the execution
// worker already understands. Warnings complete verification; every outcome
// that lacks a trustworthy comparison stays inconclusive so the worker retries.
func legacyStatus(o Outcome) string {
	switch o {
	case OutcomePassed, OutcomeWarning:
		return StatusPassed
	case OutcomeFailed:
		return StatusFailed
	}
	return StatusInconclusive
}

// adHocPlan wraps an unqualified baseline for the snapshot-comparison path.
// The baseline was qualified when the action was submitted.
func adHocPlan(before plugin.MetricsSnapshot, rules RuleSet) Plan {
	values := map[string]float64{}
	units := map[string]string{}
	for _, key := range requiredKeys(rules) {
		if v, ok := numericSignal(before, key); ok {
			values[key] = v
		}
	}
	for _, record := range before.Records {
		if record.Unit != "" {
			units[record.Signal] = record.Unit
		}
	}
	p := Plan{
		ModelVersion:    ModelVersion,
		State:           PlanActive,
		ResourceID:      before.ResourceID,
		MetricsPluginID: before.PluginID,
		QueryVersions:   QueryVersions(before),
		RuleSet:         rules,
		RuleSetDigest:   rules.Digest(),
		Baseline:        Baseline{ResourceID: before.ResourceID, PluginID: before.PluginID, CollectedAt: before.CollectedAt, Window: before.Window, Values: values, Units: units},
		CreatedAt:       before.CollectedAt,
	}
	p.Digest = p.computeDigest()
	return p
}

func withDefaults(cfg bootstrap.VerificationConfig) bootstrap.VerificationConfig {
	if cfg.MaxMemoryP95IncreaseRatio == 0 {
		cfg.MaxMemoryP95IncreaseRatio = 1.25
	}
	if cfg.MaxCPUP95IncreaseRatio == 0 {
		cfg.MaxCPUP95IncreaseRatio = 1.50
	}
	if cfg.MaxRestartIncrease == 0 {
		cfg.MaxRestartIncrease = 0
	}
	return cfg
}

func numericSignal(snapshot plugin.MetricsSnapshot, key string) (float64, bool) {
	v, ok := snapshot.Signals[key]
	if !ok {
		return 0, false
	}
	switch t := v.(type) {
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case float64:
		return t, true
	case jsonNumber:
		n, err := t.Float64()
		return n, err == nil
	default:
		return 0, false
	}
}

type jsonNumber interface {
	Float64() (float64, error)
}

func (s *Service) AssessQuality(snapshot plugin.MetricsSnapshot, at time.Time) quality.Assessment {
	thresholds, err := quality.Resolve(s.cfg.Quality, quality.Verification, false, false)
	if err != nil {
		return quality.Assess(quality.Input{Invalid: true}, quality.Verification, thresholds, at)
	}
	signals := []quality.Signal{}
	for _, key := range RequiredSignals(s.cfg) {
		statistic := "p95"
		unit := "count"
		switch key {
		case "memory_working_set_bytes":
			unit = "bytes"
		case "cpu_cores":
			unit = "cores"
		case "restarts_30m":
			statistic = "max"
		case "cpu_throttling_ratio", "error_rate":
			unit = "ratio"
		case "latency_seconds":
			unit = "seconds"
		}
		for _, check := range s.cfg.Checks {
			if check.Signal == key {
				statistic = check.Statistic
				if check.Unit != "" {
					unit = check.Unit
				}
			}
		}
		signals = append(signals, quality.Signal{Name: key + "_" + statistic, Unit: unit})
	}
	if s.cfg.MetricsPluginID != "" && snapshot.PluginID != s.cfg.MetricsPluginID {
		snapshot.Records = nil
	}
	return snapshot.AssessQuality(signals, quality.Verification, thresholds, at)
}
