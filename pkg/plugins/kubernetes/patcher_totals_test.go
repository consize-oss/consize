package kubernetes

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	k8sresource "k8s.io/apimachinery/pkg/api/resource"
)

func TestAggregatePatchMustStartFromLiveTotals(t *testing.T) {
	containers := func() []corev1.Container {
		return []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: k8sresource.MustParse("128Mi")}}}}
	}
	const live = 128 << 20
	if mutateResources(containers(), PatchDiff{Resource: "memory", CurrentReq: 1 << 40, ProposedReq: 1<<40 - 100<<20}) {
		t.Fatal("inflated current request was applied to the live value")
	}
	if !mutateResources(containers(), PatchDiff{Resource: "memory", CurrentReq: live, ProposedReq: live - 1<<20}) {
		t.Fatal("matching totals rejected")
	}
}

func TestWorkloadCutNeverExceedsTheProportionForOneContainer(t *testing.T) {
	var containers []corev1.Container
	before := []int64{333, 333, 333, 3}
	for i, millis := range before {
		containers = append(containers, corev1.Container{Name: string(rune('a' + i)), Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: *k8sresource.NewMilliQuantity(millis, k8sresource.DecimalSI)}}})
	}
	if !mutateResources(containers, PatchDiff{Resource: "cpu", CurrentReq: 1002, ProposedReq: 752}) {
		t.Fatal("patch rejected")
	}
	var total int64
	for i, c := range containers {
		after := c.Resources.Requests.Cpu().MilliValue()
		total += after
		if (before[i]-after)*1002 > 250*before[i] {
			t.Errorf("container %d cut from %d to %d", i, before[i], after)
		}
	}
	if total < 752 || total >= 752+int64(len(before)) {
		t.Errorf("total %d", total)
	}
}
