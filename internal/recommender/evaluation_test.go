package recommender

import (
	"context"
	"encoding/json"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/testevidence"
	"github.com/consize-oss/consize/pkg/evidence"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

func testConfig() bootstrap.RecommenderConfig {
	return bootstrap.RecommenderConfig{MetricsPluginID: "prometheus-metrics", ActionPluginID: "kubernetes-action"}
}
func TestHeadroomIntegerBounds(t *testing.T) {
	cases := []struct {
		name, kind string
		current    int64
		usage      float64
		want       int64
	}{
		{"memory conservative cap", "memory", 512 << 20, 100 << 20, 384 << 20},
		{"CPU cap", "cpu", 1000, .1, 750},
		{"CPU fractional rounds up", "cpu", 1000, .5001, 751},
		{"odd CPU cap", "cpu", 1001, .1, 751},
		{"memory no reduction", "memory", 512 << 20, 400 << 20, 600 << 20},
		{"minimum CPU", "cpu", 5, .001, 10},
		{"minimum memory", "memory", 8 << 20, 1, 16 << 20},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			c := withDefaults(bootstrap.RecommenderConfig{ResourceKind: tt.kind})
			scale := int64(1)
			if tt.kind == "cpu" {
				scale = 1000
			}
			got, _, err := calculate(tt.current, tt.usage, scale, c)
			if err != nil || got != tt.want {
				t.Fatalf("got %d, %v; want %d", got, err, tt.want)
			}
		})
	}
	for _, v := range []float64{0, -1, math.NaN(), math.Inf(1), math.MaxFloat64} {
		if _, _, err := calculate(math.MaxInt64, v, 1000, withDefaults(bootstrap.RecommenderConfig{})); err == nil {
			t.Fatalf("invalid quantity accepted: %v", v)
		}
	}
	for _, v := range []any{1.2, math.Inf(1), float64(1 << 54), "9223372036854775808", "1.0", nil} {
		if _, err := integer(v); err == nil {
			t.Fatalf("inexact integer accepted: %v", v)
		}
	}
	if got, err := integer(json.Number("9223372036854775807")); err != nil || got != math.MaxInt64 {
		t.Fatal("lost int64 precision")
	}
}
func evaluationFixture(t *testing.T) (Input, time.Time) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Millisecond)
	res := resource.Resource{ID: "test", Type: resource.TypeKubernetesDeployment, Environment: resource.EnvDevelopment, CurrentState: map[string]any{"cpu_request_millicores": int64(1200), "memory_request_bytes": int64(640 << 20)}, Metadata: map[string]any{"uid": "deployment-1", "resource_version": "10", "mapping": map[string]any{"version": "kubernetes-deployment-mapper-v1", "containers": []any{
		map[string]any{"name": "app", "kind": "container", "requests": []any{map[string]any{"resource": "cpu", "unit": "millicores", "value": "1000"}, map[string]any{"resource": "memory", "unit": "bytes", "value": "536870912"}}, "limits": []any{map[string]any{"resource": "memory", "unit": "bytes", "value": "1073741824"}}},
		map[string]any{"name": "sidecar", "kind": "container", "requests": []any{map[string]any{"resource": "cpu", "unit": "millicores", "value": "200"}, map[string]any{"resource": "memory", "unit": "bytes", "value": "134217728"}}},
	}}}}
	s := testevidence.Attach(plugin.MetricsSnapshot{ResourceID: res.ID, PluginID: "prometheus-metrics", CollectedAt: now, Window: "24h", Signals: map[string]any{"cpu_cores_p95": .3, "cpu_cores_max": .3, "memory_working_set_bytes_p95": float64(160 << 20), "memory_working_set_bytes_max": float64(160 << 20)}})
	originals := append([]evidence.Record(nil), s.Records...)
	for _, name := range []string{"app", "sidecar"} {
		for _, parent := range originals {
			r := parent
			r.Signal = plugin.ContainerSignal(name, parent.Signal)
			r.Extensions = map[string]string{}
			for k, v := range parent.Extensions {
				r.Extensions[k] = v
			}
			r.Extensions["mapping_container"] = name
			v := *parent.Value
			if name == "sidecar" {
				v /= 4
			}
			r.Value = evidence.Number(v)
			sealed, err := evidence.Seal(r)
			if err != nil {
				t.Fatal(err)
			}
			s.Records = append(s.Records, sealed)
			s.Signals[r.Signal] = v
		}
	}
	return Input{Resource: res, Evidence: []plugin.MetricsSnapshot{s}}, now
}
func TestIndependentContainerCPUAndMemoryDecisions(t *testing.T) {
	in, now := evaluationFixture(t)
	cfg := testConfig()
	cfg.ResourceKinds = []string{"cpu", "memory"}
	r := New(cfg)
	results, err := r.Evaluate(context.Background(), in, now)
	if err != nil || len(results) != 4 {
		t.Fatal(results, err)
	}
	wants := []int64{750, 150, 384 << 20, 96 << 20}
	for i, v := range results {
		if v.Status != "actionable" || v.Recommendation == nil {
			t.Fatalf("decision %d: %+v", i, v)
		}
		patch := v.Recommendation.Parameters["patch"].(map[string]any)
		if patch["container"] != v.Container || patch["proposed_request"] != wants[i] {
			t.Fatal("incorrect container target", patch)
		}
		if v.Recommendation.AlgorithmVersion != AlgorithmVersion {
			t.Fatal("missing version")
		}
	}
	again, err := r.Evaluate(context.Background(), in, now)
	if err != nil || !reflect.DeepEqual(results, again) {
		t.Fatal("identical evaluation is not deterministic", err)
	}
	// Mutating caller-owned facts must not rewrite the frozen trace/evidence.
	in.Resource.CurrentState["memory_request_bytes"] = 1
	if reflect.DeepEqual(results[0].Recommendation.Parameters["headroom"].(map[string]any)["resource_snapshot"].(map[string]any)["current_state"], in.Resource.CurrentState) {
		t.Fatal("resource snapshot aliases input")
	}
}
func TestMixedEvidenceDoesNotHideIndependentDecision(t *testing.T) {
	in, now := evaluationFixture(t)
	cfg := testConfig()
	cfg.ResourceKinds = []string{"cpu", "memory"}
	key := plugin.ContainerSignal("sidecar", "memory_working_set_bytes_p95")
	delete(in.Evidence[0].Signals, key)
	results, err := New(cfg).Evaluate(context.Background(), in, now)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, v := range results {
		if v.Status == "actionable" {
			count++
		}
		if v.Container == "sidecar" && v.ResourceKind == "memory" && v.Status != "insufficient_evidence" {
			t.Fatal("bad memory evidence not withheld")
		}
	}
	if count != 3 {
		t.Fatalf("actionable=%d, want 3; %+v", count, results)
	}
}
func TestContainerEvidenceNeverInferredFromAggregate(t *testing.T) {
	in, now := evaluationFixture(t)
	kept := []evidence.Record{}
	for _, r := range in.Evidence[0].Records {
		if r.Extensions["mapping_container"] == "" {
			kept = append(kept, r)
		}
	}
	in.Evidence[0].Records = kept
	results, err := New(testConfig()).Evaluate(context.Background(), in, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range results {
		if r.Code != "container_evidence_missing" || r.Recommendation != nil {
			t.Fatal("aggregate evidence apportioned to sidecars", r)
		}
	}
}
func TestStructuredNoOpAndLimitStrategies(t *testing.T) {
	in, now := evaluationFixture(t)
	cfg := testConfig()
	cfg.LimitStrategy = "require_limit"
	results, err := New(cfg).Evaluate(context.Background(), in, now)
	if err != nil {
		t.Fatal(err)
	}
	if results[0].Status != "actionable" || results[1].Code != "limit_required" {
		t.Fatal(results)
	}
	cfg = testConfig()
	cfg.MinimumChange = 1 << 30
	results, err = New(cfg).Evaluate(context.Background(), in, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range results {
		if r.Status != "no_op" || r.Recommendation != nil {
			t.Fatal(r)
		}
	}
}
func TestConfigurationRejectedBeforeEvaluation(t *testing.T) {
	in, now := evaluationFixture(t)
	for _, mutate := range []func(*bootstrap.RecommenderConfig){func(c *bootstrap.RecommenderConfig) { c.ResourceKind = "gpu" }, func(c *bootstrap.RecommenderConfig) { c.LimitStrategy = "proportional" }, func(c *bootstrap.RecommenderConfig) { c.HeadroomRatio = math.NaN() }, func(c *bootstrap.RecommenderConfig) { c.MaxReductionRatio = .26 }, func(c *bootstrap.RecommenderConfig) { c.Rounding = -1 }, func(c *bootstrap.RecommenderConfig) { c.ResourceKinds = []string{"cpu", "cpu"} }} {
		cfg := testConfig()
		mutate(&cfg)
		if _, err := New(cfg).Evaluate(context.Background(), in, now); err == nil {
			t.Fatal("invalid configuration accepted", cfg)
		}
	}
}

func TestConfidenceRevalidationUsesCPUAndContainerDimension(t *testing.T) {
	in, now := evaluationFixture(t)
	cfg := testConfig()
	cfg.ResourceKinds = []string{"cpu", "memory"}
	results, err := New(cfg).Evaluate(context.Background(), in, now)
	if err != nil {
		t.Fatal(err)
	}
	rec := *results[0].Recommendation
	report := ConfidenceForRecommendation(cfg, rec, in.Resource, in.Evidence[0], now)
	if report.Label == "low" || report.Signal != plugin.ContainerSignal("app", "cpu_cores") {
		t.Fatal("CPU proposal revalidated as aggregate memory", report)
	}
}
func TestContainerIdentityCannotBeChangedWithoutResealing(t *testing.T) {
	in, now := evaluationFixture(t)
	key := plugin.ContainerSignal("app", "memory_working_set_bytes_p95")
	for i := range in.Evidence[0].Records {
		if in.Evidence[0].Records[i].Signal == key {
			in.Evidence[0].Records[i].Extensions["mapping_container"] = "sidecar"
		}
	}
	results, err := New(testConfig()).Evaluate(context.Background(), in, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range results {
		if r.Status == "actionable" {
			t.Fatal("tampered provenance accepted", r)
		}
	}
}

func TestScopedConfidenceCannotFallBackToAggregate(t *testing.T) {
	in, now := evaluationFixture(t)
	cfg := testConfig()
	results, err := New(cfg).Evaluate(context.Background(), in, now)
	if err != nil || results[0].Recommendation == nil {
		t.Fatal(results, err)
	}
	rec := *results[0].Recommendation
	snapshot := in.Evidence[0]
	snapshot.Records = nil
	for _, record := range in.Evidence[0].Records {
		if record.Extensions["mapping_container"] == "" {
			snapshot.Records = append(snapshot.Records, record)
		}
	}
	report := ConfidenceForRecommendation(cfg, rec, in.Resource, snapshot, now)
	if report.Label != "low" || report.Signal != plugin.ContainerSignal("app", "memory_working_set_bytes") {
		t.Fatal("scoped proposal accepted aggregate baseline", report)
	}
}

func TestSealedPeakMustBelongToTargetContainer(t *testing.T) {
	in, now := evaluationFixture(t)
	key := plugin.ContainerSignal("app", "memory_working_set_bytes_max")
	for i, record := range in.Evidence[0].Records {
		if record.Signal == key {
			record.Extensions["mapping_container"] = "sidecar"
			sealed, err := evidence.Seal(record)
			if err != nil {
				t.Fatal(err)
			}
			in.Evidence[0].Records[i] = sealed
		}
	}
	results, err := New(testConfig()).Evaluate(context.Background(), in, now)
	if err != nil {
		t.Fatal(err)
	}
	if results[0].Code != "container_identity_mismatch" || results[0].Recommendation != nil {
		t.Fatal("wrong-container sealed peak accepted", results[0])
	}
	if results[1].Status != "actionable" {
		t.Fatal("independent sidecar decision withheld", results[1])
	}
}
