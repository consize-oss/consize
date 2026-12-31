package recommendation

import (
	"slices"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/evidence"
	"github.com/consize-oss/consize/pkg/resource"
)

func workload(environment, criticality string, replicas int) resource.Resource {
	return resource.Resource{
		ID: "r", Owner: "team", Environment: environment, Criticality: criticality,
		Labels: map[string]string{}, Metadata: map[string]any{"replicas": replicas},
	}
}

func memoryChange(current, proposed int64, confidence string) store.Recommendation {
	return store.Recommendation{
		Confidence: confidence,
		Current:    map[string]any{"request": current, "limit": int64(2000)},
		Proposed:   map[string]any{"resource": "memory", "request": proposed, "container": "app"},
	}
}

func codes(a store.RiskAssessment) []string {
	out := []string{}
	for _, f := range a.Factors {
		out = append(out, f.Code)
	}
	return out
}

func TestImpact(t *testing.T) {
	got := Impact(memoryChange(1000, 750, "high"), workload(resource.EnvDevelopment, resource.CriticalityLow, 4))
	if got == nil || got.Unit != "bytes" || got.ReductionPerReplica != 250 || got.ReductionRatio != 0.25 || *got.Replicas != 4 || *got.TotalReduction != 1000 {
		t.Fatalf("impact = %+v", got)
	}
	noReplicas := workload(resource.EnvDevelopment, resource.CriticalityLow, 1)
	delete(noReplicas.Metadata, "replicas")
	if got := Impact(memoryChange(1000, 750, "high"), noReplicas); got.Replicas != nil || got.TotalReduction != nil {
		t.Fatalf("unknown replica count was assumed: %+v", got)
	}
	for name, rec := range map[string]store.Recommendation{
		"empty":            {},
		"zero current":     memoryChange(0, 1, "high"),
		"unknown resource": {Current: map[string]any{"request": 2}, Proposed: map[string]any{"resource": "disk", "request": 1}},
		"fraction":         {Current: map[string]any{"request": 2.5}, Proposed: map[string]any{"resource": "cpu", "request": 1}},
	} {
		if got := Impact(rec, noReplicas); got != nil {
			t.Errorf("%s: invented impact %+v", name, got)
		}
	}
}

func TestAssess(t *testing.T) {
	restarted := memoryChange(1000, 900, "high")
	restarted.EvidenceSnapshot = []evidence.Record{{Signal: "restarts_30m_max", Value: evidence.Number(2)}}
	noLimit := memoryChange(1000, 900, "high")
	noLimit.Current["limit"] = 0
	stateful := workload(resource.EnvDevelopment, resource.CriticalityLow, 3)
	stateful.Labels[StatefulLabel] = "true"
	rollingOut := workload(resource.EnvDevelopment, resource.CriticalityLow, 3)
	rollingOut.Metadata["discovery"] = map[string]any{"generation": 2, "observed_generation": 1}
	quiet := workload(resource.EnvDevelopment, resource.CriticalityLow, 3)

	for name, c := range map[string]struct {
		rec   store.Recommendation
		res   resource.Resource
		level string
		codes []string
	}{
		"low":             {memoryChange(1000, 900, "high"), quiet, store.RiskLow, []string{}},
		"boundary 20%":    {memoryChange(1000, 800, "high"), quiet, store.RiskLow, []string{}},
		"moderate":        {memoryChange(1000, 799, "high"), quiet, store.RiskMedium, []string{"reduction_moderate"}},
		"boundary 40%":    {memoryChange(1000, 600, "high"), quiet, store.RiskMedium, []string{"reduction_moderate"}},
		"large":           {memoryChange(1000, 599, "high"), quiet, store.RiskHigh, []string{"reduction_large"}},
		"low confidence":  {memoryChange(1000, 900, "low"), quiet, store.RiskHigh, []string{"confidence_low"}},
		"production":      {memoryChange(1000, 900, "high"), workload(resource.EnvProduction, resource.CriticalityHigh, 3), store.RiskHigh, []string{"criticality_high_in_production", "environment_production"}},
		"unknowns":        {store.Recommendation{Confidence: "high"}, resource.Resource{Metadata: map[string]any{}}, store.RiskMedium, []string{"environment_unknown", "criticality_unconfirmed", "impact_unknown", "replicas_unknown"}},
		"single replica":  {memoryChange(1000, 900, "high"), workload(resource.EnvDevelopment, resource.CriticalityLow, 1), store.RiskMedium, []string{"single_replica"}},
		"stateful":        {memoryChange(1000, 900, "high"), stateful, store.RiskHigh, []string{"stateful_workload"}},
		"rollout":         {memoryChange(1000, 900, "high"), rollingOut, store.RiskHigh, []string{"rollout_in_progress"}},
		"recent restarts": {restarted, quiet, store.RiskHigh, []string{"recent_restarts"}},
		"missing limit":   {noLimit, quiet, store.RiskMedium, []string{"limit_missing"}},
	} {
		got := Assess(c.rec, c.res, Impact(c.rec, c.res))
		if got.Version != RiskVersion || got.Level != c.level || !slices.Equal(codes(got), c.codes) {
			t.Errorf("%s: %s %v, want %s %v", name, got.Level, codes(got), c.level, c.codes)
		}
	}
	// Signals with no data are named rather than treated as safe.
	got := Assess(memoryChange(1000, 900, "high"), quiet, nil)
	if !slices.Equal(got.NotAssessed, []string{"statefulness", "rollout", "restarts"}) {
		t.Fatalf("not assessed = %v", got.NotAssessed)
	}
}

func TestPrepare(t *testing.T) {
	now := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	res := workload(resource.EnvDevelopment, resource.CriticalityLow, 3)
	got := Prepare(memoryChange(1000, 900, "high"), res, time.Hour, now)
	if !got.ExpiresAt.Equal(now.Add(time.Hour)) || got.Risk != store.RiskLow || got.RiskAssessment == nil || got.Impact == nil {
		t.Fatalf("prepared = %+v", got)
	}
	if got.SavingsEstimate.Status != store.EstimateUnavailable || got.SavingsEstimate.AmountMonthlyMicros != nil || got.SavingsEstimate.UnavailableReason != "pricing_not_configured" {
		t.Fatalf("missing price read as an amount: %+v", got.SavingsEstimate)
	}

	stated := memoryChange(1000, 900, "high")
	stated.Risk, stated.ExpiresAt = store.RiskHigh, now.Add(time.Minute)
	got = Prepare(stated, res, time.Hour, now)
	if got.Risk != store.RiskHigh || codes(*got.RiskAssessment)[0] != "producer_stated" || !got.ExpiresAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("producer risk or earlier expiry lost: %+v", got)
	}
	stated.Risk, stated.ExpiresAt = store.RiskLow, now.Add(48*time.Hour)
	risky := Prepare(stated, workload(resource.EnvProduction, resource.CriticalityHigh, 3), time.Hour, now)
	if risky.Risk != store.RiskHigh || !risky.ExpiresAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("producer lowered risk or extended expiry: %+v", risky)
	}
}

func candidate(id int64, status store.RecommendationStatus, confidence string, now time.Time) Candidate {
	res := workload(resource.EnvDevelopment, resource.CriticalityLow, 3)
	return Candidate{
		Recommendation: store.Recommendation{ID: id, Status: status, Confidence: confidence, Risk: store.RiskLow, CreatedAt: now, ExpiresAt: now.Add(time.Hour)},
		Resource:       &res, PluginAvailable: true, Policy: &policy.Decision{Decision: policy.DecisionApproved},
	}
}

func order(ranked []Ranked) []int64 {
	out := []int64{}
	for _, r := range ranked {
		out = append(out, r.Recommendation.ID)
	}
	return out
}

func TestRankNeverPutsAnUnusableProposalFirst(t *testing.T) {
	now := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	weak := candidate(1, store.RecommendationPending, "low", now)
	weak.Recommendation.Risk = store.RiskHigh

	expired := candidate(2, store.RecommendationPending, "high", now)
	expired.Recommendation.ExpiresAt = now
	denied := candidate(3, store.RecommendationPending, "high", now)
	denied.Policy = &policy.Decision{Decision: policy.DecisionBlocked}
	noPlugin := candidate(4, store.RecommendationPlanned, "high", now)
	noPlugin.PluginAvailable = false
	gone := candidate(5, store.RecommendationPending, "high", now)
	gone.Resource = nil
	manual := candidate(6, store.RecommendationManualIntervention, "high", now)
	rejected := candidate(7, store.RecommendationRejected, "high", now)
	running := candidate(8, store.RecommendationExecuting, "low", now)

	ranked := Rank([]Candidate{expired, denied, noPlugin, gone, manual, rejected, running, weak}, Options{Now: now, MaxAge: time.Hour})
	if ranked[0].Recommendation.ID != 1 || ranked[0].Actionability.State != Actionable || ranked[1].Recommendation.ID != 8 || ranked[len(ranked)-1].Recommendation.ID != 7 {
		t.Fatalf("order = %v", order(ranked))
	}
	reasons := map[int64]string{2: store.ReasonExpiredAge, 3: BlockedPolicy, 4: BlockedPlugin, 5: BlockedResourceMissing, 6: BlockedManual}
	for _, r := range ranked {
		if want, ok := reasons[r.Recommendation.ID]; ok && (r.Actionability.State != Blocked || !slices.Contains(r.Actionability.Reasons, want)) {
			t.Errorf("%d: %+v, want %s", r.Recommendation.ID, r.Actionability, want)
		}
	}
}

func TestRankIsDeterministicAndKeepsCurrenciesApart(t *testing.T) {
	now := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	priced := func(id int64, currency string, micros int64) Candidate {
		c := candidate(id, store.RecommendationPending, "high", now)
		c.Recommendation.SavingsEstimate = store.SavingsEstimate{Status: store.EstimateAvailable, Currency: currency, AmountMonthlyMicros: &micros}
		return c
	}
	// A large number in another currency must not outrank the configured one.
	input := []Candidate{priced(1, "JPY", 900_000_000), priced(2, "USD", 1_000_000), priced(3, "USD", 2_000_000), candidate(4, store.RecommendationPending, "high", now)}
	o := Options{Now: now, MaxAge: time.Hour, Currency: "USD"}
	want := []int64{3, 2, 4, 1}
	for range 4 {
		slices.Reverse(input)
		ranked := Rank(input, o)
		if !slices.Equal(order(ranked), want) || ranked[0].Ranking.Position != 1 {
			t.Fatalf("order = %v, want %v", order(ranked), want)
		}
	}
	if got := Rank(input, Options{Now: now, MaxAge: time.Hour}); !slices.Equal(order(got), []int64{4, 3, 2, 1}) {
		t.Fatalf("without a currency money must not order: %v", order(got))
	}
}

func TestRankScore(t *testing.T) {
	now := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	c := candidate(1, store.RecommendationPending, "high", now)
	c.Recommendation.Impact = &store.TechnicalImpact{ReductionRatio: 0.4}
	got := Rank([]Candidate{c}, Options{Now: now, MaxAge: time.Hour})[0].Ranking
	if got.Components != (ScoreComponents{Confidence: 30, Risk: 30, Reduction: 10, Readiness: 10, Freshness: 5}) || got.Score != 85 {
		t.Fatalf("ranking = %+v", got)
	}
}
