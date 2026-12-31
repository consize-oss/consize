package marketplace

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Revocation is a publisher's statement, inside a signed catalog, that one
// released binary must no longer be used.
type Revocation struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
	Reason string `json:"reason"`
	// BlockAll also stops inspection and rollback, for a release that must not
	// run at all.
	BlockAll bool `json:"block_all,omitempty"`
}

// ErrRevoked is returned for a release its publisher has revoked.
var ErrRevoked = errors.New("plugin release is revoked")

func validRevocation(r Revocation) bool {
	digest, err := hex.DecodeString(r.SHA256)
	return identifier.MatchString(r.ID) && err == nil && len(digest) == 32 && r.Reason != "" && len(r.Reason) <= 500
}

func revokedPath(root, id string) string { return filepath.Join(root, id+".revoked.json") }

// revocations returns the recorded revocations of a plugin by digest. An
// unreadable record blocks, since it may name the release being run.
func revocations(root, id string) (map[string]Revocation, error) {
	out := map[string]Revocation{}
	b, err := os.ReadFile(revokedPath(root, id))
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if len(b) > 1<<20 || json.Unmarshal(b, &out) != nil {
		return nil, errors.New("plugin revocation record is invalid")
	}
	return out, nil
}

func revocationError(r Revocation) error { return fmt.Errorf("%w: %s", ErrRevoked, r.Reason) }

// ApplyRevocations records what a verified catalog revokes for one plugin. The
// caller must have verified the catalog with that plugin's publisher key.
// Records are only added or tightened, so an older catalog cannot undo them.
func ApplyRevocations(root, id string, c Catalog) (int, error) {
	if !identifier.MatchString(id) {
		return 0, errors.New("invalid plugin ID")
	}
	root, err := resolveRoot(root)
	if err != nil {
		return 0, err
	}
	unlock, err := lockState(root)
	if err != nil {
		return 0, err
	}
	defer unlock()
	recorded, err := revocations(root, id)
	if err != nil {
		return 0, err
	}
	var added []Revocation
	for _, r := range c.Revoked {
		old, ok := recorded[r.SHA256]
		if r.ID != id || (ok && (old.BlockAll || !r.BlockAll)) {
			continue
		}
		recorded[r.SHA256] = r
		added = append(added, r)
	}
	if len(added) == 0 {
		return 0, nil
	}
	b, err := json.Marshal(recorded)
	if err != nil {
		return 0, err
	}
	if err = writeFile(root, revokedPath(root, id), b); err != nil {
		return 0, err
	}
	for _, r := range added {
		if err = record(root, Operation{Action: "revoke", ID: id, SHA256: r.SHA256, Outcome: OutcomeSucceeded, Detail: r.Reason}); err != nil {
			return len(added), err
		}
	}
	return len(added), nil
}
