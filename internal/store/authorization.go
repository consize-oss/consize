package store

import (
	"errors"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
)

// Authorization is the durable permission to dispatch one job. It names exactly
// what was reviewed and checked when it was issued, and covers one dispatch
// identity: a retry of that dispatch reuses it, and nothing else may.
type Authorization struct {
	ID                   string `json:"id"`
	RecommendationID     int64  `json:"recommendation_id"`
	ResourceID           string `json:"resource_id"`
	ResourceFingerprint  string `json:"resource_fingerprint"`
	Mode                 string `json:"mode"`
	PlanDigest           string `json:"plan_digest"`
	DispatchID           string `json:"dispatch_id"`
	PreflightReportID    string `json:"preflight_report_id"`
	PolicyConfigDigest   string `json:"policy_config_digest,omitempty"`
	PluginID             string `json:"plugin_id"`
	PluginVersion        string `json:"plugin_version"`
	PluginArtifactDigest string `json:"plugin_artifact_digest,omitempty"`
	// RequestedBy submitted the action; ReviewedBy accepted the recommendation.
	RequestedBy string     `json:"requested_by"`
	ReviewedBy  string     `json:"reviewed_by"`
	ReviewedAt  time.Time  `json:"reviewed_at"`
	IssuedAt    time.Time  `json:"issued_at"`
	ExpiresAt   time.Time  `json:"expires_at"`
	ConsumedAt  *time.Time `json:"consumed_at,omitempty"`
}

// Check reports why this authorization does not permit dispatching job.
func (a *Authorization) Check(job Job, rec Recommendation, resourceFingerprint string, now time.Time) error {
	switch {
	case a == nil:
		return errors.New("the action has no authorization")
	case !now.Before(a.ExpiresAt):
		return errors.New("the authorization expired")
	case a.RecommendationID != job.RecommendationID || a.RecommendationID != rec.ID || a.ResourceID != job.Resource.ID || a.ResourceID != rec.ResourceID:
		return errors.New("the authorization belongs to a different recommendation or resource")
	case a.Mode != "approved" || a.PlanDigest != job.PlanDigest || a.DispatchID != job.DispatchID || a.RequestedBy != job.Actor:
		return errors.New("the authorization does not match this dispatch")
	case !samePlugin(a, job.Plan):
		return errors.New("the authorized plugin release changed")
	case !rec.Accepted() || rec.Review.Actor != a.ReviewedBy || !rec.Review.ReviewedAt.Equal(a.ReviewedAt):
		return errors.New("the accepted review changed")
	case a.ResourceFingerprint != resourceFingerprint:
		return errors.New("the resource changed after authorization")
	}
	return nil
}

func samePlugin(a *Authorization, plan plugin.ActionPlan) bool {
	return a.PluginID == plan.PluginID && a.PluginVersion == plan.PluginVersion && a.PluginArtifactDigest == plan.PluginArtifactDigest
}

// validateAuthorizationWrite keeps an authorization as issued. The only change
// allowed afterwards is marking it consumed, once.
func validateAuthorizationWrite(existing, candidate *Authorization) error {
	changed := errors.New("an authorization cannot be added, removed or changed")
	if existing == nil || candidate == nil {
		if existing == candidate {
			return nil
		}
		return changed
	}
	before, after := *existing, *candidate
	if before.ConsumedAt != nil && (after.ConsumedAt == nil || !after.ConsumedAt.Equal(*before.ConsumedAt)) {
		return errors.New("a consumed authorization cannot be reused")
	}
	if !before.ReviewedAt.Equal(after.ReviewedAt) || !before.IssuedAt.Equal(after.IssuedAt) || !before.ExpiresAt.Equal(after.ExpiresAt) {
		return changed
	}
	before.ConsumedAt, after.ConsumedAt = nil, nil
	before.ReviewedAt, before.IssuedAt, before.ExpiresAt = after.ReviewedAt, after.IssuedAt, after.ExpiresAt
	if before != after {
		return changed
	}
	return nil
}
