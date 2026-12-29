package recommender

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/testevidence"
	"github.com/consize-oss/consize/pkg/evidence"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

func history(now time.Time, window, step time.Duration) plugin.MetricsSnapshot {
	count := int(window/step) + 1
	return testevidence.Attach(plugin.MetricsSnapshot{ResourceID: "test", PluginID: "prometheus-metrics", Window: window.String(), CollectedAt: now, Signals: map[string]any{"memory_working_set_bytes_p95": 100., "memory_working_set_bytes_max": 120.}, Coverage: map[string]plugin.MetricCoverage{"memory_working_set_bytes": {FirstSample: now.Add(-window), LastSample: now, Step: step, MaxGap: step, ActualPoints: count, ExpectedPoints: count}}})
}
func TestConfidenceRequiresActualHistory(t *testing.T) {
	now := time.Now()
	res := resource.Resource{ID: "test", Environment: resource.EnvProduction}
	for _, tc := range []struct {
		window time.Duration
		label  string
	}{{time.Hour, "low"}, {24 * time.Hour, "low"}, {7 * 24 * time.Hour, "medium"}, {11 * 24 * time.Hour, "medium"}, {14 * 24 * time.Hour, "high"}} {
		got := AssessConfidence(bootstrap.RecommenderConfig{MetricsPluginID: "prometheus-metrics", ActionPluginID: "kubernetes-action"}, res, history(now, tc.window, time.Minute), now)
		if got.Label != tc.label {
			t.Fatalf("%s: %+v", tc.window, got)
		}
	}
}
func TestConfidenceLabRestrictions(t *testing.T) {
	now := time.Now()
	cfg := bootstrap.RecommenderConfig{MetricsPluginID: "prometheus-metrics", ActionPluginID: "kubernetes-action", ConfidenceProfile: "lab"}
	for _, tc := range []struct{ environment, criticality, want string }{{resource.EnvDevelopment, resource.CriticalityLow, "medium"}, {resource.EnvProduction, resource.CriticalityLow, "low"}, {resource.EnvStaging, resource.CriticalityLow, "low"}, {resource.EnvDevelopment, resource.CriticalityHigh, "low"}} {
		res := resource.Resource{ID: "test", Environment: tc.environment, Criticality: tc.criticality}
		if got := AssessConfidence(cfg, res, history(now, 30*time.Minute, 30*time.Second), now); got.Label != tc.want {
			t.Fatalf("%+v: %+v", tc, got)
		}
	}
	if got := AssessConfidence(cfg, resource.Resource{ID: "test", Environment: resource.EnvDevelopment}, history(now, 14*24*time.Hour, time.Minute), now); got.Label != "medium" {
		t.Fatal("lab cannot receive high confidence")
	}
}
func TestConfidenceRejectsBadEvidence(t *testing.T) {
	now := time.Now()
	res := resource.Resource{ID: "test", Environment: resource.EnvProduction}
	for _, tc := range []struct {
		name   string
		mutate func(*plugin.MetricsSnapshot)
	}{
		{"stale", func(s *plugin.MetricsSnapshot) { s.CollectedAt = now.Add(-time.Hour) }},
		{"wrong resource", func(s *plugin.MetricsSnapshot) { s.ResourceID = "other" }},
		{"wrong plugin", func(s *plugin.MetricsSnapshot) { s.PluginID = "other" }},
		{"missing coverage", func(s *plugin.MetricsSnapshot) {
			s.Coverage = nil
			for i := range s.Records {
				s.Records[i].Extensions = nil
			}
		}},
		{"sparse", func(s *plugin.MetricsSnapshot) {
			c := s.Coverage["memory_working_set_bytes"]
			c.ActualPoints = 100
			s.Coverage["memory_working_set_bytes"] = c
		}},
		{"claimed long history", func(s *plugin.MetricsSnapshot) {
			c := s.Coverage["memory_working_set_bytes"]
			c.FirstSample = now.Add(-time.Hour)
			s.Coverage["memory_working_set_bytes"] = c
		}},
		{"large gap", func(s *plugin.MetricsSnapshot) {
			c := s.Coverage["memory_working_set_bytes"]
			c.MaxGap = time.Hour
			s.Coverage["memory_working_set_bytes"] = c
		}},
		{"unknown gap", func(s *plugin.MetricsSnapshot) {
			c := s.Coverage["memory_working_set_bytes"]
			c.MaxGap = 0
			s.Coverage["memory_working_set_bytes"] = c
		}},
		{"burst", func(s *plugin.MetricsSnapshot) { s.Signals["memory_working_set_bytes_max"] = 300. }},
		{"missing peak", func(s *plugin.MetricsSnapshot) { delete(s.Signals, "memory_working_set_bytes_max") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := history(now, 14*24*time.Hour, time.Minute)
			tc.mutate(&s)
			if got := AssessConfidence(bootstrap.RecommenderConfig{MetricsPluginID: "prometheus-metrics", ActionPluginID: "kubernetes-action"}, res, s, now); got.Label != "low" || len(got.Reasons) == 0 {
				t.Fatalf("bad evidence: %+v", got)
			}
		})
	}
}

func TestConfidenceScoreDoesNotOverrideEligibilityGates(t *testing.T) {
	now := time.Now().UTC()
	cfg := bootstrap.RecommenderConfig{MetricsPluginID: "prometheus-metrics", ActionPluginID: "kubernetes-action"}
	for _, tc := range []struct {
		name, reason string
		metadata     map[string]any
	}{
		{"rollout", "deployment_rollout_in_progress", map[string]any{"generation": float64(4), "observed_generation": float64(3), "desired_replicas": float64(3), "available_replicas": float64(3), "unavailable_replicas": float64(0)}},
		{"unavailable replicas", "deployment_replicas_unavailable", map[string]any{"generation": float64(4), "observed_generation": float64(4), "desired_replicas": float64(3), "available_replicas": float64(2), "unavailable_replicas": float64(1)}},
		{"unknown replica state", "deployment_replica_state_unknown", map[string]any{"generation": float64(4), "observed_generation": float64(4)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := resource.Resource{ID: "test", Environment: resource.EnvProduction, Metadata: map[string]any{"discovery": tc.metadata}}
			report := AssessConfidence(cfg, res, history(now, 14*24*time.Hour, time.Minute), now)
			if report.Eligible || report.Label != "low" || report.Score < 95 || !contains(report.Reasons, tc.reason) {
				t.Fatalf("high score must not override %s gate: %+v", tc.name, report)
			}
		})
	}
}

func TestConfidenceReportsVersionedDimensionsAndWeights(t *testing.T) {
	now := time.Now().UTC()
	report := AssessConfidence(bootstrap.RecommenderConfig{MetricsPluginID: "prometheus-metrics", ActionPluginID: "kubernetes-action"}, resource.Resource{ID: "test", Environment: resource.EnvProduction}, history(now, 14*24*time.Hour, time.Minute), now)
	if report.Model != ConfidenceModelVersion || !report.Eligible || report.Score < 95 {
		t.Fatalf("unexpected confidence report: %+v", report)
	}
	weights := 0.0
	names := map[string]bool{}
	for _, dimension := range report.Dimensions {
		weights += dimension.Weight
		if dimension.Name == "" || dimension.Score < 0 || dimension.Score > 100 || names[dimension.Name] {
			t.Fatalf("invalid confidence dimension: %+v", dimension)
		}
		names[dimension.Name] = true
	}
	if math.Abs(weights-1) > 1e-9 {
		t.Fatalf("dimension weights sum to %f, want 1", weights)
	}
}

func TestConfidenceParsesFrozenKubernetesDiscoveryNumbers(t *testing.T) {
	now := time.Now().UTC()
	res := resource.Resource{ID: "test", Environment: resource.EnvProduction, Metadata: map[string]any{"discovery": map[string]any{
		"generation": json.Number("4"), "observed_generation": json.Number("4"),
		"desired_replicas": json.Number("3"), "available_replicas": json.Number("3"), "unavailable_replicas": json.Number("0"),
	}}}
	report := AssessConfidence(bootstrap.RecommenderConfig{MetricsPluginID: "prometheus-metrics", ActionPluginID: "kubernetes-action"}, res, history(now, 14*24*time.Hour, time.Minute), now)
	if !report.Eligible || report.Label != "high" || contains(report.Reasons, "deployment_rollout_state_unknown") || contains(report.Reasons, "deployment_replica_state_unknown") {
		t.Fatalf("valid frozen Kubernetes discovery values were rejected: %+v", report)
	}
}

func TestHighNumericScoreCannotOverrideFailedPeakGate(t *testing.T) {
	now := time.Now().UTC()
	snapshot := history(now, 14*24*time.Hour, time.Minute)
	snapshot.Signals["memory_working_set_bytes_max"] = 300
	for i, record := range snapshot.Records {
		if record.Signal != "memory_working_set_bytes_max" {
			continue
		}
		*record.Value = 300
		sealed, err := evidence.Seal(record)
		if err != nil {
			t.Fatal(err)
		}
		snapshot.Records[i] = sealed
	}
	report := AssessConfidence(bootstrap.RecommenderConfig{MetricsPluginID: "prometheus-metrics", ActionPluginID: "kubernetes-action"}, resource.Resource{ID: "test", Environment: resource.EnvProduction}, snapshot, now)
	if report.Score < report.HighThreshold || report.Eligible || report.Label != "low" || !contains(report.Reasons, "burst_sensitive") {
		t.Fatalf("mandatory peak gate was overridden by the confidence score: %+v", report)
	}
}
