package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/consize-oss/consize/internal/setup"
)

// From nothing to a first administrator, using only the commands.
func TestPostgresAccountsInstall(t *testing.T) {
	_, _, address := commandDatabase(t)
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	addr, err := setup.FreePort()
	if err != nil {
		t.Fatal(err)
	}
	run := func(want int, args ...string) string {
		t.Helper()
		out, code := cli(t, dir, args...)
		if code != want {
			t.Fatalf("%v: exit %d, want %d\n%s", args, code, want, out)
		}
		return out
	}
	out := run(0, "init", "-auth", "-config", cfg, "-data-dir", dir, "-kubeconfig", filepath.Join(dir, "none"))
	if !strings.Contains(out, "accounts (people sign in)") {
		t.Fatal(out)
	}
	// init leaves a Prometheus address that is not running here.
	raw, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var file map[string]any
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	file["prometheus"] = map[string]any{"enabled": false}
	if raw, err = json.Marshal(file); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CONSIZE_DATABASE_URL", address)
	t.Setenv(setup.DefaultAdminTokenEnv, "")
	t.Setenv(setup.IdentityKeyEnv, "")
	if out = run(exitDiagnosticsFailed, "up", "-config", cfg, "-addr", addr, "-detach"); !strings.Contains(out, setup.DefaultAdminTokenEnv) || !strings.Contains(out, setup.IdentityKeyEnv) {
		t.Fatalf("missing settings must be named:\n%s", out)
	}
	t.Setenv(setup.DefaultAdminTokenEnv, "fixture-api-value-0123456789")
	t.Setenv(setup.IdentityKeyEnv, base64.StdEncoding.EncodeToString([]byte("fixture-key-of-exactly-32-bytes!")))

	up := func() string { return run(0, "up", "-config", cfg, "-addr", addr, "-detach") }
	out = up()
	defer cli(t, dir, "down", "-config", cfg, "-force")
	if !strings.Contains(out, "there is no administrator yet") || !strings.Contains(out, "setup-token -config "+cfg) {
		t.Fatalf("up must say how to finish setup:\n%s", out)
	}
	var value string
	for _, line := range strings.Split(run(0, "setup-token", "-config", cfg), "\n") {
		if len(line) == 43 && !strings.Contains(line, " ") {
			value = line
		}
	}
	if value == "" {
		t.Fatal("no setup token was printed")
	}
	create := func() int {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"token": value, "username": "root", "email": "root@example.com", "password": "fixture violet kettle harbor 52"})
		req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/api/auth/setup", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://"+addr)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if code := create(); code >= 300 {
		t.Fatalf("setup: HTTP %d", code)
	}

	// A restart keeps the account and leaves setup closed.
	run(0, "down", "-config", cfg)
	if out = up(); strings.Contains(out, "no administrator") {
		t.Fatalf("setup must stay complete:\n%s", out)
	}
	if code := create(); code < 400 {
		t.Fatalf("setup reopened: HTTP %d", code)
	}
	if out = run(0, "doctor", "-config", cfg, "-addr", ""); !strings.Contains(out, "setup is complete") {
		t.Fatal(out)
	}
	run(1, "setup-token", "-config", cfg)
	written, err := os.ReadFile(filepath.Join(dir, "consize.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{value, os.Getenv(setup.DefaultAdminTokenEnv), os.Getenv(setup.IdentityKeyEnv)} {
		if strings.Contains(string(written)+string(raw), private) {
			t.Error("a secret was written to the log or the configuration")
		}
	}
}
