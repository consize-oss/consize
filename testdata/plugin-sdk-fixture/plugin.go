package fixture

import (
	"context"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

type Plugin struct{}

func (*Plugin) ID() string { return "fixture-metrics" }
func (*Plugin) Manifest() plugin.Manifest {
	return plugin.Manifest{ID: "fixture-metrics", DisplayName: "External Fixture Metrics", Version: "1.2.3", Category: plugin.CategoryMetrics, SupportedResourceTypes: []string{resource.TypeKubernetesDeployment}, Capabilities: []string{plugin.CapabilityMetricsRead}, Runtime: &plugin.RuntimeManifest{SDKRange: ">=1.0.0 <2.0.0", CoreRange: ">=0.3.0-alpha <1.0.0", Provider: "fixture", ConfigurationVersion: "1", Distribution: "external", Capabilities: []plugin.CapabilityDescriptor{{Name: plugin.CapabilityMetricsRead, Version: "1.0.0", ResourceTypes: []string{resource.TypeKubernetesDeployment}, Providers: []string{resource.ProviderKubernetes}}}}}
}
func (*Plugin) Health(context.Context) plugin.Health {
	ready := true
	return plugin.Health{Status: "healthy", Message: "fixture ready", Ready: &ready, CheckedAt: time.Now().UTC()}
}
