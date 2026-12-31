// Package kubetest makes client-go's fake clientset behave like an API server
// where Kubernetes preflight depends on it.
package kubetest

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

// Prepare gives the fake two behaviours it lacks: permission reviews are
// allowed, and dry-run updates are not stored (the fake stores them). Each
// named Deployment also gets a selector and one healthy running pod. Call it
// before planning, because the selector is part of the captured spec.
func Prepare(client *fake.Clientset, deployments ...*appsv1.Deployment) error {
	client.PrependReactor("create", "selfsubjectaccessreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		review := action.(clienttesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview).DeepCopy()
		review.Status.Allowed = true
		return true, review, nil
	})
	client.PrependReactor("update", "deployments", func(action clienttesting.Action) (bool, runtime.Object, error) {
		update, ok := action.(clienttesting.UpdateActionImpl)
		if !ok || len(update.GetUpdateOptions().DryRun) == 0 {
			return false, nil, nil
		}
		return true, update.GetObject().DeepCopyObject(), nil
	})
	ctx := context.Background()
	controller := true
	for _, dep := range deployments {
		current, err := client.AppsV1().Deployments(dep.Namespace).Get(ctx, dep.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		labels := map[string]string{"app": dep.Name}
		current.Spec.Selector = &metav1.LabelSelector{MatchLabels: labels}
		current.Spec.Template.Labels = labels
		if _, err := client.AppsV1().Deployments(dep.Namespace).Update(ctx, current, metav1.UpdateOptions{}); err != nil {
			return err
		}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-0", dep.Name), Namespace: dep.Namespace, Labels: map[string]string{"app": dep.Name, appsv1.DefaultDeploymentUniqueLabelKey: "abc123"}, OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: dep.Name + "-abc123", UID: "replicaset-uid", Controller: &controller}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
		if _, err := client.CoreV1().Pods(dep.Namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
			return err
		}
	}
	client.ClearActions()
	return nil
}

// Stored reports whether an action would change the cluster: any write to a
// resource other than a dry run or a permission review.
func Stored(action clienttesting.Action) bool {
	if action.GetResource().Resource == "selfsubjectaccessreviews" {
		return false
	}
	switch action.GetVerb() {
	case "update":
		update, ok := action.(clienttesting.UpdateActionImpl)
		return !ok || len(update.GetUpdateOptions().DryRun) == 0
	case "create", "patch", "delete", "delete-collection":
		return true
	}
	return false
}
