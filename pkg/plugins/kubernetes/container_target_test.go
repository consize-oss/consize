package kubernetes

import (
	"context"
	"testing"

	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestContainerTargetPreservesUnequalSidecarAndRollback(t *testing.T) {
	p, client, _ := recoveryFixture(t)
	ctx := context.Background()
	res := resource.Resource{ID: "app", Type: resource.TypeKubernetesDeployment, Metadata: map[string]any{"namespace": "test", "name": "app", "uid": "immutable-uid"}, CurrentState: map[string]any{"memory_request_bytes": int64(640 << 20), "memory_limit_bytes": int64(1280 << 20)}}
	plan, err := p.Plan(ctx, plugin.ActionInput{ActionType: actionPatchResources, Resource: res, Parameters: map[string]any{"patch": map[string]any{"resource": "memory", "container": "app", "current_request": int64(512 << 20), "proposed_request": int64(384 << 20), "current_limit": int64(1 << 30), "proposed_limit": int64(1 << 30)}}})
	if err != nil {
		t.Fatal(err)
	}
	if plan.AppliedState["memory_request_bytes"] != int64(512<<20) {
		t.Fatal("container request replaced workload total", plan.AppliedState)
	}
	if _, err = p.Execute(ctx, enveloped(plan)); err != nil {
		t.Fatal(err)
	}
	dep, _ := client.AppsV1().Deployments("test").Get(ctx, "app", metav1.GetOptions{})
	if dep.Spec.Template.Spec.Containers[0].Resources.Requests.Memory().Value() != 384<<20 || dep.Spec.Template.Spec.Containers[1].Resources.Requests.Memory().Value() != 128<<20 {
		t.Fatal("named patch was apportioned across containers")
	}
	if _, err = p.Rollback(ctx, plan); err != nil {
		t.Fatal(err)
	}
	dep, _ = client.AppsV1().Deployments("test").Get(ctx, "app", metav1.GetOptions{})
	if dep.Spec.Template.Spec.Containers[0].Resources.Requests.Memory().Value() != 512<<20 {
		t.Fatal("exact rollback failed")
	}
	for _, name := range []string{"missing", "app/other"} {
		if _, err = p.Plan(ctx, plugin.ActionInput{ActionType: actionPatchResources, Resource: res, Parameters: map[string]any{"patch": PatchDiff{Container: name, Resource: "memory", CurrentReq: 512 << 20, ProposedReq: 384 << 20, CurrentLimit: 1 << 30, ProposedLimit: 1 << 30}}}); err == nil {
			t.Fatal("unknown/invalid target accepted", name)
		}
	}
	res.Metadata["resource_version"] = "obsolete"
	if _, err = p.Plan(ctx, plugin.ActionInput{ActionType: actionPatchResources, Resource: res, Parameters: map[string]any{"patch": PatchDiff{Container: "app", Resource: "memory", CurrentReq: 512 << 20, ProposedReq: 384 << 20, CurrentLimit: 1 << 30, ProposedLimit: 1 << 30}}}); err == nil {
		t.Fatal("obsolete resource version accepted")
	}
}
