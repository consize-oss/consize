package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	quantity "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

var updateGolden = flag.Bool("update-golden", false, "rewrite golden files")

// enveloped adds what the worker attaches before it asks for a write.
func enveloped(plan plugin.ActionPlan) plugin.ActionPlan {
	plan.Execution = &plugin.ExecutionEnvelope{DispatchID: "action-1", PlanDigest: "digest", LeaseEpoch: 1, LeaseUntil: time.Now().Add(time.Minute)}
	return plan
}

// writes counts updates that would have been stored.
func writes(client *fake.Clientset) int {
	n := 0
	for _, action := range client.Actions() {
		if update, ok := action.(clienttesting.UpdateActionImpl); ok && len(update.GetUpdateOptions().DryRun) == 0 {
			n++
		}
	}
	return n
}

// carried is a plan as it arrives after being stored or sent to a process.
func carried(t *testing.T, plan plugin.ActionPlan) plugin.ActionPlan {
	t.Helper()
	data, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	var out plugin.ActionPlan
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestExecuteRequiresAuthorizedUnchangedPlan(t *testing.T) {
	tamper := map[string]func(*plugin.ActionPlan){
		"no envelope":       func(p *plugin.ActionPlan) { p.Execution = nil },
		"no dispatch":       func(p *plugin.ActionPlan) { p.Execution.DispatchID = "" },
		"no core digest":    func(p *plugin.ActionPlan) { p.Execution.PlanDigest = "" },
		"expired":           func(p *plugin.ActionPlan) { p.Execution.LeaseUntil = time.Now().Add(-time.Second) },
		"other action":      func(p *plugin.ActionPlan) { p.ActionType = "k8s.delete" },
		"other version":     func(p *plugin.ActionPlan) { p.PluginVersion = "9.9.9" },
		"other resource":    func(p *plugin.ActionPlan) { p.ResourceID = "other" },
		"other namespace":   func(p *plugin.ActionPlan) { p.Diff["namespace"] = "kube-system" },
		"other deployment":  func(p *plugin.ActionPlan) { p.Diff["name"] = "other" },
		"unsealed":          func(p *plugin.ActionPlan) { delete(p.Diff, changeDigestKey) },
		"larger reduction":  func(p *plugin.ActionPlan) { setTarget(p, "app", "64Mi") },
		"another container": func(p *plugin.ActionPlan) { setTarget(p, "sidecar", "64Mi") },
	}
	for name, change := range tamper {
		t.Run(name, func(t *testing.T) {
			p, client, plan := recoveryFixture(t)
			client.ClearActions()
			plan = enveloped(carried(t, plan))
			change(&plan)
			if _, err := p.Execute(context.Background(), plan); !errors.Is(err, ErrUnauthorizedPlan) {
				t.Fatalf("accepted: %v", err)
			}
			if len(client.Actions()) != 0 {
				t.Fatalf("refused plan reached the cluster: %v", client.Actions())
			}
		})
	}
}

// A container target records the version and UID it was planned against, which
// must survive storage like the rest of the plan.
func TestStoredContainerPlanStillExecutes(t *testing.T) {
	_, client, _ := recoveryFixture(t)
	ctx := context.Background()
	dep, err := client.AppsV1().Deployments("test").Get(ctx, "app", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dep.ResourceVersion = "7" // the fake does not assign one
	if _, err := client.AppsV1().Deployments("test").Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	p := NewWithPatcher(NewK8sPatcherFromClient(client))
	plan, err := p.Plan(ctx, plugin.ActionInput{ActionType: actionPatchResources, Resource: resource.Resource{ID: "app", Type: resource.TypeKubernetesDeployment, Metadata: map[string]any{"namespace": "test", "name": "app", "uid": string(dep.UID), "resource_version": dep.ResourceVersion}, CurrentState: map[string]any{"memory_request_bytes": int64(640 << 20)}}, Parameters: map[string]any{"patch": PatchDiff{Resource: "memory", Container: "app", CurrentReq: 512 << 20, ProposedReq: 384 << 20, CurrentLimit: 1 << 30, ProposedLimit: 1 << 30}}})
	if err != nil {
		t.Fatal(err)
	}
	stored := enveloped(carried(t, plan))
	if patch := stored.Diff["patch"].(map[string]any); patch["uid"] == nil || patch["resource_version"] == nil {
		t.Fatalf("fixture lacks identity: %v", patch)
	}
	result, err := p.Execute(ctx, stored)
	if err != nil || result.Evidence["outcome"] != outcomeApplied {
		t.Fatalf("%+v %v", result, err)
	}
}

// The worker sees refusals through the plugin manager, which sanitizes errors.
func TestRefusalSurvivesSanitizingAsABlock(t *testing.T) {
	p, client, plan := recoveryFixture(t)
	manager := plugin.NewManager()
	if err := manager.RegisterAction(p); err != nil {
		t.Fatal(err)
	}
	action, err := manager.ActionPlugin(p.ID(), resource.TypeKubernetesDeployment, actionPatchResources)
	if err != nil {
		t.Fatal(err)
	}
	client.ClearActions()
	delete(plan.Diff, changeDigestKey) // a plan queued before plans were sealed
	_, err = action.Execute(context.Background(), enveloped(plan))
	var blocked *plugin.PreflightError
	if !errors.As(err, &blocked) || len(blocked.Checks) != 1 || blocked.Checks[0].ID != "execution_authorization" || blocked.Checks[0].ReasonCode != "plan_altered" {
		t.Fatalf("%#v", err)
	}
	if len(client.Actions()) != 0 {
		t.Fatalf("refused plan reached the cluster: %v", client.Actions())
	}
}

// A missing container is the caller's problem to fix, not a server failure.
func TestPlanReportsAMissingContainerAsItself(t *testing.T) {
	p, _, _ := recoveryFixture(t)
	_, err := p.Plan(context.Background(), plugin.ActionInput{ActionType: actionPatchResources, Resource: resource.Resource{ID: "app", Type: resource.TypeKubernetesDeployment, Metadata: map[string]any{"namespace": "test", "name": "app"}}, Parameters: map[string]any{"patch": PatchDiff{Resource: "memory", Container: "renamed", CurrentReq: 512 << 20, ProposedReq: 384 << 20}}})
	var typed *plugin.RuntimeError
	if err == nil || !strings.HasPrefix(err.Error(), "container target no longer exists") || !errors.As(err, &typed) || typed.Code != plugin.FailureInvalidRequest {
		t.Fatal(err)
	}
}

func setTarget(plan *plugin.ActionPlan, container, memory string) {
	target := plan.Diff["target"].(map[string]any)
	requests := target["resources"].(map[string]any)[container].(map[string]any)["requests"].(map[string]any)
	requests["memory"] = memory
}

func TestRollbackRefusesAlteredPlanButRecoversUnsealedOne(t *testing.T) {
	p, client, plan := recoveryFixture(t)
	ctx := context.Background()
	if _, err := p.Execute(ctx, enveloped(plan)); err != nil {
		t.Fatal(err)
	}
	client.ClearActions()
	altered := carried(t, plan)
	original := altered.Diff["original"].(map[string]any)
	original["resources"].(map[string]any)["app"].(map[string]any)["requests"].(map[string]any)["memory"] = "8Gi"
	if _, err := p.Rollback(ctx, altered); !errors.Is(err, ErrUnauthorizedPlan) || writes(client) != 0 {
		t.Fatalf("altered restore accepted: %v", err)
	}
	// Plans stored before sealing must still be recoverable.
	legacy := carried(t, plan)
	delete(legacy.Diff, changeDigestKey)
	result, err := p.Rollback(ctx, legacy)
	if err != nil || result.Evidence["outcome"] != outcomeRestored {
		t.Fatalf("%+v %v", result, err)
	}
	again, err := p.Rollback(ctx, legacy)
	if err != nil || again.Evidence["outcome"] != outcomeNoChange || writes(client) != 1 {
		t.Fatalf("%+v %v writes=%d", again, err, writes(client))
	}
}

func TestPlanDiffGolden(t *testing.T) {
	_, _, plan := recoveryFixture(t)
	got, err := json.MarshalIndent(map[string]any{"changes": plan.Diff["changes"], "patch_type": plan.Diff["patch_type"], "change_digest": plan.Diff[changeDigestKey]}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	const path = "testdata/plan-diff.golden.json"
	if *updateGolden {
		if err := os.WriteFile(path, got, 0644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil || strings.ReplaceAll(string(want), "\r\n", "\n") != string(got) {
		t.Fatalf("plan diff changed (%v):\n%s", err, got)
	}
}

func TestFieldChangesCoverAddedRemovedAndCombinedValues(t *testing.T) {
	list := func(cpu, memory string) corev1.ResourceList {
		out := corev1.ResourceList{}
		if cpu != "" {
			out[corev1.ResourceCPU] = quantity.MustParse(cpu)
		}
		if memory != "" {
			out[corev1.ResourceMemory] = quantity.MustParse(memory)
		}
		return out
	}
	before := snapshot{Resources: map[string]corev1.ResourceRequirements{"b": {Requests: list("1", "1Gi")}, "a": {Requests: list("500m", ""), Limits: list("", "1Gi")}}}
	after := snapshot{Resources: map[string]corev1.ResourceRequirements{"b": {Requests: list("1000m", "768Mi")}, "a": {Requests: list("400m", "256Mi")}}}
	var got []string
	for _, c := range fieldChanges(before, after) {
		got = append(got, c.Container+" "+c.Path[strings.LastIndex(c.Path, "resources.")+10:]+" "+c.Before+">"+c.After)
	}
	want := "a requests.cpu 500m>400m, a requests.memory >256Mi, a limits.memory 1Gi>, b requests.memory 1Gi>768Mi"
	if strings.Join(got, ", ") != want {
		t.Fatal(strings.Join(got, ", "))
	}
}

func TestApplyFailuresAreTypedSanitizedAndSayWhetherAnythingWasWritten(t *testing.T) {
	group := schema.GroupResource{Group: "apps", Resource: "deployments"}
	serverText := "server-side detail"
	for name, c := range map[string]struct {
		err           error
		code, outcome string
	}{
		"forbidden":      {apierrors.NewForbidden(group, "app", errors.New(serverText)), "forbidden", OutcomeNotApplied},
		"invalid":        {apierrors.NewBadRequest(serverText), "request", OutcomeNotApplied},
		"conflict":       {apierrors.NewConflict(group, "app", errors.New(serverText)), "conflict", OutcomeNotApplied},
		"rate limited":   {apierrors.NewTooManyRequests(serverText, 1), "rate_limited", OutcomeNotApplied},
		"server error":   {apierrors.NewInternalError(errors.New(serverText)), "server", OutcomeUnknown},
		"server timeout": {apierrors.NewTimeoutError(serverText, 1), "timeout", OutcomeUnknown},
		"connection":     {&net.OpError{Op: "read", Err: errors.New(serverText)}, "network", OutcomeUnknown},
		"deadline":       {context.DeadlineExceeded, "timeout", OutcomeUnknown},
		"cancelled":      {context.Canceled, "canceled", OutcomeUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			p, client, plan := recoveryFixture(t)
			client.PrependReactor("update", "deployments", func(action clienttesting.Action) (bool, runtime.Object, error) {
				if update := action.(clienttesting.UpdateActionImpl); len(update.GetUpdateOptions().DryRun) != 0 {
					return false, nil, nil
				}
				return true, nil, c.err
			})
			_, err := p.Execute(context.Background(), enveloped(plan))
			var failure *ActionError
			var typed *plugin.RuntimeError
			if !errors.As(err, &failure) || !errors.As(err, &typed) {
				t.Fatalf("untyped: %v", err)
			}
			if typed.Provider.Code != c.code || failure.Outcome != c.outcome || plugin.SafeFailureDetails(*typed.Provider).Code != c.code {
				t.Fatalf("%+v %+v", failure, typed.Provider)
			}
			if strings.Contains(err.Error(), serverText) {
				t.Fatal("server text leaked", err)
			}
		})
	}
}

// A write whose answer is lost is reconciled from the live object, and a retry
// writes nothing more.
func TestLostAcknowledgementIsReconciled(t *testing.T) {
	for _, applied := range []bool{false, true} {
		p, client, plan := recoveryFixture(t)
		lost := true
		client.PrependReactor("update", "deployments", func(action clienttesting.Action) (bool, runtime.Object, error) {
			update := action.(clienttesting.UpdateActionImpl)
			if len(update.GetUpdateOptions().DryRun) != 0 || !lost {
				return false, nil, nil
			}
			lost = false
			if applied {
				if err := client.Tracker().Update(appsv1.SchemeGroupVersion.WithResource("deployments"), update.GetObject(), "test", metav1.UpdateOptions{}); err != nil {
					return true, nil, err
				}
			}
			return true, nil, context.DeadlineExceeded
		})
		ctx := context.Background()
		var failure *ActionError
		if _, err := p.Execute(ctx, enveloped(plan)); !errors.As(err, &failure) || failure.Outcome != OutcomeUnknown {
			t.Fatal(err)
		}
		want, outcome := plugin.StateOriginal, outcomeApplied
		if applied {
			want, outcome = plugin.StateApplied, outcomeNoChange
		}
		if state, err := p.Inspect(ctx, plan); err != nil || state != want {
			t.Fatal(state, err)
		}
		result, err := p.Execute(ctx, enveloped(plan))
		if err != nil || result.Evidence["outcome"] != outcome {
			t.Fatalf("%+v %v", result, err)
		}
		if result.Evidence["uid"] != "immutable-uid" {
			t.Fatalf("%+v", result.Evidence)
		}
	}
}

func FuzzPlanPatchInput(f *testing.F) {
	f.Add(`{"resource":"memory","current_request":536870912,"proposed_request":402653184,"current_limit":1073741824,"proposed_limit":1073741824}`)
	f.Add(`{"resource":"cpu","current_request":-1,"proposed_request":9223372036854775807}`)
	f.Add(`{"container":"app","resource":"memory","proposed_request":1e999}`)
	f.Add(`[]`)
	f.Fuzz(func(t *testing.T, raw string) {
		var value any
		if json.Unmarshal([]byte(raw), &value) != nil {
			return
		}
		patch, err := patchDiffFromAny(value)
		if err != nil {
			return
		}
		plan := plugin.ActionPlan{Diff: map[string]any{"patch": patch}}
		// Without both snapshots nothing can be sealed, whatever the patch says.
		if _, err := changeDigest(plan); err == nil {
			t.Fatal("sealed a change with no captured state")
		}
	})
}
