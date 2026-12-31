package marketplace

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/consize-oss/consize/pkg/plugin"
)

// Grant is what an operator approves when a release is activated: who signed it
// and what it declares it may do. Declarations are reviewed, not sandboxed.
type Grant struct {
	Signer  string   `json:"signer_sha256"`
	Entries []string `json:"entries"`
}

func grantOf(m plugin.Manifest, signer string) Grant {
	seen := map[string]bool{}
	add := func(kind string, values ...string) {
		for _, v := range values {
			seen[kind+":"+v] = true
		}
	}
	add("capability", m.Capabilities...)
	add("resource", m.SupportedResourceTypes...)
	add("action", m.SupportedActionTypes...)
	if m.CanMutateInfrastructure {
		add("mutates", "infrastructure")
	}
	if m.Runtime != nil && m.Runtime.Permissions != nil {
		p := m.Runtime.Permissions
		add("network", p.Network...)
		add("filesystem", p.Filesystem...)
		add("credential", p.Credentials...)
		add("operation", p.Operations...)
	}
	g := Grant{Signer: signer, Entries: []string{}}
	for entry := range seen {
		g.Entries = append(g.Entries, entry)
	}
	sort.Strings(g.Entries)
	return g
}

// Digest names exactly this grant, so an approval cannot carry to another one.
func (g Grant) Digest() string {
	b, _ := json.Marshal(g)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func difference(a, b []string) []string {
	in := map[string]bool{}
	for _, v := range b {
		in[v] = true
	}
	out := []string{}
	for _, v := range a {
		if !in[v] {
			out = append(out, v)
		}
	}
	return out
}

// ApprovalError asks the operator to review a grant before the release runs.
type ApprovalError struct {
	Grant         Grant
	Added         []string
	Removed       []string
	SignerChanged bool
}

func (e *ApprovalError) Error() string {
	signer := ""
	if e.SignerChanged {
		signer = "\n  publisher key changed"
	}
	return fmt.Sprintf("review required before activation:%s\n  signer: %s\n  added: %s\n  removed: %s\nto approve, repeat with --approve %s", signer, e.Grant.Signer, strings.Join(e.Added, ", "), strings.Join(e.Removed, ", "), e.Grant.Digest())
}

// review passes when the grant matches what is already active or was approved.
func review(active *VersionRecord, next Grant, approved string) error {
	var current Grant
	if active != nil && active.Grant != nil {
		current = *active.Grant
		if current.Digest() == next.Digest() {
			return nil
		}
	}
	if approved == next.Digest() {
		return nil
	}
	return &ApprovalError{Grant: next, Added: difference(next.Entries, current.Entries), Removed: difference(current.Entries, next.Entries), SignerChanged: current.Signer != "" && current.Signer != next.Signer}
}

// Update describes a release an operator could move to. Nothing is applied.
type Update struct {
	Version       string   `json:"version"`
	Notes         string   `json:"notes,omitempty"`
	Unavailable   string   `json:"unavailable,omitempty"`
	Added         []string `json:"added_permissions"`
	Removed       []string `json:"removed_permissions"`
	SignerChanged bool     `json:"signer_changed"`
}

// Updates lists catalog releases newer than the active version for this
// platform. signer is the fingerprint of the key that verified the catalog.
func Updates(c Catalog, signer, root, id, osName, arch string) ([]Update, error) {
	state, err := ReadState(root, id)
	if err != nil {
		return nil, err
	}
	if state.Active == nil {
		return nil, ErrNoState
	}
	revoked, err := revocations(root, id)
	if err != nil {
		return nil, err
	}
	out := []Update{}
	for _, r := range c.Releases {
		order, comparable := compareVersions(r.Manifest.Version, state.Active.Version)
		if r.Manifest.ID != id || r.OS != osName || r.Arch != arch || !comparable || order <= 0 {
			continue
		}
		next := grantOf(r.Manifest, signer)
		var current Grant
		if state.Active.Grant != nil {
			current = *state.Active.Grant
		}
		u := Update{Version: r.Manifest.Version, Notes: r.Notes, Added: difference(next.Entries, current.Entries), Removed: difference(current.Entries, next.Entries), SignerChanged: signer != state.Active.Signer}
		if err := compatible(r.Manifest); err != nil {
			u.Unavailable = err.Error()
		}
		if v, ok := revoked[r.SHA256]; ok {
			u.Unavailable = revocationError(v).Error()
		}
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { order, _ := compareVersions(out[i].Version, out[j].Version); return order < 0 })
	return out, nil
}
