package recommendation

import (
	"time"

	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/resource"
)

// Prepare stamps the facts a proposal keeps for life: its expiry, technical
// impact, risk and savings status. Call it once, before the proposal is stored.
func Prepare(rec store.Recommendation, res resource.Resource, maxAge time.Duration, now time.Time) store.Recommendation {
	if latest := now.UTC().Add(maxAge); maxAge > 0 && (rec.ExpiresAt.IsZero() || rec.ExpiresAt.After(latest)) {
		rec.ExpiresAt = latest
	}
	rec.Impact = Impact(rec, res)
	assessment := Assess(rec, res, rec.Impact)
	// A producer may state a higher risk than these factors show, never lower.
	if riskRank[rec.Risk] > riskRank[assessment.Level] {
		assessment.Level = rec.Risk
		assessment.Factors = append([]store.RiskFactor{{Code: "producer_stated", Level: rec.Risk, Detail: "The recommending algorithm stated this level."}}, assessment.Factors...)
	}
	rec.RiskAssessment, rec.Risk = &assessment, assessment.Level
	if rec.SavingsEstimate.Status == "" {
		reason := "pricing_not_configured"
		if rec.EstimatedSavingsMonthly != 0 {
			reason = "amount_has_no_price_source"
		}
		rec.SavingsEstimate = store.SavingsEstimate{Classification: store.SavingsEstimated, Status: store.EstimateUnavailable, AmountMonthly: rec.EstimatedSavingsMonthly, UnavailableReason: reason}
	}
	return rec
}
