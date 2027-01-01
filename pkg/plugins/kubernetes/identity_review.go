package kubernetes

import (
	"context"
	"fmt"
	"slices"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// maxReviewedNamespaces bounds the reviews one health check makes.
const maxReviewedNamespaces = 10

// identityWarnings asks the API server what each identity may do and reports
// grants wider than its role needs. A review the server cannot answer is
// reported rather than treated as safe.
func (k *K8sPatcher) identityWarnings(ctx context.Context, namespaces []string) []string {
	// Cluster-wide grants are part of every namespace's rules, so an
	// unscoped connection is reviewed in one.
	if len(namespaces) == 0 {
		namespaces = []string{"default"}
	}
	if len(namespaces) > maxReviewedNamespaces {
		namespaces = namespaces[:maxReviewedNamespaces]
	}
	warnings := []string{}
	add := func(warning string) {
		if !slices.Contains(warnings, warning) {
			warnings = append(warnings, warning)
		}
	}
	review := func(client kubernetes.Interface, role, identity string, mayWrite bool) {
		for _, ns := range namespaces {
			result, err := client.AuthorizationV1().SelfSubjectRulesReviews().Create(ctx, &authorizationv1.SelfSubjectRulesReview{Spec: authorizationv1.SelfSubjectRulesReviewSpec{Namespace: ns}}, metav1.CreateOptions{})
			if err != nil || result.Status.Incomplete {
				add(fmt.Sprintf("the permissions of %s identity %q could not be fully reviewed", role, identity))
			}
			if err != nil {
				return
			}
			for _, rule := range result.Status.ResourceRules {
				if !mayWrite && grants(rule, "apps", "deployments", "create", "update", "patch", "delete") {
					add(fmt.Sprintf("read identity %q can change Deployments", identity))
				}
				if grants(rule, "", "secrets", "get", "list", "watch") {
					add(fmt.Sprintf("%s identity %q can read Secrets", role, identity))
				}
				for _, object := range []string{"roles", "rolebindings", "clusterroles", "clusterrolebindings"} {
					if grants(rule, "rbac.authorization.k8s.io", object, "create", "update", "patch", "delete", "bind", "escalate") {
						add(fmt.Sprintf("%s identity %q can change RBAC", role, identity))
					}
				}
			}
		}
	}
	switch {
	case k.identities.SharedAction:
		add(fmt.Sprintf("identity %q also serves preflight and verification; set write_auth to separate them", k.identities.Write))
		review(k.client, "write", k.identities.Write, true)
	default:
		review(k.client, "read", k.identities.Read, false)
		if k.writer != nil {
			review(k.writer, "write", k.identities.Write, true)
		}
	}
	return warnings
}

// grants reports whether a rule allows any of the verbs on the resource.
func grants(rule authorizationv1.ResourceRule, group, resource string, verbs ...string) bool {
	covers := func(values []string, want string) bool {
		return slices.Contains(values, "*") || slices.Contains(values, want)
	}
	return covers(rule.APIGroups, group) && covers(rule.Resources, resource) &&
		slices.ContainsFunc(verbs, func(verb string) bool { return covers(rule.Verbs, verb) })
}
