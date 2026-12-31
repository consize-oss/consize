package verification

import (
	"strings"
	"testing"
	"time"
)

func qualify(t *testing.T, mutate func(*BaselineInput)) (Baseline, []Rejection) {
	t.Helper()
	in := BaselineInput{
		Snapshot: snapAt(t0, 100, 1, 0), ResourceID: testResource, PluginID: testPlugin,
		ResourceVersion: "7", CurrentResourceVersion: "7", Replicas: 3, Containers: []string{"sidecar", "app"},
		Now: t0.Add(time.Minute),
	}
	if mutate != nil {
		mutate(&in)
	}
	return newService().QualifyBaseline(in, testRules())
}

func codes(r []Rejection) string {
	out := []string{}
	for _, x := range r {
		out = append(out, x.Code)
	}
	return strings.Join(out, ",")
}

func TestQualifiedBaselineRecordsWhatMadeItTrustworthy(t *testing.T) {
	b, rej := qualify(t, nil)
	if len(rej) > 0 {
		t.Fatalf("%+v", rej)
	}
	if b.ResourceID != testResource || b.Replicas != 3 || b.ResourceVersion != "7" || b.Values["memory_working_set_bytes_p95"] != 100 || b.Units["memory_working_set_bytes_p95"] != "bytes" || b.QualityState == "" || b.Digest == "" {
		t.Fatalf("%+v", b)
	}
	if b.Containers[0] != "app" {
		t.Fatalf("containers must be stored in a stable order: %v", b.Containers)
	}
	if len(b.Coverage) == 0 || b.CollectedAt != t0 {
		t.Fatalf("coverage and collection time are part of the baseline: %+v", b)
	}
	again, _ := qualify(t, nil)
	if again.Digest != b.Digest {
		t.Fatal("baseline digest is not deterministic")
	}
}

func TestBaselineRejections(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(*BaselineInput)
		want   string
	}{
		"other resource":    {func(in *BaselineInput) { in.ResourceID = "k8s:prod:other" }, RejectIdentity},
		"other plugin":      {func(in *BaselineInput) { in.PluginID = "somebody-else" }, RejectIdentity},
		"stale":             {func(in *BaselineInput) { in.Now = t0.Add(2 * time.Hour) }, RejectStale},
		"future":            {func(in *BaselineInput) { in.Now = t0.Add(-time.Minute) }, RejectChronology},
		"resource changed":  {func(in *BaselineInput) { in.CurrentResourceVersion = "8" }, RejectResource},
		"missing signal":    {func(in *BaselineInput) { delete(in.Snapshot.Signals, "cpu_cores_p95") }, RejectSignals},
		"invalid signal":    {func(in *BaselineInput) { in.Snapshot.Signals["memory_working_set_bytes_p95"] = -1.0 }, RejectSignals},
		"ambiguous mapping": {func(in *BaselineInput) { in.Snapshot.Records[0].ResourceID = "k8s:prod:other" }, RejectAmbiguous},
		"incomplete": {func(in *BaselineInput) {
			c := in.Snapshot.Coverage["cpu_cores"]
			c.ActualPoints = 3
			in.Snapshot.Coverage["cpu_cores"] = c
		}, RejectQuality},
	} {
		t.Run(name, func(t *testing.T) {
			_, rej := qualify(t, tc.mutate)
			if !strings.Contains(codes(rej), tc.want) {
				t.Fatalf("rejections %q do not include %q", codes(rej), tc.want)
			}
		})
	}
}

func TestBaselineDriftDecidesWhetherARecommendationSurvives(t *testing.T) {
	a, _ := qualify(t, nil)
	if d := CompareBaselines(a, a, 0); d.Material || d.InvalidatesRecommendation {
		t.Fatalf("identical baselines drifted: %+v", d)
	}
	b := a
	b.Values = map[string]float64{}
	for k, v := range a.Values {
		b.Values[k] = v
	}
	b.Values["memory_working_set_bytes_p95"] = 119 // 19%: inside the 20% default
	if d := CompareBaselines(a, b, 0); d.Material {
		t.Fatalf("19%% change is within tolerance: %+v", d)
	}
	b.Values["memory_working_set_bytes_p95"] = 121
	if d := CompareBaselines(a, b, 0); !d.Material || !d.InvalidatesRecommendation || len(d.Changes) != 1 {
		t.Fatalf("21%% change must invalidate the recommendation: %+v", d)
	}
	if d := CompareBaselines(a, b, 0.5); d.Material {
		t.Fatal("a looser tolerance should accept the change")
	}
	c := a
	c.Replicas = 5
	c.Containers = []string{"app"}
	c.ResourceVersion = "9"
	if d := CompareBaselines(a, c, 0); !d.Material || len(d.Changes) != 3 {
		t.Fatalf("structural changes are material: %+v", d)
	}
	delete(b.Values, "cpu_cores_p95")
	if d := CompareBaselines(a, b, 0); !strings.Contains(strings.Join(d.Changes, ";"), "cpu_cores_p95 is no longer available") {
		t.Fatalf("%+v", d)
	}
}
