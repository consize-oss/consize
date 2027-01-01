package prometheus

import (
	"context"
	"math"
	"sort"
	"time"

	"github.com/consize-oss/consize/pkg/evidence/quality"
	"github.com/consize-oss/consize/pkg/resource"
)

// Topology facts come from recorded history over the window: kube-state-metrics
// Deployment series and the pod inventory. Anything the history cannot show
// stays nil, which keeps the corresponding quality gate closed.

type deploymentState struct {
	at                            time.Time
	replicas, generation, created float64
}

// deploymentHistory returns one state per timestamp at which all three series
// exist exactly once. Missing or duplicated series yield no history.
func (p *Plugin) deploymentHistory(ctx context.Context, res resource.Resource, scope string, start, end time.Time) ([]deploymentState, error) {
	target, err := targetForMapping(res)
	if err != nil {
		return nil, nil
	}
	read := func(metric string) (map[int64]float64, error) {
		series, err := p.client.QueryRange(ctx, mappingSelector(metric, scope, mappingMatcher(p.mapping.Deployment, "=", target.Name)), start, end, p.step)
		if err != nil {
			return nil, safeError(err)
		}
		values := map[int64]float64{}
		for _, s := range series {
			if s.Metric[p.mapping.Cluster] != target.Cluster || s.Metric[p.mapping.Namespace] != target.Namespace || s.Metric[p.mapping.Deployment] != target.Name {
				return nil, nil
			}
			for _, point := range s.Points {
				if point.Timestamp.Before(start) || point.Timestamp.After(end) || math.IsNaN(point.Value) || math.IsInf(point.Value, 0) || point.Value < 0 {
					continue
				}
				key := point.Timestamp.UnixNano()
				if _, duplicate := values[key]; duplicate {
					return nil, nil
				}
				values[key] = point.Value
			}
		}
		return values, nil
	}
	replicas, err := read("kube_deployment_spec_replicas")
	if err != nil {
		return nil, err
	}
	generation, err := read("kube_deployment_metadata_generation")
	if err != nil {
		return nil, err
	}
	created, err := read("kube_deployment_created")
	if err != nil {
		return nil, err
	}
	out := []deploymentState{}
	for key, count := range replicas {
		g, hasGeneration := generation[key]
		c, hasCreated := created[key]
		if hasGeneration && hasCreated && count == math.Trunc(count) && count <= 1000000 && c > 0 && c <= 253402300799 {
			out = append(out, deploymentState{at: time.Unix(0, key).UTC(), replicas: count, generation: g, created: c})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].at.Before(out[j].at) })
	return out, nil
}

// applyTopology fills the facts that the history supports. first and last are
// the measurement boundaries the history has to cover.
func (p *Plugin) applyTopology(result *quality.Context, res resource.Resource, history []deploymentState, inventory, measured []Series, first, last time.Time) {
	target, err := targetForMapping(res)
	if err != nil || first.IsZero() || len(history) == 0 {
		return
	}
	// The history must be unbroken and span every measurement.
	tolerance := 2 * p.step
	if history[0].at.After(first.Add(p.step)) || history[len(history)-1].at.Before(last.Add(-tolerance)) {
		return
	}
	for i := 1; i < len(history); i++ {
		if history[i].at.Sub(history[i-1].at) > tolerance {
			return
		}
	}

	current := history[len(history)-1]
	replicaChanged := false
	changedAt := history[0].at
	for i := 1; i < len(history); i++ {
		previous, state := history[i-1], history[i]
		if state.replicas != previous.replicas {
			replicaChanged = true
		}
		if state.replicas != previous.replicas || state.generation != previous.generation || state.created != previous.created {
			changedAt = state.at
		}
	}
	created := time.Unix(int64(current.created), 0).UTC()
	expectedReplicas := int(current.replicas)
	result.ReplicaCountChanged = &replicaChanged
	result.ExpectedReplicas = &expectedReplicas
	result.ResourceCreatedAt = &created
	// Nothing changed since this instant; an older change may predate history.
	result.ResourceChangedAt = &changedAt

	if low, high, ok := p.podCounts(inventory); ok {
		stable := low == high
		result.CardinalityStable = &stable
	}
	if low, _, ok := p.podCounts(measured); ok {
		result.ObservedReplicas = &low
	}
	expectedContainers := len(target.Containers)
	containers := map[string]map[string]bool{}
	for _, s := range measured {
		pod := s.Metric[p.mapping.PodUID]
		if containers[pod] == nil {
			containers[pod] = map[string]bool{}
		}
		if name := s.Metric[p.mapping.Container]; name != "" {
			containers[pod][name] = true
		}
	}
	observedContainers := -1
	for _, names := range containers {
		if observedContainers < 0 || len(names) < observedContainers {
			observedContainers = len(names)
		}
	}
	if observedContainers > 0 {
		result.ExpectedContainers = &expectedContainers
		result.ObservedContainers = &observedContainers
	}
}

// podCounts returns the smallest and largest number of distinct pods seen at
// any one timestamp.
func (p *Plugin) podCounts(series []Series) (int, int, bool) {
	pods := map[int64]map[string]bool{}
	for _, s := range series {
		for _, point := range s.Points {
			key := point.Timestamp.UnixNano()
			if pods[key] == nil {
				pods[key] = map[string]bool{}
			}
			pods[key][s.Metric[p.mapping.PodUID]] = true
		}
	}
	low, high := 0, 0
	for _, seen := range pods {
		if low == 0 || len(seen) < low {
			low = len(seen)
		}
		if len(seen) > high {
			high = len(seen)
		}
	}
	return low, high, len(pods) > 0
}
