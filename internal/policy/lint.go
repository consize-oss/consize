package policy

import (
	"fmt"
	"slices"
	"strings"

	"github.com/consize-oss/consize/pkg/resource"
)

var (
	builtinProviders     = []string{resource.ProviderKubernetes, resource.ProviderAWS, resource.ProviderGCP, resource.ProviderAzure, resource.ProviderOpenAI}
	builtinResourceTypes = []string{resource.TypeKubernetesDeployment, resource.TypeAWSRDSInstance, resource.TypeStorageBucket, resource.TypeLLMApplication}
)

// Unmatched lists selector values that no built-in name or registered resource
// uses. They are warnings, not errors: a rule may be written ahead of discovery,
// and plugins can introduce their own types.
func Unmatched(rules []Rule, resources []resource.Resource) []string {
	providers, types, owners := slices.Clone(builtinProviders), slices.Clone(builtinResourceTypes), []string{}
	for _, r := range resources {
		providers, types = append(providers, r.Provider), append(types, r.Type)
		if knownOwner(r.Owner) {
			owners = append(owners, strings.TrimSpace(r.Owner))
		}
	}
	var out []string
	for _, rule := range rules {
		if !*rule.Enabled {
			continue
		}
		for _, field := range []struct {
			name            string
			selected, known []string
		}{
			{"providers", rule.Selectors.Providers, providers},
			{"resource_types", rule.Selectors.ResourceTypes, types},
			{"owners", rule.Selectors.Owners, owners},
		} {
			// With no inventory yet there is nothing to compare owners against.
			if len(field.known) == 0 {
				continue
			}
			for _, v := range field.selected {
				match := slices.Contains(field.known, v)
				if rule.Effect != EffectAllow {
					match = slices.ContainsFunc(field.known, func(k string) bool { return strings.EqualFold(k, v) })
				}
				if !match {
					out = append(out, fmt.Sprintf("policy %s: %s value %q matches no registered resource", rule.ID, field.name, v))
				}
			}
		}
	}
	return out
}
