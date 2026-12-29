package contracttest

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

type fixturePlugin struct{}

func (*fixturePlugin) ID() string { return "contract-fixture" }
func (*fixturePlugin) Manifest() plugin.Manifest {
	caps := []plugin.CapabilityDescriptor{
		{Name: plugin.CapabilityResourceDiscover, Version: "1.0.0"},
		{Name: plugin.CapabilityMetricsRead, Version: "1.0.0"},
		{Name: plugin.CapabilityActionPlan, Version: "1.0.0"},
		{Name: plugin.CapabilityRecommend, Version: "1.0.0"},
	}
	return plugin.Manifest{
		ID: "contract-fixture", DisplayName: "Contract Fixture", Version: "1.0.0",
		Category: plugin.CategoryDataSource, Capabilities: []string{plugin.CapabilityResourceDiscover, plugin.CapabilityMetricsRead, plugin.CapabilityActionPlan, plugin.CapabilityRecommend},
		Runtime: &plugin.RuntimeManifest{SDKRange: ">=1.0.0 <2.0.0", CoreRange: ">=0.3.0-alpha <1.0.0", Provider: "fixture", ConfigurationVersion: "1", Distribution: "external", Capabilities: caps},
	}
}
func (*fixturePlugin) Health(context.Context) plugin.Health {
	ready := true
	return plugin.Health{Status: "healthy", Ready: &ready, CheckedAt: time.Now().UTC()}
}

func TestSuiteChecksAllSuppliedCapabilities(t *testing.T) {
	p := &fixturePlugin{}
	res := resource.Resource{ID: "resource-1", Type: "fixture.resource", Provider: "fixture", ProviderResourceID: "provider-1"}
	Test(t, Suite{
		Plugin: p,
		Discover: func(context.Context) ([]plugin.ProviderObservation, error) {
			return []plugin.ProviderObservation{{PluginID: p.ID(), Provider: res.Provider, ObservedAt: time.Now().UTC(), Resource: res}}, nil
		},
		Metrics: func(_ context.Context, requested resource.Resource) (plugin.MetricsSnapshot, error) {
			return plugin.MetricsSnapshot{PluginID: p.ID(), ResourceID: requested.ID, Source: "fixture", CollectedAt: time.Now().UTC()}, nil
		},
		Plan: func(_ context.Context, input plugin.ActionInput) (plugin.ActionPlan, error) {
			return plugin.ActionPlan{PluginID: p.ID(), ResourceID: input.Resource.ID, ActionType: input.ActionType, Summary: "fixture plan"}, nil
		},
		Recommend: func(context.Context, plugin.RecommendationInput) ([]plugin.RecommendationEvaluation, error) {
			return []plugin.RecommendationEvaluation{{Status: "no_op", Code: "within_target", Message: "no change needed"}, {Status: "insufficient_evidence", Code: "missing_sample", Message: "more evidence is needed"}}, nil
		},
	})
}

func TestCheckCancellation(t *testing.T) {
	CheckCancellation(t, func(ctx context.Context) error { return ctx.Err() })
}

func TestAdditionalAuthorChecks(t *testing.T) {
	CheckDeadline(t, func(ctx context.Context) error { return ctx.Err() })
	CheckIdempotent(t, func(context.Context) (any, error) { return map[string]any{"result": "stable"}, nil })
	CheckInvalidInput(t, func(context.Context) error { return errors.New("rejected") })
	CheckErrorRedaction(t, func() error { return errors.New("safe provider failure") }, "fake-private-marker")
	CheckRedaction(t, map[string]any{"api_token": "fake-private-marker", "region": "west"}, "fake-private-marker")
}

type lifecycleFixture struct{ calls []string }

func (*lifecycleFixture) ID() string                           { return "lifecycle-fixture" }
func (*lifecycleFixture) Manifest() plugin.Manifest            { return plugin.Manifest{} }
func (*lifecycleFixture) Health(context.Context) plugin.Health { return plugin.Health{} }
func (f *lifecycleFixture) ValidateConfiguration(context.Context, json.RawMessage) error {
	f.calls = append(f.calls, "validate")
	return nil
}
func (f *lifecycleFixture) Initialize(context.Context, json.RawMessage, map[string]string) error {
	f.calls = append(f.calls, "initialize")
	return nil
}
func (f *lifecycleFixture) Drain(context.Context) error {
	f.calls = append(f.calls, "drain")
	return nil
}
func (f *lifecycleFixture) Shutdown(context.Context) error {
	f.calls = append(f.calls, "shutdown")
	return nil
}

func TestCheckLifecycleUsesHostOrder(t *testing.T) {
	f := &lifecycleFixture{}
	CheckLifecycle(t, f, []byte(`{}`), nil)
	want := []string{"validate", "initialize", "drain", "shutdown"}
	if !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("lifecycle order = %v, want %v", f.calls, want)
	}
}
