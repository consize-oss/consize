package marketplace

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
)

// updateCheck is the result of the operator's last catalog check. The runtime
// reports it; it never contacts a catalog itself.
type updateCheck struct {
	CheckedAt time.Time `json:"checked_at"`
	Versions  []string  `json:"versions"`
}

func updateCheckPath(root, id string) string { return filepath.Join(root, id+".updates.json") }

// SaveUpdateCheck records which updates could be installed.
func SaveUpdateCheck(root, id string, updates []Update) error {
	if !identifier.MatchString(id) {
		return errors.New("invalid plugin ID")
	}
	root, err := resolveRoot(root)
	if err != nil {
		return err
	}
	check := updateCheck{CheckedAt: time.Now().UTC(), Versions: []string{}}
	for _, u := range updates {
		if u.Unavailable == "" {
			check.Versions = append(check.Versions, u.Version)
		}
	}
	b, err := json.Marshal(check)
	if err != nil {
		return err
	}
	return writeFile(root, updateCheckPath(root, id), b)
}

// Distribution reports the trust and lifecycle state without running the plugin.
func (p *remote) Distribution() plugin.Distribution {
	d := plugin.Distribution{State: "enabled", RunningVersion: p.manifest.Version, ArtifactDigest: "sha256:" + p.digest, SignerDigest: Fingerprint(p.key), Permissions: grantOf(p.manifest, Fingerprint(p.key)).Entries}
	r, _, err := Installed(p.directory, p.key)
	if errors.Is(err, os.ErrNotExist) {
		r, _, err = Installed(retiredPath(p.directory), p.key)
	}
	if err == nil {
		d.Source = redact(r.URL)
	}
	switch blocked := p.NewChangesBlocked(); {
	case errors.Is(blocked, ErrDisabled):
		d.State, d.Reason = "disabled", blocked.Error()
	case errors.Is(blocked, ErrRevoked):
		d.State, d.Reason = "revoked", blocked.Error()
	case blocked != nil:
		d.State, d.Reason = "verification_failed", "plugin state could not be read"
	case err != nil:
		d.State, d.Reason = "verification_failed", "installed release no longer verifies"
	}
	d.RollbackBlocked = p.AllCallsBlocked() != nil
	if s, stateErr := p.state(); stateErr == nil {
		if s.Active != nil {
			d.ActiveVersion = s.Active.Version
		}
		if s.Previous != nil {
			d.PreviousVersion = s.Previous.Version
		}
	}
	var check updateCheck
	if b, readErr := os.ReadFile(updateCheckPath(p.root, p.manifest.ID)); readErr == nil && len(b) <= 1<<20 && json.Unmarshal(b, &check) == nil {
		d.UpdatesChecked = &check.CheckedAt
		for _, v := range check.Versions {
			if order, ok := compareVersions(v, p.manifest.Version); ok && order > 0 {
				d.Updates = append(d.Updates, v)
			}
		}
	}
	return d
}
