package verification

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/consize-oss/consize/internal/bootstrap"
)

// RuleSetVersion identifies the semantics of the built-in rules. A change to
// how a rule is evaluated must bump it.
const RuleSetVersion = "consize.verification.rules/v1"

// Warning policies decide what a warning (an advisory check that did not pass)
// means for completion.
const (
	WarningComplete = "complete"
	WarningReview   = "review"
)

// Conservative OSS defaults.
const (
	DefaultMemoryRatio     = 1.25
	DefaultCPURatio        = 1.50
	DefaultMinWindow       = 5 * time.Minute
	DefaultQueryStep       = time.Minute
	DefaultVerifyTimeout   = 10 * time.Minute
	DefaultMinAvailable    = 1.0
	DefaultConsecutivePass = 1
	DefaultConsecutiveFail = 1
	DefaultMaxBaselineAge  = time.Hour
)

// Hard bounds. Rule configuration is bounded so a typo cannot disable a check
// or make verification run forever.
const (
	maxRatio          = 1000.0
	maxRestartDelta   = 10000.0
	maxWarmUp         = 24 * time.Hour
	maxWindow         = 7 * 24 * time.Hour
	minQueryStep      = 15 * time.Second
	maxQueryStep      = time.Hour
	maxConsecutive    = 10
	maxDeadline       = 30 * 24 * time.Hour
	minBaselineAge    = time.Minute
	maxBaselineAge    = 24 * time.Hour
	maxSignalChecks   = 32
	minMinWindow      = time.Minute
	maxAbsoluteLimit  = 1e18
	maxCheckSignalLen = 128
)

// IncreaseLimit bounds how far a p95 value may rise over its baseline. Both
// limits apply: exceeding either one fails the check.
type IncreaseLimit struct {
	MaxRatio    float64  `json:"max_ratio"`
	MaxIncrease *float64 `json:"max_increase,omitempty"`
	Severity    Severity `json:"severity"`
}

// RestartLimit bounds new container restarts observed in the window.
type RestartLimit struct {
	MaxDelta float64  `json:"max_delta"`
	Severity Severity `json:"severity"`
}

// AvailabilityRule bounds workload availability and rollout health.
type AvailabilityRule struct {
	// Enabled turns the rule on. It evaluates a WorkloadObservation supplied by
	// the execution layer; without one the check reports unavailable.
	Enabled               bool     `json:"enabled"`
	MinAvailableRatio     float64  `json:"min_available_ratio"`
	RequireRolloutSettled bool     `json:"require_rollout_settled"`
	Severity              Severity `json:"severity"`
}

// SignalRule is a configured threshold on one signal.
type SignalRule struct {
	Signal    string   `json:"signal"`
	Statistic string   `json:"statistic"`
	Mode      string   `json:"mode"`
	Threshold float64  `json:"threshold"`
	Unit      string   `json:"unit,omitempty"`
	Severity  Severity `json:"severity"`
}

// Schedule controls when evidence is trusted and when a run must conclude.
type Schedule struct {
	WarmUp          time.Duration `json:"warm_up"`
	MinWindow       time.Duration `json:"min_window"`
	QueryStep       time.Duration `json:"query_step"`
	ConsecutivePass int           `json:"consecutive_pass"`
	ConsecutiveFail int           `json:"consecutive_fail"`
	MaxDeadline     time.Duration `json:"max_deadline"`
	MaxBaselineAge  time.Duration `json:"max_baseline_age"`
}

// RollbackPolicy states which conclusions make an action eligible for
// rollback. It is advisory input to the execution layer.
type RollbackPolicy struct {
	OnFailure bool `json:"on_failure"`
	OnTimeout bool `json:"on_timeout"`
}

// RuleSet is the complete, effective verification configuration used by a
// plan. It is part of the plan digest, so the exact rules behind every result
// can be reproduced.
type RuleSet struct {
	Version        string           `json:"version"`
	Memory         IncreaseLimit    `json:"memory"`
	CPU            IncreaseLimit    `json:"cpu"`
	Restarts       RestartLimit     `json:"restarts"`
	Availability   AvailabilityRule `json:"availability"`
	Signals        []SignalRule     `json:"signals,omitempty"`
	Schedule       Schedule         `json:"schedule"`
	WarningPolicy  string           `json:"warning_policy"`
	Rollback       RollbackPolicy   `json:"rollback"`
	MetricsPlugin  string           `json:"metrics_plugin_id,omitempty"`
	QualityProfile string           `json:"quality_profile,omitempty"`
}

// DefaultRuleSet returns the conservative OSS defaults.
func DefaultRuleSet() RuleSet {
	return RuleSet{
		Version:       RuleSetVersion,
		Memory:        IncreaseLimit{MaxRatio: DefaultMemoryRatio, Severity: SeverityMandatory},
		CPU:           IncreaseLimit{MaxRatio: DefaultCPURatio, Severity: SeverityMandatory},
		Restarts:      RestartLimit{MaxDelta: 0, Severity: SeverityMandatory},
		Availability:  AvailabilityRule{Enabled: true, MinAvailableRatio: DefaultMinAvailable, RequireRolloutSettled: true, Severity: SeverityMandatory},
		Schedule:      Schedule{MinWindow: DefaultMinWindow, QueryStep: DefaultQueryStep, ConsecutivePass: DefaultConsecutivePass, ConsecutiveFail: DefaultConsecutiveFail, MaxDeadline: DefaultMinWindow + DefaultVerifyTimeout, MaxBaselineAge: DefaultMaxBaselineAge},
		WarningPolicy: WarningReview,
	}
}

// RuleSetFromConfig derives the effective rules from local configuration,
// filling omitted values with conservative defaults. Contradictory or unsafe
// values are rejected instead of corrected.
func RuleSetFromConfig(cfg bootstrap.VerificationConfig) (RuleSet, error) {
	r := DefaultRuleSet()
	r.MetricsPlugin = cfg.MetricsPluginID
	r.Rollback = RollbackPolicy{OnFailure: cfg.RollbackOnFailure, OnTimeout: cfg.RollbackOnTimeout}
	if cfg.MaxMemoryP95IncreaseRatio != 0 {
		r.Memory.MaxRatio = cfg.MaxMemoryP95IncreaseRatio
	}
	if cfg.MaxCPUP95IncreaseRatio != 0 {
		r.CPU.MaxRatio = cfg.MaxCPUP95IncreaseRatio
	}
	if cfg.MaxMemoryP95IncreaseBytes != nil {
		v := *cfg.MaxMemoryP95IncreaseBytes
		r.Memory.MaxIncrease = &v
	}
	if cfg.MaxCPUP95IncreaseCores != nil {
		v := *cfg.MaxCPUP95IncreaseCores
		r.CPU.MaxIncrease = &v
	}
	r.Restarts.MaxDelta = cfg.MaxRestartIncrease
	if cfg.MinAvailableRatio != nil {
		r.Availability.MinAvailableRatio = *cfg.MinAvailableRatio
	}
	if cfg.WarningPolicy != "" {
		r.WarningPolicy = cfg.WarningPolicy
	}
	if cfg.ConsecutivePass != 0 {
		r.Schedule.ConsecutivePass = cfg.ConsecutivePass
	}
	if cfg.ConsecutiveFail != 0 {
		r.Schedule.ConsecutiveFail = cfg.ConsecutiveFail
	}
	for _, spec := range []struct {
		name  string
		raw   string
		field *time.Duration
	}{
		{"wait", cfg.Wait, &r.Schedule.MinWindow},
		{"warm_up", cfg.WarmUp, &r.Schedule.WarmUp},
		{"query_step", cfg.QueryStep, &r.Schedule.QueryStep},
	} {
		if spec.raw == "" {
			continue
		}
		d, err := time.ParseDuration(spec.raw)
		if err != nil {
			return RuleSet{}, fmt.Errorf("verification %s is not a duration", spec.name)
		}
		*spec.field = d
	}
	timeout := DefaultVerifyTimeout
	if cfg.Timeout != "" {
		d, err := time.ParseDuration(cfg.Timeout)
		if err != nil {
			return RuleSet{}, errors.New("verification timeout is not a duration")
		}
		timeout = d
	}
	// The deadline covers the warm-up and minimum window plus the allowed time
	// to collect usable evidence.
	r.Schedule.MaxDeadline = r.Schedule.WarmUp + r.Schedule.MinWindow + timeout
	for _, check := range cfg.Checks {
		r.Signals = append(r.Signals, SignalRule{Signal: check.Signal, Statistic: check.Statistic, Mode: check.Mode, Threshold: check.Threshold, Unit: check.Unit, Severity: SeverityMandatory})
	}
	for _, name := range cfg.AdvisoryChecks {
		if !r.markAdvisory(name) {
			return RuleSet{}, fmt.Errorf("advisory check %q is not a known check", name)
		}
	}
	return r, r.Validate()
}

// markAdvisory demotes one check by kind (memory_p95, cpu_p95, restarts,
// availability) or by "signal/statistic" for a configured signal check. The
// evidence-quality check is always mandatory.
func (r *RuleSet) markAdvisory(name string) bool {
	switch CheckKind(name) {
	case CheckMemoryP95:
		r.Memory.Severity = SeverityAdvisory
		return true
	case CheckCPUP95:
		r.CPU.Severity = SeverityAdvisory
		return true
	case CheckRestarts:
		r.Restarts.Severity = SeverityAdvisory
		return true
	case CheckAvailability:
		r.Availability.Severity = SeverityAdvisory
		return true
	}
	for i := range r.Signals {
		if r.Signals[i].Signal+"/"+r.Signals[i].Statistic == name {
			r.Signals[i].Severity = SeverityAdvisory
			return true
		}
	}
	return false
}

// Validate rejects unbounded, contradictory or unsafe configuration.
func (r RuleSet) Validate() error {
	if r.Version != RuleSetVersion {
		return fmt.Errorf("unsupported verification rule set version %q", r.Version)
	}
	for name, limit := range map[string]IncreaseLimit{"memory": r.Memory, "cpu": r.CPU} {
		if !finite(limit.MaxRatio) || limit.MaxRatio < 1 || limit.MaxRatio > maxRatio {
			return fmt.Errorf("%s max ratio must be between 1 and %g", name, maxRatio)
		}
		if limit.MaxIncrease != nil && (!finite(*limit.MaxIncrease) || *limit.MaxIncrease < 0 || *limit.MaxIncrease > maxAbsoluteLimit) {
			return fmt.Errorf("%s max increase must be a finite non-negative number", name)
		}
		if err := validSeverity(limit.Severity); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	if !finite(r.Restarts.MaxDelta) || r.Restarts.MaxDelta < 0 || r.Restarts.MaxDelta > maxRestartDelta {
		return fmt.Errorf("restart delta must be between 0 and %g", maxRestartDelta)
	}
	if err := validSeverity(r.Restarts.Severity); err != nil {
		return fmt.Errorf("restarts: %w", err)
	}
	if r.Availability.Enabled {
		if !finite(r.Availability.MinAvailableRatio) || r.Availability.MinAvailableRatio <= 0 || r.Availability.MinAvailableRatio > 1 {
			return errors.New("minimum available ratio must be greater than 0 and at most 1")
		}
		if err := validSeverity(r.Availability.Severity); err != nil {
			return fmt.Errorf("availability: %w", err)
		}
	}
	if len(r.Signals) > maxSignalChecks {
		return fmt.Errorf("at most %d signal checks are supported", maxSignalChecks)
	}
	seen := map[string]bool{}
	for _, rule := range r.Signals {
		id := rule.Signal + "/" + rule.Statistic
		if rule.Signal == "" || len(rule.Signal) > maxCheckSignalLen || seen[id] {
			return fmt.Errorf("invalid or duplicate verification check: %q", rule.Signal)
		}
		seen[id] = true
		if rule.Statistic != "p95" && rule.Statistic != "p99" && rule.Statistic != "max" {
			return fmt.Errorf("verification check %q has unsupported statistic %q", rule.Signal, rule.Statistic)
		}
		if rule.Mode != "absolute" && rule.Mode != "ratio" {
			return fmt.Errorf("verification check %q has unsupported mode %q", rule.Signal, rule.Mode)
		}
		if !finite(rule.Threshold) || rule.Threshold < 0 || rule.Threshold > maxAbsoluteLimit || (rule.Mode == "ratio" && (rule.Threshold < 1 || rule.Threshold > maxRatio)) {
			return fmt.Errorf("verification check %q has an unsafe threshold", rule.Signal)
		}
		if err := validSeverity(rule.Severity); err != nil {
			return fmt.Errorf("verification check %q: %w", rule.Signal, err)
		}
	}
	if r.WarningPolicy != WarningComplete && r.WarningPolicy != WarningReview {
		return fmt.Errorf("warning policy must be %q or %q", WarningComplete, WarningReview)
	}
	if !r.hasMandatory() {
		return errors.New("at least one mandatory check is required; advisory checks alone cannot verify an action")
	}
	s := r.Schedule
	switch {
	case s.WarmUp < 0 || s.WarmUp > maxWarmUp:
		return fmt.Errorf("warm-up must be between 0 and %s", maxWarmUp)
	case s.MinWindow < minMinWindow || s.MinWindow > maxWindow:
		return fmt.Errorf("minimum window must be between %s and %s", minMinWindow, maxWindow)
	case s.QueryStep < minQueryStep || s.QueryStep > maxQueryStep:
		return fmt.Errorf("query step must be between %s and %s", minQueryStep, maxQueryStep)
	case s.QueryStep > s.MinWindow:
		return errors.New("query step cannot be longer than the minimum window")
	case s.ConsecutivePass < 1 || s.ConsecutivePass > maxConsecutive || s.ConsecutiveFail < 1 || s.ConsecutiveFail > maxConsecutive:
		return fmt.Errorf("consecutive pass and fail counts must be between 1 and %d", maxConsecutive)
	case s.MaxBaselineAge < minBaselineAge || s.MaxBaselineAge > maxBaselineAge:
		return fmt.Errorf("maximum baseline age must be between %s and %s", minBaselineAge, maxBaselineAge)
	case s.MaxDeadline <= 0 || s.MaxDeadline > maxDeadline:
		return fmt.Errorf("deadline must be positive and at most %s", maxDeadline)
	case s.MaxDeadline < s.WarmUp+s.MinWindow:
		return errors.New("deadline is shorter than the warm-up plus the minimum window, so verification could never conclude")
	case time.Duration(s.ConsecutivePass)*s.QueryStep > s.MaxDeadline-s.WarmUp:
		return errors.New("deadline is too short to collect the required consecutive passing results")
	}
	return nil
}

func (r RuleSet) hasMandatory() bool {
	if r.Memory.Severity == SeverityMandatory || r.CPU.Severity == SeverityMandatory || r.Restarts.Severity == SeverityMandatory || (r.Availability.Enabled && r.Availability.Severity == SeverityMandatory) {
		return true
	}
	for _, rule := range r.Signals {
		if rule.Severity == SeverityMandatory {
			return true
		}
	}
	return false
}

// Digest is a stable identity for the effective rules.
func (r RuleSet) Digest() string {
	raw, _ := json.Marshal(r)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Requirements are verification rules demanded by policy. They can only make a
// rule set stricter.
type Requirements struct {
	MinWindow       time.Duration
	MaxMemoryRatio  float64
	MaxCPURatio     float64
	MaxRestartDelta *float64
	ConsecutivePass int
	MandatoryKinds  []CheckKind
}

// Tighten returns the rule set with policy requirements applied. A requirement
// never relaxes a stricter local value.
func (r RuleSet) Tighten(req Requirements) (RuleSet, error) {
	out := r
	out.Signals = append([]SignalRule(nil), r.Signals...)
	if req.MinWindow > out.Schedule.MinWindow {
		out.Schedule.MinWindow = req.MinWindow
		if out.Schedule.MaxDeadline < out.Schedule.WarmUp+out.Schedule.MinWindow {
			out.Schedule.MaxDeadline = out.Schedule.WarmUp + out.Schedule.MinWindow + DefaultVerifyTimeout
		}
	}
	if req.MaxMemoryRatio != 0 && req.MaxMemoryRatio < out.Memory.MaxRatio {
		out.Memory.MaxRatio = req.MaxMemoryRatio
	}
	if req.MaxCPURatio != 0 && req.MaxCPURatio < out.CPU.MaxRatio {
		out.CPU.MaxRatio = req.MaxCPURatio
	}
	if req.MaxRestartDelta != nil && *req.MaxRestartDelta < out.Restarts.MaxDelta {
		out.Restarts.MaxDelta = *req.MaxRestartDelta
	}
	if req.ConsecutivePass > out.Schedule.ConsecutivePass {
		out.Schedule.ConsecutivePass = req.ConsecutivePass
	}
	for _, kind := range req.MandatoryKinds {
		switch kind {
		case CheckMemoryP95:
			out.Memory.Severity = SeverityMandatory
		case CheckCPUP95:
			out.CPU.Severity = SeverityMandatory
		case CheckRestarts:
			out.Restarts.Severity = SeverityMandatory
		case CheckAvailability:
			out.Availability.Severity = SeverityMandatory
		case CheckEvidenceQuality:
		default:
			return RuleSet{}, fmt.Errorf("policy cannot require unsupported check kind %q", kind)
		}
	}
	return out, out.Validate()
}

// ValidateConfig checks the verification section of local configuration.
func ValidateConfig(cfg bootstrap.VerificationConfig) error {
	if err := ValidateChecks(cfg); err != nil {
		return err
	}
	_, err := RuleSetFromConfig(cfg)
	return err
}

func validSeverity(s Severity) error {
	if s != SeverityMandatory && s != SeverityAdvisory {
		return fmt.Errorf("severity must be %q or %q", SeverityMandatory, SeverityAdvisory)
	}
	return nil
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
