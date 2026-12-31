package marketplace

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// StateVersion is the layout of the per-plugin state file.
const StateVersion = 1

// VersionRecord is what was trusted when a version was activated.
type VersionRecord struct {
	Version string `json:"version"`
	// Grant is what the operator approved for this version.
	Grant       *Grant    `json:"grant,omitempty"`
	SHA256      string    `json:"sha256"`
	SourceURL   string    `json:"source_url"`
	Signer      string    `json:"signer_sha256"`
	OS          string    `json:"os"`
	Arch        string    `json:"arch"`
	ActivatedAt time.Time `json:"activated_at"`
}

// State records which installed version of a plugin may run.
type State struct {
	Schema   int            `json:"schema"`
	ID       string         `json:"id"`
	Active   *VersionRecord `json:"active"`
	Previous *VersionRecord `json:"previous,omitempty"`
	Disabled bool           `json:"disabled"`
	// BlockAll also stops inspection and rollback of changes already made.
	BlockAll  bool      `json:"block_all,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

type ActivateOptions struct {
	PublicKeyPath string
	// Config is handed to the candidate for its handshake and health check.
	Config         json.RawMessage
	AllowDowngrade bool
	// Approve is the digest of a grant the operator reviewed.
	Approve string
}

// ErrNoState means the plugin has never been activated under this root.
var ErrNoState = errors.New("plugin has no activated version")

func statePath(root, id string) string { return filepath.Join(root, id+".state.json") }

func versionDirectory(root, id, version string) string {
	return filepath.Join(root, id+"-"+version+"-"+runtime.GOOS+"-"+runtime.GOARCH)
}

// retiredDirectory holds removed releases so that changes they made can still
// be inspected and rolled back.
const retiredDirectory = ".retired"

func retiredPath(directory string) string {
	return filepath.Join(filepath.Dir(directory), retiredDirectory, filepath.Base(directory))
}

// locate returns the installed directory of a release, or its retired copy.
func locate(root, id, version string) string {
	directory := versionDirectory(root, id, version)
	if _, err := os.Lstat(directory); os.IsNotExist(err) {
		return retiredPath(directory)
	}
	return directory
}

// receiptIdentity reads what a directory claims to hold. ID and version may both
// contain dashes, so the directory name alone does not identify them.
func receiptIdentity(directory string) (Receipt, error) {
	var r Receipt
	b, err := os.ReadFile(filepath.Join(directory, "receipt.json"))
	if err != nil {
		return r, err
	}
	if len(b) > 4<<20 || json.Unmarshal(b, &r) != nil {
		return r, errors.New("invalid install receipt")
	}
	return r, nil
}

func installed(root, id string) bool {
	entries, err := os.ReadDir(root)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if r, err := receiptIdentity(filepath.Join(root, entry.Name())); entry.IsDir() && err == nil && r.ID == id {
			return true
		}
	}
	return false
}

// resolveRoot creates the install root. It must be administrator-owned storage.
func resolveRoot(root string) (string, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if err = os.MkdirAll(root, 0700); err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil || resolved != root {
		return "", errors.New("install root must not contain symlinks")
	}
	return root, nil
}

func flock(path string, how int) (func(), error) {
	lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(lock.Fd()), how); err != nil {
		lock.Close()
		return nil, err
	}
	return func() {
		_ = unix.Flock(int(lock.Fd()), unix.LOCK_UN)
		lock.Close()
	}, nil
}

// lockRoot serializes installs, activations and removals. These may download or
// run a plugin, so it is refused rather than waited for.
func lockRoot(root string) (string, func(), error) {
	root, err := resolveRoot(root)
	if err != nil {
		return "", nil, err
	}
	unlock, err := flock(filepath.Join(root, ".install.lock"), unix.LOCK_EX|unix.LOCK_NB)
	if err != nil {
		return "", nil, errors.New("another plugin installation is active")
	}
	return root, unlock, nil
}

// lockState guards reading and writing state files. It is only held for that, so
// an emergency disable never waits on a download or a health check.
func lockState(root string) (func(), error) {
	return flock(filepath.Join(root, ".state.lock"), unix.LOCK_EX)
}

// commitState writes next unless the plugin was disabled since before was read.
func commitState(root string, before, next State) error {
	unlock, err := lockState(root)
	if err != nil {
		return err
	}
	defer unlock()
	current, err := ReadState(root, next.ID)
	if err != nil && !errors.Is(err, ErrNoState) {
		return err
	}
	if !reflect.DeepEqual(current, before) {
		return errors.New("plugin was disabled while this ran; nothing was changed")
	}
	return writeState(root, next)
}

// ReadState returns ErrNoState when absent. Any other failure must block execution.
func ReadState(root, id string) (State, error) {
	var s State
	if !identifier.MatchString(id) {
		return s, errors.New("invalid plugin ID")
	}
	b, err := os.ReadFile(statePath(root, id))
	if os.IsNotExist(err) {
		return s, ErrNoState
	}
	if err != nil {
		return s, err
	}
	if len(b) > 1<<20 || json.Unmarshal(b, &s) != nil || s.Schema != StateVersion || s.ID != id || (s.Active == nil && !s.Disabled) || (s.Active != nil && !identifier.MatchString(s.Active.Version)) {
		return State{}, errors.New("plugin state file is invalid")
	}
	return s, nil
}

func writeState(root string, s State) error {
	s.Schema, s.UpdatedAt = StateVersion, time.Now().UTC()
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return writeFile(root, statePath(root, s.ID), b)
}

// writeFile replaces path, inside root, atomically and durably.
func writeFile(root, path string, b []byte) error {
	temp, err := os.CreateTemp(root, ".state-")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, err = temp.Write(b)
	if err = errors.Join(err, temp.Sync(), temp.Close()); err != nil {
		return err
	}
	if err = os.Rename(temp.Name(), path); err != nil {
		return err
	}
	return syncDirectory(root)
}

func syncDirectory(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// verifyCandidate checks trust, then runs the handshake and health check.
func verifyCandidate(ctx context.Context, root, id, version string, active *VersionRecord, opts ActivateOptions) (*VersionRecord, error) {
	directory := versionDirectory(root, id, version)
	// Everything up to load reads the signed release without running it.
	key, err := PublicKey(opts.PublicKeyPath)
	if err != nil {
		return nil, err
	}
	signed, _, err := Installed(directory, key)
	if err != nil {
		return nil, err
	}
	if signed.Manifest.ID != id || signed.Manifest.Version != version {
		return nil, errors.New("installed manifest does not match requested plugin version")
	}
	if err = compatible(signed.Manifest); err != nil {
		return nil, err
	}
	revoked, err := revocations(root, id)
	if err != nil {
		return nil, err
	}
	if v, ok := revoked[signed.SHA256]; ok {
		return nil, revocationError(v)
	}
	grant := grantOf(signed.Manifest, Fingerprint(key))
	if err = review(active, grant, opts.Approve); err != nil {
		return nil, err
	}
	p, err := load(ExternalConfig{Directory: directory, PublicKeyPath: opts.PublicKeyPath, Config: opts.Config}, true)
	if err != nil {
		return nil, err
	}
	// A degraded plugin runs in the core too, unless it says it is not ready.
	if h := p.Health(ctx); h.Status != "healthy" && (h.Status != "degraded" || (h.Ready != nil && !*h.Ready)) {
		return nil, fmt.Errorf("plugin health check failed: %s %s", h.Status, h.Message)
	}
	r, _, err := Installed(directory, p.key)
	if err != nil {
		return nil, err
	}
	return &VersionRecord{Version: version, Grant: &grant, SHA256: r.SHA256, SourceURL: r.URL, Signer: Fingerprint(p.key), OS: r.OS, Arch: r.Arch, ActivatedAt: time.Now().UTC()}, nil
}

// Fingerprint identifies a publisher key.
func Fingerprint(key ed25519.PublicKey) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])
}

func recorded(action, id string, r *VersionRecord) *Operation {
	return &Operation{Action: action, ID: id, Version: r.Version, SHA256: r.SHA256, Source: redact(r.SourceURL), Signer: r.Signer}
}

// Activate switches to an installed version only after it passes verification
// and health. On any failure the current state is left untouched. It also
// re-enables a disabled plugin.
func Activate(ctx context.Context, root, id, version string, opts ActivateOptions) (_ State, failure error) {
	if !identifier.MatchString(id) || !identifier.MatchString(version) {
		return State{}, errors.New("invalid plugin ID or version")
	}
	root, unlock, err := lockRoot(root)
	if err != nil {
		return State{}, err
	}
	defer unlock()
	current, err := ReadState(root, id)
	if err != nil && !errors.Is(err, ErrNoState) {
		return State{}, err
	}
	if current.Active != nil && current.Active.Version != version && !opts.AllowDowngrade {
		order, comparable := compareVersions(version, current.Active.Version)
		if !comparable || order < 0 {
			return current, fmt.Errorf("moving from %s to %s is a downgrade or cannot be ordered; allow it explicitly", current.Active.Version, version)
		}
	}
	finish, err := track(root, Operation{Action: "activate", ID: id, Version: version})
	if err != nil {
		return current, err
	}
	var done *Operation
	defer func() { failure = finish(done, failure) }()
	record, err := verifyCandidate(ctx, root, id, version, current.Active, opts)
	if err != nil {
		return current, err
	}
	done = recorded("activate", id, record)
	next := State{ID: id, Active: record, Previous: current.Previous}
	if current.Active != nil && current.Active.Version != version {
		next.Previous = current.Active
	}
	if err = commitState(root, current, next); err != nil {
		return current, err
	}
	return ReadState(root, id)
}

// Rollback swaps back to the previous known-good version.
func Rollback(ctx context.Context, root, id string, opts ActivateOptions) (_ State, failure error) {
	root, unlock, err := lockRoot(root)
	if err != nil {
		return State{}, err
	}
	defer unlock()
	current, err := ReadState(root, id)
	if err != nil {
		return State{}, err
	}
	if current.Disabled {
		return current, errors.New("plugin is disabled; activate a version to enable it")
	}
	if current.Previous == nil {
		return current, errors.New("no previous version to roll back to")
	}
	key, err := PublicKey(opts.PublicKeyPath)
	if err != nil {
		return current, err
	}
	if current.Previous.Signer != Fingerprint(key) {
		return current, errors.New("previous version was signed with a different publisher key; an earlier key cannot start new changes, so set public_key_path to that key to roll back to it")
	}
	finish, err := track(root, Operation{Action: "rollback", ID: id, Version: current.Previous.Version})
	if err != nil {
		return current, err
	}
	var done *Operation
	defer func() { failure = finish(done, failure) }()
	// The previous version was approved when it was activated.
	if current.Previous.Grant != nil {
		opts.Approve = current.Previous.Grant.Digest()
	}
	record, err := verifyCandidate(ctx, root, id, current.Previous.Version, current.Active, opts)
	if err != nil {
		return current, err
	}
	if record.SHA256 != current.Previous.SHA256 {
		return current, errors.New("previous version no longer matches its recorded digest")
	}
	done = recorded("rollback", id, record)
	if err = commitState(root, current, State{ID: id, Active: record, Previous: current.Active}); err != nil {
		return current, err
	}
	return ReadState(root, id)
}

// Disable stops new changes and new baselines. Inspection, readiness and
// rollback of changes already made keep working unless blockAll is set. It never
// runs the plugin, so it also applies to one that was never activated.
func Disable(root, id string, blockAll bool) (State, error) {
	root, err := resolveRoot(root)
	if err != nil {
		return State{}, err
	}
	unlock, err := lockState(root)
	if err != nil {
		return State{}, err
	}
	defer unlock()
	s, err := ReadState(root, id)
	if errors.Is(err, ErrNoState) {
		if !installed(root, id) {
			return State{}, errors.New("no installed plugin with that ID under this root")
		}
		s = State{ID: id}
	} else if err != nil {
		return State{}, err
	}
	s.Disabled, s.BlockAll = true, s.BlockAll || blockAll
	if err = writeState(root, s); err != nil {
		return State{}, err
	}
	// Disabling comes first: a full disk must not keep a bad plugin running.
	detail := "new changes"
	if s.BlockAll {
		detail = "all calls"
	}
	if err = record(root, Operation{Action: "disable", ID: id, Outcome: OutcomeSucceeded, Detail: detail}); err != nil {
		return s, fmt.Errorf("plugin is disabled, but the operation was not recorded: %w", err)
	}
	return ReadState(root, id)
}

// Remove takes one installed version out of use. The active version and the
// rollback target are kept unless the plugin is disabled first. The files are
// retired, not deleted, so that changes made by this release can still be rolled
// back. Purge deletes them.
func Remove(root, id, version string, purge bool) (failure error) {
	if !identifier.MatchString(id) || !identifier.MatchString(version) {
		return errors.New("invalid plugin ID or version")
	}
	root, unlock, err := lockRoot(root)
	if err != nil {
		return err
	}
	defer unlock()
	action := "remove"
	if purge {
		action = "purge"
	}
	finish, err := track(root, Operation{Action: action, ID: id, Version: version})
	if err != nil {
		return err
	}
	defer func() { failure = finish(nil, failure) }()
	s, err := ReadState(root, id)
	if err != nil && !errors.Is(err, ErrNoState) {
		return err
	}
	directory := versionDirectory(root, id, version)
	source := directory
	if purge {
		source = locate(root, id, version)
	}
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("installed version is not a directory")
	}
	if r, err := receiptIdentity(source); err != nil || r.ID != id || r.Version != version {
		return errors.New("directory does not hold that plugin and version")
	}
	active := s.Active != nil && s.Active.Version == version
	previous := s.Previous != nil && s.Previous.Version == version
	if (active || previous) && !s.Disabled {
		return errors.New("version is active or the rollback target; disable the plugin first")
	}
	// The state stays disabled so that a later reinstall cannot run unnoticed.
	if previous {
		if err = forgetPrevious(root, id, version); err != nil {
			return err
		}
	}
	if purge {
		if err = errors.Join(os.RemoveAll(directory), os.RemoveAll(retiredPath(directory))); err != nil {
			return err
		}
		return syncDirectory(root)
	}
	retired := retiredPath(directory)
	if err = os.MkdirAll(filepath.Dir(retired), 0700); err != nil {
		return err
	}
	if err = os.RemoveAll(retired); err != nil {
		return err
	}
	if err = os.Rename(directory, retired); err != nil {
		return err
	}
	return errors.Join(syncDirectory(filepath.Dir(retired)), syncDirectory(root))
}

func forgetPrevious(root, id, version string) error {
	unlock, err := lockState(root)
	if err != nil {
		return err
	}
	defer unlock()
	s, err := ReadState(root, id)
	if err != nil || s.Previous == nil || s.Previous.Version != version {
		return err
	}
	s.Previous = nil
	return writeState(root, s)
}

// ErrDisabled is returned when an operator has disabled the plugin.
var ErrDisabled = errors.New("plugin is disabled; re-enable it with pluginctl activate")

// ErrRetained is returned when an earlier release is asked to start a change.
var ErrRetained = errors.New("retained release may only inspect and roll back")

// compareVersions orders MAJOR.MINOR.PATCH[-prerelease] versions.
func compareVersions(a, b string) (int, bool) {
	aCore, aPre, aOK := splitVersion(a)
	bCore, bPre, bOK := splitVersion(b)
	if !aOK || !bOK {
		return 0, false
	}
	for i := range aCore {
		if aCore[i] != bCore[i] {
			if aCore[i] < bCore[i] {
				return -1, true
			}
			return 1, true
		}
	}
	switch {
	case aPre == bPre:
		return 0, true
	case aPre == "":
		return 1, true
	case bPre == "":
		return -1, true
	}
	x, y := strings.Split(aPre, "."), strings.Split(bPre, ".")
	for i := 0; i < len(x) && i < len(y); i++ {
		if x[i] == y[i] {
			continue
		}
		m, mErr := strconv.ParseUint(x[i], 10, 64)
		n, nErr := strconv.ParseUint(y[i], 10, 64)
		switch {
		case mErr == nil && nErr == nil && m < n:
			return -1, true
		case mErr == nil && nErr == nil:
			return 1, true
		case mErr == nil:
			return -1, true
		case nErr == nil:
			return 1, true
		}
		return strings.Compare(x[i], y[i]), true
	}
	if len(x) < len(y) {
		return -1, true
	}
	return 1, true
}

func splitVersion(v string) (core [3]uint64, pre string, ok bool) {
	number, pre, _ := strings.Cut(strings.TrimPrefix(v, "v"), "-")
	parts := strings.Split(number, ".")
	if len(parts) != 3 {
		return core, "", false
	}
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return core, "", false
		}
		core[i] = n
	}
	return core, pre, true
}
