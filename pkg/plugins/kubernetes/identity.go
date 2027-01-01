package kubernetes

import (
	"errors"

	"github.com/consize-oss/consize/pkg/plugin"
	"k8s.io/client-go/tools/clientcmd"
)

// Identities names the credentials a connection uses. Names are kubeconfig
// context names; no credential is ever held here.
type Identities struct {
	Read  string `json:"read"`
	Write string `json:"write,omitempty"`
	// Discovery is set when discovery_auth gives scans their own identity.
	Discovery string `json:"discovery,omitempty"`
	// SharedAction marks a connection configured with discovery_auth but no
	// write_auth: its action identity also serves preflight and verification.
	SharedAction bool `json:"shared_action,omitempty"`
}

const readOnlyReason = "read_only_connection"

func readOnlyCheck(id string) plugin.PreflightCheck {
	check := blocked(id, readOnlyReason, "This connection is read-only: no write identity is configured", "Set kubernetes.write_auth to an identity limited to the namespaces Consize may change")
	return check
}

// identityName is the context a client was built from. An unreadable name is
// reported as such rather than guessed.
func identityName(kubeconfig, contextName string) string {
	switch {
	case kubeconfig == "":
		return "in-cluster"
	case contextName != "":
		return contextName
	}
	if loaded, err := clientcmd.LoadFromFile(kubeconfig); err == nil && loaded.CurrentContext != "" {
		return loaded.CurrentContext
	}
	return "unnamed"
}

func (p *Plugin) requireWriteIdentity() error {
	if k, ok := p.patcher.(*K8sPatcher); ok && k.writer == nil {
		return plugin.RequirePreflight([]plugin.PreflightCheck{readOnlyCheck(checkPermissions)})
	}
	return nil
}

// denied records which identity the API server refused.
func (k *K8sPatcher) denied(identity string, err error) error {
	var failure *ActionError
	if errors.As(err, &failure) && failure.Failure.Provider != nil && plugin.ProviderDenied(failure.Failure) {
		failure.Failure.Provider.Identity = identity
	}
	return err
}
