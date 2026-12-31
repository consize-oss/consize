package plugin

import (
	"context"
	"errors"
	"strings"
)

// ErrReleaseUnavailable means an earlier release cannot be recovered by trying
// again: its files are gone, or they are not the captured release.
var ErrReleaseUnavailable = errors.New("captured plugin release is unavailable")

// ChangeGate is implemented by plugins an operator can disable.
type ChangeGate interface {
	NewChangesBlocked() error
	AllCallsBlocked() error
}

// ReleaseRetainer is implemented by plugins that keep earlier releases available
// to inspect and roll back the changes they made.
type ReleaseRetainer interface {
	Retained(version, digest string) (ActionPlugin, error)
}

func (m *Manager) entry(id string) *runtimeEntry {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.instances[id]
}

// NewChangesBlocked reports why the plugin may not start new work.
func (m *Manager) NewChangesBlocked(id string) error {
	if e := m.entry(id); e != nil {
		if gate, ok := e.raw.(ChangeGate); ok {
			return gate.NewChangesBlocked()
		}
	}
	return nil
}

// AllCallsBlocked reports why the plugin may not be invoked at all.
func (m *Manager) AllCallsBlocked(id string) error {
	if e := m.entry(id); e != nil {
		if gate, ok := e.raw.(ChangeGate); ok {
			return gate.AllCallsBlocked()
		}
	}
	return nil
}

// ActionRelease returns the release captured by a plan. It falls back to the
// configured release, which the caller must still match against the plan.
func (m *Manager) ActionRelease(id, resourceType, actionType, version, digest string) (ActionPlugin, error) {
	current, err := m.ActionPlugin(id, resourceType, actionType)
	if err != nil || digest == "" {
		return current, err
	}
	artifact, ok := current.(ArtifactIdentity)
	if ok && artifact.ArtifactDigest() == digest && current.Manifest().Version == version {
		return current, nil
	}
	e := m.entry(id)
	if e == nil {
		return current, nil
	}
	retainer, ok := e.raw.(ReleaseRetainer)
	if !ok {
		return current, nil
	}
	old, err := retainer.Retained(version, strings.TrimPrefix(digest, "sha256:"))
	// The configured release then fails the caller's match, which says what to restore.
	if errors.Is(err, ErrReleaseUnavailable) {
		return current, nil
	}
	if err != nil {
		return nil, err
	}
	// No journal: a retained release must not overwrite the instance status.
	retained := newEntry(old, old.Manifest(), e.config, nil)
	if err := captureRuntimeMetadata(context.Background(), retained); err != nil {
		return nil, err
	}
	retained.strict, retained.status.State = e.strict, StateReady
	return wrapAction(retained, old), nil
}
