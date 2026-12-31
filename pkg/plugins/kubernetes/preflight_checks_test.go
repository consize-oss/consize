package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/kubetest"
	"github.com/consize-oss/consize/pkg/plugin"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	quantity "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func preflightCheck(t *testing.T, p *Plugin, plan plugin.ActionPlan, id string) plugin.PreflightCheck {
	t.Helper()
	checks, err := p.Preflight(context.Background(), plan)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range checks {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("missing %s check: %+v", id, checks)
	return plugin.PreflightCheck{}
}

func editDeployment(t *testing.T, client *fake.Clientset, edit func(*appsv1.Deployment)) {
	t.Helper()
	dep, err := client.AppsV1().Deployments("test").Get(context.Background(), "app", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	edit(dep)
	if _, err := client.AppsV1().Deployments("test").Update(context.Background(), dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func wantBlocked(t *testing.T, p *Plugin, plan plugin.ActionPlan, id, reason string) plugin.PreflightCheck {
	t.Helper()
	c := preflightCheck(t, p, plan, id)
	if !c.Blocks() || c.ReasonCode != reason {
		t.Fatalf("%s: got %s/%s, want blocking %s: %s", id, c.Status, c.ReasonCode, reason, c.Message)
	}
	return c
}

func TestPreflightPassesWithoutStoringAnything(t *testing.T) {
	p, client, plan := recoveryFixture(t)
	client.ClearActions()
	checks, err := p.Preflight(context.Background(), plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := plugin.RequirePreflight(checks); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, c := range checks {
		seen[c.ID] = true
	}
	for _, id := range []string{checkWorkload, checkResources, checkReplicas, checkRollout, checkRecent, checkStability, checkStrategy, checkQoS, checkHPA, checkVPA, checkPermissions, checkDryRun} {
		if !seen[id] {
			t.Errorf("missing %s check", id)
		}
	}
	dryRuns := 0
	for _, action := range client.Actions() {
		if kubetest.Stored(action) {
			t.Fatalf("preflight wrote to the cluster: %s %s", action.GetVerb(), action.GetResource().Resource)
		}
		if action.GetVerb() == "update" {
			dryRuns++
		}
	}
	if dryRuns != 1 {
		t.Fatalf("dry runs = %d", dryRuns)
	}
}

func TestPreflightTargetIdentity(t *testing.T) {
	for reason, edit := range map[string]func(*appsv1.Deployment){
		"target_replaced": func(d *appsv1.Deployment) { d.UID = "another-uid" },
		"target_drifted":  func(d *appsv1.Deployment) { d.Spec.Template.Spec.Containers[0].Image = "example:v2" },
	} {
		t.Run(reason, func(t *testing.T) {
			p, client, plan := recoveryFixture(t)
			editDeployment(t, client, edit)
			wantBlocked(t, p, plan, checkWorkload, reason)
		})
	}
	t.Run("added container", func(t *testing.T) {
		p, client, plan := recoveryFixture(t)
		editDeployment(t, client, func(d *appsv1.Deployment) {
			d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, corev1.Container{Name: "injected"})
		})
		wantBlocked(t, p, plan, checkWorkload, "target_drifted")
	})
	t.Run("deleted", func(t *testing.T) {
		p, client, plan := recoveryFixture(t)
		if err := client.AppsV1().Deployments("test").Delete(context.Background(), "app", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		wantBlocked(t, p, plan, checkWorkload, "target_deleted")
	})
}

func TestPreflightRolloutAndReplicaConditions(t *testing.T) {
	for _, tc := range []struct {
		check, reason string
		edit          func(*appsv1.Deployment)
	}{
		{checkRollout, "generation_not_observed", func(d *appsv1.Deployment) { d.Status.ObservedGeneration = 0 }},
		{checkRollout, "rollout_in_progress", func(d *appsv1.Deployment) { d.Status.UpdatedReplicas = 0 }},
		{checkRollout, "rollout_in_progress", func(d *appsv1.Deployment) { d.Status.Replicas = 2 }},
		{checkRollout, "replicas_unavailable", func(d *appsv1.Deployment) { d.Status.AvailableReplicas = 0 }},
		{checkRollout, "replicas_unavailable", func(d *appsv1.Deployment) { d.Status.UnavailableReplicas = 1 }},
		{checkRollout, "rollout_failed", func(d *appsv1.Deployment) {
			d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse}}
		}},
		{checkRecent, "recently_changed", func(d *appsv1.Deployment) {
			d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, LastUpdateTime: metav1.Now()}}
		}},
		{checkRecent, "recently_changed", func(d *appsv1.Deployment) {
			now := metav1.Now()
			d.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "kubectl", Subresource: "scale", Time: &now}}
		}},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			p, client, plan := recoveryFixture(t)
			editDeployment(t, client, tc.edit)
			wantBlocked(t, p, plan, tc.check, tc.reason)
		})
	}
	t.Run("old change is quiet", func(t *testing.T) {
		p, client, plan := recoveryFixture(t)
		editDeployment(t, client, func(d *appsv1.Deployment) {
			d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, LastUpdateTime: metav1.NewTime(time.Now().Add(-time.Hour))}}
		})
		if c := preflightCheck(t, p, plan, checkRecent); c.Blocks() {
			t.Fatal(c.Message)
		}
	})
	t.Run("recent autoscale", func(t *testing.T) {
		p, client, plan := recoveryFixture(t)
		hpa := utilizationHPA("scale", corev1.ResourceCPU)
		now := metav1.Now()
		hpa.Status.LastScaleTime = &now
		if _, err := client.AutoscalingV2().HorizontalPodAutoscalers("test").Create(context.Background(), hpa, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		wantBlocked(t, p, plan, checkRecent, "recently_changed")
	})
}

func TestPreflightZeroReplicasAndRecreateStrategy(t *testing.T) {
	// Replicas are part of the captured spec, so test the checks directly.
	zero := int32(0)
	dep := &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Replicas: &zero, Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}}}
	if c := replicaCheck(dep); !c.Blocks() || c.ReasonCode != "scaled_to_zero" {
		t.Fatalf("%+v", c)
	}
	c := strategyCheck(dep)
	if c.Status == plugin.CheckPassed || c.Blocks() {
		t.Fatalf("Recreate must warn without blocking: %+v", c)
	}
}

func TestPreflightPodStability(t *testing.T) {
	setStatus := func(t *testing.T, client *fake.Clientset, status corev1.ContainerStatus) {
		t.Helper()
		pods := client.CoreV1().Pods("test")
		pod, err := pods.Get(context.Background(), "app-0", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{status}
		if _, err := pods.Update(context.Background(), pod, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	restarted := func(at time.Time) corev1.ContainerStatus {
		return corev1.ContainerStatus{Name: "app", RestartCount: 3, LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled", FinishedAt: metav1.NewTime(at)}}}
	}
	t.Run("crash loop", func(t *testing.T) {
		p, client, plan := recoveryFixture(t)
		setStatus(t, client, corev1.ContainerStatus{Name: "app", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}})
		wantBlocked(t, p, plan, checkStability, "crash_loop")
	})
	t.Run("recent restart", func(t *testing.T) {
		p, client, plan := recoveryFixture(t)
		setStatus(t, client, restarted(time.Now()))
		wantBlocked(t, p, plan, checkStability, "recent_restarts")
	})
	t.Run("old restart", func(t *testing.T) {
		p, client, plan := recoveryFixture(t)
		setStatus(t, client, restarted(time.Now().Add(-24*time.Hour)))
		if c := preflightCheck(t, p, plan, checkStability); c.Blocks() {
			t.Fatal(c.Message)
		}
	})
	t.Run("no pods", func(t *testing.T) {
		p, client, plan := recoveryFixture(t)
		if err := client.CoreV1().Pods("test").Delete(context.Background(), "app-0", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		wantBlocked(t, p, plan, checkStability, "pods_not_found")
	})
	t.Run("pods forbidden", func(t *testing.T) {
		p, client, plan := recoveryFixture(t)
		client.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New(`User "x" cannot list resource "pods"`))
		})
		wantBlocked(t, p, plan, checkStability, "permission_denied")
	})
}

func TestPreflightPermissionReview(t *testing.T) {
	p, client, plan := recoveryFixture(t)
	client.PrependReactor("create", "selfsubjectaccessreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		review := action.(clienttesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview).DeepCopy()
		review.Status.Allowed = review.Spec.ResourceAttributes.Verb == "get"
		return true, review, nil
	})
	c := wantBlocked(t, p, plan, checkPermissions, "permission_denied")
	if !strings.Contains(c.Message, "update") || strings.Contains(c.Message, "get or") {
		t.Fatal(c.Message)
	}
}

func dryRunReactor(client *fake.Clientset, react func(*appsv1.Deployment) (runtime.Object, error)) {
	client.PrependReactor("update", "deployments", func(action clienttesting.Action) (bool, runtime.Object, error) {
		update := action.(clienttesting.UpdateActionImpl)
		if len(update.GetUpdateOptions().DryRun) == 0 {
			return false, nil, nil
		}
		out, err := react(update.GetObject().(*appsv1.Deployment).DeepCopy())
		return true, out, err
	})
}

func TestPreflightDryRunFailuresAreDistinctAndRedacted(t *testing.T) {
	const serverText = "private-detail-hunter2"
	group := schema.GroupResource{Group: "apps", Resource: "deployments"}
	for _, tc := range []struct {
		reason    string
		retryable bool
		err       error
	}{
		{"permission_denied", false, apierrors.NewForbidden(group, "app", errors.New(`User "svc" cannot update resource "deployments" `+serverText))},
		{"admission_rejected", false, apierrors.NewForbidden(group, "app", errors.New("exceeded quota: "+serverText))},
		{"admission_rejected", false, apierrors.NewBadRequest(`admission webhook "p.example.com" denied the request: ` + serverText)},
		{"admission_rejected", false, apierrors.NewInvalid(schema.GroupKind{Kind: "Deployment"}, "ValidatingAdmissionPolicy 'p' with binding 'b' denied request: "+serverText, nil)},
		{"dry_run_unsupported", false, apierrors.NewBadRequest(`admission webhook "p.example.com" does not support dry run ` + serverText)},
		{"admission_unavailable", true, apierrors.NewInternalError(errors.New("failed calling webhook " + serverText))},
		{"invalid_patch", false, apierrors.NewInvalid(schema.GroupKind{Kind: "Deployment"}, serverText, nil)},
		{"conflict", true, apierrors.NewConflict(group, "app", errors.New(serverText))},
		{"timeout", true, apierrors.NewServerTimeout(group, "update", 1)},
		{"timeout", true, context.DeadlineExceeded},
		{"api_unavailable", true, errors.New("dial tcp: connection refused " + serverText)},
		{"authentication_failed", false, apierrors.NewUnauthorized(serverText)},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			p, client, plan := recoveryFixture(t)
			dryRunReactor(client, func(*appsv1.Deployment) (runtime.Object, error) { return nil, tc.err })
			c := wantBlocked(t, p, plan, checkDryRun, tc.reason)
			if c.Retryable != tc.retryable {
				t.Fatalf("retryable = %v", c.Retryable)
			}
			data, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), "hunter2") {
				t.Fatalf("server text leaked: %s", data)
			}
		})
	}
}

func TestPreflightBlocksAdmissionMutation(t *testing.T) {
	for name, mutate := range map[string]func(*appsv1.Deployment){
		"resources": func(d *appsv1.Deployment) {
			d.Spec.Template.Spec.Containers[0].Resources.Requests[corev1.ResourceMemory] = quantity.MustParse("64Mi")
		},
		"sidecar": func(d *appsv1.Deployment) {
			d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, corev1.Container{Name: "injected"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, client, plan := recoveryFixture(t)
			dryRunReactor(client, func(d *appsv1.Deployment) (runtime.Object, error) { mutate(d); return d, nil })
			wantBlocked(t, p, plan, checkDryRun, "admission_would_mutate")
		})
	}
}

func TestPreflightResourceValidation(t *testing.T) {
	list := func(cpu, memory string) corev1.ResourceList {
		return corev1.ResourceList{corev1.ResourceCPU: quantity.MustParse(cpu), corev1.ResourceMemory: quantity.MustParse(memory)}
	}
	base := corev1.ResourceRequirements{Requests: list("400m", "400Mi"), Limits: list("1", "1Gi")}
	for _, tc := range []struct {
		name, reason string
		next         corev1.ResourceRequirements
	}{
		{"exactly a quarter", "", corev1.ResourceRequirements{Requests: list("300m", "400Mi"), Limits: base.Limits}},
		{"equivalent units", "no_change", corev1.ResourceRequirements{Requests: list("0.4", "409600Ki"), Limits: list("1000m", "1024Mi")}},
		{"just over a quarter", "step_too_large", corev1.ResourceRequirements{Requests: list("299m", "400Mi"), Limits: base.Limits}},
		{"one byte over", "step_too_large", corev1.ResourceRequirements{Requests: list("400m", "314572799"), Limits: base.Limits}},
		{"increase", "request_increase", corev1.ResourceRequirements{Requests: list("401m", "400Mi"), Limits: base.Limits}},
		{"zero", "invalid_quantity", corev1.ResourceRequirements{Requests: list("0", "400Mi"), Limits: base.Limits}},
		{"limit change", "unsupported_change", corev1.ResourceRequirements{Requests: list("300m", "400Mi"), Limits: list("900m", "1Gi")}},
		{"removed request", "unsupported_change", corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: quantity.MustParse("300m")}, Limits: base.Limits}},
		{"new extended resource", "unsupported_change", corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: quantity.MustParse("300m"), corev1.ResourceMemory: quantity.MustParse("400Mi"), "example.com/gpu": quantity.MustParse("1")}, Limits: base.Limits}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Resources: base}}}
			c := resourceCheck(before, before, snapshot{Resources: map[string]corev1.ResourceRequirements{"app": base}}, snapshot{Resources: map[string]corev1.ResourceRequirements{"app": tc.next}})
			if c.ReasonCode != tc.reason || c.Blocks() != (tc.reason != "") {
				t.Fatalf("%+v", c)
			}
		})
	}
	before := corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Resources: base}}}
	renamed := resourceCheck(before, before, snapshot{Resources: map[string]corev1.ResourceRequirements{"app": base}}, snapshot{Resources: map[string]corev1.ResourceRequirements{"other": base}})
	if renamed.ReasonCode != "containers_changed" {
		t.Fatalf("%+v", renamed)
	}
}

func TestPreflightCancellationAndOutage(t *testing.T) {
	p, client, plan := recoveryFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Preflight(ctx, plan); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled preflight returned %v", err)
	}
	client.PrependReactor("get", "deployments", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused secret-host")
	})
	c := wantBlocked(t, p, plan, checkWorkload, "api_unavailable")
	if !c.Retryable || strings.Contains(c.Message, "secret-host") {
		t.Fatalf("%+v", c)
	}
}

func TestPreflightIsSafeWithConcurrentChanges(t *testing.T) {
	p, client, plan := recoveryFixture(t)
	var group sync.WaitGroup
	for i := 0; i < 8; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			if _, err := p.Preflight(context.Background(), plan); err != nil {
				t.Error(err)
			}
		}()
	}
	editDeployment(t, client, func(d *appsv1.Deployment) { d.Spec.Template.Spec.Containers[0].Image = "example:v2" })
	group.Wait()
	wantBlocked(t, p, plan, checkWorkload, "target_drifted")
}

func TestQoSCountsDefaultedRequests(t *testing.T) {
	list := func(values map[corev1.ResourceName]string) corev1.ResourceList {
		out := corev1.ResourceList{}
		for k, v := range values {
			out[k] = quantity.MustParse(v)
		}
		return out
	}
	limits := list(map[corev1.ResourceName]string{corev1.ResourceCPU: "1", corev1.ResourceMemory: "1Gi"})
	spec := func(memory string) corev1.PodSpec {
		return corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{Limits: limits, Requests: list(map[corev1.ResourceName]string{corev1.ResourceMemory: memory})}}}}
	}
	if c := qosCheck(spec("1Gi"), spec("800Mi")); !c.Blocks() || c.ReasonCode != "qos_downgrade" {
		t.Fatalf("Guaranteed downgrade passed: %+v", c)
	}
}

func TestStabilityIgnoresPodsThatAreNotCurrent(t *testing.T) {
	stuck := []corev1.ContainerStatus{{Name: "app", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}}
	p, client, plan := recoveryFixture(t)
	current, err := client.CoreV1().Pods("test").Get(context.Background(), "app-0", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	add := func(name string, edit func(*corev1.Pod)) {
		pod := current.DeepCopy()
		pod.Name, pod.ResourceVersion, pod.Status.ContainerStatuses = name, "", stuck
		edit(pod)
		if _, err := client.CoreV1().Pods("test").Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	add("job", func(p *corev1.Pod) { p.OwnerReferences = nil })
	add("evicted", func(p *corev1.Pod) { p.Status.Phase = corev1.PodFailed })
	add("terminating", func(p *corev1.Pod) { now := metav1.Now(); p.DeletionTimestamp = &now })
	add("other-deployment", func(p *corev1.Pod) { p.OwnerReferences[0].Name = "other-abc123" })
	if c := preflightCheck(t, p, plan, checkStability); c.Blocks() {
		t.Fatal(c.Message)
	}
	add("broken", func(*corev1.Pod) {})
	wantBlocked(t, p, plan, checkStability, "crash_loop")
}
