package prometheus

import (
	"github.com/consize-oss/consize/pkg/evidence"
	"github.com/consize-oss/consize/pkg/plugin"
	"testing"
	"time"
)

func TestContainerEvidenceUsesIndividualUsageAndSealedIdentity(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	cfg, _ := resolveMapping(MappingConfig{})
	template := evidence.Record{ResourceID: "test", PluginID: ID, Signal: "cpu_cores_p95", Query: "fixture cpu query", Kind: evidence.Aggregated, Aggregation: "p95", Unit: "cores", OriginalUnit: "cores", Scale: 1, Value: evidence.Number(.9), SampleCount: 3, WindowStart: now.Add(-2 * time.Minute), WindowEnd: now, CollectedAt: now, FreshUntil: now.Add(time.Minute), Quality: evidence.Valid, Extensions: map[string]string{}}
	rows := []Series{}
	for _, entry := range []struct {
		name  string
		usage float64
	}{{"app", .8}, {"sidecar", .1}} {
		points := []Point{}
		for i := 0; i < 3; i++ {
			points = append(points, Point{Timestamp: now.Add(time.Duration(i-2) * time.Minute), Value: entry.usage})
		}
		rows = append(rows, Series{Metric: map[string]string{cfg.Container: entry.name, cfg.Pod: "pod-a", cfg.PodUID: "uid-a"}, Points: points})
	}
	records, err := containerRecords(template, rows, cfg, "cpu_cores", "p95", time.Minute, 3)
	if err != nil || len(records) != 2 {
		t.Fatal(records, err)
	}
	for i, want := range []float64{.8, .1} {
		r := records[i]
		if r.Validate() != nil || r.Value == nil || *r.Value != want || r.Signal != plugin.ContainerSignal([]string{"app", "sidecar"}[i], "cpu_cores_p95") {
			t.Fatal("incorrect individual provenance", r)
		}
	}
	// A missing timestamp in one sidecar cannot become measured zero or inherit the app's coverage.
	rows[1].Points = rows[1].Points[:1]
	records, err = containerRecords(template, rows, cfg, "cpu_cores", "p95", time.Minute, 3)
	if err != nil {
		t.Fatal(err)
	}
	if records[0].Quality != evidence.Valid || records[1].Quality == evidence.Valid {
		t.Fatal("partial sidecar promoted to valid", records)
	}
}
