package plugin

import "time"

// Distribution is where an installed package came from and whether it may run.
type Distribution struct {
	// State is enabled, disabled, revoked or verification_failed.
	State          string `json:"state"`
	Reason         string `json:"reason,omitempty"`
	RunningVersion string `json:"running_version"`
	ArtifactDigest string `json:"artifact_digest"`
	SignerDigest   string `json:"signer_sha256"`
	Source         string `json:"source_url"`
	// RollbackBlocked means even inspection and rollback are stopped.
	RollbackBlocked bool `json:"all_calls_blocked,omitempty"`
	// ActiveVersion differs from RunningVersion until the process restarts.
	ActiveVersion   string     `json:"active_version,omitempty"`
	PreviousVersion string     `json:"previous_version,omitempty"`
	Permissions     []string   `json:"permissions"`
	Updates         []string   `json:"available_updates,omitempty"`
	UpdatesChecked  *time.Time `json:"updates_checked_at,omitempty"`
}

type distributed interface{ Distribution() Distribution }

// Distribution returns nil for a plugin that was not installed from a package.
func (m *Manager) Distribution(id string) *Distribution {
	if e := m.entry(id); e != nil {
		if d, ok := e.raw.(distributed); ok {
			info := d.Distribution()
			return &info
		}
	}
	return nil
}
