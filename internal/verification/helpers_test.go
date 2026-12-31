package verification

import (
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/testevidence"
	"github.com/consize-oss/consize/pkg/plugin"
)

var t0 = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

const (
	testResource = "k8s:prod:checkout-api"
	testPlugin   = "prometheus-metrics"
)

func snapAt(at time.Time, memory, cpu, restarts float64) plugin.MetricsSnapshot {
	return testevidence.Attach(plugin.MetricsSnapshot{
		PluginID:    testPlugin,
		ResourceID:  testResource,
		Source:      "prometheus",
		Window:      "5m",
		CollectedAt: at,
		Signals: map[string]any{
			"memory_working_set_bytes_points": 10,
			"cpu_cores_points":                10,
			"restarts_30m_points":             10,
			"memory_working_set_bytes_p95":    memory,
			"cpu_cores_p95":                   cpu,
			"restarts_30m_max":                restarts,
		},
	})
}

func testRules() RuleSet {
	r := DefaultRuleSet()
	r.Rollback = RollbackPolicy{OnFailure: true, OnTimeout: true}
	r.Availability.Enabled = false
	return r
}

// newPlan qualifies a baseline of (memory 100, cpu 1, restarts 0) taken at t0
// and seals a plan with the given rules.
func newPlan(t *testing.T, rules RuleSet) (*Service, Plan) {
	t.Helper()
	svc := New(bootstrap.VerificationConfig{})
	baseline, rejections := svc.QualifyBaseline(BaselineInput{
		Snapshot: snapAt(t0, 100, 1, 0), ResourceID: testResource, PluginID: testPlugin,
		ResourceVersion: "7", CurrentResourceVersion: "7", Replicas: 3, Containers: []string{"app"},
		Now: t0.Add(time.Minute),
	}, rules)
	if len(rejections) > 0 {
		t.Fatalf("baseline rejected: %+v", rejections)
	}
	plan, err := BuildPlan(PlanInput{
		ActionID: 11, RecommendationID: 5, ResourceID: testResource,
		BeforeState: map[string]any{"memory": "512Mi"}, AfterState: map[string]any{"memory": "256Mi"},
		MetricsPluginID: testPlugin, QuerySnapshot: snapAt(t0, 100, 1, 0),
		PolicyID: "oss-foundation-v1", PolicyDecision: "approved",
		Rules: rules, Baseline: baseline, Now: t0.Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	return svc, plan
}

func observe(after plugin.MetricsSnapshot) Observation {
	return Observation{After: after, WindowStart: t0.Add(2 * time.Minute), WindowEnd: after.CollectedAt, Now: after.CollectedAt}
}

func check(t *testing.T, ev Evaluation, id string) CheckResult {
	t.Helper()
	for _, c := range ev.Checks {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("no check %q in %+v", id, ev.Checks)
	return CheckResult{}
}

func ptr(v float64) *float64 { return &v }

type Snapshot = plugin.MetricsSnapshot

func newService() *Service { return New(bootstrap.VerificationConfig{}) }

func testAttach(s plugin.MetricsSnapshot) plugin.MetricsSnapshot { return testevidence.Attach(s) }
