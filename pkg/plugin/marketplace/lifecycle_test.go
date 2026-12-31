package marketplace

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
)

// installScript writes a signed install directory whose executable answers
// every request with a canned handshake or health result.
func installScript(t *testing.T, root string, key ed25519.PrivateKey, version, health string) {
	t.Helper()
	manifest := plugin.Manifest{ID: "fixture", Version: version, Category: plugin.CategoryMetrics, SupportedResourceTypes: []string{"deployment"}, Capabilities: []string{plugin.CapabilityMetricsRead}}
	handshake, err := json.Marshal(map[string]any{"protocol": Protocol, "result": map[string]any{"manifest": manifest, "windowed": true}})
	if err != nil {
		t.Fatal(err)
	}
	script := []byte("#!/bin/sh\nread -r request\ncase \"$request\" in\n*'\"method\":\"handshake\"'*) echo '" + string(handshake) + "';;\n*) d=$(dirname \"$0\"); if [ -f \"$d/hold\" ]; then : >\"$d/started\"; while [ -f \"$d/hold\" ]; do sleep 0.05; done; fi; echo '{\"protocol\":1,\"result\":{\"status\":\"" + health + "\"}}';;\nesac\n")
	digest := sha256.Sum256(script)
	release := Release{Manifest: manifest, OS: runtime.GOOS, Arch: runtime.GOARCH, URL: "https://example.test/" + version, SHA256: hex.EncodeToString(digest[:]), Size: int64(len(script))}
	payload, err := json.Marshal(Catalog{Protocol: Protocol, ExpiresAt: time.Now().Add(time.Hour), Releases: []Release{release}})
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := json.Marshal(Receipt{Envelope: Envelope{Payload: base64.StdEncoding.EncodeToString(payload), Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(key, payload))}, ID: "fixture", Version: version, OS: runtime.GOOS, Arch: runtime.GOARCH})
	if err != nil {
		t.Fatal(err)
	}
	directory := versionDirectory(root, "fixture", version)
	if err = os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(directory, "plugin"), script, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(directory, "receipt.json"), receipt, 0600); err != nil {
		t.Fatal(err)
	}
}

func lifecycleFixture(t *testing.T) (string, ed25519.PrivateKey, ActivateOptions) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(root, "publisher.pub")
	if err = os.WriteFile(keyPath, []byte(base64.StdEncoding.EncodeToString(public)), 0600); err != nil {
		t.Fatal(err)
	}
	return root, private, ActivateOptions{PublicKeyPath: keyPath}
}

func TestUpdateFailureKeepsActiveVersionAndRollbackRestores(t *testing.T) {
	root, key, opts := lifecycleFixture(t)
	installScript(t, root, key, "1.0.0", "healthy")
	installScript(t, root, key, "1.1.0", "healthy")
	installScript(t, root, key, "1.2.0", "unhealthy")
	ctx := context.Background()
	if _, err := approve(ctx, root, "fixture", "1.0.0", opts); err != nil {
		t.Fatal(err)
	}
	if _, err := approve(ctx, root, "fixture", "1.1.0", opts); err != nil {
		t.Fatal(err)
	}
	if _, err := approve(ctx, root, "fixture", "1.2.0", opts); err == nil {
		t.Fatal("unhealthy version activated")
	}
	s, err := ReadState(root, "fixture")
	if err != nil || s.Active.Version != "1.1.0" || s.Previous.Version != "1.0.0" || s.Active.Signer == "" || s.Active.SourceURL == "" {
		t.Fatalf("state after failed update: %+v %v", s, err)
	}
	if _, err = approve(ctx, root, "fixture", "1.0.0", opts); err == nil {
		t.Fatal("silent downgrade accepted")
	}
	if s, err = Rollback(ctx, root, "fixture", opts); err != nil || s.Active.Version != "1.0.0" || s.Previous.Version != "1.1.0" {
		t.Fatalf("rollback: %+v %v", s, err)
	}
	p, err := Load(ExternalConfig{Root: root, PluginID: "fixture", PublicKeyPath: opts.PublicKeyPath})
	if err != nil || p.manifest.Version != "1.0.0" {
		t.Fatal("runtime did not load the active version", err)
	}
}

func TestDisableStopsInvocationAndRemoveProtectsActiveVersions(t *testing.T) {
	root, key, opts := lifecycleFixture(t)
	installScript(t, root, key, "1.0.0", "healthy")
	installScript(t, root, key, "1.1.0", "healthy")
	ctx := context.Background()
	for _, version := range []string{"1.0.0", "1.1.0"} {
		if _, err := approve(ctx, root, "fixture", version, opts); err != nil {
			t.Fatal(err)
		}
	}
	for _, version := range []string{"1.0.0", "1.1.0"} {
		if err := Remove(root, "fixture", version, false); err == nil {
			t.Fatal("removed a protected version", version)
		}
	}
	// Loaded before the disable, by directory: the disable must still apply.
	cfg := ExternalConfig{Directory: versionDirectory(root, "fixture", "1.1.0"), PublicKeyPath: opts.PublicKeyPath}
	running, err := Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = Disable(root, "fixture", true); err != nil {
		t.Fatal(err)
	}
	if err = running.call(ctx, Request{Method: "metrics"}, nil); !errors.Is(err, ErrDisabled) {
		t.Fatal("disabled plugin invoked", err)
	}
	if h := running.Health(ctx); h.Status != "unhealthy" {
		t.Fatal("disabled plugin executed for health")
	}
	// It still registers, so startup works, but the plugin is not run.
	blocked, err := Load(cfg)
	if err != nil || blocked.negotiated {
		t.Fatal("blocked plugin must load without running", err)
	}
	if err = blocked.call(ctx, Request{Method: "inspect"}, nil); !errors.Is(err, ErrDisabled) {
		t.Fatal("disable --all must stop inspection", err)
	}
	manager := plugin.NewManager()
	if err = Register(manager, ExternalConfig{Root: root, PluginID: "fixture", PublicKeyPath: opts.PublicKeyPath}); err != nil {
		t.Fatal("a disabled plugin must not break startup", err)
	}
	if err = Remove(root, "fixture", "1.0.0", false); err != nil {
		t.Fatal(err)
	}
	if _, err = Rollback(ctx, root, "fixture", opts); err == nil {
		t.Fatal("rolled back a disabled plugin")
	}
	s, err := approve(ctx, root, "fixture", "1.1.0", opts)
	if err != nil || s.Disabled || s.Previous != nil {
		t.Fatalf("enable: %+v %v", s, err)
	}
}

func TestCorruptStateBlocksExecution(t *testing.T) {
	root, key, opts := lifecycleFixture(t)
	installScript(t, root, key, "1.0.0", "healthy")
	if err := os.WriteFile(statePath(root, "fixture"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(ExternalConfig{Directory: versionDirectory(root, "fixture", "1.0.0"), PublicKeyPath: opts.PublicKeyPath}); err == nil {
		t.Fatal("loaded with unreadable state")
	}
}

func TestDisableKeepsRecoveryAndIgnoresPathSpelling(t *testing.T) {
	root, key, opts := lifecycleFixture(t)
	installScript(t, root, key, "1.0.0", "healthy")
	// Disable needs no earlier activation.
	if _, err := Disable(root, "fixture", false); err != nil {
		t.Fatal(err)
	}
	if _, err := Disable(root, "missing", false); err == nil {
		t.Fatal("disabled a plugin that is not installed")
	}
	directory := versionDirectory(root, "fixture", "1.0.0")
	link := filepath.Join(t.TempDir(), "current")
	if err := os.Symlink(directory, link); err != nil {
		t.Fatal(err)
	}
	for _, spelling := range []string{directory, directory + "/", directory + "/.", link} {
		p, err := Load(ExternalConfig{Directory: spelling, PublicKeyPath: opts.PublicKeyPath})
		if err != nil {
			t.Fatal(err)
		}
		for _, method := range []string{"plan", "execute", "metrics"} {
			if err = p.call(context.Background(), Request{Method: method}, nil); !errors.Is(err, ErrDisabled) {
				t.Fatal("new work allowed", spelling, method, err)
			}
		}
		for _, method := range []string{"inspect", "rollback", "ready"} {
			if err = p.call(context.Background(), Request{Method: method}, nil); errors.Is(err, ErrDisabled) {
				t.Fatal("recovery blocked", spelling, method)
			}
		}
	}
}

func TestRemoveChecksIdentityAndRetiresFiles(t *testing.T) {
	root, key, _ := lifecycleFixture(t)
	installScript(t, root, key, "1.0.0", "healthy")
	directory := versionDirectory(root, "fixture", "1.0.0")
	collision := versionDirectory(root, "fix", "ture-1.0.0")
	if err := os.Rename(directory, collision); err != nil {
		t.Fatal(err)
	}
	if err := Remove(root, "fix", "ture-1.0.0", false); err == nil {
		t.Fatal("removed another plugin's directory")
	}
	if err := os.Rename(collision, directory); err != nil {
		t.Fatal(err)
	}
	if err := Remove(root, "fixture", "1.0.0", false); err != nil {
		t.Fatal(err)
	}
	if locate(root, "fixture", "1.0.0") != retiredPath(directory) {
		t.Fatal("release was not retired")
	}
	if _, err := os.Stat(retiredPath(directory)); err != nil {
		t.Fatal(err)
	}
	if err := Remove(root, "fixture", "1.0.0", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(retiredPath(directory)); !os.IsNotExist(err) {
		t.Fatal("purge kept the files", err)
	}
}

func TestDisableDoesNotWaitAndIsNotOverwritten(t *testing.T) {
	root, key, opts := lifecycleFixture(t)
	installScript(t, root, key, "1.0.0", "healthy")
	installScript(t, root, key, "1.1.0", "healthy")
	ctx := context.Background()
	if _, err := approve(ctx, root, "fixture", "1.0.0", opts); err != nil {
		t.Fatal(err)
	}
	directory := versionDirectory(root, "fixture", "1.1.0")
	hold := filepath.Join(directory, "hold")
	if err := os.WriteFile(hold, nil, 0600); err != nil {
		t.Fatal(err)
	}
	activation := make(chan error, 1)
	go func() {
		_, err := approve(ctx, root, "fixture", "1.1.0", opts)
		activation <- err
	}()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(directory, "started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("health check never started")
		}
	}
	// The activation still holds the install lock here.
	if _, err := Disable(root, "fixture", false); err != nil {
		t.Fatal("disable refused during activation", err)
	}
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	if err := <-activation; err == nil {
		t.Fatal("activation overwrote the disable")
	}
	s, err := ReadState(root, "fixture")
	if err != nil || !s.Disabled || s.Active.Version != "1.0.0" {
		t.Fatalf("state: %+v %v", s, err)
	}
}

func TestEarlierKeyOnlyRecoversTheCapturedRelease(t *testing.T) {
	root, oldKey, oldOpts := lifecycleFixture(t)
	installScript(t, root, oldKey, "1.0.0", "healthy")
	_, newKey, newOpts := lifecycleFixture(t)
	installScript(t, root, newKey, "1.1.0", "healthy")
	ctx := context.Background()
	first, err := approve(ctx, root, "fixture", "1.0.0", oldOpts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = approve(ctx, root, "fixture", "1.1.0", newOpts); err != nil {
		t.Fatal(err)
	}
	if _, err = Rollback(ctx, root, "fixture", newOpts); err == nil || !strings.Contains(err.Error(), "different publisher key") {
		t.Fatal("rollback across keys", err)
	}
	cfg := ExternalConfig{Root: root, PluginID: "fixture", PublicKeyPath: newOpts.PublicKeyPath}
	digest := first.Active.SHA256
	load := func() *Action {
		p, err := Load(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return &Action{p}
	}
	if _, err = load().Retained("1.0.0", digest); err == nil {
		t.Fatal("old release verified without its key")
	}
	cfg.PreviousPublicKeyPaths = []string{filepath.Join(root, "missing.pub"), oldOpts.PublicKeyPath}
	if _, err = load().Retained("1.0.0", strings.Repeat("0", 64)); err == nil {
		t.Fatal("earlier key accepted another binary")
	}
	old, err := load().Retained("1.0.0", digest)
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"plan", "execute"} {
		if err = old.(*Action).call(ctx, Request{Method: method}, nil); !errors.Is(err, ErrRetained) {
			t.Fatal("earlier key started new work", method, err)
		}
	}
	// An earlier key never verifies the configured release.
	cfg = ExternalConfig{Directory: versionDirectory(root, "fixture", "1.0.0"), PublicKeyPath: newOpts.PublicKeyPath, PreviousPublicKeyPaths: []string{oldOpts.PublicKeyPath}}
	if _, err = Load(cfg); err == nil {
		t.Fatal("earlier key loaded the configured release")
	}
}

func TestRetainedSeparatesMissingReleasesFromTransientFailures(t *testing.T) {
	root, key, opts := lifecycleFixture(t)
	installScript(t, root, key, "1.0.0", "healthy")
	installScript(t, root, key, "1.1.0", "healthy")
	ctx := context.Background()
	first, err := approve(ctx, root, "fixture", "1.0.0", opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = approve(ctx, root, "fixture", "1.1.0", opts); err != nil {
		t.Fatal(err)
	}
	p, err := Load(ExternalConfig{Root: root, PluginID: "fixture", PublicKeyPath: opts.PublicKeyPath})
	if err != nil {
		t.Fatal(err)
	}
	action := &Action{p}
	// The files verify but the executable cannot start.
	binary := filepath.Join(versionDirectory(root, "fixture", "1.0.0"), "plugin")
	if err = os.Chmod(binary, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = action.Retained("1.0.0", first.Active.SHA256); err == nil || errors.Is(err, plugin.ErrReleaseUnavailable) {
		t.Fatal("a release that failed to start must be retried", err)
	}
	if err = os.RemoveAll(filepath.Dir(binary)); err != nil {
		t.Fatal(err)
	}
	if _, err = action.Retained("1.0.0", first.Active.SHA256); !errors.Is(err, plugin.ErrReleaseUnavailable) {
		t.Fatal("a missing release cannot be retried", err)
	}
}

func TestCompareVersions(t *testing.T) {
	ordered := []string{"0.9.0", "1.0.0-alpha", "1.0.0-alpha.2", "1.0.0-alpha.10", "1.0.0-beta", "1.0.0", "1.0.1", "1.10.0"}
	for i := 1; i < len(ordered); i++ {
		if order, ok := compareVersions(ordered[i-1], ordered[i]); !ok || order >= 0 {
			t.Fatal("wrong order", ordered[i-1], ordered[i])
		}
	}
	if _, ok := compareVersions("latest", "1.0.0"); ok {
		t.Fatal("unordered version compared")
	}
}

// approve activates as an operator who accepts whatever the review shows.
func approve(ctx context.Context, root, id, version string, opts ActivateOptions) (State, error) {
	s, err := Activate(ctx, root, id, version, opts)
	var review *ApprovalError
	if errors.As(err, &review) {
		opts.Approve = review.Grant.Digest()
		return Activate(ctx, root, id, version, opts)
	}
	return s, err
}

func digestOf(t *testing.T, root, version string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(versionDirectory(root, "fixture", version), "plugin"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestActivationNeedsReviewOfNewPermissions(t *testing.T) {
	root, key, opts := lifecycleFixture(t)
	installScript(t, root, key, "1.0.0", "healthy")
	ctx := context.Background()
	_, err := Activate(ctx, root, "fixture", "1.0.0", opts)
	var review *ApprovalError
	if !errors.As(err, &review) || len(review.Added) == 0 {
		t.Fatalf("first activation skipped review: %v", err)
	}
	if _, err = ReadState(root, "fixture"); !errors.Is(err, ErrNoState) {
		t.Fatalf("unapproved activation wrote state: %v", err)
	}
	opts.Approve = "0000"
	if _, err = Activate(ctx, root, "fixture", "1.0.0", opts); !errors.As(err, &review) {
		t.Fatalf("wrong approval accepted: %v", err)
	}
	opts.Approve = review.Grant.Digest()
	if _, err = Activate(ctx, root, "fixture", "1.0.0", opts); err != nil {
		t.Fatal(err)
	}
	// The same permissions under the same publisher need no second review.
	installScript(t, root, key, "1.1.0", "healthy")
	opts.Approve = ""
	if _, err = Activate(ctx, root, "fixture", "1.1.0", opts); err != nil {
		t.Fatal(err)
	}
}

func TestRevokedReleaseIsStoppedAndCannotBeUndone(t *testing.T) {
	root, key, opts := lifecycleFixture(t)
	installScript(t, root, key, "1.0.0", "healthy")
	installScript(t, root, key, "1.1.0", "healthy")
	ctx := context.Background()
	if _, err := approve(ctx, root, "fixture", "1.0.0", opts); err != nil {
		t.Fatal(err)
	}
	cfg := ExternalConfig{Root: root, PluginID: "fixture", PublicKeyPath: opts.PublicKeyPath}
	running, err := Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	revoke := Revocation{ID: "fixture", SHA256: digestOf(t, root, "1.0.0"), Reason: "credential leak"}
	if n, err := ApplyRevocations(root, "fixture", Catalog{Revoked: []Revocation{revoke}}); n != 1 || err != nil {
		t.Fatalf("apply: %d %v", n, err)
	}
	if err = running.NewChangesBlocked(); !errors.Is(err, ErrRevoked) {
		t.Fatalf("running plugin not blocked: %v", err)
	}
	if err = running.AllCallsBlocked(); err != nil {
		t.Fatalf("recovery blocked without block_all: %v", err)
	}
	revoke.BlockAll = true
	if _, err = ApplyRevocations(root, "fixture", Catalog{Revoked: []Revocation{revoke}}); err != nil {
		t.Fatal(err)
	}
	// An older catalog must not soften or remove the record.
	revoke.BlockAll = false
	for _, older := range []Catalog{{}, {Revoked: []Revocation{revoke}}} {
		if n, err := ApplyRevocations(root, "fixture", older); n != 0 || err != nil {
			t.Fatalf("older catalog changed the record: %d %v", n, err)
		}
	}
	if h := running.Health(ctx); h.Status != "unhealthy" {
		t.Fatalf("blocked release still ran: %+v", h)
	}
	if _, err = Load(cfg); err != nil {
		t.Fatalf("one revoked plugin stopped startup: %v", err)
	}
	if _, err = approve(ctx, root, "fixture", "1.0.0", opts); !errors.Is(err, ErrRevoked) {
		t.Fatalf("revoked release activated: %v", err)
	}
	if err = os.WriteFile(revokedPath(root, "fixture"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if running.NewChangesBlocked() == nil {
		t.Fatal("unreadable revocation record allowed changes")
	}
}

func TestHistoryRecordsOutcomes(t *testing.T) {
	root, key, opts := lifecycleFixture(t)
	installScript(t, root, key, "1.0.0", "unhealthy")
	if _, err := approve(context.Background(), root, "fixture", "1.0.0", opts); err == nil {
		t.Fatal("unhealthy version activated")
	}
	if _, err := Disable(root, "fixture", false); err != nil {
		t.Fatal(err)
	}
	history, err := History(root, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, o := range history {
		got = append(got, o.Action+" "+o.Outcome)
	}
	// The first attempt stops at review, the second at the health check.
	want := "activate started,activate failed,activate started,activate failed,disable succeeded"
	if strings.Join(got, ",") != want {
		t.Fatalf("history: %v", got)
	}
}

func TestUpdatesShowPermissionChanges(t *testing.T) {
	root, key, opts := lifecycleFixture(t)
	installScript(t, root, key, "1.0.0", "healthy")
	if _, err := approve(context.Background(), root, "fixture", "1.0.0", opts); err != nil {
		t.Fatal(err)
	}
	public, err := PublicKey(opts.PublicKeyPath)
	if err != nil {
		t.Fatal(err)
	}
	offer := func(version string) Release {
		return Release{Manifest: plugin.Manifest{ID: "fixture", Version: version, SupportedResourceTypes: []string{"deployment"}, Capabilities: []string{plugin.CapabilityMetricsRead}, Runtime: &plugin.RuntimeManifest{SDKRange: ">=1.0.0", CoreRange: ">=0.3.0-alpha", Permissions: &plugin.Permissions{Network: []string{"prometheus:9090"}}}}, OS: "linux", Arch: "amd64"}
	}
	got, err := Updates(Catalog{Releases: []Release{offer("0.9.0"), offer("2.0.0")}}, Fingerprint(public), root, "fixture", "linux", "amd64")
	if err != nil || len(got) != 1 || got[0].Version != "2.0.0" || got[0].Unavailable != "" || got[0].SignerChanged || strings.Join(got[0].Added, ",") != "network:prometheus:9090" {
		t.Fatalf("updates: %+v %v", got, err)
	}
}

func TestTornHistoryLineDoesNotSwallowTheNextRecord(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(operationsPath(root), []byte(`{"id":"fix`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := record(root, Operation{Action: "disable", ID: "fixture", Outcome: OutcomeSucceeded}); err != nil {
		t.Fatal(err)
	}
	if got, err := History(root, "fixture"); err != nil || len(got) != 1 {
		t.Fatalf("history: %+v %v", got, err)
	}
}
