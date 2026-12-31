package plugin

import (
	"context"
	"time"

	"github.com/consize-oss/consize/pkg/evidence"
	"github.com/consize-oss/consize/pkg/resource"
)

const (
	CategoryAction     = "action"
	CategoryDataSource = "data_source"
	CategoryMetrics    = "metrics"
	CategoryCost       = "cost"
	CategoryAlgorithm  = "algorithm"
)

const (
	CapabilityActionPlan       = "action.plan"
	CapabilityActionExecute    = "action.execute"
	CapabilityActionPreflight  = "action.preflight"
	CapabilityMetricsRead      = "metrics.read"
	CapabilityCostRead         = "cost.read"
	CapabilityResourceDiscover = "resource.discover"
	// CapabilityActionPatch declares that an action plugin changes resource
	// quantities exactly as parameters.patch describes and nothing else, so
	// policy can check the change before it is planned.
	CapabilityActionPatch = "action.parameter_patch"
)

type Manifest struct {
	DataVersion             string           `json:"data_version,omitempty"`
	Runtime                 *RuntimeManifest `json:"runtime,omitempty"`
	ID                      string           `json:"id"`
	DisplayName             string           `json:"display_name"`
	Version                 string           `json:"version"`
	Category                string           `json:"category"`
	SupportedResourceTypes  []string         `json:"supported_resource_types"`
	SupportedActionTypes    []string         `json:"supported_action_types"`
	Capabilities            []string         `json:"capabilities"`
	CanMutateInfrastructure bool             `json:"can_mutate_infrastructure"`
	RequiresApproval        bool             `json:"requires_approval"`
}

type Health struct {
	Ready     *bool          `json:"ready,omitempty"`
	Details   map[string]any `json:"details,omitempty"`
	Status    string         `json:"status"`
	Message   string         `json:"message"`
	CheckedAt time.Time      `json:"checked_at"`
}

type Plugin interface {
	ID() string
	Manifest() Manifest
	Health(ctx context.Context) Health
}

type ActionInput struct {
	Resource   resource.Resource `json:"resource"`
	ActionType string            `json:"action_type"`
	Mode       string            `json:"mode"`
	Actor      string            `json:"actor"`
	Parameters map[string]any    `json:"parameters"`
}

// ExecutionEnvelope carries workflow intent and ownership; providers still must reconcile uncertain writes.
type ExecutionEnvelope struct {
	DispatchID string    `json:"dispatch_id"`
	PlanDigest string    `json:"plan_digest"`
	LeaseEpoch uint64    `json:"attempt_token"`
	LeaseUntil time.Time `json:"lease_until"`
}

type ResourceScope struct {
	Provider   string `json:"provider"`
	Account    string `json:"account"`
	Location   string `json:"location"`
	ResourceID string `json:"resource_id"`
}
type ActionPlan struct {
	ResourceScope *ResourceScope     `json:"resource_scope,omitempty"`
	Runtime       *Provenance        `json:"runtime,omitempty"`
	Execution     *ExecutionEnvelope `json:"execution,omitempty"`

	Preflight            []PreflightCheck `json:"preflight,omitempty"`
	PluginArtifactDigest string           `json:"plugin_artifact_digest,omitempty"`
	PluginVersion        string           `json:"plugin_version,omitempty"`
	OriginalState        map[string]any   `json:"original_state,omitempty"`
	AppliedState         map[string]any   `json:"applied_state,omitempty"`
	PluginID             string           `json:"plugin_id"`
	ResourceID           string           `json:"resource_id"`
	ActionType           string           `json:"action_type"`
	Summary              string           `json:"summary"`
	Diff                 map[string]any   `json:"diff"`
	RollbackAvailable    bool             `json:"rollback_available"`
	RequiresApproval     bool             `json:"requires_approval"`
}

// Preflight check statuses. Anything other than passed is a failure; failed and
// blocked mean the condition was observed, unknown means it could not be.
const (
	CheckPassed  = "passed"
	CheckFailed  = "failed"
	CheckBlocked = "blocked"
	CheckUnknown = "unknown"
)

// SeverityAdvisory marks a check that informs the operator without blocking. A
// check with no severity is mandatory.
const (
	SeverityMandatory = "mandatory"
	SeverityAdvisory  = "advisory"
)

type PreflightCheck struct {
	ID          string         `json:"id"`
	Status      string         `json:"status"`
	Severity    string         `json:"severity,omitempty"`
	ReasonCode  string         `json:"reason_code,omitempty"`
	Message     string         `json:"message"`
	Observed    map[string]any `json:"observed,omitempty"`
	Expected    map[string]any `json:"expected,omitempty"`
	Remediation string         `json:"remediation,omitempty"`
	// Retryable reports that the same request may pass later without a new
	// recommendation.
	Retryable bool           `json:"retryable,omitempty"`
	Details   map[string]any `json:"details,omitempty"`
}

// Blocks reports whether this check prevents the action.
func (c PreflightCheck) Blocks() bool {
	return c.Status != CheckPassed && c.Severity != SeverityAdvisory
}

type PreflightActionPlugin interface {
	ActionPlugin
	Preflight(context.Context, ActionPlan) ([]PreflightCheck, error)
}

// RequirePreflight passes only when no mandatory check blocks and at least one
// mandatory check passed.
func RequirePreflight(checks []PreflightCheck) error {
	proven := false
	for _, check := range checks {
		if check.Blocks() {
			return &PreflightError{Checks: checks}
		}
		proven = proven || check.Severity != SeverityAdvisory
	}
	if !proven {
		return &PreflightError{Checks: []PreflightCheck{{ID: "preflight", Status: CheckUnknown, Message: "preflight evidence is missing"}}}
	}
	return nil
}

type PreflightError struct{ Checks []PreflightCheck }

func (e *PreflightError) Error() string {
	message := "action preflight rejected"
	for _, c := range e.Checks {
		if c.Blocks() {
			message += ": " + c.Message
		}
	}
	return message
}

// ArtifactIdentity pins downloaded code for the lifetime of an action.
type ArtifactIdentity interface{ ArtifactDigest() string }

type ActionResult struct {
	Runtime    *Provenance    `json:"runtime,omitempty"`
	PluginID   string         `json:"plugin_id"`
	ResourceID string         `json:"resource_id"`
	ActionType string         `json:"action_type"`
	Applied    bool           `json:"applied"`
	Message    string         `json:"message"`
	Evidence   map[string]any `json:"evidence"`
}

type MetricsSnapshot struct {
	Runtime     *Provenance               `json:"runtime,omitempty"`
	Records     []evidence.Record         `json:"records,omitempty"`
	Coverage    map[string]MetricCoverage `json:"coverage,omitempty"`
	PluginID    string                    `json:"plugin_id"`
	ResourceID  string                    `json:"resource_id"`
	Source      string                    `json:"source"`
	Window      string                    `json:"window"`
	Signals     map[string]any            `json:"signals"`
	Evidence    []string                  `json:"evidence"`
	CollectedAt time.Time                 `json:"collected_at"`
}

type MetricCoverage struct {
	MaxGap         time.Duration `json:"max_gap,omitempty"`
	FirstSample    time.Time     `json:"first_sample"`
	LastSample     time.Time     `json:"last_sample"`
	ExpectedPoints int           `json:"expected_points"`
	ActualPoints   int           `json:"actual_points"`
	Step           time.Duration `json:"step"`
}

type ActionPlugin interface {
	Plugin
	Plan(ctx context.Context, input ActionInput) (ActionPlan, error)
	Execute(ctx context.Context, plan ActionPlan) (ActionResult, error)
}

// RecoverableActionPlugin makes apply and rollback idempotent and rejects external drift.
type RecoverableActionPlugin interface {
	ActionPlugin
	Inspect(ctx context.Context, plan ActionPlan) (string, error)
	Rollback(ctx context.Context, plan ActionPlan) (ActionResult, error)
	Ready(ctx context.Context, plan ActionPlan) error
}

const (
	StateOriginal = "original"
	StateApplied  = "applied"
	StateDrifted  = "drifted"
)

type MetricsPlugin interface {
	Plugin
	ReadMetrics(ctx context.Context, res resource.Resource) (MetricsSnapshot, error)
}

// CostEstimate prices a proposed state. It is intentionally distinct from
// realized billing, which requires provider invoice or billing-export data.
type CostEstimate struct {
	Runtime         *Provenance    `json:"runtime,omitempty"`
	PluginID        string         `json:"plugin_id"`
	ResourceID      string         `json:"resource_id"`
	Classification  string         `json:"classification"`
	Currency        string         `json:"currency"`
	CurrentMonthly  float64        `json:"current_monthly"`
	ProposedMonthly float64        `json:"proposed_monthly"`
	SavingsMonthly  float64        `json:"savings_monthly"`
	PricingSource   string         `json:"pricing_source"`
	EffectiveAt     time.Time      `json:"effective_at"`
	CollectedAt     time.Time      `json:"collected_at"`
	Evidence        map[string]any `json:"evidence,omitempty"`
}

type CostPlugin interface {
	Plugin
	Estimate(ctx context.Context, res resource.Resource, proposed map[string]any) (CostEstimate, error)
}

// ProviderObservation is the immutable boundary between provider discovery and
// the universal registry. Provider plugins own collection; core owns identity,
// persistence, lifecycle, and policy-visible normalization.
type ProviderObservation struct {
	Runtime    *Provenance       `json:"runtime,omitempty"`
	PluginID   string            `json:"plugin_id"`
	Provider   string            `json:"provider"`
	ObservedAt time.Time         `json:"observed_at"`
	Resource   resource.Resource `json:"resource"`
}

type DiscoveryPlugin interface {
	Plugin
	Discover(context.Context) ([]ProviderObservation, error)
}

type WindowedMetricsPlugin interface {
	MetricsPlugin
	ReadMetricsBetween(ctx context.Context, res resource.Resource, start, end time.Time) (MetricsSnapshot, error)
}

func Supports(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}
