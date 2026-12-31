package policy

import "github.com/consize-oss/consize/pkg/resource"

// Coverage describes matching rules, never execution permission.
type Coverage struct {
	Status    string   `json:"status"`
	PolicyIDs []string `json:"policy_ids"`
	Reason    string   `json:"reason"`
}

func (e *Engine) Coverage(res resource.Resource) Coverage {
	if e == nil || res.ID == "" || res.Type == "" {
		return Coverage{Status: "unknown", PolicyIDs: []string{}, Reason: "policy_assessment_unavailable"}
	}
	s := e.active.Load()
	if s == nil {
		return Coverage{Status: "covered", PolicyIDs: []string{FoundationPolicyID}, Reason: "global_foundation_policy"}
	}
	// Only resource selectors are known here, so this lists rules that could
	// apply to some request against the resource.
	ids := []string{}
	for _, r := range s.rules {
		sel := r.Selectors
		sel.Risk, sel.Confidence, sel.RecommendationTypes, sel.ActionModes = nil, nil, nil, nil
		if *r.Enabled && sel.mismatch(Request{Resource: res}, r.Effect == EffectAllow) == "" {
			ids = append(ids, r.ID)
		}
	}
	if len(ids) == 0 {
		return Coverage{Status: "uncovered", PolicyIDs: ids, Reason: "no_matching_policy"}
	}
	return Coverage{Status: "covered", PolicyIDs: ids, Reason: "local_policy_match"}
}
