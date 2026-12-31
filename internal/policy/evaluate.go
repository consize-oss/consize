package policy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

// Request is everything a policy may depend on.
type Request struct {
	Resource           resource.Resource
	Manifest           plugin.Manifest
	Mode               string
	Actor              string
	RecommendationID   int64
	RecommendationType string
	ActionType         string
	Risk               string
	Confidence         string
	// Parameters are the parameters handed to the action plugin. Constraints are
	// enforced against parameters.patch, not against displayed values.
	Parameters map[string]any
	// Recovery marks restoration of previously captured state.
	Recovery bool
}

// InputSummary is the recorded snapshot of the policy inputs.
type InputSummary struct {
	ResourceID         string            `json:"resource_id"`
	ResourceType       string            `json:"resource_type"`
	Provider           string            `json:"provider,omitempty"`
	Environment        string            `json:"environment,omitempty"`
	Owner              string            `json:"owner,omitempty"`
	Criticality        string            `json:"criticality,omitempty"`
	Labels             map[string]string `json:"labels,omitempty"`
	PluginID           string            `json:"plugin_id"`
	Mode               string            `json:"mode"`
	RecommendationID   int64             `json:"recommendation_id,omitempty"`
	RecommendationType string            `json:"recommendation_type,omitempty"`
	ActionType         string            `json:"action_type,omitempty"`
	Risk               string            `json:"risk,omitempty"`
	Confidence         string            `json:"confidence,omitempty"`
	Change             *Change           `json:"change,omitempty"`
	Recovery           bool              `json:"recovery,omitempty"`
}

// Change is the resource quantity change a constraint is checked against.
type Change struct {
	CurrentRequest  int64 `json:"current_request"`
	ProposedRequest int64 `json:"proposed_request"`
	CurrentLimit    int64 `json:"current_limit"`
	ProposedLimit   int64 `json:"proposed_limit"`
}

// changeFrom reads the patch the way an action plugin does: exact keys and whole
// numbers. Anything it cannot read that way is unavailable, which a reduction
// limit treats as a violation.
func changeFrom(parameters map[string]any) *Change {
	data, err := json.Marshal(parameters["patch"])
	if err != nil {
		return nil
	}
	var patch map[string]json.RawMessage
	if json.Unmarshal(data, &patch) != nil {
		return nil
	}
	ok := true
	read := func(key string, required bool) int64 {
		raw, present := patch[key]
		if !present {
			ok = ok && !required
			return 0
		}
		v, err := strconv.ParseInt(string(raw), 10, 64)
		ok = ok && err == nil && v >= 0
		return v
	}
	c := Change{read("current_request", true), read("proposed_request", true), read("current_limit", false), read("proposed_limit", false)}
	// Adding or removing a limit has no meaningful reduction ratio.
	if !ok || c.CurrentRequest == 0 || c.ProposedRequest == 0 || (c.CurrentLimit == 0) != (c.ProposedLimit == 0) {
		return nil
	}
	return &c
}

func (c Change) reduction() float64 {
	ratio := func(current, proposed int64) float64 { return float64(current-proposed) / float64(current) }
	r := ratio(c.CurrentRequest, c.ProposedRequest)
	if c.CurrentLimit > 0 {
		r = max(r, ratio(c.CurrentLimit, c.ProposedLimit))
	}
	return r
}

func summarize(req Request) InputSummary {
	r := req.Resource
	var labels map[string]string
	if len(r.Labels) > 0 {
		labels = make(map[string]string, len(r.Labels))
		for k, v := range r.Labels {
			labels[k] = v
		}
	}
	return InputSummary{ResourceID: r.ID, ResourceType: r.Type, Provider: r.Provider, Environment: r.Environment, Owner: r.Owner, Criticality: r.Criticality, Labels: labels, PluginID: req.Manifest.ID, Mode: req.Mode, RecommendationID: req.RecommendationID, RecommendationType: req.RecommendationType, ActionType: req.ActionType, Risk: req.Risk, Confidence: req.Confidence, Change: changeFrom(req.Parameters), Recovery: req.Recovery}
}

func (i InputSummary) digest() string {
	data, err := json.Marshal(i)
	if err != nil {
		// Only non-finite floats can fail here, and JSON input cannot produce them.
		data = []byte(fmt.Sprintf("%+v", i))
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

type ruled struct {
	outcome          string
	matched, skipped []RuleResult
	constraints      *Constraints
	verification     bool
	codes, reasons   []string
}

// apply combines every matching rule. The result is independent of rule order:
// deny wins, constraints intersect to the most restrictive values, review beats
// allow, and only an allow rule can permit a change.
func apply(rules []Rule, req Request) ruled {
	out := ruled{}
	var limits Constraints
	var modes []string
	var allowed, denied, review, constrained, modesSet bool
	note := func(code, reason string) {
		out.codes, out.reasons = append(out.codes, code), append(out.reasons, reason)
	}
	for _, r := range rules {
		result := RuleResult{ID: r.ID, Version: r.Version, Effect: r.Effect}
		miss := "disabled"
		if *r.Enabled {
			miss = r.Selectors.mismatch(req, r.Effect == EffectAllow)
		}
		if miss != "" {
			result.Reason = miss
			out.skipped = append(out.skipped, result)
			continue
		}
		result.Reason = "selectors_matched"
		out.matched = append(out.matched, result)
		switch r.Effect {
		case EffectAllow:
			allowed = true
		case EffectDeny:
			denied = true
			note("denied_by_policy", "denied by policy "+r.ID)
		case EffectRequireReview:
			review = true
			note("review_required_by_policy", "review required by policy "+r.ID)
		case EffectRequireVerification:
			out.verification = true
			note("verification_required_by_policy", "verification required by policy "+r.ID)
		case EffectConstrain:
			constrained = true
			c := r.Constraints
			if c.MaxReductionRatio != nil && (limits.MaxReductionRatio == nil || *c.MaxReductionRatio < *limits.MaxReductionRatio) {
				v := *c.MaxReductionRatio
				limits.MaxReductionRatio = &v
			}
			if levelRank(c.MinConfidence) > levelRank(limits.MinConfidence) {
				limits.MinConfidence = c.MinConfidence
			}
			if len(c.AllowedModes) > 0 {
				if !modesSet {
					modes, modesSet = append([]string{}, c.AllowedModes...), true
				} else {
					kept := []string{}
					for _, m := range modes {
						if contains(c.AllowedModes, m) {
							kept = append(kept, m)
						}
					}
					modes = kept
				}
			}
		}
	}
	violate := func(code, reason string) {
		denied = true
		note(code, reason)
	}
	// Recovery restores captured state; change constraints do not apply to it.
	if constrained && !req.Recovery {
		limits.AllowedModes = modes
		out.constraints = &limits
		if modesSet && !contains(modes, req.Mode) {
			violate("mode_not_allowed", fmt.Sprintf("action mode %s is not permitted", req.Mode))
		}
		if limits.MinConfidence != "" && levelRank(req.Confidence) < levelRank(limits.MinConfidence) {
			violate("confidence_below_minimum", "confidence is below the required "+limits.MinConfidence)
		}
		if limits.MaxReductionRatio != nil {
			if !plugin.Supports(req.Manifest.Capabilities, plugin.CapabilityActionPatch) {
				violate("change_contract_unsupported", "action plugin "+req.Manifest.ID+" does not declare "+plugin.CapabilityActionPatch+", so the reduction limit cannot be enforced")
			} else if change := changeFrom(req.Parameters); change == nil {
				violate("change_unavailable", "proposed change cannot be checked against the reduction limit")
			} else if change.reduction() > *limits.MaxReductionRatio+1e-9 {
				violate("reduction_exceeds_maximum", fmt.Sprintf("reduction %.4f exceeds the maximum %.4f", change.reduction(), *limits.MaxReductionRatio))
			}
		}
	}
	if !allowed && !req.Recovery {
		violate("no_matching_allow", "no allow policy matches")
	}
	switch {
	case denied:
		out.outcome = OutcomeDenied
	case review:
		out.outcome = OutcomeReviewRequired
	case out.constraints != nil:
		out.outcome = OutcomeAllowedWithConstraints
	default:
		out.outcome = OutcomeAllowed
	}
	return out
}

func levelRank(level string) int {
	switch level {
	case "low":
		return 1
	case "medium":
		return 2
	case "high":
		return 3
	}
	return 0
}

// mismatch returns the first selector that does not match, or "". An unknown
// value never satisfies a permissive rule and always satisfies a restrictive one.
func (s Selectors) mismatch(req Request, permissive bool) string {
	r := req.Resource
	for _, f := range []struct {
		name     string
		selected []string
		value    string
		known    bool
		// fromRecommendation values can be legitimately absent when restoring.
		fromRecommendation bool
	}{
		{"resource_types", s.ResourceTypes, r.Type, r.Type != "", false},
		{"providers", s.Providers, r.Provider, r.Provider != "", false},
		{"environments", s.Environments, r.Environment, contains(knownEnvironments, r.Environment), false},
		{"owners", s.Owners, strings.TrimSpace(r.Owner), knownOwner(r.Owner), false},
		{"criticalities", s.Criticalities, r.Criticality, contains(knownCriticalities, r.Criticality), false},
		{"risk", s.Risk, req.Risk, levelRank(req.Risk) > 0, true},
		{"confidence", s.Confidence, req.Confidence, levelRank(req.Confidence) > 0, true},
		{"recommendation_types", s.RecommendationTypes, req.RecommendationType, req.RecommendationType != "", true},
		{"action_modes", s.ActionModes, req.Mode, req.Mode != "", false},
	} {
		if f.selected == nil {
			continue
		}
		if !f.known && !permissive && !(req.Recovery && f.fromRecommendation) {
			continue
		}
		// Restrictive rules ignore case so a capitalisation slip cannot
		// silently disable them; allow rules stay exact.
		matches := contains(f.selected, f.value)
		if !permissive {
			matches = slices.ContainsFunc(f.selected, func(v string) bool { return strings.EqualFold(v, f.value) })
		}
		if !f.known || !matches {
			return f.name + "_mismatch"
		}
	}
	for k, v := range s.Labels {
		if got, ok := r.Labels[k]; !ok || got != v {
			return "labels_mismatch"
		}
	}
	return ""
}
