package verification

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
)

// Plan is the immutable statement of what will be measured for one applied
// action. Every input that affects a result is bound into its digest, so a
// result can always be tied to exactly the rules, baseline and workflow inputs
// that produced it.
type Plan struct {
	ModelVersion     string            `json:"model_version"`
	State            PlanState         `json:"state"`
	ActionID         int64             `json:"action_id"`
	RecommendationID int64             `json:"recommendation_id"`
	ResourceID       string            `json:"resource_id"`
	BeforeState      string            `json:"before_state_digest"`
	AfterState       string            `json:"after_state_digest"`
	MetricsPluginID  string            `json:"metrics_plugin_id"`
	QueryVersions    map[string]string `json:"query_versions"`
	PolicyID         string            `json:"policy_id"`
	PolicyDecision   string            `json:"policy_decision"`
	RuleSet          RuleSet           `json:"rule_set"`
	RuleSetDigest    string            `json:"rule_set_digest"`
	Baseline         Baseline          `json:"baseline"`
	CreatedAt        time.Time         `json:"created_at"`
	Digest           string            `json:"digest"`
}

// PlanInput carries the workflow inputs a plan is bound to.
type PlanInput struct {
	ActionID         int64
	RecommendationID int64
	ResourceID       string
	BeforeState      map[string]any
	AfterState       map[string]any
	MetricsPluginID  string
	QuerySnapshot    plugin.MetricsSnapshot
	PolicyID         string
	PolicyDecision   string
	Rules            RuleSet
	Baseline         Baseline
	Now              time.Time
}

// BuildPlan validates the inputs and returns a sealed plan.
func BuildPlan(in PlanInput) (Plan, error) {
	switch {
	case in.ActionID <= 0 || in.RecommendationID <= 0:
		return Plan{}, errors.New("a verification plan must be bound to an action and a recommendation")
	case in.ResourceID == "" || in.MetricsPluginID == "":
		return Plan{}, errors.New("a verification plan must name its resource and metrics plugin")
	case in.PolicyID == "" || in.PolicyDecision == "":
		return Plan{}, errors.New("a verification plan must be bound to a policy decision")
	case in.Baseline.ResourceID != in.ResourceID || in.Baseline.PluginID != in.MetricsPluginID:
		return Plan{}, errors.New("baseline does not belong to the planned resource and metrics plugin")
	case in.Baseline.Digest == "" || in.Baseline.Digest != baselineDigest(in.Baseline):
		return Plan{}, errors.New("baseline digest does not match its content")
	case in.Now.IsZero():
		return Plan{}, errors.New("plan creation time is required")
	}
	if err := in.Rules.Validate(); err != nil {
		return Plan{}, err
	}
	if len(in.BeforeState) == 0 || len(in.AfterState) == 0 {
		return Plan{}, errors.New("a verification plan requires the before and after states")
	}
	p := Plan{
		ModelVersion:     ModelVersion,
		State:            PlanReady,
		ActionID:         in.ActionID,
		RecommendationID: in.RecommendationID,
		ResourceID:       in.ResourceID,
		BeforeState:      digestOf(in.BeforeState),
		AfterState:       digestOf(in.AfterState),
		MetricsPluginID:  in.MetricsPluginID,
		QueryVersions:    QueryVersions(in.QuerySnapshot),
		PolicyID:         in.PolicyID,
		PolicyDecision:   in.PolicyDecision,
		RuleSet:          in.Rules,
		RuleSetDigest:    in.Rules.Digest(),
		Baseline:         in.Baseline,
		CreatedAt:        in.Now.UTC(),
	}
	p.Digest = p.computeDigest()
	return p, nil
}

// computeDigest covers every immutable input. State is excluded: it is the only
// field that changes after creation.
func (p Plan) computeDigest() string {
	p.State = ""
	p.Digest = ""
	return digestOf(p)
}

// Verify confirms the plan still matches the digest it was sealed with.
func (p Plan) Verify() error {
	if p.ModelVersion != ModelVersion {
		return fmt.Errorf("unsupported verification model version %q", p.ModelVersion)
	}
	if p.Digest == "" || p.Digest != p.computeDigest() {
		return errors.New("verification plan was modified after it was sealed")
	}
	if p.RuleSetDigest != p.RuleSet.Digest() {
		return errors.New("verification rule set does not match its recorded digest")
	}
	// The digest is an unkeyed hash. It detects accidental or partial edits, not
	// a writer who recomputes it, so the rules are also re-validated here: a
	// resealed plan cannot carry limits that configuration would refuse.
	if err := p.RuleSet.Validate(); err != nil {
		return fmt.Errorf("verification rule set is not valid: %w", err)
	}
	return nil
}

// Transition moves the plan to a new state if the lifecycle allows it. The
// digest is unchanged because state is not an input.
func (p Plan) Transition(next PlanState) (Plan, error) {
	if !p.State.CanTransition(next) {
		return Plan{}, fmt.Errorf("verification plan cannot move from %s to %s", p.State, next)
	}
	p.State = next
	return p, nil
}

func baselineDigest(b Baseline) string {
	b.Digest = ""
	return digestOf(b)
}

// QueryVersions identifies the exact query behind each signal without storing
// the query text: a short digest per signal.
func QueryVersions(s plugin.MetricsSnapshot) map[string]string {
	out := map[string]string{}
	signals := make([]string, 0, len(s.Records))
	for _, r := range s.Records {
		signals = append(signals, r.Signal)
	}
	sort.Strings(signals)
	for _, name := range signals {
		for _, r := range s.Records {
			if r.Signal == name {
				// Prefer the plugin's stable query identity: the query text can
				// differ between a point-in-time read and a windowed read.
				identity := r.Query
				if digest := r.Extensions["query_digest"]; digest != "" {
					identity = digest
				}
				sum := sha256.Sum256([]byte(identity))
				out[name] = hex.EncodeToString(sum[:8])
			}
		}
	}
	return out
}
