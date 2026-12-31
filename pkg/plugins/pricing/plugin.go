package pricing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

const ID = "configured-rate-card"

type Config struct {
	Currency         string  `json:"currency"`
	Source           string  `json:"source"`
	MemoryGiBMonthly float64 `json:"memory_gib_monthly"`
	CPUCoreMonthly   float64 `json:"cpu_core_monthly"`
}

type Plugin struct {
	cfg Config
	now func() time.Time
}

func New(cfg Config) (*Plugin, error) {
	if cfg.Currency == "" || cfg.Source == "" {
		return nil, errors.New("pricing currency and source are required")
	}
	if cfg.MemoryGiBMonthly < 0 || cfg.CPUCoreMonthly < 0 || (cfg.MemoryGiBMonthly == 0 && cfg.CPUCoreMonthly == 0) {
		return nil, errors.New("at least one non-negative pricing rate is required")
	}
	return &Plugin{cfg: cfg, now: time.Now}, nil
}

func (p *Plugin) ID() string { return ID }

func (p *Plugin) Manifest() plugin.Manifest {
	return plugin.WithBuiltinRuntime(plugin.Manifest{
		ID:                     ID,
		DisplayName:            "Configured Rate Card",
		Version:                "0.3.0-alpha",
		Category:               plugin.CategoryCost,
		SupportedResourceTypes: []string{resource.TypeKubernetesDeployment},
		Capabilities:           []string{plugin.CapabilityCostRead},
	}, "kubernetes")
}

func (p *Plugin) Health(context.Context) plugin.Health {
	return plugin.Health{Status: "healthy", Message: "configured pricing rates available", CheckedAt: p.now().UTC()}
}

// Estimate prices one proposed request change. The proposal carries "resource"
// (cpu or memory), "request" (millicores or bytes) and, for mapped workloads,
// "container". The estimate covers that container across the observed replicas.
func (p *Plugin) Estimate(_ context.Context, res resource.Resource, proposed map[string]any) (plugin.CostEstimate, error) {
	kind, _ := proposed["resource"].(string)
	var rate, unit float64
	var stateKey string
	switch kind {
	case "cpu":
		rate, unit, stateKey = p.cfg.CPUCoreMonthly, 1000, "cpu_request_millicores"
	case "memory":
		rate, unit, stateKey = p.cfg.MemoryGiBMonthly, 1<<30, "memory_request_bytes"
	default:
		return plugin.CostEstimate{}, unavailable("unsupported proposed resource %q", kind)
	}
	if rate == 0 {
		return plugin.CostEstimate{}, unavailable("no %s rate is configured", kind)
	}
	request, ok := quantity(proposed["request"])
	if !ok {
		return plugin.CostEstimate{}, unavailable("proposed %s request is missing or invalid", kind)
	}
	container, _ := proposed["container"].(string)
	current, err := currentRequest(res, container, kind, stateKey)
	if err != nil {
		return plugin.CostEstimate{}, err
	}
	replicas, assumed := 1.0, true
	if raw, present := res.Metadata["replicas"]; present {
		if replicas, ok = quantity(raw); !ok {
			return plugin.CostEstimate{}, unavailable("replica count is invalid")
		}
		assumed = false
	}
	before := round(current / unit * rate * replicas)
	after := round(request / unit * rate * replicas)
	now := p.now().UTC()
	return plugin.CostEstimate{
		PluginID:        ID,
		ResourceID:      res.ID,
		Classification:  "estimate",
		Currency:        p.cfg.Currency,
		CurrentMonthly:  before,
		ProposedMonthly: after,
		SavingsMonthly:  round(math.Max(0, before-after)),
		PricingSource:   p.cfg.Source,
		EffectiveAt:     now,
		CollectedAt:     now,
		Evidence: map[string]any{
			"memory_gib_monthly": p.cfg.MemoryGiBMonthly,
			"cpu_core_monthly":   p.cfg.CPUCoreMonthly,
			"replicas":           replicas,
			"replicas_assumed":   assumed,
			"container":          container,
			"billing_realized":   false,
		},
	}, nil
}

// currentRequest never substitutes a pod total for one container of several.
func currentRequest(res resource.Resource, container, kind, stateKey string) (float64, error) {
	mapping, mapped := res.Metadata["mapping"].(map[string]any)
	if !mapped {
		if container != "" {
			return 0, unavailable("container %q is not mapped on this resource", container)
		}
		if value, ok := quantity(res.CurrentState[stateKey]); ok {
			return value, nil
		}
		return 0, unavailable("current %s request is unknown", kind)
	}
	var containers []struct {
		Name     string `json:"name"`
		Kind     string `json:"kind"`
		Requests []struct {
			Resource string `json:"resource"`
			Value    string `json:"value"`
		} `json:"requests"`
	}
	raw, err := json.Marshal(mapping["containers"])
	if err != nil || json.Unmarshal(raw, &containers) != nil {
		return 0, unavailable("container inventory is invalid")
	}
	matches, value, found := 0, 0.0, false
	for _, c := range containers {
		if c.Kind != "container" || container != "" && c.Name != container {
			continue
		}
		matches++
		for _, request := range c.Requests {
			if request.Resource == kind {
				value, found = quantity(json.Number(request.Value))
			}
		}
	}
	if matches != 1 || !found {
		return 0, unavailable("current %s request cannot be attributed to one container", kind)
	}
	return value, nil
}

func unavailable(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{plugin.ErrEstimateUnavailable}, args...)...)
}

// quantity accepts the finite, non-negative numbers a resource or proposal holds.
func quantity(value any) (float64, bool) {
	n, ok := optionalNumber(value)
	return n, ok && !math.IsNaN(n) && !math.IsInf(n, 0) && n >= 0
}

func optionalNumber(value any) (float64, bool) {
	switch v := value.(type) {
	case json.Number:
		n, err := v.Float64()
		return n, err == nil
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case int32:
		return float64(v), true
	default:
		return 0, false
	}
}

func round(value float64) float64 { return math.Round(value*100) / 100 }
