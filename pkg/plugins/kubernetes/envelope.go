package kubernetes

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
	corev1 "k8s.io/api/core/v1"
)

// changeDigestKey holds the seal over what a plan would change.
const changeDigestKey = "change_digest"

// ErrUnauthorizedPlan reports a plan this plugin will not apply.
var ErrUnauthorizedPlan = errors.New("plan is not authorized for execution")

// unauthorized is ErrUnauthorizedPlan carried as a preflight block, the form
// that survives the runtime's error sanitizing and makes the worker cancel the
// job instead of retrying a plan that can never be applied. The reason code
// says why.
func unauthorized(code, reason string) error {
	return fmt.Errorf("%w: %w", ErrUnauthorizedPlan, &plugin.PreflightError{Checks: []plugin.PreflightCheck{{ID: "execution_authorization", Status: plugin.CheckBlocked, ReasonCode: code, Message: reason}}})
}

// changeDigest seals the fields that decide what is written and where. It
// detects a plan altered or corrupted after planning; it is not a signature, so
// it does not replace the core's stored plan digest.
func changeDigest(plan plugin.ActionPlan) (string, error) {
	ns, _ := plan.Diff["namespace"].(string)
	name, _ := plan.Diff["name"].(string)
	// Decoding first makes the digest independent of how the plan was carried.
	// The parameter parser is not used: it ignores the captured version and UID.
	var patch PatchDiff
	data, err := json.Marshal(plan.Diff["patch"])
	if err == nil {
		err = json.Unmarshal(data, &patch)
	}
	if err != nil {
		return "", err
	}
	original, err := decodeSnapshot(plan.Diff["original"])
	if err != nil {
		return "", err
	}
	target, err := decodeSnapshot(plan.Diff["target"])
	if err != nil {
		return "", err
	}
	data, err = json.Marshal([]any{"v1", plan.ResourceID, plan.ActionType, ns, name, patch, original, target})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// verifySeal checks the plan still describes the sealed change.
func verifySeal(plan plugin.ActionPlan) error {
	sealed, _ := plan.Diff[changeDigestKey].(string)
	current, err := changeDigest(plan)
	if err != nil || sealed == "" || sealed != current {
		return unauthorized("plan_altered", "the change does not match its plan digest; generate a new plan")
	}
	return nil
}

// authorize checks everything Execute needs before it may write.
func (p *Plugin) authorize(plan plugin.ActionPlan, now time.Time) error {
	envelope := plan.Execution
	switch {
	case envelope == nil || envelope.DispatchID == "" || envelope.PlanDigest == "":
		return unauthorized("envelope_missing", "an execution envelope from the worker is required")
	case !now.Before(envelope.LeaseUntil):
		return unauthorized("envelope_expired", "the execution envelope has expired")
	case plan.ActionType != actionPatchResources:
		return unauthorized("unsupported_action", "unsupported action type")
	case plan.ResourceID == "":
		return unauthorized("resource_missing", "resource identity is missing")
	case plan.PluginVersion != "" && plan.PluginVersion != p.Manifest().Version:
		return unauthorized("plugin_version_mismatch", "the plan was made by a different plugin version")
	}
	return verifySeal(plan)
}

// FieldChange is one value a plan writes.
type FieldChange struct {
	Container string `json:"container"`
	// Path is the field inside the Deployment.
	Path     string `json:"path"`
	Resource string `json:"resource"`
	Before   string `json:"before"`
	After    string `json:"after"`
}

// fieldChanges lists every request and limit that differs, in container order,
// with quantities as Kubernetes writes them.
func fieldChanges(original, target snapshot) []FieldChange {
	names := make([]string, 0, len(original.Resources))
	for name := range original.Resources {
		names = append(names, name)
	}
	slices.Sort(names)
	out := []FieldChange{}
	for _, name := range names {
		before, after := original.Resources[name], target.Resources[name]
		for _, list := range []struct {
			field    string
			old, new corev1.ResourceList
		}{{"requests", before.Requests, after.Requests}, {"limits", before.Limits, after.Limits}} {
			keys := map[corev1.ResourceName]bool{}
			for key := range list.old {
				keys[key] = true
			}
			for key := range list.new {
				keys[key] = true
			}
			ordered := make([]corev1.ResourceName, 0, len(keys))
			for key := range keys {
				ordered = append(ordered, key)
			}
			slices.Sort(ordered)
			for _, key := range ordered {
				old, had := list.old[key]
				next, has := list.new[key]
				if had == has && old.Cmp(next) == 0 {
					continue
				}
				change := FieldChange{Container: name, Path: fmt.Sprintf("spec.template.spec.containers[name=%s].resources.%s.%s", name, list.field, key), Resource: string(key)}
				if had {
					change.Before = old.String()
				}
				if has {
					change.After = next.String()
				}
				out = append(out, change)
			}
		}
	}
	return out
}
