package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Check IDs. docs/reference/preflight.md is the catalog.
const (
	checkWorkload    = "workload"
	checkResources   = "resources"
	checkReplicas    = "replicas"
	checkRollout     = "rollout"
	checkRecent      = "recent_change"
	checkStability   = "stability"
	checkStrategy    = "strategy"
	checkQoS         = "qos"
	checkHPA         = "hpa"
	checkVPA         = "vpa"
	checkPermissions = "permissions"
	checkDryRun      = "server_dry_run"
)

// DefaultRecentChangeWindow is how long a rollout, scale or restart keeps a
// Deployment ineligible.
const DefaultRecentChangeWindow = 10 * time.Minute

func (k *K8sPatcher) recentChangeWindow() time.Duration {
	if k.recentChange > 0 {
		return k.recentChange
	}
	return DefaultRecentChangeWindow
}

func passed(id, message string) plugin.PreflightCheck {
	return plugin.PreflightCheck{ID: id, Status: plugin.CheckPassed, Severity: plugin.SeverityMandatory, Message: message}
}

func blocked(id, reason, message, remediation string) plugin.PreflightCheck {
	return plugin.PreflightCheck{ID: id, Status: plugin.CheckBlocked, Severity: plugin.SeverityMandatory, ReasonCode: reason, Message: message, Remediation: remediation}
}

func unknown(id, reason, message string) plugin.PreflightCheck {
	return plugin.PreflightCheck{ID: id, Status: plugin.CheckUnknown, Severity: plugin.SeverityMandatory, ReasonCode: reason, Message: message, Remediation: "Inspect the object named by this check, then retry"}
}

type apiFailure struct {
	reason, description, remediation string
	retryable                        bool
}

// classify reduces a Kubernetes API error to a fixed reason. The server's own
// text is never copied into a report: admission and authorization messages can
// carry object contents and identities.
func classify(err error) apiFailure {
	message := err.Error()
	var network net.Error
	switch {
	case strings.Contains(message, "admission webhook") && strings.Contains(message, "does not support dry run"):
		return apiFailure{"dry_run_unsupported", "an admission webhook does not support dry run", "Ask the webhook owner to declare sideEffects None or NoneOnDryRun", false}
	case strings.Contains(message, "failed calling webhook"):
		return apiFailure{"admission_unavailable", "an admission webhook could not be called", "Restore the admission webhook, then retry", true}
	case strings.Contains(message, "admission webhook") && strings.Contains(message, "denied the request"),
		// Policy denials arrive as 422 Invalid by default.
		strings.Contains(message, "ValidatingAdmissionPolicy") && strings.Contains(message, "denied request"):
		return apiFailure{"admission_rejected", "an admission webhook rejected the change", "Review cluster admission policy for this workload", false}
	case apierrors.IsUnauthorized(err):
		return apiFailure{"authentication_failed", "the cluster rejected Consize's credentials", "Renew the service account credentials", false}
	case apierrors.IsForbidden(err) && strings.Contains(message, "cannot ") && strings.Contains(message, " resource "):
		return apiFailure{"permission_denied", "Kubernetes RBAC denied the request", "Grant the permissions listed in the preflight documentation", false}
	case apierrors.IsForbidden(err):
		return apiFailure{"admission_rejected", "admission control (such as a quota or limit range) rejected the change", "Review ResourceQuota, LimitRange and admission policy in the namespace", false}
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		return apiFailure{"invalid_patch", "the API server rejected the patched object as invalid", "Generate a new recommendation", false}
	case apierrors.IsConflict(err):
		return apiFailure{"conflict", "the object changed while it was being checked", "Retry once the workload stops changing", true}
	case apierrors.IsNotFound(err):
		return apiFailure{"not_found", "the requested object or API was not found", "Run discovery and generate a new recommendation", false}
	case errors.Is(err, context.DeadlineExceeded), apierrors.IsTimeout(err), apierrors.IsServerTimeout(err), errors.As(err, &network) && network.Timeout():
		return apiFailure{"timeout", "the Kubernetes API did not answer in time", "Check API server latency, then retry", true}
	default:
		return apiFailure{"api_unavailable", "the Kubernetes API request failed", "Check API server health and connectivity, then retry", true}
	}
}

// unavailable reports a check that could not be evaluated. It blocks.
func unavailable(id, what string, err error) plugin.PreflightCheck {
	f := classify(err)
	return plugin.PreflightCheck{ID: id, Status: plugin.CheckUnknown, Severity: plugin.SeverityMandatory, ReasonCode: f.reason, Message: what + ": " + f.description, Remediation: f.remediation, Retryable: f.retryable}
}

func identityCheck(dep *appsv1.Deployment, original, target snapshot) plugin.PreflightCheck {
	observed := map[string]any{"namespace": dep.Namespace, "name": dep.Name, "uid": string(dep.UID), "resource_version": dep.ResourceVersion, "generation": dep.Generation}
	result := passed(checkWorkload, "The live Deployment matches the captured plan")
	switch actual := capture(dep); {
	case string(dep.UID) != original.UID || original.UID != target.UID:
		result = blocked(checkWorkload, "target_replaced", "The Deployment was deleted and recreated since the plan was captured", "Run discovery and generate a new recommendation")
	case !equalSnapshot(actual, original) && !equalSnapshot(actual, target):
		result = blocked(checkWorkload, "target_drifted", "Deployment changed since the captured plan", "Generate a new recommendation from the current state")
	}
	result.Observed, result.Expected = observed, map[string]any{"uid": original.UID}
	return result
}

// resourceCheck validates every container of the final patch: only CPU and
// memory requests may fall, by at most a quarter, and stay within limits.
func resourceCheck(before, after corev1.PodSpec, original, target snapshot) plugin.PreflightCheck {
	invalid := func(reason, message string) plugin.PreflightCheck {
		return blocked(checkResources, reason, message, "Generate a new recommendation")
	}
	if len(original.Resources) != len(target.Resources) || len(before.Containers) != len(after.Containers) {
		return invalid("containers_changed", "The patch does not cover the same containers as the Deployment")
	}
	changes := []any{}
	for _, c := range before.Containers {
		next, ok := target.Resources[c.Name]
		if !ok {
			return invalid("containers_changed", "Container "+c.Name+" is missing from the patch")
		}
		if !sameQuantities(c.Resources.Limits, next.Limits) {
			return invalid("unsupported_change", "Container "+c.Name+": limit changes are not supported")
		}
		names := map[corev1.ResourceName]bool{}
		for key := range c.Resources.Requests {
			names[key] = true
		}
		for key := range next.Requests {
			names[key] = true
		}
		for key := range names {
			old, had := c.Resources.Requests[key]
			proposed, has := next.Requests[key]
			if had == has && old.Cmp(proposed) == 0 {
				continue
			}
			label := c.Name + " " + string(key)
			if key != corev1.ResourceCPU && key != corev1.ResourceMemory || !had || !has {
				return invalid("unsupported_change", "Only an existing CPU or memory request can change: "+label)
			}
			if proposed.Sign() <= 0 {
				return invalid("invalid_quantity", "The proposed request is not positive: "+label)
			}
			if limit, ok := next.Limits[key]; ok && proposed.Cmp(limit) > 0 {
				return invalid("request_exceeds_limit", "The proposed request exceeds its limit: "+label)
			}
			if proposed.Cmp(old) > 0 {
				return invalid("request_increase", "Rightsizing cannot increase a request: "+label)
			}
			// proposed*4 >= old*3, in exact decimal arithmetic.
			floor := old.DeepCopy()
			floor.Add(old)
			floor.Add(old)
			scaled := proposed.DeepCopy()
			scaled.Add(proposed)
			scaled.Add(proposed)
			scaled.Add(proposed)
			if scaled.Cmp(floor) < 0 {
				return invalid("step_too_large", "The reduction exceeds 25%: "+label)
			}
			changes = append(changes, map[string]any{"container": c.Name, "resource": string(key), "current": old.String(), "proposed": proposed.String()})
		}
	}
	if len(changes) == 0 {
		return invalid("no_change", "The patch changes nothing")
	}
	result := passed(checkResources, "Proposed requests are valid and within the step limit")
	result.Observed = map[string]any{"changes": changes}
	result.Expected = map[string]any{"maximum_reduction_ratio": big.NewRat(1, 4).FloatString(2)}
	return result
}

func sameQuantities(a, b corev1.ResourceList) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		other, ok := b[key]
		if !ok || value.Cmp(other) != 0 {
			return false
		}
	}
	return true
}

func desiredReplicas(dep *appsv1.Deployment) int32 {
	if dep.Spec.Replicas == nil {
		return 1
	}
	return *dep.Spec.Replicas
}

func replicaCheck(dep *appsv1.Deployment) plugin.PreflightCheck {
	desired := desiredReplicas(dep)
	result := passed(checkReplicas, "The Deployment has running replicas")
	if desired == 0 {
		result = blocked(checkReplicas, "scaled_to_zero", "The Deployment is scaled to zero, so a change cannot be verified", "Wait until the workload is running")
	}
	result.Observed = map[string]any{"desired": desired}
	return result
}

func rolloutCheck(dep *appsv1.Deployment) plugin.PreflightCheck {
	desired, status := desiredReplicas(dep), dep.Status
	observed := map[string]any{"paused": dep.Spec.Paused, "generation": dep.Generation, "observed_generation": status.ObservedGeneration, "desired": desired, "current": status.Replicas, "updated": status.UpdatedReplicas, "ready": status.ReadyReplicas, "available": status.AvailableReplicas, "unavailable": status.UnavailableReplicas}
	reason, message := "", ""
	switch {
	case dep.Spec.Paused:
		reason, message = "rollout_paused", "The Deployment is paused"
	case status.ObservedGeneration < dep.Generation:
		reason, message = "generation_not_observed", "The controller has not yet observed the latest change"
	case status.UpdatedReplicas != desired || status.Replicas != desired:
		reason, message = "rollout_in_progress", "A rollout is in progress"
	case status.UnavailableReplicas > 0 || status.AvailableReplicas < desired || status.ReadyReplicas < desired:
		reason, message = "replicas_unavailable", "Not every replica is ready and available"
	}
	for _, c := range status.Conditions {
		if c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse || c.Type == appsv1.DeploymentReplicaFailure && c.Status == corev1.ConditionTrue {
			reason, message = "rollout_failed", "The Deployment reports a failed rollout"
		}
	}
	result := passed(checkRollout, "The rollout is complete and healthy")
	if reason != "" {
		result = blocked(checkRollout, reason, message, "Let the Deployment finish a healthy rollout, then retry")
		result.Retryable = !dep.Spec.Paused && reason != "rollout_failed"
	}
	result.Observed = observed
	return result
}

// recentChangeCheck looks for a rollout, availability change or scale inside
// the window, using what the API records about the Deployment and its HPAs.
func recentChangeCheck(dep *appsv1.Deployment, hpas *autoscalingv2.HorizontalPodAutoscalerList, hpaErr error, window time.Duration, now time.Time) plugin.PreflightCheck {
	if hpaErr != nil {
		return unavailable(checkRecent, "Cannot inspect recent autoscaling", hpaErr)
	}
	var latest time.Time
	source := ""
	consider := func(at time.Time, what string) {
		if at.After(latest) {
			latest, source = at, what
		}
	}
	for _, c := range dep.Status.Conditions {
		switch c.Type {
		case appsv1.DeploymentProgressing:
			consider(c.LastUpdateTime.Time, "rollout")
		case appsv1.DeploymentAvailable:
			consider(c.LastTransitionTime.Time, "availability change")
		}
	}
	for _, field := range dep.ManagedFields {
		if field.Subresource == "scale" && field.Time != nil {
			consider(field.Time.Time, "scale")
		}
	}
	for _, hpa := range hpas.Items {
		if deploymentTarget(hpa.Spec.ScaleTargetRef.APIVersion, hpa.Spec.ScaleTargetRef.Kind, hpa.Spec.ScaleTargetRef.Name, dep.Name) && hpa.Status.LastScaleTime != nil {
			consider(hpa.Status.LastScaleTime.Time, "autoscale")
		}
	}
	result := passed(checkRecent, "No rollout or scale was recorded inside the window")
	if !latest.IsZero() && now.Sub(latest) < window {
		result = blocked(checkRecent, "recently_changed", "The Deployment had a recent "+source, "Wait for the workload to settle, then retry")
		result.Retryable = true
	}
	if !latest.IsZero() {
		result.Observed = map[string]any{"last_change": latest.UTC().Format(time.RFC3339), "source": source}
	}
	result.Expected = map[string]any{"quiet_for": window.String()}
	return result
}

var unhealthyWaiting = []string{"CrashLoopBackOff", "ImagePullBackOff", "ErrImagePull", "CreateContainerConfigError", "CreateContainerError", "InvalidImageName", "RunContainerError"}

func (k *K8sPatcher) stabilityCheck(ctx context.Context, dep *appsv1.Deployment, window time.Duration, now time.Time) plugin.PreflightCheck {
	if desiredReplicas(dep) == 0 {
		return passed(checkStability, "No pods are expected")
	}
	selector, err := metav1.LabelSelectorAsSelector(dep.Spec.Selector)
	if err != nil || dep.Spec.Selector == nil || selector.Empty() {
		return unknown(checkStability, "selector_unreadable", "The Deployment selector cannot identify its pods")
	}
	pods, err := k.client.CoreV1().Pods(dep.Namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return unavailable(checkStability, "Cannot inspect pods", err)
	}
	live := slices.DeleteFunc(pods.Items, func(pod corev1.Pod) bool { return !livePodOf(dep.Name, pod) })
	if len(live) == 0 {
		return unknown(checkStability, "pods_not_found", "No running pods of this Deployment can be found")
	}
	crashing, restarted := 0, 0
	for _, pod := range live {
		bad, recent := false, false
		for _, status := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
			if status.State.Waiting != nil && slices.Contains(unhealthyWaiting, status.State.Waiting.Reason) {
				bad = true
			}
			// Init containers that completed are not restarts.
			last := status.LastTerminationState.Terminated
			if status.RestartCount > 0 && last != nil && now.Sub(last.FinishedAt.Time) < window {
				recent = true
			}
		}
		if bad {
			crashing++
		}
		if recent {
			restarted++
		}
	}
	result := passed(checkStability, "No crash loops or recent restarts")
	switch {
	case crashing > 0:
		result = blocked(checkStability, "crash_loop", fmt.Sprintf("%d pod(s) have containers that cannot start or keep crashing", crashing), "Fix the failing pods before resizing")
	case restarted > 0:
		result = blocked(checkStability, "recent_restarts", fmt.Sprintf("%d pod(s) restarted recently", restarted), "Find the cause of the restarts before resizing")
		result.Retryable = true
	}
	result.Observed = map[string]any{"pods": len(live), "crashing": crashing, "recently_restarted": restarted}
	return result
}

// livePodOf reports whether a pod is a current pod of the Deployment. Other
// workloads can share its selector, and finished or terminating pods keep old
// failure states. A Deployment's ReplicaSets are named after it and the pod
// template hash.
func livePodOf(deployment string, pod corev1.Pod) bool {
	if pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return false
	}
	owner := metav1.GetControllerOf(&pod)
	hash := pod.Labels[appsv1.DefaultDeploymentUniqueLabelKey]
	return owner != nil && owner.Kind == "ReplicaSet" && hash != "" && owner.Name == deployment+"-"+hash
}

// strategyCheck is advisory: a resource change is valid under either strategy,
// but Recreate takes every replica down while it rolls out.
func strategyCheck(dep *appsv1.Deployment) plugin.PreflightCheck {
	result := passed(checkStrategy, "The Deployment replaces pods gradually")
	if dep.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType {
		result = plugin.PreflightCheck{ID: checkStrategy, Status: plugin.CheckFailed, ReasonCode: "recreate_strategy", Message: "The Recreate strategy stops every pod while this change rolls out", Remediation: "Plan for downtime or use RollingUpdate"}
	}
	result.Severity = plugin.SeverityAdvisory
	return result
}

func qosCheck(before, after corev1.PodSpec) plugin.PreflightCheck {
	oldQoS, oldErr := qosClass(before)
	newQoS, newErr := qosClass(after)
	var result plugin.PreflightCheck
	rank := map[corev1.PodQOSClass]int{corev1.PodQOSBestEffort: 0, corev1.PodQOSBurstable: 1, corev1.PodQOSGuaranteed: 2}
	switch {
	case oldErr != nil || newErr != nil:
		result = unknown(checkQoS, "qos_unsupported", fmt.Sprintf("Cannot establish QoS classification: %v; %v", oldErr, newErr))
	case rank[newQoS] < rank[oldQoS]:
		result = blocked(checkQoS, "qos_downgrade", "Request reduction would downgrade Pod QoS", "Keep requests equal to limits for Guaranteed workloads")
	default:
		result = passed(checkQoS, "No Pod QoS downgrade")
	}
	result.Details = map[string]any{"before": string(oldQoS), "after": string(newQoS)}
	return result
}

// permissionCheck asks the API server what this identity may do. A review
// creates nothing.
func (k *K8sPatcher) permissionCheck(ctx context.Context, ns, name string) plugin.PreflightCheck {
	if k.writer == nil {
		return readOnlyCheck(checkPermissions)
	}
	denied := []string{}
	for _, verb := range []string{"get", "update"} {
		review, err := k.writer.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &authorizationv1.ResourceAttributes{Namespace: ns, Verb: verb, Group: "apps", Resource: "deployments", Name: name}}}, metav1.CreateOptions{})
		if err != nil {
			return unavailable(checkPermissions, "Cannot review permissions", err)
		}
		if !review.Status.Allowed || review.Status.Denied {
			denied = append(denied, verb)
		}
	}
	result := passed(checkPermissions, "Consize may read and update this Deployment")
	if len(denied) > 0 {
		result = blocked(checkPermissions, "permission_denied", fmt.Sprintf("Identity %q may not %s apps/deployments %q in namespace %q", k.identities.Write, strings.Join(denied, " or "), name, ns), "Grant the permissions listed in the preflight documentation")
	}
	result.Expected = map[string]any{"verbs": []string{"get", "update"}}
	return result
}

// dryRunCheck submits the intended update with dryRun=All, so admission and
// validation run and nothing is stored.
func (k *K8sPatcher) dryRunCheck(ctx context.Context, ns, name string, original, target snapshot) plugin.PreflightCheck {
	if k.writer == nil {
		return readOnlyCheck(checkDryRun)
	}
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		var dep, admitted *appsv1.Deployment
		dep, err = k.client.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return unavailable(checkDryRun, "Cannot read the Deployment for dry run", err)
		}
		if found := identityCheck(dep, original, target); found.Status != plugin.CheckPassed {
			return blocked(checkDryRun, found.ReasonCode, found.Message, found.Remediation)
		}
		for i := range dep.Spec.Template.Spec.Containers {
			resources := target.Resources[dep.Spec.Template.Spec.Containers[i].Name]
			dep.Spec.Template.Spec.Containers[i].Resources = *resources.DeepCopy()
		}
		admitted, err = k.writer.AppsV1().Deployments(ns).Update(ctx, dep, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}})
		if apierrors.IsConflict(err) {
			continue
		}
		if err != nil {
			break
		}
		if !equalSnapshot(capture(admitted), target) {
			return blocked(checkDryRun, "admission_would_mutate", "Admission would store something other than the planned change", "Review mutating admission webhooks and LimitRange defaults for this workload")
		}
		return passed(checkDryRun, "Server-side dry run accepted the exact change")
	}
	result := unavailable(checkDryRun, "Server-side dry run failed", err)
	if !result.Retryable && result.ReasonCode != "not_found" {
		result.Status = plugin.CheckFailed
	}
	return result
}
