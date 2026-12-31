package recommendation

import (
	"math"
	"slices"
	"strings"
	"time"

	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/resource"
)

// RankVersion changes whenever a tier, score component or tie-break does.
const RankVersion = "rank-v1"

// Actionability is computed when a list is read. It is never stored, because it
// depends on the current resource, plugins, policy and time.
const (
	Actionable = "actionable"
	InProgress = "in_progress"
	Blocked    = "blocked"
	Closed     = "closed"
)

const (
	BlockedResourceMissing = "resource_missing"
	BlockedPlugin          = "action_plugin_unavailable"
	BlockedPolicy          = "policy_blocked"
	BlockedManual          = "manual_intervention_required"
)

var tiers = map[string]int{Actionable: 0, InProgress: 1, Blocked: 2, Closed: 3}

type Actionability struct {
	State   string   `json:"state"`
	Reasons []string `json:"reasons"`
}

type ScoreComponents struct {
	Confidence int `json:"confidence"`
	Risk       int `json:"risk"`
	Reduction  int `json:"reduction"`
	Readiness  int `json:"readiness"`
	Freshness  int `json:"freshness"`
}

type Ranking struct {
	Position   int             `json:"position"`
	Score      int             `json:"score"`
	Components ScoreComponents `json:"components"`
	// PricedAmountMicros is set only for an estimate in the ranking currency.
	PricedAmountMicros *int64 `json:"priced_amount_micros,omitempty"`
}

type Ranked struct {
	Recommendation store.Recommendation `json:"recommendation"`
	Actionability  Actionability        `json:"actionability"`
	Policy         *policy.Decision     `json:"policy,omitempty"`
	Ranking        Ranking              `json:"ranking"`
}

// Candidate is one stored proposal with the facts needed to rank it.
type Candidate struct {
	Recommendation store.Recommendation
	// Resource is nil when the registry no longer holds it.
	Resource        *resource.Resource
	PluginAvailable bool
	// Policy is nil when no decision could be made.
	Policy *policy.Decision
}

type Options struct {
	Now      time.Time
	MaxAge   time.Duration
	Currency string
}

// Assessable reports whether a proposal could still be approved, so callers only
// evaluate plugins and policy where the answer matters.
func Assessable(status store.RecommendationStatus) bool {
	return status == store.RecommendationPending || status == store.RecommendationPlanned
}

func actionability(c Candidate, o Options) Actionability {
	rec := c.Recommendation
	switch rec.Status {
	case store.RecommendationPending, store.RecommendationPlanned:
	case store.RecommendationApproved, store.RecommendationExecuting:
		return Actionability{State: InProgress, Reasons: []string{}}
	case store.RecommendationManualIntervention:
		return Actionability{State: Blocked, Reasons: []string{BlockedManual}}
	default:
		return Actionability{State: Closed, Reasons: []string{}}
	}
	reasons := []string{}
	if c.Resource == nil {
		reasons = append(reasons, BlockedResourceMissing)
	} else if reason := store.StaleReason(rec, *c.Resource, o.MaxAge, o.Now); reason != "" {
		reasons = append(reasons, reason)
	}
	if !c.PluginAvailable {
		reasons = append(reasons, BlockedPlugin)
	}
	if c.Policy != nil && c.Policy.Decision == policy.DecisionBlocked {
		reasons = append(reasons, BlockedPolicy)
	}
	if len(reasons) != 0 {
		return Actionability{State: Blocked, Reasons: reasons}
	}
	return Actionability{State: Actionable, Reasons: []string{}}
}

func components(c Candidate, o Options) ScoreComponents {
	rec := c.Recommendation
	out := ScoreComponents{
		Confidence: map[string]int{"high": 30, "medium": 20}[rec.Confidence],
		Risk:       map[string]int{store.RiskLow: 30, store.RiskMedium: 15}[rec.Risk],
	}
	if rec.Impact != nil && rec.Impact.ReductionRatio > 0 {
		out.Reduction = int(math.Round(math.Min(rec.Impact.ReductionRatio, 1) * 25))
	}
	if c.Resource != nil {
		if owner := strings.TrimSpace(c.Resource.Owner); owner != "" && !strings.EqualFold(owner, resource.OwnerUnassigned) {
			out.Readiness += 5
		}
		switch c.Resource.Environment {
		case resource.EnvProduction, resource.EnvStaging, resource.EnvDevelopment:
			out.Readiness += 5
		}
	}
	if o.MaxAge > 0 && !rec.CreatedAt.IsZero() {
		remaining := 1 - float64(max(o.Now.Sub(rec.CreatedAt), 0))/float64(o.MaxAge)
		out.Freshness = int(math.Ceil(5 * math.Max(remaining, 0)))
	}
	return out
}

func pricedAmount(rec store.Recommendation, currency string) *int64 {
	e := rec.SavingsEstimate
	if e.Status != store.EstimateAvailable || e.AmountMonthlyMicros == nil || currency == "" || e.Currency != currency {
		return nil
	}
	amount := *e.AmountMonthlyMicros
	return &amount
}

// Rank orders candidates. Actionability decides first, so an expired, blocked or
// closed proposal never sits above one that can be approved. Money only breaks
// ties between equal scores, and only within one currency.
func Rank(candidates []Candidate, o Options) []Ranked {
	out := make([]Ranked, 0, len(candidates))
	for _, c := range candidates {
		parts := components(c, o)
		out = append(out, Ranked{
			Recommendation: c.Recommendation, Actionability: actionability(c, o), Policy: c.Policy,
			Ranking: Ranking{
				Components: parts, Score: parts.Confidence + parts.Risk + parts.Reduction + parts.Readiness + parts.Freshness,
				PricedAmountMicros: pricedAmount(c.Recommendation, o.Currency),
			},
		})
	}
	amount := func(r Ranked) int64 {
		if r.Ranking.PricedAmountMicros == nil {
			return 0
		}
		return *r.Ranking.PricedAmountMicros
	}
	slices.SortFunc(out, func(a, b Ranked) int {
		if d := tiers[a.Actionability.State] - tiers[b.Actionability.State]; d != 0 {
			return d
		}
		if d := b.Ranking.Score - a.Ranking.Score; d != 0 {
			return d
		}
		if x, y := amount(a), amount(b); x != y {
			if x > y {
				return -1
			}
			return 1
		}
		if d := b.Recommendation.CreatedAt.Compare(a.Recommendation.CreatedAt); d != 0 {
			return d
		}
		if a.Recommendation.ID > b.Recommendation.ID {
			return -1
		}
		if a.Recommendation.ID < b.Recommendation.ID {
			return 1
		}
		return 0
	})
	for i := range out {
		out[i].Ranking.Position = i + 1
	}
	return out
}
