// Package recommendation classifies, prepares and ranks stored proposals. It
// does not generate proposals, decide policy or execute anything.
package recommendation

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/resource"
)

// RiskVersion changes whenever a factor, threshold or combination rule does.
const RiskVersion = "risk-v1"

const (
	highReduction   = 0.40
	mediumReduction = 0.20
	// StatefulLabel lets an operator declare a workload that holds state.
	StatefulLabel = "consize.io/stateful"
)

var riskRank = map[string]int{store.RiskLow: 0, store.RiskMedium: 1, store.RiskHigh: 2}

// Impact derives the technical change from the proposal. It returns nil when the
// proposal does not state a comparable request, so nothing is invented.
func Impact(rec store.Recommendation, res resource.Resource) *store.TechnicalImpact {
	kind, _ := rec.Proposed["resource"].(string)
	unit := map[string]string{"cpu": "millicores", "memory": "bytes"}[kind]
	current, currentOK := integer(rec.Current["request"])
	proposed, proposedOK := integer(rec.Proposed["request"])
	if unit == "" || !currentOK || !proposedOK || current <= 0 || proposed < 0 {
		return nil
	}
	container, _ := rec.Proposed["container"].(string)
	out := &store.TechnicalImpact{
		Resource: kind, Unit: unit, Container: container, CurrentRequest: current, ProposedRequest: proposed,
		ReductionPerReplica: current - proposed, ReductionRatio: math.Round(float64(current-proposed)/float64(current)*1e4) / 1e4,
	}
	if replicas, ok := integer(res.Metadata["replicas"]); ok && replicas >= 0 {
		out.Replicas = &replicas
		reduction := out.ReductionPerReplica
		if replicas == 0 || reduction <= math.MaxInt64/replicas && reduction >= math.MinInt64/replicas {
			total := reduction * replicas
			out.TotalReduction = &total
		}
	}
	return out
}

// Assess explains the operational risk of applying a proposal. The level is the
// highest factor. Missing facts raise risk rather than lowering it.
func Assess(rec store.Recommendation, res resource.Resource, impact *store.TechnicalImpact) store.RiskAssessment {
	factors, notAssessed := []store.RiskFactor{}, []string{}
	add := func(code, level, detail string) {
		factors = append(factors, store.RiskFactor{Code: code, Level: level, Detail: detail})
	}

	production := res.Environment == resource.EnvProduction
	switch res.Environment {
	case resource.EnvProduction:
		add("environment_production", store.RiskMedium, "The workload runs in production.")
	case resource.EnvStaging, resource.EnvDevelopment:
	default:
		add("environment_unknown", store.RiskMedium, "The environment is not known.")
	}

	switch {
	case res.Criticality == resource.CriticalityHigh && production:
		add("criticality_high_in_production", store.RiskHigh, "A high-criticality production workload.")
	case res.Criticality == resource.CriticalityHigh:
		add("criticality_high", store.RiskMedium, "The workload is marked high criticality.")
	case !confirmed(res, "criticality"):
		add("criticality_unconfirmed", store.RiskMedium, "No one has confirmed how critical this workload is.")
	}

	if impact == nil {
		add("impact_unknown", store.RiskMedium, "The size of the change cannot be determined.")
	} else if impact.ReductionRatio > highReduction {
		add("reduction_large", store.RiskHigh, fmt.Sprintf("The request falls by %.0f%%.", impact.ReductionRatio*100))
	} else if impact.ReductionRatio > mediumReduction {
		add("reduction_moderate", store.RiskMedium, fmt.Sprintf("The request falls by %.0f%%.", impact.ReductionRatio*100))
	}

	switch rec.Confidence {
	case "high":
	case "medium":
		add("confidence_medium", store.RiskMedium, "Evidence supports the change with medium confidence.")
	default:
		add("confidence_low", store.RiskHigh, "Evidence confidence is low or not stated.")
	}

	switch replicas, ok := integer(res.Metadata["replicas"]); {
	case !ok:
		add("replicas_unknown", store.RiskMedium, "The replica count is not known.")
	case replicas == 1:
		add("single_replica", store.RiskMedium, "A single replica has no redundancy during rollout.")
	}

	if strings.EqualFold(res.Labels[StatefulLabel], "true") {
		add("stateful_workload", store.RiskHigh, "The workload is labelled as stateful.")
	} else if res.Labels[StatefulLabel] == "" {
		notAssessed = append(notAssessed, "statefulness")
	}

	if observed, ok := res.Metadata["discovery"].(map[string]any); !ok {
		notAssessed = append(notAssessed, "rollout")
	} else if rolling(observed) {
		add("rollout_in_progress", store.RiskHigh, "A rollout was incomplete when the workload was observed.")
	}

	if restarted, seen := restarts(rec); !seen {
		notAssessed = append(notAssessed, "restarts")
	} else if restarted {
		add("recent_restarts", store.RiskHigh, "The evidence shows restarts or OOM kills.")
	}

	if limit, ok := integer(rec.Current["limit"]); !ok {
		notAssessed = append(notAssessed, "limits")
	} else if limit == 0 {
		add("limit_missing", store.RiskMedium, "No limit is set for the changed resource.")
	}

	level := store.RiskLow
	for _, factor := range factors {
		if riskRank[factor.Level] > riskRank[level] {
			level = factor.Level
		}
	}
	sort.SliceStable(factors, func(i, j int) bool { return riskRank[factors[i].Level] > riskRank[factors[j].Level] })
	return store.RiskAssessment{Version: RiskVersion, Level: level, Factors: factors, NotAssessed: notAssessed}
}

func confirmed(res resource.Resource, field string) bool {
	mapping, ok := res.Metadata["mapping"].(map[string]any)
	if !ok {
		// Manually registered resources state their own metadata.
		return res.Criticality != ""
	}
	raw, err := json.Marshal(mapping["provenance"])
	if err != nil {
		return false
	}
	var provenance map[string]struct {
		Confirmed bool `json:"confirmed"`
	}
	return json.Unmarshal(raw, &provenance) == nil && provenance[field].Confirmed
}

func rolling(observed map[string]any) bool {
	generation, g := integer(observed["generation"])
	seen, s := integer(observed["observed_generation"])
	desired, d := integer(observed["desired_replicas"])
	updated, u := integer(observed["updated_replicas"])
	unavailable, _ := integer(observed["unavailable_replicas"])
	return g && s && seen < generation || d && u && updated < desired || unavailable > 0
}

// restarts reports whether the evidence shows instability, and whether it
// carried any restart or OOM signal for this target at all.
func restarts(rec store.Recommendation) (restarted, seen bool) {
	for _, record := range rec.EvidenceSnapshot {
		if !strings.Contains(record.Signal, "restarts_30m") && !strings.Contains(record.Signal, "oom_events_30m") {
			continue
		}
		if record.Value == nil {
			continue
		}
		seen = true
		restarted = restarted || *record.Value > 0
	}
	return restarted, seen
}

// integer reads an exact whole number as stored in memory or decoded from JSON.
func integer(value any) (int64, bool) {
	switch v := value.(type) {
	case int:
		return int64(v), true
	case int32:
		return int64(v), true
	case int64:
		return v, true
	case float64:
		return int64(v), !math.IsNaN(v) && math.Trunc(v) == v && math.Abs(v) <= 1<<53
	case json.Number:
		n, err := v.Int64()
		return n, err == nil
	case string:
		n, err := strconv.ParseInt(v, 10, 64)
		return n, err == nil
	}
	return 0, false
}
