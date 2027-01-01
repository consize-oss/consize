package kubernetes

import (
	"context"
	"errors"
	"testing"

	"github.com/consize-oss/consize/pkg/plugin/contracttest"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clienttesting "k8s.io/client-go/testing"
)

func TestKubernetesFollowsProviderIdentityRules(t *testing.T) {
	contracttest.CheckProviderIdentities(t, func(writable, denyWrites bool) (contracttest.IdentityConnection, error) {
		// The plan is prepared while the connection is still whole, then the
		// identities are split onto two recording clients over the same object.
		p, reader, plan := recoveryFixture(t)
		_, writer, _ := recoveryFixture(t)
		k := p.patcher.(*K8sPatcher)
		k.writer, k.identities = nil, Identities{Read: "reader"}
		if writable {
			k.writer, k.identities.Write = writer, "writer"
		}
		if denyWrites {
			writer.PrependReactor("update", "deployments", func(action clienttesting.Action) (bool, runtime.Object, error) {
				if len(action.(clienttesting.UpdateActionImpl).UpdateOptions.DryRun) > 0 {
					return false, nil, nil
				}
				return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, "app", errors.New("fixture"))
			})
		}
		reader.ClearActions()
		writer.ClearActions()
		calls := func() []contracttest.ProviderCall {
			out := []contracttest.ProviderCall{}
			add := func(identity string, actions []clienttesting.Action) {
				for _, action := range actions {
					// Dry runs and permission reviews store nothing, so only
					// a real update counts as the dispatched write.
					update, isUpdate := action.(clienttesting.UpdateActionImpl)
					read := action.GetVerb() == "get" || action.GetVerb() == "list" || action.GetVerb() == "watch"
					if identity == contracttest.WriteIdentity && !read && (!isUpdate || len(update.UpdateOptions.DryRun) > 0) {
						continue
					}
					if identity == contracttest.ReadIdentity && action.GetResource().Resource == "selfsubjectaccessreviews" {
						out = append(out, contracttest.ProviderCall{Identity: identity, Write: true})
						continue
					}
					out = append(out, contracttest.ProviderCall{Identity: identity, Write: !read})
				}
			}
			add(contracttest.ReadIdentity, reader.Actions())
			add(contracttest.WriteIdentity, writer.Actions())
			return out
		}
		return contracttest.IdentityConnection{
			Read: func(ctx context.Context) error {
				if _, err := p.Inspect(ctx, plan); err != nil {
					return err
				}
				return p.Ready(ctx, plan)
			},
			Dispatch: func(ctx context.Context) error {
				_, err := p.Execute(ctx, enveloped(plan))
				return err
			},
			Calls: calls,
		}, nil
	})
}
