package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	quantity "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// These tests need a real API server but no nodes: they write Deployment status
// themselves. Point CONSIZE_APISERVER_KUBECONFIG at a disposable one, such as
// envtest, with RBAC enabled and an administrator identity.
func apiServer(t *testing.T) (context.Context, *rest.Config, *kubernetes.Clientset, string) {
	t.Helper()
	path := os.Getenv("CONSIZE_APISERVER_KUBECONFIG")
	if path == "" {
		t.Skip("set CONSIZE_APISERVER_KUBECONFIG to a disposable API server")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	cfg, err := clientcmd.BuildConfigFromFlags("", path)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ns, err := admin.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "consize-action-"}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	container := func(name, cpu, memory, limit string) corev1.Container {
		return corev1.Container{Name: name, Image: "example.test/" + name + ":v1", Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: quantity.MustParse(cpu), corev1.ResourceMemory: quantity.MustParse(memory)},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: quantity.MustParse(limit)},
		}}
	}
	replicas := int32(1)
	labels := map[string]string{"app": "app"}
	_, err = admin.AppsV1().Deployments(ns.Name).Create(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: ns.Name}, Spec: appsv1.DeploymentSpec{Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{Containers: []corev1.Container{
		container("app", "500m", "512Mi", "1Gi"), container("sidecar", "100m", "128Mi", "256Mi"),
	}}}}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Preflight looks for a running pod owned by the Deployment's ReplicaSet.
	controller := true
	pod, err := admin.CoreV1().Pods(ns.Name).Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app-0", Labels: map[string]string{"app": "app", appsv1.DefaultDeploymentUniqueLabelKey: "abc123"}, OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "app-abc123", UID: "replicaset-uid", Controller: &controller}}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example.test/app:v1"}}}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod.Status.Phase = corev1.PodRunning
	if _, err := admin.CoreV1().Pods(ns.Name).UpdateStatus(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	healthy(ctx, t, admin, ns.Name)
	return ctx, cfg, admin, ns.Name
}

// healthy reports the rollout the absent controllers would have reported.
func healthy(ctx context.Context, t *testing.T, admin kubernetes.Interface, ns string) {
	t.Helper()
	dep := get(ctx, t, admin, ns)
	dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	if _, err := admin.AppsV1().Deployments(ns).UpdateStatus(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func get(ctx context.Context, t *testing.T, client kubernetes.Interface, ns string) *appsv1.Deployment {
	t.Helper()
	dep, err := client.AppsV1().Deployments(ns).Get(ctx, "app", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return dep
}

// planFor reduces the app container's memory or CPU request.
func planFor(ctx context.Context, t *testing.T, p *Plugin, client kubernetes.Interface, ns, field string) plugin.ActionPlan {
	t.Helper()
	dep := get(ctx, t, client, ns)
	patch := PatchDiff{Resource: field, Container: "app", CurrentReq: 512 << 20, ProposedReq: 384 << 20, CurrentLimit: 1 << 30, ProposedLimit: 1 << 30}
	state := map[string]any{"memory_request_bytes": int64(640 << 20), "memory_limit_bytes": int64(1280 << 20)}
	if field == "cpu" {
		patch = PatchDiff{Resource: field, Container: "app", CurrentReq: 500, ProposedReq: 400}
		state = map[string]any{"cpu_request_millicores": int64(600), "cpu_limit_millicores": int64(0)}
	}
	plan, err := p.Plan(ctx, plugin.ActionInput{ActionType: actionPatchResources, Parameters: map[string]any{"patch": patch}, Resource: resource.Resource{
		ID: ns, Type: resource.TypeKubernetesDeployment, CurrentState: state,
		Metadata: map[string]any{"namespace": ns, "name": "app", "uid": string(dep.UID), "resource_version": dep.ResourceVersion},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestAPIServerApplyAndRollback(t *testing.T) {
	for _, field := range []string{"memory", "cpu"} {
		t.Run(field, func(t *testing.T) {
			ctx, _, admin, ns := apiServer(t)
			p := NewWithPatcher(NewK8sPatcherFromClient(admin))
			before := get(ctx, t, admin, ns)
			plan := planFor(ctx, t, p, admin, ns, field)
			if err := plugin.RequirePreflight(plan.Preflight); err != nil {
				t.Fatal(err)
			}
			if get(ctx, t, admin, ns).ResourceVersion != before.ResourceVersion {
				t.Fatal("planning wrote to the deployment")
			}
			plan = enveloped(carried(t, plan))
			result, err := p.Execute(ctx, plan)
			if err != nil || result.Evidence["outcome"] != outcomeApplied {
				t.Fatalf("%+v %v", result, err)
			}
			after := get(ctx, t, admin, ns)
			if after.Generation != before.Generation+1 || fmt.Sprint(result.Evidence["resource_version"]) != after.ResourceVersion {
				t.Fatalf("generation %d, evidence %+v", after.Generation, result.Evidence)
			}
			changed := fieldChanges(capture(before), capture(after))
			if len(changed) != 1 || changed[0].Container != "app" || changed[0].Resource != field {
				t.Fatalf("unexpected changes: %+v", changed)
			}
			if !equalSnapshot(snapshot{Context: capture(before).Context}, snapshot{Context: capture(after).Context}) {
				t.Fatal("fields outside container resources changed")
			}
			owned := false
			for _, f := range after.ManagedFields {
				owned = owned || f.Manager == fieldManager
			}
			if !owned {
				t.Fatalf("missing field manager: %+v", after.ManagedFields)
			}
			again, err := p.Execute(ctx, plan)
			if err != nil || again.Evidence["outcome"] != outcomeNoChange {
				t.Fatalf("%+v %v", again, err)
			}
			for _, want := range []string{outcomeRestored, outcomeNoChange} {
				got, err := p.Rollback(ctx, plan)
				if err != nil || got.Evidence["outcome"] != want {
					t.Fatalf("%+v %v", got, err)
				}
			}
			if state, err := p.Inspect(ctx, plan); err != nil || state != plugin.StateOriginal {
				t.Fatal(state, err)
			}
		})
	}
}

func TestAPIServerRefusesToOverwriteOtherChanges(t *testing.T) {
	ctx, _, admin, ns := apiServer(t)
	p := NewWithPatcher(NewK8sPatcherFromClient(admin))
	setImage := func(image string) string {
		dep := get(ctx, t, admin, ns)
		dep.Spec.Template.Spec.Containers[1].Image = image
		written, err := admin.AppsV1().Deployments(ns).Update(ctx, dep, metav1.UpdateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		healthy(ctx, t, admin, ns)
		return written.ResourceVersion
	}
	plan := enveloped(planFor(ctx, t, p, admin, ns, "memory"))
	setImage("example.test/sidecar:v2")
	version := get(ctx, t, admin, ns).ResourceVersion
	if _, err := p.Execute(ctx, plan); err == nil || !strings.Contains(err.Error(), "drifted") {
		t.Fatal("stale plan applied", err)
	}
	if get(ctx, t, admin, ns).ResourceVersion != version {
		t.Fatal("refused apply wrote")
	}
	plan = enveloped(planFor(ctx, t, p, admin, ns, "memory"))
	if _, err := p.Execute(ctx, plan); err != nil {
		t.Fatal(err)
	}
	setImage("example.test/sidecar:v3")
	version = get(ctx, t, admin, ns).ResourceVersion
	if _, err := p.Rollback(ctx, plan); err == nil || !strings.Contains(err.Error(), "drifted") {
		t.Fatal("rollback overwrote an unrelated change", err)
	}
	if get(ctx, t, admin, ns).ResourceVersion != version {
		t.Fatal("refused rollback wrote")
	}
}

// dropResponse forwards the first stored update and then loses the answer.
type dropResponse struct {
	next    http.RoundTripper
	dropped bool
}

func (d *dropResponse) RoundTrip(r *http.Request) (*http.Response, error) {
	response, err := d.next.RoundTrip(r)
	if err == nil && r.Method == http.MethodPut && r.URL.Query().Get("dryRun") == "" && !d.dropped {
		d.dropped = true
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		return nil, errors.New("connection lost")
	}
	return response, err
}

func TestAPIServerReconcilesALostResponse(t *testing.T) {
	ctx, cfg, admin, ns := apiServer(t)
	lossy := rest.CopyConfig(cfg)
	lossy.Wrap(func(next http.RoundTripper) http.RoundTripper { return &dropResponse{next: next} })
	client, err := kubernetes.NewForConfig(lossy)
	if err != nil {
		t.Fatal(err)
	}
	p := NewWithPatcher(NewK8sPatcherFromClient(client))
	plan := enveloped(planFor(ctx, t, p, admin, ns, "memory"))
	var failure *ActionError
	if _, err := p.Execute(ctx, plan); !errors.As(err, &failure) || failure.Outcome != OutcomeUnknown {
		t.Fatal(err)
	}
	if state, err := p.Inspect(ctx, plan); err != nil || state != plugin.StateApplied {
		t.Fatal(state, err)
	}
	version := get(ctx, t, admin, ns).ResourceVersion
	result, err := p.Execute(ctx, plan)
	if err != nil || result.Evidence["outcome"] != outcomeNoChange || get(ctx, t, admin, ns).ResourceVersion != version {
		t.Fatalf("%+v %v", result, err)
	}
}

// exampleRole grants the shipped example's permissions, or only its reads, to a
// new identity in the namespace and returns a client using that identity.
func exampleRole(ctx context.Context, t *testing.T, cfg *rest.Config, admin kubernetes.Interface, ns string, write bool) *kubernetes.Clientset {
	t.Helper()
	data, err := os.ReadFile("../../../examples/rbac/kubernetes-apply.yaml")
	if err != nil {
		t.Fatal(err)
	}
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(string(data)), 4096)
	var role rbacv1.Role
	for role.Kind != "Role" {
		role = rbacv1.Role{}
		if err := decoder.Decode(&role); err != nil {
			t.Fatal("no Role in example", err)
		}
	}
	role.Namespace = ns
	if !write {
		for i := range role.Rules {
			role.Rules[i].Verbs = []string{"get", "list"}
		}
	}
	if _, err := admin.RbacV1().Roles(ns).Create(ctx, &role, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	user := "consize-test-" + ns
	binding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: role.Name}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name}, Subjects: []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: user}}}
	if _, err := admin.RbacV1().RoleBindings(ns).Create(ctx, binding, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	limited := rest.CopyConfig(cfg)
	limited.Impersonate = rest.ImpersonationConfig{UserName: user}
	client, err := kubernetes.NewForConfig(limited)
	if err != nil {
		t.Fatal(err)
	}
	// RBAC is served from a cache that lags the write.
	for {
		_, err := client.AppsV1().Deployments(ns).Get(ctx, "app", metav1.GetOptions{})
		if err == nil {
			return client
		}
		if !apierrors.IsForbidden(err) || ctx.Err() != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestAPIServerExampleRoleIsSufficientAndNecessary(t *testing.T) {
	t.Run("apply role", func(t *testing.T) {
		ctx, cfg, admin, ns := apiServer(t)
		client := exampleRole(ctx, t, cfg, admin, ns, true)
		p := NewWithPatcher(NewK8sPatcherFromClient(client))
		plan := planFor(ctx, t, p, client, ns, "memory")
		if err := plugin.RequirePreflight(plan.Preflight); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Execute(ctx, enveloped(plan)); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Rollback(ctx, plan); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("read only", func(t *testing.T) {
		ctx, cfg, admin, ns := apiServer(t)
		client := exampleRole(ctx, t, cfg, admin, ns, false)
		p := NewWithPatcher(NewK8sPatcherFromClient(client))
		plan := planFor(ctx, t, p, client, ns, "memory")
		version := get(ctx, t, admin, ns).ResourceVersion
		var blocked *plugin.PreflightError
		if _, err := p.Execute(ctx, enveloped(plan)); !errors.As(err, &blocked) {
			t.Fatal("expected a blocked preflight", err)
		}
		reasons := ""
		for _, check := range blocked.Checks {
			if check.Status == plugin.CheckBlocked {
				reasons += check.ReasonCode + " "
			}
		}
		if !strings.Contains(reasons, "permission_denied") {
			t.Fatal("blocked for another reason:", reasons)
		}
		if get(ctx, t, admin, ns).ResourceVersion != version {
			t.Fatal("read-only identity wrote")
		}
	})
}
