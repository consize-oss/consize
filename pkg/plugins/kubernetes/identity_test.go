package kubernetes

import (
	"context"
	"errors"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func rules(rs ...authorizationv1.ResourceRule) *fake.Clientset {
	client := fake.NewClientset()
	client.PrependReactor("create", "selfsubjectrulesreviews", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, &authorizationv1.SelfSubjectRulesReview{Status: authorizationv1.SubjectRulesReviewStatus{ResourceRules: rs}}, nil
	})
	return client
}

func rule(group, resource string, verbs ...string) authorizationv1.ResourceRule {
	return authorizationv1.ResourceRule{APIGroups: []string{group}, Resources: []string{resource}, Verbs: verbs}
}

func TestIdentityWarningsReportGrantsBeyondTheRole(t *testing.T) {
	reader := rules(rule("apps", "deployments", "get", "list"))
	writer := rules(rule("apps", "deployments", "get", "update"))
	k := &K8sPatcher{client: reader, writer: writer, identities: Identities{Read: "reader", Write: "writer"}}
	if got := k.identityWarnings(context.Background(), []string{"alpha"}); len(got) != 0 {
		t.Fatalf("correctly scoped identities warned: %v", got)
	}
	k.client = rules(rule("*", "*", "*"))
	k.writer = rules(rule("", "secrets", "get"), rule("rbac.authorization.k8s.io", "rolebindings", "create"))
	got := k.identityWarnings(context.Background(), []string{"alpha", "beta"})
	for _, want := range []string{`read identity "reader" can change Deployments`, `read identity "reader" can read Secrets`, `read identity "reader" can change RBAC`, `write identity "writer" can read Secrets`, `write identity "writer" can change RBAC`} {
		if !slices.Contains(got, want) {
			t.Errorf("missing %q in %v", want, got)
		}
	}
	if len(got) != 5 {
		t.Errorf("repeated or extra warnings: %v", got)
	}
}

func TestReadOnlyConnectionNeverWrites(t *testing.T) {
	client := fake.NewClientset()
	k := &K8sPatcher{client: client, identities: Identities{Read: "reader"}}
	p := newWithIdentity(k, "cluster", "local")
	if check := k.permissionCheck(context.Background(), "alpha", "app"); check.ReasonCode != readOnlyReason {
		t.Fatalf("%+v", check)
	}
	if check := k.dryRunCheck(context.Background(), "alpha", "app", snapshot{}, snapshot{}); check.ReasonCode != readOnlyReason {
		t.Fatalf("%+v", check)
	}
	if err := p.requireWriteIdentity(); err == nil {
		t.Fatal("a read-only connection accepted execution")
	}
	if err := k.PatchDeployment(context.Background(), "alpha", "app", PatchDiff{}); err == nil {
		t.Fatal("a read-only connection accepted a patch")
	}
	if len(client.Actions()) != 0 {
		t.Fatalf("a refusal reached the API: %v", client.Actions())
	}
}

func TestDeniedWriteNamesTheWriteIdentityAndIsNotRepeated(t *testing.T) {
	writes := 0
	writer := fake.NewClientset()
	writer.PrependReactor("update", "deployments", func(clienttesting.Action) (bool, runtime.Object, error) {
		writes++
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, "app", errors.New("fixture"))
	})
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "alpha", Name: "app"}, Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")},
	}}}}}}}
	reader := fake.NewClientset(dep)
	k := &K8sPatcher{client: reader, writer: writer, identities: Identities{Read: "reader", Write: "writer"}}
	err := k.PatchDeployment(context.Background(), dep.Namespace, dep.Name, PatchDiff{Container: dep.Spec.Template.Spec.Containers[0].Name, Resource: "cpu", CurrentReq: 100, CurrentLimit: 200, ProposedReq: 80, ProposedLimit: 200})
	if !apierrors.IsForbidden(err) || writes != 1 {
		t.Fatalf("%v after %d writes", err, writes)
	}
	for _, action := range reader.Actions() {
		if action.GetVerb() != "get" {
			t.Fatalf("the read identity was used to %s", action.GetVerb())
		}
	}
}
