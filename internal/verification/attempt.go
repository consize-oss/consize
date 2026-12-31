package verification

import (
	"strings"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
)

// Collection statuses classify what the metrics source returned for one
// observation, independently of how the evidence was then judged. Anything but
// CollectionValid can never count as a pass.
const (
	CollectionValid             = "valid"
	CollectionPluginUnavailable = "plugin_unavailable"
	CollectionQueryFailed       = "query_failed"
	CollectionMissingSeries     = "missing_series"
	CollectionPartial           = "partial"
	CollectionStale             = "stale"
)

// ValidCollectionStatus reports whether s is a known collection status.
func ValidCollectionStatus(s string) bool {
	switch s {
	case CollectionValid, CollectionPluginUnavailable, CollectionQueryFailed, CollectionMissingSeries, CollectionPartial, CollectionStale:
		return true
	}
	return false
}

// Slot numbers the query-step interval an observation falls in, counted from
// the start of the run. A run records at most one attempt per slot, so a
// duplicate delivery, a worker takeover that collects again, or a manual
// refresh in the same interval cannot add to a streak. ok is false for a time
// before the run started.
func (r Run) Slot(at time.Time) (slot int64, ok bool) {
	if r.QueryStep <= 0 || at.Before(r.StartedAt) {
		return 0, false
	}
	return int64(at.Sub(r.StartedAt) / r.QueryStep), true
}

// RequiredKeys lists the signal keys a rule set compares, such as
// memory_working_set_bytes_p95.
func (r RuleSet) RequiredKeys() []string { return requiredKeys(r) }

// ClassifyCollection decides what the metrics source returned for one
// observation before the evidence is judged. Anything but CollectionValid means
// the observation cannot be compared with the baseline at all. The reason is a
// fixed sentence that never repeats provider text.
func ClassifyCollection(plan Plan, after plugin.MetricsSnapshot, windowStart, now time.Time) (status, reason string) {
	step := plan.RuleSet.Schedule.QueryStep
	oldest := 2 * step
	if oldest < 2*time.Minute {
		oldest = 2 * time.Minute
	}
	if after.CollectedAt.IsZero() || now.Sub(after.CollectedAt) > oldest {
		return CollectionStale, "the metrics source returned evidence that is too old to describe the workload now"
	}
	for _, key := range plan.RuleSet.RequiredKeys() {
		if _, present := after.Signals[key]; !present {
			return CollectionMissingSeries, "the metrics source returned no series for a required signal"
		}
		name := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(key, "_p95"), "_p99"), "_max")
		if _, covered := after.Coverage[name]; !covered {
			return CollectionMissingSeries, "the metrics source returned no timestamped coverage for a required signal"
		}
	}
	for _, key := range plan.RuleSet.RequiredKeys() {
		name := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(key, "_p95"), "_p99"), "_max")
		cov := after.Coverage[name]
		if cov.FirstSample.Before(windowStart) || cov.LastSample.After(now) {
			return CollectionPartial, "the evidence reaches outside the isolated verification window"
		}
	}
	return CollectionValid, ""
}

// CollectionEvaluation is the evaluation recorded for an observation that could
// not be compared: it carries no checks and is never a pass or a failure.
func CollectionEvaluation(plan Plan, status string, windowStart, now time.Time) Evaluation {
	outcome := OutcomeUnavailable
	if status == CollectionPartial || status == CollectionStale {
		outcome = OutcomeInconclusive
	}
	ev := Evaluation{
		ModelVersion: ModelVersion, PlanDigest: plan.Digest, RuleSetVersion: plan.RuleSet.Version,
		WindowStart: windowStart.UTC(), WindowEnd: now.UTC(), EvaluatedAt: now.UTC(),
		Outcome: outcome, Checks: []CheckResult{}, Reasons: []string{"collection: " + status},
		Rollback: RollbackAssessment{Reason: "no comparison was possible, so no conclusion about the workload was reached"},
	}
	ev.Statement = statement(ev)
	return ev
}
