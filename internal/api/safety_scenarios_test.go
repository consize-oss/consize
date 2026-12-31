package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/preflight"
	"github.com/consize-oss/consize/pkg/plugin"
	authorizationv1 "k8s.io/api/authorization/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	quantity "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func usePolicy(t *testing.T, s *Server, rule string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, []byte(`{"schema_version":1,"policies":[`+rule+`]}`), 0600); err != nil {
		t.Fatal(err)
	}
	engine, err := policy.Open(context.Background(), path, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.policies = engine
}

func blockedBy(t *testing.T, operation preflight.Operation, id string) {
	t.Helper()
	if operation.Report == nil || operation.Report.Status != preflight.StatusBlocked {
		t.Fatalf("not blocked: %+v", operation)
	}
	if !slices.ContainsFunc(operation.Report.Checks, func(c plugin.PreflightCheck) bool { return c.ID == id && c.Blocks() }) {
		t.Fatalf("%s did not block: %+v", id, operation.Report.Checks)
	}
}

// These are the ticket's validation scenarios, run through the HTTP API against
// a fake cluster.
func TestSafetyScenarios(t *testing.T) {
	t.Run("conservative production review", func(t *testing.T) {
		s, st, _ := apiFixture(t)
		res, err := st.GetResource(context.Background(), "test")
		if err != nil {
			t.Fatal(err)
		}
		res.Environment, res.Criticality = "production", "high"
		if _, err := st.UpsertResource(context.Background(), res); err != nil {
			t.Fatal(err)
		}
		if got := safetyMode(t, s, "approved"); got.Policy.State != PolicyReviewRequired {
			t.Fatalf("%+v", got.Policy)
		}
	})
	for name, rule := range map[string]string{
		"deny":     `{"id":"d","version":"1.0.0","enabled":true,"effect":"deny"}`,
		"max step": `{"id":"step","version":"1.0.0","enabled":true,"effect":"constrain","constraints":{"max_reduction_ratio":0.1}}`,
	} {
		t.Run(name, func(t *testing.T) {
			s, _, _ := apiFixture(t)
			usePolicy(t, s, rule)
			got := safetyMode(t, s, "approved")
			if got.Available || got.Policy.State != PolicyDenied || !slices.Contains(got.ReasonCodes, "policy_denied") {
				t.Fatalf("%+v", got)
			}
			conflict := decode[Conflict](t, serve(t, s, "POST", "/api/recommendations/1/preflight", `{"mode":"approved"}`), 409)
			if conflict.Code != "policy_denied" || conflict.Decision == nil || len(conflict.Decision.Reasons) == 0 {
				t.Fatalf("%+v", conflict)
			}
		})
	}
	t.Run("stale recommendation", func(t *testing.T) {
		s, _, client := apiFixture(t)
		dep, err := client.AppsV1().Deployments("test").Get(context.Background(), "app", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		// The cluster moved on after the recommendation was made.
		dep.Spec.Template.Spec.Containers[0].Resources.Requests[corev1.ResourceMemory] = quantity.MustParse("640Mi")
		if _, err := client.AppsV1().Deployments("test").Update(context.Background(), dep, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		if got := startPreflight(t, s, "approved"); got.Status != preflight.OperationFailed || got.ReasonCode != "plan_rejected" || got.Report != nil {
			t.Fatalf("%+v", got)
		}
		if got := safetyMode(t, s, "approved").Preflight.State; got != PreflightFailed {
			t.Fatal(got)
		}
	})
	t.Run("autoscaler conflict", func(t *testing.T) {
		s, _, client := apiFixture(t)
		utilization := int32(70)
		hpa := &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "test"}, Spec: autoscalingv2.HorizontalPodAutoscalerSpec{ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "app"}, MaxReplicas: 3, Metrics: []autoscalingv2.MetricSpec{{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{Name: corev1.ResourceMemory, Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: &utilization}}}}}}
		if _, err := client.AutoscalingV2().HorizontalPodAutoscalers("test").Create(context.Background(), hpa, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		blockedBy(t, startPreflight(t, s, "approved"), "hpa")
	})
	t.Run("permission refused", func(t *testing.T) {
		s, _, client := apiFixture(t)
		denyAccess(client)
		blockedBy(t, startPreflight(t, s, "approved"), "permissions")
	})
	t.Run("dry run rejected", func(t *testing.T) {
		s, _, client := apiFixture(t)
		client.PrependReactor("update", "deployments", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, "app", errors.New("refused by admission"))
		})
		blockedBy(t, startPreflight(t, s, "approved"), "server_dry_run")
	})
	t.Run("expiry", func(t *testing.T) {
		s, st, _ := apiFixture(t)
		s.preflights = preflight.NewManager(st, time.Nanosecond)
		startPreflight(t, s, "approved")
		if got := safetyMode(t, s, "approved").Preflight.State; got != PreflightExpired {
			t.Fatal(got)
		}
	})
}

func denyAccess(client *fake.Clientset) {
	client.PrependReactor("create", "selfsubjectaccessreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		review := action.(clienttesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview).DeepCopy()
		review.Status.Allowed = false
		return true, review, nil
	})
}
