package safety

import (
	"context"
	"errors"
	"strings"

	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

// policyRequest is shared by submission and dispatch so a recorded decision can
// be compared with a fresh one.
// PolicyRequest is the policy input an approved submission is evaluated with.
func PolicyRequest(rec store.Recommendation, res resource.Resource, manifest plugin.Manifest, actor string) policy.Request {
	return policyRequest(rec, res, manifest, actor)
}

func policyRequest(rec store.Recommendation, res resource.Resource, manifest plugin.Manifest, actor string) policy.Request {
	return policy.Request{Resource: res, Manifest: manifest, Mode: policy.ModeApproved, Actor: actor, RecommendationID: rec.ID, RecommendationType: rec.RecommendationType, ActionType: rec.ActionType, Risk: rec.Risk, Confidence: rec.Confidence, Parameters: rec.Parameters}
}

// recoveryRequest evaluates the resource as it is now, so a freeze added after
// apply is honored. A resource that no longer exists falls back to the snapshot.
func (c *Controller) recoveryRequest(ctx context.Context, job store.Job, manifest plugin.Manifest, actor string) (policy.Request, error) {
	res, err := c.st.GetResource(ctx, job.Resource.ID)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, resource.ErrNotFound) {
		res, err = job.Resource, nil
	}
	if err != nil {
		return policy.Request{}, err
	}
	rec, err := c.st.GetRecommendation(ctx, job.RecommendationID)
	if err != nil {
		return policy.Request{}, err
	}
	request := policyRequest(rec, res, manifest, actor)
	request.Recovery = true
	return request, nil
}

type policyRefusal struct{ decision policy.Decision }

func (r *policyRefusal) Error() string {
	reasons := strings.Join(r.decision.Reasons, "; ")
	if r.decision.Decision == policy.DecisionApproved {
		reasons = "the policy or its inputs changed after approval"
	}
	return "policy no longer permits dispatch: " + reasons
}
