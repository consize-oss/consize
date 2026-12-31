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
