package cost

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

// Enrich attaches a transparent price estimate without changing the
// recommendation when pricing is not configured. A price that cannot be
// calculated or trusted is recorded as unavailable and does not block the
// technical proposal.
func Enrich(ctx context.Context, manager *plugin.Manager, pluginID string, res resource.Resource, rec store.Recommendation) (store.Recommendation, error) {
	if pluginID == "" {
		return rec, nil
	}
	p, err := manager.CostPlugin(pluginID, res.Type)
	if err != nil {
		return rec, fmt.Errorf("cost plugin: %w", err)
	}
	estimate, err := p.Estimate(ctx, res, rec.Proposed)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return rec, ctxErr
	}
	switch {
	case errors.Is(err, plugin.ErrEstimateUnavailable):
		return unpriced(rec, "price_inputs_unavailable"), nil
	case err != nil:
		return unpriced(rec, "pricing_provider_failed"), nil
	case estimate.Classification != "estimate" || estimate.ResourceID != res.ID || estimate.Currency == "" || estimate.PricingSource == "" || !exact(estimate.SavingsMonthly):
		return unpriced(rec, "pricing_evidence_invalid"), nil
	}
	rec.CostEstimate = &estimate
	rec.EstimatedSavingsMonthly = estimate.SavingsMonthly
	micros := int64(math.Round(estimate.SavingsMonthly * 1e6))
	rec.SavingsEstimate = store.SavingsEstimate{
		Classification: store.SavingsEstimated, Status: store.EstimateAvailable,
		AmountMonthly: estimate.SavingsMonthly, AmountMonthlyMicros: &micros,
		Currency: estimate.Currency, Source: estimate.PricingSource, CalculatedAt: estimate.CollectedAt,
		Assumptions: []string{"list rate applied to the changed request only", "replica count as last observed", "not billing data; no discounts, commitments or node packing"},
		Coverage:    "changed_request",
	}
	if !estimate.EffectiveAt.IsZero() {
		at := estimate.EffectiveAt
		rec.SavingsEstimate.RateEffectiveAt = &at
	}
	rec.Evidence = append(rec.Evidence,
		fmt.Sprintf("estimated monthly savings: %.2f %s", estimate.SavingsMonthly, estimate.Currency),
		fmt.Sprintf("pricing source: %s (estimate; not realized billing)", estimate.PricingSource),
	)
	return rec, nil
}

// maxMonthly keeps the micro-unit conversion exact in an int64.
const maxMonthly = 1e12

func exact(amount float64) bool { return amount >= 0 && amount <= maxMonthly }

func unpriced(rec store.Recommendation, reason string) store.Recommendation {
	rec.CostEstimate = nil
	rec.EstimatedSavingsMonthly = 0
	rec.SavingsEstimate = store.SavingsEstimate{Classification: store.SavingsEstimated, Status: store.EstimateUnavailable, UnavailableReason: reason}
	return rec
}
