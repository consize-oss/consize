package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func (p *Plugin) Preflight(ctx context.Context, plan plugin.ActionPlan) ([]plugin.PreflightCheck, error) {
	k, ns, name, original, target, err := p.snapshots(plan)
	if err != nil {
		return nil, err
	}
	return k.PreflightSnapshot(ctx, ns, name, original, target)
}

func podFromSnapshot(s snapshot) (corev1.PodSpec, error) {
	var spec appsv1.DeploymentSpec
	if err := json.Unmarshal([]byte(s.Context), &spec); err != nil {
		return corev1.PodSpec{}, err
	}
	if len(spec.Template.Spec.Containers) == 0 {
		return corev1.PodSpec{}, fmt.Errorf("snapshot has no containers")
	}
	for i := range spec.Template.Spec.Containers {
		r, ok := s.Resources[spec.Template.Spec.Containers[i].Name]
		if !ok {
			return corev1.PodSpec{}, fmt.Errorf("snapshot is missing container resources")
		}
		spec.Template.Spec.Containers[i].Resources = *r.DeepCopy()
	}
	return spec.Template.Spec, nil
}

// Container-level QoS follows Kubernetes's CPU/memory rules, including init
// containers. Pod-level budgets are blocked rather than guessed across feature gates.
func qosClass(spec corev1.PodSpec) (corev1.PodQOSClass, error) {
	if spec.Resources != nil {
		return "", fmt.Errorf("pod-level resource budgets require a separate supported QoS model")
	}
	anyResource, guaranteed := false, true
	containers := append(append([]corev1.Container{}, spec.Containers...), spec.InitContainers...)
	if len(containers) == 0 {
		return "", fmt.Errorf("no containers to classify")
	}
	for _, c := range containers {
		for _, key := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
			request, requestOK := c.Resources.Requests[key]
			limit, limitOK := c.Resources.Limits[key]
			// A pod's omitted request is defaulted from its limit; the
			// Deployment template does not show that.
			if !requestOK && limitOK {
				request, requestOK = limit, true
			}
			if request.Sign() > 0 || limit.Sign() > 0 {
				anyResource = true
			}
			if !requestOK || !limitOK || request.Sign() <= 0 || limit.Sign() <= 0 || request.Cmp(limit) != 0 {
				guaranteed = false
			}
		}
	}
	if !anyResource {
		return corev1.PodQOSBestEffort, nil
	}
	if guaranteed {
		return corev1.PodQOSGuaranteed, nil
	}
	return corev1.PodQOSBurstable, nil
}

func (k *K8sPatcher) PreflightSnapshot(ctx context.Context, ns, name string, original, target snapshot) ([]plugin.PreflightCheck, error) {
	before, err := podFromSnapshot(original)
	if err != nil {
		return nil, err
	}
	after, err := podFromSnapshot(target)
	if err != nil {
		return nil, err
	}
	dep, err := k.client.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		if apierrors.IsNotFound(err) {
			return []plugin.PreflightCheck{blocked(checkWorkload, "target_deleted", "The Deployment no longer exists", "Run discovery and generate a new recommendation")}, nil
		}
		return []plugin.PreflightCheck{unavailable(checkWorkload, "Cannot inspect the live Deployment", err)}, nil
	}
	if found := identityCheck(dep, original, target); found.Status != plugin.CheckPassed {
		return []plugin.PreflightCheck{found}, nil
	}
	window := k.recentChangeWindow()
	now := time.Now()
	hpas, hpaErr := k.client.AutoscalingV2().HorizontalPodAutoscalers(ns).List(ctx, metav1.ListOptions{})
	results := []plugin.PreflightCheck{
		identityCheck(dep, original, target),
		resourceCheck(before, after, original, target),
		replicaCheck(dep),
		rolloutCheck(dep),
		recentChangeCheck(dep, hpas, hpaErr, window, now),
		k.stabilityCheck(ctx, dep, window, now),
		strategyCheck(dep),
		qosCheck(before, after),
		hpaCheck(hpas, hpaErr, name, before, target),
		k.vpaCheck(ctx, ns, name),
		k.permissionCheck(ctx, ns, name),
		k.dryRunCheck(ctx, ns, name, original, target),
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return results, nil
}

func hpaCheck(hpas *autoscalingv2.HorizontalPodAutoscalerList, listErr error, name string, before corev1.PodSpec, target snapshot) plugin.PreflightCheck {
	if listErr != nil {
		return unavailable(checkHPA, "Cannot inspect HPA controllers", listErr)
	}
	changed := map[corev1.ResourceName]map[string]bool{}
	for _, key := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		changed[key] = map[string]bool{}
		for _, c := range before.Containers {
			old := c.Resources.Requests[key]
			next := target.Resources[c.Name].Requests[key]
			if old.Cmp(next) != 0 {
				changed[key][c.Name] = true
			}
		}
	}
	conflicts, matching := []string{}, []string{}
	for _, hpa := range hpas.Items {
		if !deploymentTarget(hpa.Spec.ScaleTargetRef.APIVersion, hpa.Spec.ScaleTargetRef.Kind, hpa.Spec.ScaleTargetRef.Name, name) {
			continue
		}
		matching = append(matching, hpa.Name)
		metrics := hpa.Spec.Metrics
		if len(metrics) == 0 {
			metrics = []autoscalingv2.MetricSpec{{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{Name: corev1.ResourceCPU, Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType}}}}
		}
		for _, metric := range metrics {
			if metric.Resource != nil && metric.Resource.Target.Type == autoscalingv2.UtilizationMetricType && len(changed[metric.Resource.Name]) > 0 {
				conflicts = append(conflicts, hpa.Name+": "+string(metric.Resource.Name)+" utilization depends on the changed request")
			}
			if metric.ContainerResource != nil && metric.ContainerResource.Target.Type == autoscalingv2.UtilizationMetricType && changed[metric.ContainerResource.Name][metric.ContainerResource.Container] {
				conflicts = append(conflicts, hpa.Name+": container utilization depends on the changed request")
			}
		}
	}
	result := passed(checkHPA, "No request-dependent HPA conflict detected")
	if len(conflicts) > 0 {
		result = blocked(checkHPA, "hpa_conflict", strings.Join(conflicts, "; "), "Change the HPA to an absolute-value metric, or handle this workload manually")
	}
	result.Details = map[string]any{"controllers": matching}
	return result
}

func deploymentTarget(apiVersion, kind, target, name string) bool {
	if kind != "Deployment" || target != name {
		return false
	}
	if apiVersion == "" {
		return true
	}
	gv, err := schema.ParseGroupVersion(apiVersion)
	return err == nil && gv.Group == "apps"
}

func (k *K8sPatcher) vpaCheck(ctx context.Context, ns, name string) plugin.PreflightCheck {
	groups, err := k.client.Discovery().ServerGroups()
	if err != nil {
		return unavailable(checkVPA, "Cannot discover VPA APIs", err)
	}
	var resource *schema.GroupVersionResource
	for _, group := range groups.Groups {
		if group.Name != "autoscaling.k8s.io" {
			continue
		}
		for _, version := range group.Versions {
			resources, err := k.client.Discovery().ServerResourcesForGroupVersion(version.GroupVersion)
			if err != nil {
				return unavailable(checkVPA, "Cannot inspect the advertised VPA API", err)
			}
			for _, r := range resources.APIResources {
				if r.Name == "verticalpodautoscalers" {
					gv, err := schema.ParseGroupVersion(version.GroupVersion)
					if err != nil {
						return unknown(checkVPA, "vpa_unreadable", "Malformed VPA API version")
					}
					gvr := gv.WithResource(r.Name)
					resource = &gvr
					break
				}
			}
			if resource != nil {
				break
			}
		}
		if resource != nil {
			break
		}
	}
	if resource == nil {
		return passed(checkVPA, "API discovery reports no installed VPA resource")
	}
	if k.dynamic == nil {
		return unknown(checkVPA, "vpa_unreadable", "VPA API is installed but no dynamic inspection client is available")
	}
	list, err := k.dynamic.Resource(*resource).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return unavailable(checkVPA, "Cannot list VPA controllers", err)
	}
	matching, active := []string{}, []string{}
	for _, vpa := range list.Items {
		ref, found, err := unstructured.NestedMap(vpa.Object, "spec", "targetRef")
		if err != nil || !found {
			return unknown(checkVPA, "vpa_unreadable", "VPA has an unreadable target reference")
		}
		kind, _ := ref["kind"].(string)
		target, _ := ref["name"].(string)
		version, _ := ref["apiVersion"].(string)
		if kind == "" || target == "" {
			return unknown(checkVPA, "vpa_unreadable", "VPA target reference is incomplete")
		}
		if !deploymentTarget(version, kind, target, name) {
			continue
		}
		matching = append(matching, vpa.GetName())
		mode, found, err := unstructured.NestedString(vpa.Object, "spec", "updatePolicy", "updateMode")
		if err != nil {
			return unknown(checkVPA, "vpa_unreadable", "VPA update mode is unreadable")
		}
		if !found {
			mode = "Auto"
		}
		switch mode {
		case "Off":
		case "Auto", "Initial", "Recreate", "InPlaceOrRecreate", "InPlace":
			active = append(active, vpa.GetName()+" ("+mode+")")
		default:
			return unknown(checkVPA, "vpa_unreadable", "Unsupported VPA update mode: "+mode)
		}
	}
	if len(active) > 0 {
		result := blocked(checkVPA, "vpa_conflict", "VPA may override requests during rollout: "+strings.Join(active, ", "), "Set the VPA updateMode to Off, or let the VPA manage this workload")
		result.Details = map[string]any{"controllers": matching}
		return result
	}
	result := passed(checkVPA, "No actively managing VPA targets this Deployment")
	result.Details = map[string]any{"controllers": matching}
	return result
}
