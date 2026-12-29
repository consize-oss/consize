// Package contracttest contains reusable conformance checks for plugin authors.
// It imports only Consize's public plugin contracts and is safe to use from an
// external plugin module.
package contracttest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/plugin/safelog"
	"github.com/consize-oss/consize/pkg/resource"
)

// Suite describes the public behavior an implementation exposes. Supply only
// capabilities implemented by the plugin. Inputs should be representative,
// non-production fixtures; action callbacks must never mutate live resources.
type Suite struct {
	Plugin    plugin.Plugin
	Discover  func(context.Context) ([]plugin.ProviderObservation, error)
	Metrics   func(context.Context, resource.Resource) (plugin.MetricsSnapshot, error)
	Plan      func(context.Context, plugin.ActionInput) (plugin.ActionPlan, error)
	Recommend func(context.Context, plugin.RecommendationInput) ([]plugin.RecommendationEvaluation, error)
}

// Test registers common and supplied capability checks as subtests.
func Test(t *testing.T, suite Suite) {
	t.Helper()
	t.Run("plugin", func(t *testing.T) { testPlugin(t, suite.Plugin) })
	if isNil(suite.Plugin) {
		return
	}
	if suite.Discover != nil {
		t.Run("discovery", func(t *testing.T) { testDiscovery(t, suite.Plugin, suite.Discover) })
	}
	if suite.Metrics != nil {
		t.Run("metrics", func(t *testing.T) { testMetrics(t, suite.Plugin, suite.Metrics) })
	}
	if suite.Plan != nil {
		t.Run("action_plan", func(t *testing.T) { testPlan(t, suite.Plugin, suite.Plan) })
	}
	if suite.Recommend != nil {
		t.Run("recommendation_evaluation", func(t *testing.T) { testRecommendations(t, suite.Plugin, suite.Recommend) })
	}
}

func testPlugin(t *testing.T, p plugin.Plugin) {
	t.Helper()
	if isNil(p) {
		t.Fatal("plugin is nil")
	}
	m := p.Manifest()
	if p.ID() == "" || p.ID() != m.ID {
		t.Fatalf("plugin ID %q must match manifest ID %q", p.ID(), m.ID)
	}
	if err := plugin.ValidateRuntimeManifest(m); err != nil {
		t.Fatalf("manifest is not valid for the runtime: %v", err)
	}
	h := p.Health(context.Background())
	if h.Status == "" || h.CheckedAt.IsZero() {
		t.Fatal("health must include a status and checked_at timestamp")
	}
	if h.Ready != nil && *h.Ready && (h.Status == "unhealthy" || h.Status == "unavailable") {
		t.Fatalf("health cannot be ready while status is %q", h.Status)
	}
}

func testDiscovery(t *testing.T, p plugin.Plugin, discover func(context.Context) ([]plugin.ProviderObservation, error)) {
	t.Helper()
	if !plugin.Supports(p.Manifest().Capabilities, plugin.CapabilityResourceDiscover) {
		t.Fatal("discovery callback supplied but manifest does not declare resource.discover")
	}
	observations, err := discover(context.Background())
	if err != nil {
		t.Fatalf("discovery returned an error: %v", err)
	}
	if len(observations) > 100_000 {
		t.Fatalf("discovery returned %d observations; maximum is 100000", len(observations))
	}
	seen := make(map[string]struct{}, len(observations))
	for i, observation := range observations {
		if observation.PluginID != p.ID() || observation.Provider == "" || observation.ObservedAt.IsZero() {
			t.Errorf("observation %d must include this plugin ID, provider, and observed_at", i)
		}
		if observation.Resource.ID == "" || observation.Resource.Provider != observation.Provider {
			t.Errorf("observation %d must include a resource whose provider matches the observation", i)
		}
		if _, duplicate := seen[observation.Resource.ID]; duplicate {
			t.Errorf("discovery returned duplicate resource ID %q", observation.Resource.ID)
		}
		seen[observation.Resource.ID] = struct{}{}
	}
}

func testMetrics(t *testing.T, p plugin.Plugin, read func(context.Context, resource.Resource) (plugin.MetricsSnapshot, error)) {
	t.Helper()
	if !plugin.Supports(p.Manifest().Capabilities, plugin.CapabilityMetricsRead) {
		t.Fatal("metrics callback supplied but manifest does not declare metrics.read")
	}
	res := resource.Resource{ID: "contract-resource", Type: "contract.resource", Provider: "contract", ProviderResourceID: "fixture", Account: "fixture", Region: "local"}
	snapshot, err := read(context.Background(), res)
	if err != nil {
		t.Fatalf("metrics callback returned an error: %v", err)
	}
	if snapshot.PluginID != p.ID() || snapshot.ResourceID != res.ID || snapshot.Source == "" || snapshot.CollectedAt.IsZero() {
		t.Fatal("metrics snapshot must identify the plugin, requested resource, source, and collection time")
	}
}

func testPlan(t *testing.T, p plugin.Plugin, plan func(context.Context, plugin.ActionInput) (plugin.ActionPlan, error)) {
	t.Helper()
	if !plugin.Supports(p.Manifest().Capabilities, plugin.CapabilityActionPlan) {
		t.Fatal("action callback supplied but manifest does not declare action.plan")
	}
	input := plugin.ActionInput{Resource: resource.Resource{ID: "contract-resource", Type: "contract.resource", Provider: "contract", ProviderResourceID: "fixture", Account: "fixture", Region: "local"}, ActionType: "contract.noop", Mode: "plan", Actor: "contract-test"}
	result, err := plan(context.Background(), input)
	if err != nil {
		t.Fatalf("action planning returned an error: %v", err)
	}
	if result.PluginID != p.ID() || result.ResourceID != input.Resource.ID || result.ActionType != input.ActionType || result.Summary == "" {
		t.Fatal("action plan must identify the plugin, requested resource and action, and include a summary")
	}
}

func testRecommendations(t *testing.T, p plugin.Plugin, recommend func(context.Context, plugin.RecommendationInput) ([]plugin.RecommendationEvaluation, error)) {
	t.Helper()
	if !plugin.Supports(p.Manifest().Capabilities, plugin.CapabilityRecommend) {
		t.Fatal("recommendation callback supplied but manifest does not declare recommendation.generate")
	}
	input := plugin.RecommendationInput{Resource: resource.Resource{ID: "contract-resource", Type: "contract.resource", Provider: "contract", ProviderResourceID: "fixture", Account: "fixture", Region: "local"}}
	results, err := recommend(context.Background(), input)
	if err != nil {
		t.Fatalf("recommendation evaluation returned an error: %v", err)
	}
	if len(results) > 256 {
		t.Fatalf("recommendation evaluation returned %d results; maximum is 256", len(results))
	}
	for i, result := range results {
		if result.Code == "" || result.Message == "" {
			t.Errorf("result %d must include a stable code and explanatory message", i)
		}
		switch result.Status {
		case "actionable":
			if result.Proposal == nil || result.Proposal.ResourceID != input.Resource.ID || result.Proposal.Title == "" {
				t.Errorf("actionable result %d must include a proposal for the requested resource", i)
			}
		case "no_op", "blocked", "insufficient_evidence":
			if result.Proposal != nil {
				t.Errorf("non-actionable result %d must not include an executable proposal", i)
			}
		default:
			t.Errorf("result %d has unsupported status %q", i, result.Status)
		}
	}
}

// CheckCancellation lets a plugin author verify that an operation observes a
// canceled context. The callback must be safe to run against test fixtures.
func CheckCancellation(t *testing.T, operation func(context.Context) error) {
	t.Helper()
	if operation == nil {
		t.Fatal("cancellation operation is nil")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := operation(ctx)
	if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("operation must return a context cancellation error, got %v", printable(err))
	}
}

// CheckDeadline verifies that an operation honors an already-expired deadline.
// The callback must return promptly and must use isolated test fixtures.
func CheckDeadline(t *testing.T, operation func(context.Context) error) {
	t.Helper()
	if operation == nil {
		t.Fatal("deadline operation is nil")
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	err := operation(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("operation must return a deadline error, got %v", printable(err))
	}
}

// CheckIdempotent invokes an operation twice and requires an equal result. Use
// only operations whose repeated execution is safe by contract.
func CheckIdempotent(t *testing.T, operation func(context.Context) (any, error)) {
	t.Helper()
	if operation == nil {
		t.Fatal("idempotency operation is nil")
	}
	first, err := operation(context.Background())
	if err != nil {
		t.Fatalf("first operation failed: %v", err)
	}
	second, err := operation(context.Background())
	if err != nil {
		t.Fatalf("second operation failed: %v", err)
	}
	if !reflect.DeepEqual(first, second) {
		t.Fatal("repeated operation returned different results")
	}
}

// CheckInvalidInput verifies that a supplied invalid-input case is rejected.
func CheckInvalidInput(t *testing.T, operation func(context.Context) error) {
	t.Helper()
	if operation == nil {
		t.Fatal("invalid-input operation is nil")
	}
	if err := operation(context.Background()); err == nil {
		t.Fatal("operation accepted the invalid input")
	}
}

// CheckErrorRedaction asserts that an error omits caller-supplied secret markers.
// The caller should exercise the managed runtime boundary, not a raw provider
// method that is expected to return its own errors to the host.
func CheckErrorRedaction(t *testing.T, operation func() error, secretMarkers ...string) {
	t.Helper()
	if operation == nil {
		t.Fatal("error operation is nil")
	}
	err := operation()
	if err == nil {
		t.Fatal("operation did not return the expected error")
	}
	message := err.Error()
	for _, marker := range secretMarkers {
		if marker != "" && strings.Contains(message, marker) {
			t.Fatal("error exposed a forbidden secret marker")
		}
	}
}

// CheckRedaction verifies structured log fields using the SDK's bounded redactor.
func CheckRedaction(t *testing.T, fields map[string]any, secretMarkers ...string) {
	t.Helper()
	safe := safelog.Fields(fields)
	message := fmt.Sprint(safe)
	for _, marker := range secretMarkers {
		if marker != "" && strings.Contains(message, marker) {
			t.Fatal("redacted log fields exposed a forbidden secret marker")
		}
	}
}

// CheckLifecycle exercises supported optional lifecycle hooks in host order.
// Pass an isolated plugin instance: this initializes it, then drains and shuts
// it down. Hooks not implemented by the plugin are reported as skipped.
func CheckLifecycle(t *testing.T, p plugin.Plugin, config []byte, secrets map[string]string) {
	t.Helper()
	if isNil(p) {
		t.Fatal("plugin is nil")
	}
	ctx := context.Background()
	if validator, ok := p.(plugin.ConfigValidator); ok {
		if !t.Run("validate_config", func(t *testing.T) {
			if err := validator.ValidateConfiguration(ctx, config); err != nil {
				t.Fatalf("configuration validation failed: %v", err)
			}
		}) {
			return
		}
	}
	if initializer, ok := p.(plugin.Initializer); ok {
		if !t.Run("initialize", func(t *testing.T) {
			if err := initializer.Initialize(ctx, config, secrets); err != nil {
				t.Fatalf("initialization failed: %v", err)
			}
		}) {
			return
		}
	}
	if drainer, ok := p.(plugin.Drainer); ok {
		if !t.Run("drain", func(t *testing.T) {
			if err := drainer.Drain(ctx); err != nil {
				t.Fatalf("drain failed: %v", err)
			}
		}) {
			return
		}
	}
	if shutdowner, ok := p.(plugin.Shutdowner); ok {
		t.Run("shutdown", func(t *testing.T) {
			if err := shutdowner.Shutdown(ctx); err != nil {
				t.Fatalf("shutdown failed: %v", err)
			}
		})
	}
}

func printable(err error) string {
	if err == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%T: %v", err, err)
}

func isNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}
