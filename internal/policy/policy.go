// Package policy decides whether a proposed change may proceed. Evaluation is
// provider-neutral, deterministic and calls no external service.
package policy

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

// Decision values describe the permitted path.
const (
	DecisionBlocked          = "blocked"
	DecisionRecommendOnly    = "recommend_only"
	DecisionApprovalRequired = "approval_required"
	DecisionAutoApply        = "auto_apply"
	DecisionApproved         = "approved"
)

// Outcome values are the policy result, independent of the requested mode.
const (
	OutcomeAllowed                = "allowed"
	OutcomeAllowedWithConstraints = "allowed_with_constraints"
	OutcomeReviewRequired         = "review_required"
	OutcomeDenied                 = "denied"
)

const (
	ModeDryRun   = "dry_run"
	ModeApproved = "approved"
	ModeAuto     = "auto"
)

// FoundationPolicyID names the built-in policy used when no file is configured.
const FoundationPolicyID = "oss-foundation-v1"

// FilePolicyID identifies decisions made from a configured policy file. The
// exact contents are identified by ConfigDigest.
const FilePolicyID = "local-policy"

type Decision struct {
	PolicyID string   `json:"policy_id"`
	Decision string   `json:"decision"`
	Reasons  []string `json:"reasons"`

	Outcome              string        `json:"outcome,omitempty"`
	ReasonCodes          []string      `json:"reason_codes,omitempty"`
	MatchedPolicies      []RuleResult  `json:"matched_policies,omitempty"`
	SkippedPolicies      []RuleResult  `json:"skipped_policies,omitempty"`
	Constraints          *Constraints  `json:"effective_constraints,omitempty"`
	VerificationRequired bool          `json:"verification_required,omitempty"`
	ConfigDigest         string        `json:"config_digest,omitempty"`
	EvaluatorVersion     string        `json:"evaluator_version,omitempty"`
	InputDigest          string        `json:"input_digest,omitempty"`
	Input                *InputSummary `json:"input,omitempty"`
	EvaluatedAt          *time.Time    `json:"evaluated_at,omitempty"`
}

type RuleResult struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	Effect  string `json:"effect"`
	Reason  string `json:"reason"`
}

// Stale reports whether a recorded decision no longer describes a fresh
// evaluation: the policy set, evaluator or any policy input has changed.
// Decisions recorded before digests existed compare by policy identity only.
func Stale(recorded, current Decision) bool {
	if recorded.PolicyID != current.PolicyID {
		return true
	}
	if recorded.ConfigDigest == "" {
		return false
	}
	return recorded.ConfigDigest != current.ConfigDigest || recorded.EvaluatorVersion != current.EvaluatorVersion || recorded.InputDigest != current.InputDigest
}

// Engine evaluates the active policy set. The zero value uses the built-in
// foundation policy.
type Engine struct {
	AutoApplyNonProduction bool

	active   atomic.Pointer[snapshot]
	path     string
	observer func(context.Context, Event)
	now      func() time.Time
}

func NewEngine() *Engine {
	return &Engine{}
}

// Evaluate evaluates a request that carries no recommendation details.
func (e *Engine) Evaluate(ctx context.Context, res resource.Resource, manifest plugin.Manifest, mode, actor string) Decision {
	return e.EvaluateRequest(ctx, Request{Resource: res, Manifest: manifest, Mode: mode, Actor: actor})
}

func (e *Engine) EvaluateRequest(ctx context.Context, req Request) Decision {
	d := e.Preview(req)
	if e.observer != nil {
		e.observer(ctx, Event{Type: EventEvaluated, Actor: req.Actor, ResourceID: req.Resource.ID, Decision: &d, At: *d.EvaluatedAt})
	}
	return d
}

// Preview returns the decision a request would get without reporting it. Reads
// use it: nothing is being authorized, so no evaluation is recorded.
func (e *Engine) Preview(req Request) Decision {
	s := e.active.Load()
	d := e.evaluate(s, req)
	d.EvaluatorVersion = EvaluatorVersion
	input := summarize(req)
	d.Input, d.InputDigest = &input, input.digest()
	now := time.Now
	if e.now != nil {
		now = e.now
	}
	at := now().UTC()
	d.EvaluatedAt = &at
	return d
}

func blocked(policyID, code, reason string) Decision {
	return Decision{PolicyID: policyID, Decision: DecisionBlocked, Outcome: OutcomeDenied, ReasonCodes: []string{code}, Reasons: []string{reason}}
}

func (e *Engine) evaluate(s *snapshot, req Request) Decision {
	id, digest := FoundationPolicyID, "builtin:"+FoundationPolicyID
	if e.AutoApplyNonProduction {
		digest += "+auto-non-production"
	}
	if s != nil {
		id, digest = FilePolicyID, s.digest
	}
	d := e.decide(s, id, req)
	d.ConfigDigest = digest
	return d
}

func (e *Engine) decide(s *snapshot, id string, req Request) Decision {
	res, manifest := req.Resource, req.Manifest
	switch {
	case res.ID == "":
		return blocked(id, "resource_id_missing", "resource id is required")
	case res.Type == "":
		return blocked(id, "resource_type_missing", "resource type is required")
	case !plugin.Supports(manifest.SupportedResourceTypes, res.Type):
		return blocked(id, "resource_type_unsupported", fmt.Sprintf("plugin %s does not support %s", manifest.ID, res.Type))
	case req.Mode != ModeDryRun && req.Mode != ModeApproved && req.Mode != ModeAuto:
		return blocked(id, "mode_invalid", "mode must be dry_run, approved, or auto")
	case req.Mode == ModeApproved && req.Actor == "":
		return blocked(id, "actor_missing", "approved mode requires actor")
	}

	var unknown, codes, reasons []string
	note := func(code, reason string) {
		codes, reasons = append(codes, code), append(reasons, reason)
	}
	if !knownOwner(res.Owner) {
		unknown = append(unknown, "owner_unknown")
		note("owner_unknown", "resource has no owner")
	}
	if !contains(knownEnvironments, res.Environment) {
		unknown = append(unknown, "environment_unknown")
		note("environment_unknown", "resource environment is unknown")
	}

	d := Decision{PolicyID: id, Outcome: OutcomeAllowed}
	if s == nil {
		if res.Environment == resource.EnvProduction {
			note("environment_production", "resource is production")
		}
		if res.Criticality == resource.CriticalityHigh {
			note("criticality_high", "resource criticality is high")
		}
		if manifest.CanMutateInfrastructure || manifest.RequiresApproval {
			note("plugin_requires_approval", "plugin can mutate infrastructure or requires approval")
		}
		if len(reasons) > 0 {
			d.Outcome = OutcomeReviewRequired
		}
	} else {
		ruled := apply(s.rules, req)
		d.Outcome, d.MatchedPolicies, d.SkippedPolicies = ruled.outcome, ruled.matched, ruled.skipped
		d.Constraints, d.VerificationRequired = ruled.constraints, ruled.verification
		codes, reasons = append(codes, ruled.codes...), append(reasons, ruled.reasons...)
	}

	// Unknown safety-critical metadata never permits a change, and approval
	// cannot override it. Recovery restores state that was already authorized,
	// so only an explicit deny stops it.
	if len(unknown) > 0 && req.Mode != ModeDryRun && !req.Recovery {
		d.Outcome = OutcomeDenied
	}
	switch {
	case d.Outcome == OutcomeDenied && (s != nil || req.Mode == ModeApproved):
		d.Decision = DecisionBlocked
	case req.Mode == ModeDryRun:
		d.Decision = DecisionRecommendOnly
		note("dry_run_requested", "dry run requested")
	case req.Mode == ModeApproved:
		d.Decision = DecisionApproved
		note("approval_supplied", "explicit approval supplied by actor")
	case e.autoAllowed(s, d, req):
		d.Decision = DecisionAutoApply
		codes, reasons = []string{"auto_apply_allowed"}, []string{"non-production auto-apply is allowed"}
	default:
		d.Decision = DecisionApprovalRequired
		note("auto_not_permitted", "auto mode is not allowed by current policy")
	}
	d.ReasonCodes, d.Reasons = codes, reasons
	return d
}

func (e *Engine) autoAllowed(s *snapshot, d Decision, req Request) bool {
	nonProduction := req.Resource.Environment == resource.EnvStaging || req.Resource.Environment == resource.EnvDevelopment
	if !e.AutoApplyNonProduction || !nonProduction || !knownOwner(req.Resource.Owner) || d.VerificationRequired {
		return false
	}
	if s == nil {
		return d.Outcome == OutcomeAllowed
	}
	return d.Outcome == OutcomeAllowed || d.Outcome == OutcomeAllowedWithConstraints
}

func knownOwner(owner string) bool {
	owner = strings.TrimSpace(owner)
	return owner != "" && !strings.EqualFold(owner, resource.OwnerUnassigned)
}
