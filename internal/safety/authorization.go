package safety

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/preflight"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

// baselineValidity is how long a baseline supports a dispatch.
const baselineValidity = 2 * time.Minute

type authorizationRefusal struct{ err error }

func (r *authorizationRefusal) Error() string {
	return "authorization no longer permits dispatch: " + r.err.Error()
}
func (r *authorizationRefusal) Unwrap() error { return r.err }

// authorize binds one dispatch to the accepted review and to what was checked.
// It lasts no longer than the evidence behind it.
func (c *Controller) authorize(rec store.Recommendation, res resource.Resource, plan plugin.ActionPlan, decision policy.Decision, report preflight.Report, baseline plugin.MetricsSnapshot, dispatchID, actor string) (store.Authorization, error) {
	if !rec.Accepted() {
		return store.Authorization{}, ErrReviewRequired
	}
	fingerprint, err := store.RecommendationResourceFingerprint(res)
	if err != nil {
		return store.Authorization{}, fmt.Errorf("authorize action: %w", err)
	}
	expires := baseline.CollectedAt.Add(baselineValidity)
	if !rec.ExpiresAt.IsZero() && rec.ExpiresAt.Before(expires) {
		expires = rec.ExpiresAt
	}
	return store.Authorization{
		ID: uuid.NewString(), RecommendationID: rec.ID, ResourceID: rec.ResourceID, ResourceFingerprint: fingerprint,
		Mode: policy.ModeApproved, PlanDigest: digestPlan(plan), DispatchID: dispatchID, PreflightReportID: report.ID,
		PolicyConfigDigest: decision.ConfigDigest, PluginID: plan.PluginID, PluginVersion: plan.PluginVersion, PluginArtifactDigest: plan.PluginArtifactDigest,
		RequestedBy: actor, ReviewedBy: rec.Review.Actor, ReviewedAt: rec.Review.ReviewedAt,
		IssuedAt: c.now().UTC(), ExpiresAt: expires.UTC(),
	}, nil
}

func (c *Controller) checkAuthorization(job store.Job, rec store.Recommendation, res resource.Resource) error {
	fingerprint, err := store.RecommendationResourceFingerprint(res)
	if err != nil {
		return err
	}
	if err := job.Authorization.Check(job, rec, fingerprint, c.now()); err != nil {
		return &authorizationRefusal{err}
	}
	return nil
}

// accountsActive refuses a change that a now disabled account requested or
// accepted. A subject that is not a stored account, such as a service
// credential, passes.
func (c *Controller) accountsActive(ctx context.Context, subjects ...string) error {
	accounts, ok := c.st.(interface {
		GetUser(context.Context, string) (store.User, error)
	})
	if !ok {
		return nil
	}
	for _, subject := range subjects {
		user, err := accounts.GetUser(ctx, subject)
		if errors.Is(err, store.ErrIdentityNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("check the requesting account: %w", err)
		}
		if user.Status == store.UserDisabled {
			return &authorizationRefusal{errors.New("the account that requested or accepted it is disabled")}
		}
	}
	return nil
}

// checkRequester stops queued work whose service credential has since been
// revoked or has expired. A store without credentials cannot have issued one.
func (c *Controller) checkRequester(ctx context.Context, actor string) error {
	credentials, ok := c.st.(interface {
		ServiceCredentialActive(context.Context, string) (bool, error)
	})
	if !ok || !strings.HasPrefix(actor, "svc_") {
		return nil
	}
	active, err := credentials.ServiceCredentialActive(ctx, actor)
	if err != nil {
		return err
	}
	if !active {
		return &authorizationRefusal{errors.New("the service credential that requested it was revoked or has expired")}
	}
	return nil
}

// consumeAuthorization records the use before the plugin is called, so a restart
// can tell that a mutation may have been sent.
func (c *Controller) consumeAuthorization(ctx context.Context, job *store.Job) error {
	if job.Authorization.ConsumedAt != nil {
		return nil
	}
	used := *job.Authorization
	now := c.now().UTC()
	used.ConsumedAt = &now
	job.Authorization = &used
	if err := c.st.SaveJob(ctx, *job, "Authorization consumed for dispatch"); err != nil {
		return err
	}
	job.Version++
	return nil
}
