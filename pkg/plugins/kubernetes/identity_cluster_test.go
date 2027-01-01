package kubernetes

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	quantity "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// These tests run the identity rules against a real cluster with nodes, using
// real ServiceAccount tokens and the shipped RBAC examples. Point
// CONSIZE_IDENTITY_TEST_KUBECONFIG at a disposable cluster with an
// administrator identity, such as a new kind cluster.

type identityCluster struct {
	ctx   context.Context
	t     *testing.T
	admin *kubernetes.Clientset
	raw   clientcmdapi.Config
	ns    string // holds the workload
	other string // a second namespace Consize may also see
}

func newIdentityCluster(t *testing.T) *identityCluster {
	t.Helper()
	path := os.Getenv("CONSIZE_IDENTITY_TEST_KUBECONFIG")
	if path == "" {
		t.Skip("set CONSIZE_IDENTITY_TEST_KUBECONFIG to a disposable cluster")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	t.Cleanup(cancel)
	cfg, err := clientcmd.BuildConfigFromFlags("", path)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := clientcmd.LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	c := &identityCluster{ctx: ctx, t: t, admin: kubernetes.NewForConfigOrDie(cfg), raw: *raw}
	for _, target := range []*string{&c.ns, &c.other} {
		ns, err := c.admin.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "consize-identity-"}}, metav1.CreateOptions{})
		c.must(err)
		*target = ns.Name
		t.Cleanup(func() {
			c.admin.CoreV1().Namespaces().Delete(context.Background(), ns.Name, metav1.DeleteOptions{})
		})
	}
	return c
}

func (c *identityCluster) must(err error) {
	c.t.Helper()
	if err != nil {
		c.t.Fatal(err)
	}
}

// deploy runs a real one-replica workload and waits for it to be ready.
func (c *identityCluster) deploy() {
	c.t.Helper()
	replicas, labels := int32(1), map[string]string{"app": "app"}
	_, err := c.admin.AppsV1().Deployments(c.ns).Create(c.ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "app"}, Spec: appsv1.DeploymentSpec{Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{Containers: []corev1.Container{{
		Name: "app", Image: "registry.k8s.io/pause:3.10", ImagePullPolicy: corev1.PullIfNotPresent,
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: quantity.MustParse("20m"), corev1.ResourceMemory: quantity.MustParse("64Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: quantity.MustParse("128Mi")},
		},
	}}}}}}, metav1.CreateOptions{})
	c.must(err)
	c.settle()
}

func (c *identityCluster) settle() {
	c.t.Helper()
	for {
		dep := c.deployment()
		s := dep.Status
		if s.ObservedGeneration >= dep.Generation && s.Replicas == 1 && s.UpdatedReplicas == 1 && s.ReadyReplicas == 1 && s.AvailableReplicas == 1 {
			return
		}
		select {
		case <-c.ctx.Done():
			c.t.Fatal("the workload did not become ready")
		case <-time.After(time.Second):
		}
	}
}

func (c *identityCluster) deployment() *appsv1.Deployment {
	c.t.Helper()
	dep, err := c.admin.AppsV1().Deployments(c.ns).Get(c.ctx, "app", metav1.GetOptions{})
	c.must(err)
	return dep
}

func (c *identityCluster) memoryRequest() int64 {
	return c.deployment().Spec.Template.Spec.Containers[0].Resources.Requests.Memory().Value()
}

// bind gives a ServiceAccount the rules of a shipped example in one namespace.
func (c *identityCluster) bind(account, namespace, example string) {
	c.t.Helper()
	data, err := os.ReadFile(filepath.Join("../../../examples/rbac", example))
	c.must(err)
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(string(data)), 4096)
	var role rbacv1.Role
	for role.Kind != "Role" {
		role = rbacv1.Role{}
		c.must(decoder.Decode(&role))
	}
	c.grant(account, namespace, role.Name, role.Rules)
}

func (c *identityCluster) grant(account, namespace, name string, rules []rbacv1.PolicyRule) {
	c.t.Helper()
	_, err := c.admin.RbacV1().Roles(namespace).Create(c.ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: rules}, metav1.CreateOptions{})
	// A second account may share a shipped role.
	if !apierrors.IsAlreadyExists(err) {
		c.must(err)
	}
	_, err = c.admin.RbacV1().RoleBindings(namespace).Create(c.ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name + "-" + account}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: account, Namespace: c.ns}}}, metav1.CreateOptions{})
	c.must(err)
}

// kubeconfig creates a ServiceAccount and writes a kubeconfig holding its token,
// under a context named after it.
func (c *identityCluster) kubeconfig(account string) string {
	c.t.Helper()
	_, err := c.admin.CoreV1().ServiceAccounts(c.ns).Create(c.ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: account}}, metav1.CreateOptions{})
	c.must(err)
	issued, err := c.admin.CoreV1().ServiceAccounts(c.ns).CreateToken(c.ctx, account, &authenticationv1.TokenRequest{}, metav1.CreateOptions{})
	c.must(err)
	bearer := issued.Status.Token
	cluster := c.raw.Clusters[c.raw.Contexts[c.raw.CurrentContext].Cluster]
	path := filepath.Join(c.t.TempDir(), account)
	c.must(clientcmd.WriteToFile(clientcmdapi.Config{Clusters: map[string]*clientcmdapi.Cluster{"test": cluster}, AuthInfos: map[string]*clientcmdapi.AuthInfo{account: {Token: bearer}},
		Contexts: map[string]*clientcmdapi.Context{account: {Cluster: "test", AuthInfo: account}}, CurrentContext: account}, path))
	return path
}

func (c *identityCluster) connect(reader, writer string) *Plugin {
	c.t.Helper()
	cfg := Config{Kubeconfig: reader, ClusterID: "identity-test", Location: "local", RecentChangeWindow: "1m", Discovery: DiscoveryConfig{Namespaces: []string{c.ns}}}
	if writer != "" {
		cfg.WriteAuth = &WriteAuthConfig{Kubeconfig: writer}
	}
	p, err := New(cfg)
	c.must(err)
	return p
}

func (c *identityCluster) plan(p *Plugin) plugin.ActionPlan {
	c.t.Helper()
	dep := c.deployment()
	plan, err := p.Plan(c.ctx, plugin.ActionInput{ActionType: actionPatchResources,
		Parameters: map[string]any{"patch": PatchDiff{Resource: "memory", Container: "app", CurrentReq: 64 << 20, ProposedReq: 48 << 20, CurrentLimit: 128 << 20, ProposedLimit: 128 << 20}},
		Resource: resource.Resource{ID: "app", Type: resource.TypeKubernetesDeployment, CurrentState: map[string]any{"memory_request_bytes": int64(64 << 20), "memory_limit_bytes": int64(128 << 20)},
			Metadata: map[string]any{"namespace": c.ns, "name": "app", "uid": string(dep.UID), "resource_version": dep.ResourceVersion}}})
	c.must(err)
	return enveloped(plan)
}

func refusedChecks(t *testing.T, err error) map[string]string {
	t.Helper()
	var refused *plugin.PreflightError
	if !errors.As(err, &refused) {
		t.Fatalf("not a preflight refusal: %v", err)
	}
	out := map[string]string{}
	for _, check := range refused.Checks {
		if check.Status != plugin.CheckPassed {
			out[check.ID] = check.ReasonCode
		}
	}
	return out
}

func warningsOf(p *Plugin, ctx context.Context) []string {
	warnings, _ := p.Health(ctx).Details["warnings"].([]string)
	return warnings
}

// until waits for a condition. RBAC is served from a cache that lags writes.
func (c *identityCluster) until(what string, done func() bool) {
	c.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			c.t.Fatal("timed out waiting for " + what)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestClusterProviderIdentities(t *testing.T) {
	c := newIdentityCluster(t)
	c.deploy()
	reader, writer := c.kubeconfig("reader"), c.kubeconfig("writer")
	c.bind("reader", c.ns, "kubernetes-read.yaml")
	c.bind("writer", c.ns, "kubernetes-write.yaml")
	elsewhere := c.kubeconfig("elsewhere")
	c.bind("elsewhere", c.other, "kubernetes-write.yaml")

	readOnly, scoped := c.connect(reader, ""), c.connect(reader, writer)
	c.until("the reader role", func() bool {
		snapshot, err := readOnly.DiscoverSnapshot(c.ctx)
		return err == nil && snapshot.Scan.Count == 1
	})
	// A workload that just rolled out is ineligible for the recent change window.
	c.until("the writer role", func() bool {
		return scoped.patcher.(*K8sPatcher).permissionCheck(c.ctx, c.ns, "app").Status == plugin.CheckPassed
	})
	time.Sleep(65 * time.Second)

	t.Run("read-only identity discovers and plans but cannot change", func(t *testing.T) {
		health := readOnly.Health(c.ctx)
		if health.Details["mode"] != "read_only" || len(warningsOf(readOnly, c.ctx)) != 0 {
			t.Fatalf("%v", health.Details)
		}
		plan := c.plan(readOnly)
		checks, err := readOnly.Preflight(c.ctx, plan)
		c.must(err)
		got := refusedChecks(t, plugin.RequirePreflight(checks))
		if len(got) != 2 || got[checkPermissions] != readOnlyReason || got[checkDryRun] != readOnlyReason {
			t.Fatalf("%v", got)
		}
		if _, err := readOnly.Execute(c.ctx, plan); err == nil || c.memoryRequest() != 64<<20 {
			t.Fatalf("read-only connection changed the workload: %v", err)
		}
	})

	t.Run("writer scoped to another namespace is refused before dispatch", func(t *testing.T) {
		wrong := c.connect(reader, elsewhere)
		plan := c.plan(wrong)
		checks, err := wrong.Preflight(c.ctx, plan)
		c.must(err)
		got := refusedChecks(t, plugin.RequirePreflight(checks))
		if got[checkPermissions] != "permission_denied" {
			t.Fatalf("%v", got)
		}
		for _, check := range checks {
			if check.ID == checkPermissions && (!strings.Contains(check.Message, `"elsewhere"`) || !strings.Contains(check.Message, c.ns) || !strings.Contains(check.Message, "update apps/deployments")) {
				t.Fatalf("denial does not name identity, verb, resource and namespace: %q", check.Message)
			}
		}
		if _, err := wrong.Execute(c.ctx, plan); err == nil || c.memoryRequest() != 64<<20 {
			t.Fatalf("wrong-namespace writer changed the workload: %v", err)
		}
		// The API server, not the request, bounds each writer.
		dryRun := metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}}
		if _, err := wrong.patcher.(*K8sPatcher).writer.AppsV1().Deployments(c.ns).Update(c.ctx, c.deployment(), dryRun); !apierrors.IsForbidden(err) {
			t.Fatal("the other namespace's writer can update here", err)
		}
		if check := scoped.patcher.(*K8sPatcher).permissionCheck(c.ctx, c.other, "app"); check.ReasonCode != "permission_denied" {
			t.Fatalf("naming another namespace widened the writer: %+v", check)
		}
	})

	t.Run("scoped writer applies, and losing the permission denies rollback", func(t *testing.T) {
		if w := warningsOf(scoped, c.ctx); len(w) != 0 {
			t.Fatalf("correctly scoped identities warned: %v", w)
		}
		plan := c.plan(scoped)
		_, err := scoped.Execute(c.ctx, plan)
		c.must(err)
		c.settle()
		c.must(scoped.Ready(c.ctx, plan))
		if c.memoryRequest() != 48<<20 {
			t.Fatal("change not applied")
		}
		c.must(c.admin.RbacV1().RoleBindings(c.ns).Delete(c.ctx, "consize-write-writer", metav1.DeleteOptions{}))
		c.until("the binding to be removed", func() bool {
			return scoped.patcher.(*K8sPatcher).permissionCheck(c.ctx, c.ns, "app").Status != plugin.CheckPassed
		})
		version := c.deployment().ResourceVersion
		_, err = scoped.Rollback(c.ctx, plan)
		var failure *ActionError
		if !plugin.ProviderDenied(err) || !errors.As(err, &failure) || failure.Failure.Provider.Identity != "writer" || failure.Outcome != OutcomeNotApplied {
			t.Fatalf("%v", err)
		}
		if c.deployment().ResourceVersion != version || c.memoryRequest() != 48<<20 {
			t.Fatal("a refused rollback changed the workload")
		}
		// The read identity still verifies, and still cannot write.
		c.must(scoped.Ready(c.ctx, plan))
		dep := c.deployment()
		_, err = scoped.patcher.(*K8sPatcher).client.AppsV1().Deployments(c.ns).Update(c.ctx, dep, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}})
		if !apierrors.IsForbidden(err) {
			t.Fatal("the read identity can write", err)
		}
	})

	t.Run("permission removed between approval and dispatch stops the change", func(t *testing.T) {
		gone := c.kubeconfig("temporary")
		c.grant("temporary", c.ns, "temporary-write", []rbacv1.PolicyRule{{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"get", "update"}}})
		p := c.connect(reader, gone)
		c.until("the temporary role", func() bool {
			return p.patcher.(*K8sPatcher).permissionCheck(c.ctx, c.ns, "app").Status == plugin.CheckPassed
		})
		// Back to the original requests so there is a change to make.
		dep := c.deployment()
		dep.Spec.Template.Spec.Containers[0].Resources.Requests[corev1.ResourceMemory] = quantity.MustParse("64Mi")
		_, err := c.admin.AppsV1().Deployments(c.ns).Update(c.ctx, dep, metav1.UpdateOptions{})
		c.must(err)
		c.settle()
		time.Sleep(65 * time.Second)
		plan := c.plan(p)
		checks, err := p.Preflight(c.ctx, plan)
		c.must(err)
		c.must(plugin.RequirePreflight(checks))
		c.must(c.admin.RbacV1().RoleBindings(c.ns).Delete(c.ctx, "temporary-write-temporary", metav1.DeleteOptions{}))
		c.until("the binding to be removed", func() bool {
			return p.patcher.(*K8sPatcher).permissionCheck(c.ctx, c.ns, "app").Status != plugin.CheckPassed
		})
		_, err = p.Execute(c.ctx, plan)
		if got := refusedChecks(t, err); got[checkPermissions] != "permission_denied" {
			t.Fatalf("%v", got)
		}
		if c.memoryRequest() != 64<<20 {
			t.Fatal("changed after the permission was removed")
		}
	})

	t.Run("over-privileged identities are warned about", func(t *testing.T) {
		wide := c.kubeconfig("wide-reader")
		c.bind("wide-reader", c.ns, "kubernetes-read.yaml")
		c.grant("wide-reader", c.ns, "wide-reader-extra", []rbacv1.PolicyRule{
			{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"update"}},
			{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"}},
		})
		wideWriter := c.kubeconfig("wide-writer")
		c.grant("wide-writer", c.ns, "wide-writer", []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"list"}},
			{APIGroups: []string{"rbac.authorization.k8s.io"}, Resources: []string{"rolebindings"}, Verbs: []string{"create"}},
		})
		p := c.connect(wide, wideWriter)
		want := []string{`read identity "wide-reader" can change Deployments`, `read identity "wide-reader" can read Secrets`, `write identity "wide-writer" can read Secrets`, `write identity "wide-writer" can change RBAC`}
		var got []string
		c.until("the over-privileged warnings", func() bool { got = warningsOf(p, c.ctx); return len(got) >= len(want) })
		if strings.Join(got, "; ") != strings.Join(want, "; ") {
			t.Fatalf("%q", got)
		}
	})
}
