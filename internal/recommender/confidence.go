package recommender

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/evidence/quality"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

const ConfidenceModelVersion = "confidence-eligibility-v2"

type ConfidenceDimension struct {
	Name   string  `json:"name"`
	Score  float64 `json:"score"`
	Weight float64 `json:"weight"`
	Reason string  `json:"reason"`
}

// ConfidenceReport is a reproducible explanation. Eligible is an independent
// mandatory gate; the score never grants eligibility.
type ConfidenceReport struct {
	Model           string                `json:"model"`
	Label           string                `json:"label"`
	Score           int                   `json:"score"`
	Eligible        bool                  `json:"eligible"`
	MediumThreshold int                   `json:"medium_threshold"`
	HighThreshold   int                   `json:"high_threshold"`
	Profile         string                `json:"profile"`
	Environment     string                `json:"environment"`
	Criticality     string                `json:"criticality"`
	Signal          string                `json:"signal"`
	PeakWindow      string                `json:"peak_window"`
	PeakThreshold   float64               `json:"peak_threshold_ratio"`
	RequiredHistory string                `json:"required_history"`
	ObservedHistory string                `json:"observed_history"`
	CoverageRatio   float64               `json:"coverage_ratio"`
	PeakToP95Ratio  float64               `json:"peak_to_p95_ratio"`
	Observation     string                `json:"observation_limitations"`
	AssessedAt      time.Time             `json:"assessed_at"`
	CollectedAt     time.Time             `json:"collected_at"`
	Dimensions      []ConfidenceDimension `json:"dimensions"`
	Reasons         []string              `json:"reasons"`
	Remediations    []string              `json:"remediations"`
}

func AssessConfidence(cfg bootstrap.RecommenderConfig, res resource.Resource, snapshot plugin.MetricsSnapshot, now time.Time) ConfidenceReport {
	cfg = withDefaults(cfg)
	signal := strings.TrimSuffix(cfg.MetricKey, "_p95")
	report := ConfidenceReport{Model: ConfidenceModelVersion, Label: "low", MediumThreshold: 50, HighThreshold: 95, Profile: cfg.ConfidenceProfile, Environment: res.Environment, Criticality: res.Criticality, Signal: signal, CollectedAt: snapshot.CollectedAt, AssessedAt: now.UTC(), Eligible: true, Observation: "This score describes only the observed window; it does not predict future spikes, seasonality, deployments, or incidents.", Dimensions: []ConfidenceDimension{}, Reasons: []string{}, Remediations: []string{}}
	production := res.Environment == resource.EnvProduction || res.Criticality == resource.CriticalityHigh
	highHistory := 7 * 24 * time.Hour
	if production {
		highHistory = 14 * 24 * time.Hour
	}
	assessment := AssessQuality(cfg, res, snapshot, now)
	report.RequiredHistory = assessment.Thresholds.MinHistory
	report.PeakWindow = snapshot.Window
	report.PeakThreshold = assessment.Thresholds.MaximumPeakRatio
	report.Eligible = assessment.Eligible
	if snapshot.ResourceID != res.ID || snapshot.PluginID != cfg.MetricsPluginID {
		report.Eligible = false
		report.Reasons = appendUnique(report.Reasons, "metrics_identity_mismatch")
		report.Remediations = appendUnique(report.Remediations, "Collect evidence for this resource from the configured metrics plugin.")
	}
	if reasons, remediation := activeRolloutBlock(res); len(reasons) > 0 {
		report.Eligible = false
		for _, reason := range reasons {
			report.Reasons = appendUnique(report.Reasons, reason)
		}
		for _, guidance := range remediation {
			report.Remediations = appendUnique(report.Remediations, guidance)
		}
	}
	span := time.Duration(0)
	historySeen, coverageSeen := false, false
	for _, dimension := range assessment.Dimensions {
		if dimension.Observed == nil {
			continue
		}
		switch dimension.Name {
		case "history":
			d := time.Duration(*dimension.Observed * float64(time.Second))
			if !historySeen || d < span {
				span = d
			}
			historySeen = true
		case "coverage", "source_coverage":
			if !coverageSeen || *dimension.Observed < report.CoverageRatio {
				report.CoverageRatio = *dimension.Observed
			}
			coverageSeen = true
		case "peak":
			report.PeakToP95Ratio = *dimension.Observed
		}
	}
	report.ObservedHistory = span.String()
	report.Dimensions = append(report.Dimensions,
		qualityDimension(assessment, "evidence_quality", .20, []string{"provenance", "availability", "sample_count"}, "Evidence is attributable, present and sufficiently sampled."),
		qualityDimension(assessment, "continuity", .15, []string{"continuity", "source_continuity", "gaps", "source_gaps"}, "Observed time-series continuity and maximum gaps."),
		qualityDimension(assessment, "mapping_certainty", .10, []string{"mapping"}, "Evidence-to-resource mapping certainty."),
		qualityDimension(assessment, "workload_stability", .10, []string{"cardinality", "replica_change", "replicas", "containers", "workload_age", "workload_change"}, "Container coverage and workload or replica stability across the evidence window."),
	)
	historyScore := 0.0
	if historySeen && highHistory > 0 {
		historyScore = min(100, 100*float64(span)/float64(highHistory))
	}
	report.Dimensions = append(report.Dimensions, ConfidenceDimension{Name: "history", Score: historyScore, Weight: .20, Reason: "Observed history relative to the environment-specific high-confidence window."})
	coverageScore := 0.0
	if coverageSeen {
		coverageScore = min(100, max(0, report.CoverageRatio*100))
	}
	report.Dimensions = append(report.Dimensions, ConfidenceDimension{Name: "coverage", Score: coverageScore, Weight: .15, Reason: "Measured time coverage."})
	peakScore := 0.0
	if report.PeakToP95Ratio > 0 {
		peakScore = min(100, 100*assessment.Thresholds.MaximumPeakRatio/report.PeakToP95Ratio)
	}
	report.Dimensions = append(report.Dimensions, ConfidenceDimension{Name: "peak_exposure", Score: peakScore, Weight: .05, Reason: "Lower max-to-p95 ratios indicate fewer observed bursts; this does not forecast future peaks."})
	freshScore := 0.0
	maxAge, maxAgeErr := time.ParseDuration(assessment.Thresholds.MaxAge)
	if maxAgeErr == nil && maxAge > 0 && !snapshot.CollectedAt.IsZero() && !snapshot.CollectedAt.After(now) {
		freshScore = max(0, 100*(1-float64(now.Sub(snapshot.CollectedAt))/float64(maxAge)))
	}
	report.Dimensions = append(report.Dimensions, ConfidenceDimension{Name: "freshness", Score: freshScore, Weight: .05, Reason: "Age of the evidence snapshot."})
	for _, d := range report.Dimensions {
		report.Score += int(d.Score*d.Weight + .5)
	}
	report.Score = min(100, report.Score)
	if !assessment.Eligible {
		report.Eligible = false
		for _, d := range assessment.Dimensions {
			if d.Mandatory && d.Status != "pass" {
				report.Reasons = appendUnique(report.Reasons, d.Code)
				report.Remediations = appendUnique(report.Remediations, d.Message)
			}
		}
	}
	if cfg.ConfidenceProfile == "lab" && (res.Environment != resource.EnvDevelopment || res.Criticality == resource.CriticalityHigh) {
		report.Eligible = false
		report.Reasons = appendUnique(report.Reasons, "lab_profile_restricted")
		report.Remediations = appendUnique(report.Remediations, "Use the standard profile for production or high-criticality workloads.")
	}
	if !report.Eligible {
		report.Label = "low"
		return report
	}
	switch {
	case report.Score >= report.HighThreshold && span >= highHistory && report.CoverageRatio >= .98:
		report.Label = "high"
	case report.Score >= 50:
		report.Label = "medium"
	default:
		report.Label = "low"
	}
	if cfg.ConfidenceProfile == "lab" && report.Label == "high" {
		report.Label = "medium"
	}
	if report.Label == "low" {
		report.Eligible = false
		report.Reasons = appendUnique(report.Reasons, "confidence_below_action_threshold")
		report.Remediations = appendUnique(report.Remediations, "Collect a longer, fresher, more complete and stable observation window.")
	}
	if report.Score >= report.HighThreshold && report.Label != "high" {
		report.Reasons = appendUnique(report.Reasons, "high_confidence_history_or_coverage_not_met")
		report.Remediations = appendUnique(report.Remediations, fmt.Sprintf("Collect at least %s of history with at least 98%% coverage for high confidence.", highHistory))
	}
	if report.Label != "low" {
		report.Reasons = append(report.Reasons, fmt.Sprintf("confidence score %d from versioned quality, history, coverage, peak and freshness dimensions", report.Score))
	}
	return report
}

func qualityDimension(a quality.Assessment, name string, weight float64, names []string, reason string) ConfidenceDimension {
	passed, total := 0, 0
	for _, d := range a.Dimensions {
		if !d.Mandatory || !contains(names, d.Name) {
			continue
		}
		total++
		if d.Status == "pass" {
			passed++
		}
	}
	score := 0.0
	if total > 0 {
		score = 100 * float64(passed) / float64(total)
	}
	return ConfidenceDimension{Name: name, Score: score, Weight: weight, Reason: reason}
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

func appendUnique(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

// activeRolloutBlock uses bounded, provider-neutral discovery fields when they
// are available. Unknown or malformed optional fields never become evidence of
// a healthy rollout; the historical topology quality gate remains authoritative.
func activeRolloutBlock(res resource.Resource) ([]string, []string) {
	discovery, ok := res.Metadata["discovery"].(map[string]any)
	if !ok || len(discovery) == 0 {
		return nil, nil
	}
	reasons, remediation := []string{}, []string{}
	generation, generationOK := finiteNumber(discovery["generation"])
	observed, observedOK := finiteNumber(discovery["observed_generation"])
	if !generationOK || !observedOK {
		reasons = append(reasons, "deployment_rollout_state_unknown")
		remediation = append(remediation, "Refresh Kubernetes discovery so the current and observed Deployment generations are available.")
	} else if generationOK && observed < generation {
		reasons = append(reasons, "deployment_rollout_in_progress")
		remediation = append(remediation, "Wait for the Deployment controller to observe the latest generation, then collect fresh evidence.")
	}
	desired, desiredOK := finiteNumber(discovery["desired_replicas"])
	available, availableOK := finiteNumber(discovery["available_replicas"])
	unavailable, unavailableOK := finiteNumber(discovery["unavailable_replicas"])
	if !desiredOK || !availableOK || !unavailableOK {
		reasons = append(reasons, "deployment_replica_state_unknown")
		remediation = append(remediation, "Refresh Kubernetes discovery so desired and available replica counts are available.")
	} else if available < desired || unavailable > 0 {
		reasons = append(reasons, "deployment_replicas_unavailable")
		remediation = append(remediation, "Restore the desired available replica count and collect fresh evidence after the workload stabilizes.")
	}
	return reasons, remediation
}

func finiteNumber(value any) (float64, bool) {
	var n float64
	switch typed := value.(type) {
	case float64:
		n = typed
	case float32:
		n = float64(typed)
	case int:
		n = float64(typed)
	case int32:
		n = float64(typed)
	case int64:
		n = float64(typed)
	case json.Number:
		parsed, err := strconv.ParseFloat(typed.String(), 64)
		if err != nil {
			return 0, false
		}
		n = parsed
	default:
		return 0, false
	}
	return n, !math.IsNaN(n) && !math.IsInf(n, 0) && n >= 0
}

func AssessQuality(cfg bootstrap.RecommenderConfig, res resource.Resource, snapshot plugin.MetricsSnapshot, now time.Time) quality.Assessment {
	cfg = withDefaults(cfg)
	production := res.Environment == resource.EnvProduction || res.Criticality == resource.CriticalityHigh
	thresholds, err := quality.Resolve(cfg.Quality, quality.Recommendation, production, cfg.ConfidenceProfile == "lab")
	if err != nil {
		return quality.Assess(quality.Input{Invalid: true}, quality.Recommendation, thresholds, now)
	}
	if snapshot.ResourceID != res.ID || snapshot.PluginID != cfg.MetricsPluginID {
		snapshot.Records = nil
	}
	unit := "bytes"
	if cfg.ResourceKind == "cpu" {
		unit = "cores"
	}
	return snapshot.AssessQuality([]quality.Signal{{Name: cfg.MetricKey, Unit: unit, PeakName: quality.BaseSignal(cfg.MetricKey) + "_max"}}, quality.Recommendation, thresholds, now)
}

// ConfidenceForRecommendation revalidates the proposal's resource dimension
// against fresh evidence using operator configuration, never caller thresholds.
func ConfidenceForRecommendation(cfg bootstrap.RecommenderConfig, rec store.Recommendation, res resource.Resource, snapshot plugin.MetricsSnapshot, at time.Time) ConfidenceReport {
	kind, _ := rec.Current["resource"].(string)
	configured := withDefaults(cfg)
	if kind != "" && kind != configured.ResourceKind {
		configured.ResourceKind = kind
		configured.MetricKey = ""
		configured.CurrentRequestKey = ""
		configured.CurrentLimitKey = ""
		configured = withDefaults(configured)
	}
	container, _ := rec.Current["container"].(string)
	if container != "" {
		key := plugin.ContainerSignal(container, configured.MetricKey)
		trace, _ := rec.Parameters["headroom"].(map[string]any)
		originalMetric, _ := trace["metric"].(string)
		if originalMetric == key {
			configured.MetricKey = key
		}
		for _, record := range snapshot.Records {
			if record.Signal == key {
				configured.MetricKey = key
				break
			}
		}
	}
	return AssessConfidence(configured, res, snapshot, at)
}
