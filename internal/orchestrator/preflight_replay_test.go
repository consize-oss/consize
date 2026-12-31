package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

// releasedAction stands for a plugin that rejects plans from an earlier release.
type releasedAction struct {
	release int
	message string
}

func (a *releasedAction) ID() string { return "released" }
func (a *releasedAction) Manifest() plugin.Manifest {
	return plugin.Manifest{ID: a.ID(), Category: plugin.CategoryAction, SupportedResourceTypes: []string{"test.resource"}, SupportedActionTypes: []string{"resize"}, Capabilities: []string{plugin.CapabilityActionPlan}}
}
func (a *releasedAction) Health(context.Context) plugin.Health {
	return plugin.Health{Status: "healthy"}
}
func (a *releasedAction) Plan(context.Context, plugin.ActionInput) (plugin.ActionPlan, error) {
	return plugin.ActionPlan{PluginID: a.ID(), ResourceID: "test", ActionType: "resize", RollbackAvailable: true, Diff: map[string]any{"release": a.release}}, nil
}
func (a *releasedAction) Execute(context.Context, plugin.ActionPlan) (plugin.ActionResult, error) {
	return plugin.ActionResult{}, errors.New("not used")
}
func (a *releasedAction) Preflight(_ context.Context, plan plugin.ActionPlan) ([]plugin.PreflightCheck, error) {
	if fmt.Sprint(plan.Diff["release"]) != fmt.Sprint(a.release) {
		return nil, errors.New("plan is incompatible with this release")
	}
	return []plugin.PreflightCheck{{ID: "test", Status: plugin.CheckPassed, Message: a.message}}, nil
}

func TestRepeatedDryRunRechecksAndReplansAfterUpgrade(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	if _, err := st.UpsertResource(ctx, resource.Resource{ID: "test", Type: "test.resource", Name: "test", Provider: "test", Account: "a", Region: "r", ProviderResourceID: "test", Environment: "development", Criticality: "low", Owner: "team", LifecycleState: "active", SupportStatus: "supported"}); err != nil {
		t.Fatal(err)
	}
	rec, err := st.CreateRecommendation(ctx, store.Recommendation{ResourceID: "test", PluginID: "released", ActionType: "resize", AlgorithmID: "test", EvidenceRefs: []string{"test"}, Confidence: "high"})
	if err != nil {
		t.Fatal(err)
	}
	action := &releasedAction{release: 1, message: "Bearer abc.def.ghi"}
	plugins := plugin.NewManager()
	if err := plugins.RegisterAction(action); err != nil {
		t.Fatal(err)
	}
	service := New(st, plugins, policy.NewEngine())
	run := func() Response {
		t.Helper()
		out, err := service.ExecuteRecommendation(ctx, rec.ID, "dry_run", "operator")
		if err != nil {
			t.Fatal(err)
		}
		if message := out.Planned.Plan.Preflight[0].Message; strings.Contains(message, "abc.def") {
			t.Fatalf("plan carries unredacted plugin text: %q", message)
		}
		return out
	}
	first := run()
	action.message = "changed"
	if again := run(); again.Planned.ID != first.Planned.ID || again.Planned.Plan.Preflight[0].Message != "changed" {
		t.Fatalf("repeat did not re-check the same plan: %+v", again.Planned)
	}
	action.release = 2
	if after := run(); after.Planned.ActionID == first.Planned.ActionID {
		t.Fatal("an incompatible stored plan was not planned again")
	}
}
