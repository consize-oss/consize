package cost

import (
	"context"
	"errors"
	"testing"

	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/plugins/pricing"
	"github.com/consize-oss/consize/pkg/resource"
)

func TestEnrichKeepsEstimateClassification(t *testing.T) {
	manager := plugin.NewManager()
	p, _ := pricing.New(pricing.Config{Currency: "USD", Source: "fixture", MemoryGiBMonthly: 10})
	if err := manager.RegisterCost(p); err != nil {
		t.Fatal(err)
	}
	res := resource.Resource{ID: "resource", Type: resource.TypeKubernetesDeployment, Provider: resource.ProviderKubernetes, CurrentState: map[string]any{"memory_request_bytes": int64(1024 * 1024 * 1024)}}
	rec, err := Enrich(context.Background(), manager, p.ID(), res, store.Recommendation{Proposed: map[string]any{"resource": "memory", "request": int64(512 * 1024 * 1024)}})
	if err != nil {
		t.Fatal(err)
	}
	if rec.CostEstimate == nil || rec.CostEstimate.Classification != "estimate" || rec.EstimatedSavingsMonthly != 5 {
		t.Fatalf("unexpected recommendation: %+v", rec)
	}
}

type stubCost struct {
	estimate plugin.CostEstimate
	err      error
}

func (stubCost) ID() string { return "stub" }
func (stubCost) Manifest() plugin.Manifest {
	return plugin.Manifest{ID: "stub", Category: plugin.CategoryCost, SupportedResourceTypes: []string{resource.TypeKubernetesDeployment}, Capabilities: []string{plugin.CapabilityCostRead}}
}
func (stubCost) Health(context.Context) plugin.Health { return plugin.Health{Status: "healthy"} }
func (s stubCost) Estimate(context.Context, resource.Resource, map[string]any) (plugin.CostEstimate, error) {
	return s.estimate, s.err
}

func TestEnrichNeverBlocksOrZeroesAnUnpricedProposal(t *testing.T) {
	res := resource.Resource{ID: "resource", Type: resource.TypeKubernetesDeployment}
	valid := plugin.CostEstimate{PluginID: "stub", ResourceID: res.ID, Classification: "estimate", Currency: "USD", PricingSource: "fixture", SavingsMonthly: 1}
	misclassified := valid
	misclassified.Classification = "actual"
	huge := valid
	huge.SavingsMonthly = 1e15
	for name, c := range map[string]struct {
		stub   stubCost
		reason string
	}{
		"inputs missing": {stubCost{err: plugin.ErrEstimateUnavailable}, "price_inputs_unavailable"},
		"provider down":  {stubCost{err: errors.New("boom: secret=1")}, "pricing_provider_failed"},
		"misclassified":  {stubCost{estimate: misclassified}, "pricing_evidence_invalid"},
		"out of range":   {stubCost{estimate: huge}, "pricing_evidence_invalid"},
	} {
		manager := plugin.NewManager()
		if err := manager.RegisterCost(c.stub); err != nil {
			t.Fatal(err)
		}
		rec, err := Enrich(context.Background(), manager, "stub", res, store.Recommendation{EstimatedSavingsMonthly: 99, Title: "keep"})
		got := rec.SavingsEstimate
		if err != nil || rec.Title != "keep" || rec.CostEstimate != nil || rec.EstimatedSavingsMonthly != 0 ||
			got.Status != store.EstimateUnavailable || got.UnavailableReason != c.reason || got.AmountMonthlyMicros != nil {
			t.Errorf("%s: %+v err=%v", name, rec, err)
		}
		// Being unable to price one proposal says nothing about plugin health.
		if c.reason == "price_inputs_unavailable" {
			for _, status := range manager.InstanceStatuses() {
				if status.Failure != "" || status.LastFailure != nil {
					t.Errorf("unpriceable proposal degraded the plugin: %+v", status)
				}
			}
		}
	}
	manager := plugin.NewManager()
	if err := manager.RegisterCost(stubCost{err: errors.New("cancelled")}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Enrich(ctx, manager, "stub", res, store.Recommendation{}); err == nil {
		t.Fatal("cancelled request was stored as unpriced")
	}
}
