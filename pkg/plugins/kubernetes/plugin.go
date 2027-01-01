package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

const ID = "kubernetes-action"

const actionPatchResources = "k8s.patch_resources"

type DiscoveryAuthConfig struct {
	Kubeconfig string `json:"kubeconfig,omitempty"`
	Context    string `json:"context,omitempty"`
}

// WriteAuthConfig is the only way to give a connection an identity that may
// change infrastructure.
type WriteAuthConfig struct {
	Kubeconfig string `json:"kubeconfig"`
	Context    string `json:"context,omitempty"`
}

type Config struct {
	WriteAuth     *WriteAuthConfig `json:",omitempty"`
	DiscoveryAuth *DiscoveryAuthConfig
	Context       string
	Discovery     DiscoveryConfig
	Kubeconfig    string
	ClusterID     string
	Location      string
	// RecentChangeWindow is a Go duration; empty means DefaultRecentChangeWindow.
	RecentChangeWindow string `json:",omitempty"`
}

type PatchDiff struct {
	Container       string `json:"container,omitempty"`
	ResourceVersion string `json:"resource_version,omitempty"`
	UID             string `json:"uid,omitempty"`
	Resource        string `json:"resource"`
	CurrentReq      int64  `json:"current_request"`
	ProposedReq     int64  `json:"proposed_request"`
	CurrentLimit    int64  `json:"current_limit"`
	ProposedLimit   int64  `json:"proposed_limit"`
}

type Patcher interface {
	PatchDeployment(ctx context.Context, namespace, name string, diff PatchDiff) error
	ReadDeploymentResources(ctx context.Context, namespace, name, kind string) (req, lim int64, err error)
	Health(ctx context.Context) error
}

type Plugin struct {
	patcher   Patcher
	clusterID string
	location  string
	discovery discoveryOptions
	scans     scanState
}

func New(cfg Config) (*Plugin, error) {
	if cfg.ClusterID == "" || cfg.Location == "" {
		return nil, errors.New("kubernetes cluster_id and location are required for stable resource identity")
	}
	if _, err := discoveryDefaults(cfg.Discovery); err != nil {
		return nil, err
	}
	patcher, err := newK8sPatcher(cfg.Kubeconfig, cfg.Context, cfg.DiscoveryAuth, cfg.WriteAuth)
	if err != nil {
		return nil, err
	}
	if cfg.RecentChangeWindow != "" {
		window, err := time.ParseDuration(cfg.RecentChangeWindow)
		if err != nil || window < time.Minute {
			return nil, errors.New("kubernetes recent_change_window must be at least 1m")
		}
		patcher.recentChange = window
	}
	return NewWithPatcherAndConfig(patcher, cfg)
}

func NewWithPatcher(patcher Patcher) *Plugin {
	return newWithIdentity(patcher, "test-cluster", "local")
}

func newWithIdentity(patcher Patcher, clusterID, location string) *Plugin {
	options, _ := discoveryDefaults(DiscoveryConfig{})
	return &Plugin{patcher: patcher, clusterID: clusterID, location: location, discovery: options}
}

// NewWithPatcherAndConfig provides the same validated immutable discovery scope
// with an explicitly supplied provider client (including fake clients in tests).
func NewWithPatcherAndConfig(patcher Patcher, cfg Config) (*Plugin, error) {
	cfg.ClusterID = strings.TrimSpace(cfg.ClusterID)
	cfg.Location = strings.TrimSpace(cfg.Location)
	if _, err := resource.BuildID(resource.Identity{Provider: resource.ProviderKubernetes, Account: cfg.ClusterID, Location: cfg.Location, Type: resource.TypeKubernetesDeployment, ProviderResourceID: "validation/probe"}); err != nil {
		return nil, scanFailure("configuration")
	}
	options, err := discoveryDefaults(cfg.Discovery)
	if err != nil {
		return nil, err
	}
	return &Plugin{patcher: patcher, clusterID: cfg.ClusterID, location: cfg.Location, discovery: options}, nil
}

func (p *Plugin) ID() string { return ID }

func (p *Plugin) Manifest() plugin.Manifest {
	m := plugin.WithBuiltinRuntime(plugin.Manifest{
		ID:                      ID,
		DisplayName:             "Kubernetes Action",
		Version:                 "0.3.0-alpha",
		Category:                plugin.CategoryAction,
		SupportedResourceTypes:  []string{resource.TypeKubernetesDeployment},
		SupportedActionTypes:    []string{actionPatchResources},
		Capabilities:            []string{plugin.CapabilityActionPlan, plugin.CapabilityActionExecute, plugin.CapabilityActionPreflight, plugin.CapabilityActionPatch, plugin.CapabilityResourceDiscover},
		CanMutateInfrastructure: true,
		RequiresApproval:        true,
	}, "kubernetes")
	m.Runtime.Permissions = &plugin.Permissions{Network: []string{"Kubernetes API"}, Filesystem: []string{"configured kubeconfig"}, Credentials: []string{"kubeconfig or service account"}, Operations: []string{"read deployments, pods and autoscalers", "update deployment container requests"}}
	return m
}

func (p *Plugin) Health(ctx context.Context) plugin.Health {
	if p.patcher == nil {
		return plugin.Health{Status: "unhealthy", Message: "kubernetes patcher is not configured", CheckedAt: time.Now().UTC()}
	}
	return p.discoveryHealth(ctx)
}

func (p *Plugin) Plan(ctx context.Context, input plugin.ActionInput) (plugin.ActionPlan, error) {
	if input.Resource.Type != resource.TypeKubernetesDeployment {
		return plugin.ActionPlan{}, fmt.Errorf("unsupported resource type %q", input.Resource.Type)
	}
	ns, name, err := deploymentIdentity(input.Resource)
	if err != nil {
		return plugin.ActionPlan{}, err
	}
	patch, err := patchDiffFromParameters(input.Parameters)
	if err != nil {
		return plugin.ActionPlan{}, err
	}
	if patch.Container != "" {
		patch.ResourceVersion, _ = input.Resource.Metadata["resource_version"].(string)
		patch.UID, _ = input.Resource.Metadata["uid"].(string)
	}
	if patch.CurrentReq <= 0 || patch.ProposedReq > patch.CurrentReq || patch.ProposedReq < patch.CurrentReq-patch.CurrentReq/4 {
		return plugin.ActionPlan{}, errors.New("rightsizing requires a positive request and a reduction of no more than 25%")
	}
	if patch.ProposedLimit != patch.CurrentLimit {
		return plugin.ActionPlan{}, errors.New("rightsizing preserves limits; limit changes require a separate action capability")
	}
	if p.patcher != nil {
		var req, lim int64
		var err error
		if patch.Container != "" {
			scoped, ok := p.patcher.(interface {
				ReadContainerResources(context.Context, string, string, string, string) (int64, int64, error)
			})
			if !ok {
				return plugin.ActionPlan{}, errors.New("patcher does not support exact container targets")
			}
			req, lim, err = scoped.ReadContainerResources(ctx, ns, name, patch.Container, patch.Resource)
		} else {
			req, lim, err = p.patcher.ReadDeploymentResources(ctx, ns, name, patch.Resource)
		}
		if err != nil {
			return plugin.ActionPlan{}, err
		}
		if req != patch.CurrentReq || lim != patch.CurrentLimit {
			return plugin.ActionPlan{}, fmt.Errorf("current %s resources changed: expected request=%d limit=%d, got request=%d limit=%d", patch.Resource, patch.CurrentReq, patch.CurrentLimit, req, lim)
		}
	}
	plan := plugin.ActionPlan{
		OriginalState: input.Resource.CurrentState,
		PluginID:      ID,
		ResourceID:    input.Resource.ID,
		ActionType:    input.ActionType,
		Summary:       fmt.Sprintf("Patch %s/%s %s resources", ns, name, patch.Resource),
		Diff: map[string]any{
			"namespace": ns,
			"name":      name,
			"patch":     patch,
			"current":   input.Resource.CurrentState,
			"proposed":  input.Parameters["proposed"],
		},
		RollbackAvailable: false,
		RequiresApproval:  true,
	}
	plan.AppliedState = map[string]any{}
	for key, value := range input.Resource.CurrentState {
		plan.AppliedState[key] = value
	}
	suffix := "_bytes"
	if patch.Resource == "cpu" {
		suffix = "_millicores"
	}
	proposedTotal := patch.ProposedReq
	if patch.Container != "" {
		currentTotal := int64Value(input.Resource.CurrentState[patch.Resource+"_request"+suffix])
		if currentTotal < patch.CurrentReq {
			return plugin.ActionPlan{}, errors.New("invalid aggregate request for container target")
		}
		proposedTotal = currentTotal - patch.CurrentReq + patch.ProposedReq
	}
	plan.AppliedState[patch.Resource+"_request"+suffix] = proposedTotal
	if patch.Container == "" {
		plan.AppliedState[patch.Resource+"_limit"+suffix] = patch.ProposedLimit
	}
	if recoverable, ok := p.patcher.(snapshotPatcher); ok {
		original, target, err := recoverable.PrepareSnapshot(ctx, ns, name, patch)
		if err != nil {
			return plugin.ActionPlan{}, err
		}
		if patch.Container == "" {
			// Record the totals that will really be applied, after rounding.
			var applied int64
			for _, resources := range target.Resources {
				req, _ := fieldValues(patch.Resource, resources.Requests, resources.Limits)
				applied += req
			}
			if len(target.Resources) > 0 {
				plan.AppliedState[patch.Resource+"_request"+suffix] = applied
			}
		}
		plan.Diff["original"] = original
		plan.Diff["target"] = target
		plan.Diff["changes"] = fieldChanges(original, target)
		plan.Diff["patch_type"] = "update"
		if plan.Diff[changeDigestKey], err = changeDigest(plan); err != nil {
			return plugin.ActionPlan{}, err
		}
		plan.RollbackAvailable = true
		plan.Preflight, err = recoverable.PreflightSnapshot(ctx, ns, name, original, target)
		if err != nil {
			return plugin.ActionPlan{}, err
		}
	}
	return plan, nil
}

func (p *Plugin) Execute(ctx context.Context, plan plugin.ActionPlan) (plugin.ActionResult, error) {
	if p.patcher == nil {
		return plugin.ActionResult{}, errors.New("kubernetes patcher is not configured")
	}
	if err := p.requireWriteIdentity(); err != nil {
		return plugin.ActionResult{}, err
	}
	ns, _ := plan.Diff["namespace"].(string)
	name, _ := plan.Diff["name"].(string)
	_, err := patchDiffFromAny(plan.Diff["patch"])
	if err != nil {
		return plugin.ActionResult{}, err
	}
	if ns == "" || name == "" {
		return plugin.ActionResult{}, errors.New("kubernetes action plan is missing namespace or name")
	}
	if _, ok := plan.Diff["original"]; ok {
		if err := p.authorize(plan, time.Now()); err != nil {
			return plugin.ActionResult{}, err
		}
		return p.applySnapshot(ctx, plan, false)
	}
	return plugin.ActionResult{}, errors.New("execution requires an original and target recovery snapshot")
}

func deploymentIdentity(res resource.Resource) (string, string, error) {
	ns, _ := res.Metadata["namespace"].(string)
	name, _ := res.Metadata["name"].(string)
	if ns == "" {
		ns, _ = res.Labels["namespace"]
	}
	if name == "" {
		name = res.Name
	}
	if ns == "" || name == "" {
		return "", "", errors.New("kubernetes deployment resource requires metadata.namespace and metadata.name")
	}
	return ns, name, nil
}

func (p *Plugin) InstanceScope() plugin.ResourceScope {
	return plugin.ResourceScope{Provider: resource.ProviderKubernetes, Account: p.clusterID, Location: p.location}
}
