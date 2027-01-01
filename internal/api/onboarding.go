package api

import (
	"context"
	"net/http"
	"time"

	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

// Onboarding is how far the first connection has got. Every field is read from
// the running providers and the stored discovery runs, never from a saved flag.
type Onboarding struct {
	Metrics                 OnboardingMetrics        `json:"metrics"`
	Infrastructure          OnboardingInfrastructure `json:"infrastructure"`
	FirstDiscoveryCompleted bool                     `json:"first_discovery_completed"`
}

type OnboardingMetrics struct {
	Connected bool                      `json:"connected"`
	Sources   []OnboardingMetricsSource `json:"sources"`
}

type OnboardingMetricsSource struct {
	PluginID string `json:"plugin_id"`
	Status   string `json:"status"`
}

type OnboardingInfrastructure struct {
	Connected bool                             `json:"connected"`
	Sources   []OnboardingInfrastructureSource `json:"sources"`
}

type OnboardingInfrastructureSource struct {
	PluginID string `json:"plugin_id"`
	Status   string `json:"status"`
	// Scope is what discovery is configured to observe, not what it has read.
	Scope       map[string]string `json:"scope"`
	ScopeDigest string            `json:"scope_digest"`
	// Discovered is true once a run completed for this exact scope.
	Discovered bool           `json:"discovered"`
	LastRun    *OnboardingRun `json:"last_run,omitempty"`
}

type OnboardingRun struct {
	ID          string     `json:"id"`
	State       string     `json:"state"`
	ErrorCode   string     `json:"error_code,omitempty"`
	RequestedAt time.Time  `json:"requested_at"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
	Resources   int        `json:"resources"`
}

func connected(status string) bool { return status == "healthy" || status == "degraded" }

func (s *Server) handleOnboarding(w http.ResponseWriter, r *http.Request) {
	runs, ok := s.st.(store.DiscoveryRunStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "durable discovery store unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	out := Onboarding{
		Metrics:        OnboardingMetrics{Sources: []OnboardingMetricsSource{}},
		Infrastructure: OnboardingInfrastructure{Sources: []OnboardingInfrastructureSource{}},
	}
	for _, p := range s.plugins.MetricsPlugins(resource.TypeKubernetesDeployment) {
		health, err := s.plugins.Health(ctx, p.ID())
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "plugin health unavailable")
			return
		}
		out.Metrics.Connected = out.Metrics.Connected || connected(health.Status)
		out.Metrics.Sources = append(out.Metrics.Sources, OnboardingMetricsSource{PluginID: p.ID(), Status: health.Status})
	}
	for _, p := range s.plugins.DiscoveryPlugins() {
		// Only a provider with a declared scope can run durable discovery.
		scoped, ok := p.(plugin.ScopedDiscoveryPlugin)
		if !ok {
			continue
		}
		health, err := s.plugins.Health(ctx, p.ID())
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "plugin health unavailable")
			return
		}
		source := OnboardingInfrastructureSource{PluginID: p.ID(), Status: health.Status, Scope: scoped.DiscoveryScope()}
		source.ScopeDigest, _ = store.DiscoveryScopeIdentity(p.ID(), source.Scope)
		// Newest first.
		history, err := runs.ListDiscoveryRuns(ctx, store.DiscoveryRunQuery{PluginID: p.ID(), Limit: 100})
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "discovery storage unavailable")
			return
		}
		for _, run := range history {
			if run.ScopeDigest != source.ScopeDigest {
				continue
			}
			if source.LastRun == nil {
				source.LastRun = &OnboardingRun{ID: run.ID, State: run.State, ErrorCode: run.ErrorCode, RequestedAt: run.RequestedAt, Resources: len(run.ResourceIDs)}
				if !run.FinishedAt.IsZero() {
					source.LastRun.FinishedAt = &run.FinishedAt
				}
			}
			source.Discovered = source.Discovered || run.State == "succeeded"
		}
		out.Infrastructure.Connected = out.Infrastructure.Connected || connected(health.Status)
		out.FirstDiscoveryCompleted = out.FirstDiscoveryCompleted || source.Discovered
		out.Infrastructure.Sources = append(out.Infrastructure.Sources, source)
	}
	writeJSON(w, http.StatusOK, out)
}
