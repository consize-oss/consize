package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRuntimePluginUsesTheRuntimeEntry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "consize.json")
	write := func(body string) {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"external_plugins":[{"root":"/srv/plugins","plugin_id":"acme","public_key_path":"/etc/key.pub","config":{"a":1}}]}`)
	root, opts, err := runtimePlugin(path, "acme")
	if err != nil || root != "/srv/plugins" || opts.PublicKeyPath != "/etc/key.pub" || string(opts.Config) != `{"a":1}` {
		t.Fatal(root, opts, err)
	}
	for _, body := range []string{
		`{}`,
		`{"external_plugins":[{"directory":"/srv/plugins/acme","public_key_path":"/etc/key.pub"}]}`,
		`{"external_plugins":[{"root":"plugins","plugin_id":"acme","public_key_path":"/etc/key.pub"}]}`,
		`{"external_plugins":[{"root":"/srv/plugins","plugin_id":"acme","public_key_path":"key.pub"}]}`,
	} {
		write(body)
		if _, _, err = runtimePlugin(path, "acme"); err == nil {
			t.Fatal("accepted", body)
		}
	}
	if err = run([]string{"activate", "--id", "acme", "--version", "1.0.0"}); err == nil {
		t.Fatal("activated without the runtime config")
	}
}
