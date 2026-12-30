package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/consize-oss/consize/internal/setup"
)

// TestMain lets the test binary act as the consize CLI (and as the detached
// `serve` child it spawns), so the clean-install flow runs the real code paths.
func TestMain(m *testing.M) {
	if os.Getenv("CONSIZE_TEST_AS_CLI") == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

func cli(t *testing.T, dir string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CONSIZE_TEST_AS_CLI=1")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("run %v: %v", args, err)
	}
	return out.String(), code
}

func fakePrometheus(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/-/ready" {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/query_range") {
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[1,"1"],[2,"1"]]}]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"3"]}]}}`))
	}))
}

func TestCleanInstallLifecycle(t *testing.T) {
	prom := fakePrometheus(t)
	defer prom.Close()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "cfg", "config.json")
	data := filepath.Join(dir, "data")
	addr, err := setup.FreePort()
	if err != nil {
		t.Fatal(err)
	}

	// 1. A clean machine: nothing exists yet.
	if out, code := cli(t, dir, "init", "-config", cfg, "-data-dir", data, "-kubeconfig", filepath.Join(dir, "none"), "-prometheus-url", prom.URL); code != 0 {
		t.Fatalf("init: %d\n%s", code, out)
	}
	if out, code := cli(t, dir, "init", "-config", cfg, "-data-dir", data, "-kubeconfig", filepath.Join(dir, "none"), "-prometheus-url", prom.URL); code != 0 || !strings.Contains(out, "(unchanged)") {
		t.Fatalf("init must be idempotent: %d\n%s", code, out)
	}

	// 2. Machine-readable diagnostics pass.
	out, code := cli(t, dir, "doctor", "-config", cfg, "-addr", addr, "-json")
	if code != 0 {
		t.Fatalf("doctor: %d\n%s", code, out)
	}
	var report setup.Report
	if err := json.Unmarshal([]byte(out[:strings.LastIndex(out, "}")+1]), &report); err != nil || !report.OK || report.SchemaVersion != setup.SchemaVersion {
		t.Fatalf("doctor report: %v\n%s", err, out)
	}

	// 3. Start detached: waits for real readiness and prints the URL.
	out, code = cli(t, dir, "up", "-config", cfg, "-addr", addr, "-detach")
	if code != 0 || !strings.Contains(out, "Consize API ready on http://"+addr) {
		t.Fatalf("up: %d\n%s", code, out)
	}
	stopped := false
	defer func() {
		if !stopped {
			cli(t, dir, "down", "-config", cfg, "-force")
		}
	}()
	if out, code = cli(t, dir, "up", "-config", cfg, "-addr", addr, "-detach"); code != 0 || !strings.Contains(out, "already running") {
		t.Fatalf("a second up must be a no-op: %d\n%s", code, out)
	}
	if out, code = cli(t, dir, "status", "-config", cfg); code != 0 || !strings.Contains(out, "healthy") {
		t.Fatalf("status: %d\n%s", code, out)
	}

	// 4. A clean installation contains no seeded operational state. The audit log
	// may hold only the plugin runtime's own startup events, never actions,
	// recommendations or approvals.
	for _, endpoint := range []string{"resources", "actions", "jobs", "audit"} {
		resp, err := http.Get("http://" + addr + "/api/" + endpoint)
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]json.RawMessage
		_ = json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		for key, raw := range body {
			s := strings.TrimSpace(string(raw))
			if !strings.HasPrefix(s, "[") || s == "[]" {
				continue
			}
			if endpoint != "audit" || key != "events" {
				t.Fatalf("seeded %s.%s: %s", endpoint, key, s)
			}
			var events []struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(raw, &events); err != nil {
				t.Fatal(err)
			}
			for _, e := range events {
				if !strings.HasPrefix(e.Type, "plugin.runtime.") {
					t.Fatalf("unexpected pre-existing audit event %q", e.Type)
				}
			}
		}
	}

	// 5. A port collision is distinguishable and does not disturb the running instance.
	if out, code = cli(t, dir, "doctor", "-config", cfg, "-addr", addr); code != exitDiagnosticsFailed || !strings.Contains(out, "already in use") {
		t.Fatalf("doctor on a busy port: %d\n%s", code, out)
	}

	// 6. Graceful stop, then restart over the same durable state.
	if out, code = cli(t, dir, "down", "-config", cfg); code != 0 || !strings.Contains(out, "durable state was preserved") {
		t.Fatalf("down: %d\n%s", code, out)
	}
	stopped = true
	if _, code = cli(t, dir, "status", "-config", cfg); code != exitNotRunning {
		t.Fatalf("status after down: %d", code)
	}
	statePath := filepath.Join(data, "state.json")
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("durable state missing after shutdown: %v", err)
	}

	// 7. Backup, reset and restore are separate, explicit operations.
	backup := filepath.Join(dir, "backup.json")
	if out, code = cli(t, dir, "storage", "backup", "-state", statePath, "-backup", backup); code != 0 {
		t.Fatalf("backup: %d\n%s", code, out)
	}
	if _, err := os.Stat(backup + ".sha256"); err != nil {
		t.Fatalf("backup checksum missing: %v", err)
	}
	if out, code = cli(t, dir, "storage", "reset", "-state", statePath); code == 0 || !strings.Contains(out, "ERASE LOCAL STATE") {
		t.Fatalf("reset must demand confirmation: %d\n%s", code, out)
	}
	if out, code = cli(t, dir, "storage", "reset", "-state", statePath, "-confirm", "ERASE LOCAL STATE"); code != 0 || !strings.Contains(out, "previous_state_archive") {
		t.Fatalf("reset: %d\n%s", code, out)
	}
	if out, code = cli(t, dir, "storage", "restore", "-state", statePath, "-backup", backup); code != 0 {
		t.Fatalf("restore: %d\n%s", code, out)
	}
	if out, code = cli(t, dir, "up", "-config", cfg, "-addr", addr, "-detach"); code != 0 {
		t.Fatalf("restart after restore: %d\n%s", code, out)
	}
	if out, code = cli(t, dir, "down", "-config", cfg); code != 0 {
		t.Fatalf("final down: %d\n%s", code, out)
	}
}
