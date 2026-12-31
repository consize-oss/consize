package marketplace

import (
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
