package prometheus

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/pkg/evidence/quality"
)

// historyClient answers the measurement, inventory and Deployment queries with
// one sample per second. edit changes a Deployment value at a given second, and
// returning false drops that sample.
type historyClient struct {
	seconds int
	edit    func(metric string, second int) (float64, bool)
}

func (c historyClient) QueryRange(_ context.Context, query string, _, _ time.Time, _ time.Duration) ([]Series, error) {
	series := mapSeries("owned-pod", "app", 0)
	series.Points = nil
	metric, _, _ := strings.Cut(query, "{")
	defaults := map[string]float64{"kube_deployment_spec_replicas": 1, "kube_deployment_metadata_generation": 3, "kube_deployment_created": float64(mapAt.Add(-48 * time.Hour).Unix())}
	base, deployment := defaults[metric]
	if deployment {
		series.Metric = map[string]string{"cluster": series.Metric["cluster"], "namespace": series.Metric["namespace"], "deployment": series.Metric["deployment"]}
	}
	for i := range c.seconds {
		at := mapAt.Add(time.Duration(i) * time.Second)
		value, keep := float64(at.Unix()), true
		switch {
		case deployment:
			value = base
			if c.edit != nil {
				if edited, ok := c.edit(metric, i); !ok {
					keep = false
				} else if edited != 0 {
					value = edited
				}
			}
		case strings.Contains(query, "kube_pod_container_info"):
			value = 1
		}
		if keep {
			series.Points = append(series.Points, Point{Timestamp: at, Value: value})
		}
	}
	return []Series{series}, nil
}

func topologyContext(t *testing.T, client historyClient) quality.Context {
	t.Helper()
	p := NewWithClient(client, Config{Step: time.Second, SourceScrapeInterval: 2 * time.Second, SourceTimestampQueries: map[string]string{"cpu_cores": "timestamp(fixture_source)"}})
	end := mapAt.Add(time.Duration(client.seconds-1) * time.Second)
	history, err := p.deploymentHistory(context.Background(), mapResource(), "", mapAt, end)
	if err != nil {
		t.Fatal(err)
	}
	facts, err := p.mappedInventory(context.Background(), mapResource(), "", mapAt, end)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _, err := p.sourceQuality(context.Background(), mapResource(), "cpu_cores", "", mapAt, end, facts, MappingResult{Status: "mapped"}, history)
	if err != nil {
		t.Fatal(err)
	}
	got, err := quality.DecodeContext(encoded)
	if err != nil {
		t.Fatal(err)
	}
	return *got
}

func TestTopologyFactsComeFromRecordedHistory(t *testing.T) {
	got := topologyContext(t, historyClient{seconds: 10})
	if got.Mapping != "exact" || got.CardinalityStable == nil || !*got.CardinalityStable || got.ReplicaCountChanged == nil || *got.ReplicaCountChanged {
		t.Fatal("stable history not reported", got)
	}
	if got.ExpectedReplicas == nil || *got.ExpectedReplicas != 1 || got.ObservedReplicas == nil || *got.ObservedReplicas != 1 || got.ExpectedContainers == nil || *got.ExpectedContainers != 1 || got.ObservedContainers == nil || *got.ObservedContainers != 1 {
		t.Fatal("membership not reported", got)
	}
	if got.ResourceCreatedAt == nil || !got.ResourceCreatedAt.Equal(mapAt.Add(-48*time.Hour)) || got.ResourceChangedAt == nil || !got.ResourceChangedAt.Equal(mapAt) {
		t.Fatal("workload age must come from recorded history", got)
	}
}

func TestTopologyReportsChangesInsideTheWindow(t *testing.T) {
	after := func(changed string, value float64) func(string, int) (float64, bool) {
		return func(metric string, second int) (float64, bool) {
			if metric == changed && second >= 6 {
				return value, true
			}
			return 0, true
		}
	}
	scaled := topologyContext(t, historyClient{seconds: 10, edit: after("kube_deployment_spec_replicas", 2)})
	if scaled.ReplicaCountChanged == nil || !*scaled.ReplicaCountChanged || *scaled.ExpectedReplicas != 2 || *scaled.ObservedReplicas != 1 || !scaled.ResourceChangedAt.Equal(mapAt.Add(6*time.Second)) {
		t.Fatal("scale change hidden", scaled)
	}
	rolled := topologyContext(t, historyClient{seconds: 10, edit: after("kube_deployment_metadata_generation", 4)})
	if *rolled.ReplicaCountChanged || !rolled.ResourceChangedAt.Equal(mapAt.Add(6*time.Second)) {
		t.Fatal("rollout hidden", rolled)
	}
}

func TestTopologyStaysUnknownWithoutCompleteHistory(t *testing.T) {
	drop := func(missing string, from, to int) func(string, int) (float64, bool) {
		return func(metric string, second int) (float64, bool) {
			return 0, metric != missing || second < from || second >= to
		}
	}
	for name, edit := range map[string]func(string, int) (float64, bool){
		"metric absent":      drop("kube_deployment_created", 0, 10),
		"gap":                drop("kube_deployment_spec_replicas", 3, 7),
		"starts too late":    drop("kube_deployment_metadata_generation", 0, 4),
		"stops before usage": drop("kube_deployment_spec_replicas", 5, 10),
	} {
		t.Run(name, func(t *testing.T) {
			got := topologyContext(t, historyClient{seconds: 10, edit: edit})
			if got.CardinalityStable != nil || got.ReplicaCountChanged != nil || got.ExpectedReplicas != nil || got.ObservedReplicas != nil || got.ExpectedContainers != nil || got.ResourceCreatedAt != nil || got.ResourceChangedAt != nil {
				t.Fatal("partial history was treated as fact", got)
			}
		})
	}
}
