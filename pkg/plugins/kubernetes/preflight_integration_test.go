package kubernetes

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	quantity "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// Runs preflight against a real API server. Fixtures are created and deleted in
// a throwaway namespace of an explicitly named kind cluster.
//
//	kind create cluster --name consize-preflight --kubeconfig /tmp/preflight.kubeconfig
//	CONSIZE_PREFLIGHT_TEST_KUBECONFIG=/tmp/preflight.kubeconfig go test -run IsolatedKubernetesPreflight ./pkg/plugins/kubernetes
func TestIsolatedKubernetesPreflight(t *testing.T) {
	kubeconfig := os.Getenv("CONSIZE_PREFLIGHT_TEST_KUBECONFIG")
	if kubeconfig == "" {
		t.Skip("set CONSIZE_PREFLIGHT_TEST_KUBECONFIG to an isolated kind cluster")
	}
	if !filepath.IsAbs(kubeconfig) {
		t.Fatal("the test kubeconfig path must be absolute")
	}
	loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(&clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfig}, nil)
	raw, err := loader.RawConfig()
	if err != nil || !strings.HasPrefix(raw.CurrentContext, "kind-") {
		t.Fatal("refusing a target that is not a kind cluster")
	}
	cfg, err := loader.ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	admin := kubernetes.NewForConfigOrDie(cfg)

	ns, err := admin.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "preflight-"}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.CoreV1().Namespaces().Delete(context.Background(), ns.Name, metav1.DeleteOptions{}) })
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	labels := map[string]string{"app": "app"}
	replicas := int32(2)
	_, err = admin.AppsV1().Deployments(ns.Name).Create(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "app"}, Spec: appsv1.DeploymentSpec{Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{Containers: []corev1.Container{
		{Name: "app", Image: "registry.k8s.io/pause:3.10", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: quantity.MustParse("64Mi"), corev1.ResourceCPU: quantity.MustParse("40m")}, Limits: corev1.ResourceList{corev1.ResourceMemory: quantity.MustParse("128Mi")}}},
		{Name: "sidecar", Image: "registry.k8s.io/pause:3.10", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: quantity.MustParse("32Mi")}, Limits: corev1.ResourceList{corev1.ResourceMemory: quantity.MustParse("64Mi")}}},
	}}}}}, metav1.CreateOptions{})
	must(err)
	ready := func() {
		t.Helper()
		patcher := NewK8sPatcherFromClient(admin)
		for patcher.ReadySnapshot(ctx, ns.Name, "app") != nil {
			select {
			case <-ctx.Done():
				t.Fatal("deployment never became ready")
			case <-time.After(time.Second):
			}
		}
	}
	ready()

	newPlan := func(patcher *K8sPatcher) (*Plugin, plugin.ActionPlan) {
		t.Helper()
		p := NewWithPatcher(patcher)
		current, limit, err := patcher.ReadDeploymentResources(ctx, ns.Name, "app", "memory")
		must(err)
		plan, err := p.Plan(ctx, plugin.ActionInput{ActionType: actionPatchResources, Resource: resource.Resource{ID: "app", Type: resource.TypeKubernetesDeployment, Metadata: map[string]any{"namespace": ns.Name, "name": "app"}, CurrentState: map[string]any{"memory_request_bytes": current, "memory_limit_bytes": limit}}, Parameters: map[string]any{"patch": PatchDiff{Resource: "memory", CurrentReq: current, ProposedReq: current * 9 / 10, CurrentLimit: limit, ProposedLimit: limit}}})
		must(err)
		return p, plan
	}
	patcher := NewK8sPatcherFromClient(admin)
	// The fixture was just created, so only the recency check would object.
	patcher.recentChange = time.Nanosecond
	p, plan := newPlan(patcher)

	run := func(p *Plugin, plan plugin.ActionPlan) map[string]plugin.PreflightCheck {
		t.Helper()
		checks, err := p.Preflight(ctx, plan)
		must(err)
		out := map[string]plugin.PreflightCheck{}
		for _, c := range checks {
			out[c.ID] = c
		}
		return out
	}
	expect := func(t *testing.T, checks map[string]plugin.PreflightCheck, id, reason string) {
		t.Helper()
		c := checks[id]
		if c.ReasonCode != reason || c.Blocks() != (reason != "") {
			t.Fatalf("%s: %s/%s %s", id, c.Status, c.ReasonCode, c.Message)
		}
	}
	generation := func() int64 {
		dep, err := admin.AppsV1().Deployments(ns.Name).Get(ctx, "app", metav1.GetOptions{})
		must(err)
		return dep.Generation
	}

	t.Run("passes without changing the object", func(t *testing.T) {
		before := generation()
		checks := run(p, plan)
		for id, c := range checks {
			if c.Status != plugin.CheckPassed {
				t.Errorf("%s: %s %s", id, c.ReasonCode, c.Message)
			}
		}
		if generation() != before {
			t.Fatal("preflight changed the Deployment")
		}
	})
	t.Run("recent rollout", func(t *testing.T) {
		strict := NewK8sPatcherFromClient(admin)
		expect(t, run(NewWithPatcher(strict), plan), checkRecent, "recently_changed")
	})
	t.Run("RBAC without update", func(t *testing.T) {
		_, err := admin.CoreV1().ServiceAccounts(ns.Name).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "reader"}}, metav1.CreateOptions{})
		must(err)
		_, err = admin.RbacV1().Roles(ns.Name).Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "reader"}, Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"get"}},
			{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"list"}},
			{APIGroups: []string{"autoscaling"}, Resources: []string{"horizontalpodautoscalers"}, Verbs: []string{"list"}},
		}}, metav1.CreateOptions{})
		must(err)
		_, err = admin.RbacV1().RoleBindings(ns.Name).Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "reader"}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "reader"}, Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "reader", Namespace: ns.Name}}}, metav1.CreateOptions{})
		must(err)
		token, err := admin.CoreV1().ServiceAccounts(ns.Name).CreateToken(ctx, "reader", &authenticationv1.TokenRequest{}, metav1.CreateOptions{})
		must(err)
		restricted := rest.AnonymousClientConfig(cfg)
		issued := token.Status.Token
		restricted.BearerToken = issued
		client := NewK8sPatcherFromClient(kubernetes.NewForConfigOrDie(restricted))
		client.recentChange = time.Nanosecond
		checks := run(NewWithPatcher(client), plan)
		expect(t, checks, checkPermissions, "permission_denied")
		expect(t, checks, checkDryRun, "permission_denied")
		expect(t, checks, checkStability, "")
	})
	t.Run("admission policy rejects the dry run", func(t *testing.T) {
		fail := admissionv1.Fail
		name := ns.Name
		_, err := admin.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, &admissionv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: admissionv1.ValidatingAdmissionPolicySpec{FailurePolicy: &fail,
			MatchConstraints: &admissionv1.MatchResources{ResourceRules: []admissionv1.NamedRuleWithOperations{{RuleWithOperations: admissionv1.RuleWithOperations{Operations: []admissionv1.OperationType{admissionv1.Update}, Rule: admissionv1.Rule{APIGroups: []string{"apps"}, APIVersions: []string{"v1"}, Resources: []string{"deployments"}}}}}},
			Validations:      []admissionv1.Validation{{Expression: "false", Message: "frozen by test policy"}},
		}}, metav1.CreateOptions{})
		must(err)
		_, err = admin.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, &admissionv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{PolicyName: name, ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
			MatchResources: &admissionv1.MatchResources{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": ns.Name}}}}}, metav1.CreateOptions{})
		must(err)
		cleanup := func() {
			_ = admin.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Delete(context.Background(), name, metav1.DeleteOptions{})
			_ = admin.AdmissionregistrationV1().ValidatingAdmissionPolicies().Delete(context.Background(), name, metav1.DeleteOptions{})
		}
		defer cleanup()
		var c plugin.PreflightCheck
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(time.Second) {
			if c = run(p, plan)[checkDryRun]; c.Status != plugin.CheckPassed {
				break
			}
		}
		if !c.Blocks() || c.ReasonCode != "admission_rejected" {
			t.Fatalf("%s/%s %s", c.Status, c.ReasonCode, c.Message)
		}
		cleanup()
		for deadline := time.Now().Add(30 * time.Second); run(p, plan)[checkDryRun].Blocks(); time.Sleep(time.Second) {
			if time.Now().After(deadline) {
				t.Fatal("admission policy was not removed")
			}
		}
	})
	t.Run("utilization HPA", func(t *testing.T) {
		percent := int32(70)
		_, err := admin.AutoscalingV2().HorizontalPodAutoscalers(ns.Name).Create(ctx, &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Name: "app"}, Spec: autoscalingv2.HorizontalPodAutoscalerSpec{MaxReplicas: 2, MinReplicas: &replicas, ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "app"}, Metrics: []autoscalingv2.MetricSpec{{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{Name: corev1.ResourceMemory, Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: &percent}}}}}}, metav1.CreateOptions{})
		must(err)
		expect(t, run(p, plan), checkHPA, "hpa_conflict")
		must(admin.AutoscalingV2().HorizontalPodAutoscalers(ns.Name).Delete(ctx, "app", metav1.DeleteOptions{}))
	})
	t.Run("apply matches the dry run, then drift blocks", func(t *testing.T) {
		if _, err := p.Execute(ctx, enveloped(plan)); err != nil {
			t.Fatal(err)
		}
		state, err := p.Inspect(ctx, plan)
		if err != nil || state != plugin.StateApplied {
			t.Fatalf("state=%s err=%v", state, err)
		}
		ready()
		scale, err := admin.AppsV1().Deployments(ns.Name).GetScale(ctx, "app", metav1.GetOptions{})
		must(err)
		scale.Spec.Replicas = 1
		_, err = admin.AppsV1().Deployments(ns.Name).UpdateScale(ctx, "app", scale, metav1.UpdateOptions{})
		must(err)
		expect(t, run(p, plan), checkWorkload, "target_drifted")
		ready()
		strict := NewK8sPatcherFromClient(admin)
		fresh, freshPlan := newPlan(strict)
		expect(t, run(fresh, freshPlan), checkRecent, "recently_changed")
	})
}
