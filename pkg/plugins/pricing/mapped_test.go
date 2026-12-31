package pricing_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/plugins/kubernetes"
	"github.com/consize-oss/consize/pkg/plugins/pricing"
	"github.com/consize-oss/consize/pkg/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	quantity "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// mapped builds the resource with the real mapper so the rate card is tested
// against the units and keys discovery actually stores.
func mapped(t *testing.T, replicas int32, containers ...corev1.Container) resource.Resource {
	t.Helper()
	res, err := kubernetes.MapDeployment(appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "shop", UID: "uid-1"},
		Spec:       appsv1.DeploymentSpec{Replicas: &replicas, Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: containers}}},
	}, kubernetes.MappingConfig{ClusterID: "test", Location: "local"}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	res.ID = "resource"
	return res
}

func container(name, cpu, memory string) corev1.Container {
	requests := corev1.ResourceList{}
	if cpu != "" {
		requests[corev1.ResourceCPU] = quantity.MustParse(cpu)
	}
	if memory != "" {
		requests[corev1.ResourceMemory] = quantity.MustParse(memory)
	}
	return corev1.Container{Name: name, Resources: corev1.ResourceRequirements{Requests: requests}}
}

func rateCard(t *testing.T, cpu, memory float64) *pricing.Plugin {
	t.Helper()
	p, err := pricing.New(pricing.Config{Currency: "USD", Source: "test", CPUCoreMonthly: cpu, MemoryGiBMonthly: memory})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEstimatePricesMillicoreProposals(t *testing.T) {
	res := mapped(t, 1, container("app", "1", "1Gi"))
	got, err := rateCard(t, 40, 10).Estimate(context.Background(), res, map[string]any{"resource": "cpu", "container": "app", "request": int64(750)})
	if err != nil {
		t.Fatal(err)
	}
	if got.CurrentMonthly != 40 || got.ProposedMonthly != 30 || got.SavingsMonthly != 10 {
		t.Fatalf("a quarter of one core at 40/core must save 10: %+v", got)
	}
}

func TestEstimatePricesTheTargetContainerAcrossReplicas(t *testing.T) {
	res := mapped(t, 4, container("app", "1", "1Gi"), container("sidecar", "1", "3Gi"))
	got, err := rateCard(t, 0, 10).Estimate(context.Background(), res, map[string]any{"resource": "memory", "container": "app", "request": int64(512 << 20)})
	if err != nil {
		t.Fatal(err)
	}
	// Half a GiB on each of four replicas. The sidecar is not being changed.
	if got.CurrentMonthly != 40 || got.ProposedMonthly != 20 || got.SavingsMonthly != 20 {
		t.Fatalf("unexpected estimate: %+v", got)
	}
}

func TestEstimateRefusesToInventAPrice(t *testing.T) {
	res := mapped(t, 1, container("app", "1", "1Gi"), container("sidecar", "1", "1Gi"))
	for name, tc := range map[string]struct {
		plugin   *pricing.Plugin
		proposed map[string]any
	}{
		"no rate for the kind": {rateCard(t, 0, 10), map[string]any{"resource": "cpu", "container": "app", "request": int64(750)}},
		"unknown container":    {rateCard(t, 40, 10), map[string]any{"resource": "cpu", "container": "gone", "request": int64(750)}},
		"ambiguous container":  {rateCard(t, 40, 10), map[string]any{"resource": "cpu", "request": int64(750)}},
		"unknown resource":     {rateCard(t, 40, 10), map[string]any{"resource": "disk", "request": int64(1)}},
		"missing request":      {rateCard(t, 40, 10), map[string]any{"resource": "cpu", "container": "app"}},
		"negative request":     {rateCard(t, 40, 10), map[string]any{"resource": "cpu", "container": "app", "request": int64(-1)}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := tc.plugin.Estimate(context.Background(), res, tc.proposed)
			if !errors.Is(err, plugin.ErrEstimateUnavailable) {
				t.Fatalf("want unavailable, got %+v, %v", got, err)
			}
		})
	}
}
