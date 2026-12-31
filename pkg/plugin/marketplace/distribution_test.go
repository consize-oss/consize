package marketplace

import (
	"context"
	"crypto/ed25519"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
)

func TestOfflineInstallChecksArtifactAndCompatibility(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	binary := []byte("plugin bytes")
	artifact := filepath.Join(dir, "artifact")
	if err = os.WriteFile(artifact, binary, 0600); err != nil {
		t.Fatal(err)
	}
	r := release(binary)
	envelope, key := signed(t, r, time.Now().Add(time.Hour))
	root := filepath.Join(dir, "installed")
	wrong := filepath.Join(dir, "wrong")
	if err = os.WriteFile(wrong, []byte("other bytes!"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = InstallFile(root, envelope, key, r.Manifest.ID, r.Manifest.Version, wrong); err == nil {
		t.Fatal("mismatched artifact installed")
	}
	if _, err = InstallFile(root, envelope, key, r.Manifest.ID, r.Manifest.Version, artifact); err != nil {
		t.Fatal(err)
	}

	r.Manifest.Version = "2.0.0"
	r.Manifest.Runtime = &plugin.RuntimeManifest{SDKRange: ">=1.0.0 <2.0.0", CoreRange: ">=9.0.0"}
	envelope, key = signed(t, r, time.Now().Add(time.Hour))
	if _, err = InstallFile(root, envelope, key, r.Manifest.ID, "2.0.0", artifact); err == nil {
		t.Fatal("incompatible release installed")
	}
}

func TestRedirectStaysOnTrustedHosts(t *testing.T) {
	for _, c := range []struct {
		from, to string
		ok       bool
	}{
		{"https://plugins.example/a", "https://plugins.example/b", true},
		{"https://github.com/a", "https://release-assets.githubusercontent.com/b", true},
		{"https://github.com/a", "https://attacker.example/b", false},
		{"https://plugins.example/a", "https://objects.githubusercontent.com/b", false},
	} {
		from, _ := url.Parse(c.from)
		to, _ := url.Parse(c.to)
		if err := allowedRedirect(from, to); (err == nil) != c.ok {
			t.Errorf("%s -> %s: %v", c.from, c.to, err)
		}
	}
}

// TestPublishInstallInvokeUpdateRollbackRemove runs the operator's whole path
// over signed releases.
func TestPublishInstallInvokeUpdateRollbackRemove(t *testing.T) {
	root, key, opts := lifecycleFixture(t)
	publisher := filepath.Join(root, "publisher")
	if err := os.Mkdir(publisher, 0700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	cfg := ExternalConfig{Root: root, PluginID: "fixture", PublicKeyPath: opts.PublicKeyPath}
	public := key.Public().(ed25519.PublicKey)
	for _, version := range []string{"1.0.0", "1.1.0"} {
		installScript(t, publisher, key, version, "healthy")
		published := versionDirectory(publisher, "fixture", version)
		receipt, err := receiptIdentity(published)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = InstallFile(root, receipt.Envelope, public, "fixture", version, filepath.Join(published, "plugin")); err != nil {
			t.Fatal(err)
		}
		if _, err = approve(ctx, root, "fixture", version, opts); err != nil {
			t.Fatal(err)
		}
		running, err := Load(cfg)
		if err != nil || running.ArtifactDigest() != digestOf(t, root, version) || running.Health(ctx).Status != "healthy" {
			t.Fatalf("invoke %s: %v", version, err)
		}
	}
	if s, err := Rollback(ctx, root, "fixture", opts); err != nil || s.Active.Version != "1.0.0" {
		t.Fatalf("rollback: %+v %v", s, err)
	}
	if _, err := Disable(root, "fixture", false); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"1.0.0", "1.1.0"} {
		if err := Remove(root, "fixture", version, false); err != nil {
			t.Fatal(err)
		}
	}
	history, err := History(root, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	finished := map[string]int{}
	for _, o := range history {
		if o.Outcome == OutcomeSucceeded {
			finished[o.Action]++
		}
	}
	for action, n := range map[string]int{"install": 2, "activate": 2, "rollback": 1, "disable": 1, "remove": 2} {
		if finished[action] != n {
			t.Errorf("%s recorded %d times, want %d", action, finished[action], n)
		}
	}
}

func TestDistributionReportsStateAndUpdates(t *testing.T) {
	root, key, opts := lifecycleFixture(t)
	installScript(t, root, key, "1.0.0", "healthy")
	if _, err := approve(context.Background(), root, "fixture", "1.0.0", opts); err != nil {
		t.Fatal(err)
	}
	running, err := Load(ExternalConfig{Root: root, PluginID: "fixture", PublicKeyPath: opts.PublicKeyPath})
	if err != nil {
		t.Fatal(err)
	}
	if err = SaveUpdateCheck(root, "fixture", []Update{{Version: "1.1.0"}, {Version: "2.0.0", Unavailable: "incompatible"}}); err != nil {
		t.Fatal(err)
	}
	d := running.Distribution()
	if d.State != "enabled" || d.Source != "https://example.test/1.0.0" || d.ActiveVersion != "1.0.0" || d.RollbackBlocked || len(d.Updates) != 1 || d.Updates[0] != "1.1.0" {
		t.Fatalf("distribution: %+v", d)
	}
	if _, err = Disable(root, "fixture", true); err != nil {
		t.Fatal(err)
	}
	if d = running.Distribution(); d.State != "disabled" || !d.RollbackBlocked {
		t.Fatalf("disabled distribution: %+v", d)
	}
}
