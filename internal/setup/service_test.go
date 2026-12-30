package setup

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain lets the test binary double as a stand-in for `consize serve`, so
// the real detach, readiness and shutdown paths run without a built binary.
func TestMain(m *testing.M) {
	if mode := os.Getenv("CONSIZE_TEST_HELPER"); mode != "" && len(os.Args) > 1 && os.Args[1] == "serve" {
		os.Exit(helperServe(mode))
	}
	os.Exit(m.Run())
}

func helperServe(mode string) int {
	addr := ""
	for i, a := range os.Args {
		if a == "-addr" && i+1 < len(os.Args) {
			addr = os.Args[i+1]
		}
	}
	if mode == "crash" {
		os.Stderr.WriteString("error: startup failed: plugin invocation failed: unavailable\n")
		return 1
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		os.Stderr.WriteString("listen: " + err.Error() + "\n")
		return 1
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"status":"healthy"}`)) })
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	os.Stdout.WriteString("Consize API ready on http://" + addr + "\n")
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, os.Interrupt)
	<-sig
	if ms, _ := strconv.Atoi(os.Getenv("CONSIZE_TEST_SHUTDOWN_MS")); ms > 0 {
		time.Sleep(time.Duration(ms) * time.Millisecond)
	}
	os.Stdout.WriteString("shutdown complete\n")
	return 0
}

func startOpts(t *testing.T) (StartOptions, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	addr, err := FreePort()
	if err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfg, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	return StartOptions{ConfigPath: cfg, Addr: addr, Executable: exe, ReadyTimeout: 20 * time.Second}, cfg
}

func TestDetachedLifecycle(t *testing.T) {
	t.Setenv("CONSIZE_TEST_HELPER", "serve")
	opts, cfg := startOpts(t)
	ctx := context.Background()

	state, err := Start(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = Stop(ctx, cfg, 10*time.Second, true, nil) })

	st, err := InstanceStatus(ctx, cfg, nil)
	if err != nil || !st.Running || !st.Ready || st.PID != state.PID {
		t.Fatalf("status %+v %v", st, err)
	}
	if _, err := Start(ctx, opts); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("a second start must be refused: %v", err)
	}
	_, logPath, _ := RunPaths(cfg)
	if info, err := os.Stat(logPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("log file: %v %v", info, err)
	}

	if _, err := Stop(ctx, cfg, 10*time.Second, false, nil); err != nil {
		t.Fatal(err)
	}
	if processAlive(state.PID) {
		t.Fatal("process still alive after Stop")
	}
	if !strings.Contains(TailLog(logPath, 5), "shutdown complete") {
		t.Fatalf("shutdown was not graceful; log:\n%s", TailLog(logPath, 20))
	}
	st, _ = InstanceStatus(ctx, cfg, nil)
	if st.Running || st.Ready {
		t.Fatalf("status after stop: %+v", st)
	}
	if _, err := Stop(ctx, cfg, time.Second, false, nil); err == nil || !strings.HasPrefix(err.Error(), "not running") {
		t.Fatalf("stopping twice: %v", err)
	}
}

func TestStartReportsEarlyExitWithLogTail(t *testing.T) {
	t.Setenv("CONSIZE_TEST_HELPER", "crash")
	opts, cfg := startOpts(t)
	_, err := Start(context.Background(), opts)
	if err == nil || !strings.Contains(err.Error(), "exited before becoming ready") || !strings.Contains(err.Error(), "plugin invocation failed") {
		t.Fatalf("expected the failure and log tail, got %v", err)
	}
	pidPath, _, _ := RunPaths(cfg)
	if _, statErr := os.Stat(pidPath); !os.IsNotExist(statErr) {
		t.Fatal("a failed start must not leave a pid file")
	}
}

func TestStartRejectsUnusableAddresses(t *testing.T) {
	t.Setenv("CONSIZE_TEST_HELPER", "serve")
	opts, _ := startOpts(t)
	bad := opts
	bad.Addr = "127.0.0.1:0"
	if _, err := Start(context.Background(), bad); err == nil || !strings.Contains(err.Error(), "concrete -addr") {
		t.Fatalf("%v", err)
	}
	ln, err := net.Listen("tcp", opts.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, err := Start(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("port collision must be reported before spawning: %v", err)
	}
}

func TestStopDoesNotKillAnUnrelatedProcess(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Skip("sleep unavailable")
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	_, cfg := startOpts(t)
	pidPath, logPath, _ := RunPaths(cfg)
	free, _ := FreePort()
	if err := writeRunState(pidPath, RunState{PID: cmd.Process.Pid, Addr: free, Config: cfg, Log: logPath, StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	_, err := Stop(context.Background(), cfg, time.Second, false, nil)
	if err == nil || !strings.Contains(err.Error(), "may belong to something else") {
		t.Fatalf("expected a refusal, got %v", err)
	}
	if !processAlive(cmd.Process.Pid) {
		t.Fatal("an unrelated process was signalled")
	}
}

func TestStopWaitsForGracefulShutdownAndNeverKills(t *testing.T) {
	t.Setenv("CONSIZE_TEST_HELPER", "serve")
	t.Setenv("CONSIZE_TEST_SHUTDOWN_MS", "1500")
	opts, cfg := startOpts(t)
	ctx := context.Background()
	state, err := Start(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = Stop(ctx, cfg, 15*time.Second, true, nil) })

	_, err = Stop(ctx, cfg, 200*time.Millisecond, false, nil)
	if err == nil || !strings.Contains(err.Error(), "was not killed") {
		t.Fatalf("expected a timeout that does not kill: %v", err)
	}
	// The slow worker finishes on its own and is not force-killed.
	deadline := time.Now().Add(10 * time.Second)
	for processAlive(state.PID) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	_, logPath, _ := RunPaths(cfg)
	if processAlive(state.PID) || !strings.Contains(TailLog(logPath, 5), "shutdown complete") {
		t.Fatalf("worker did not finish gracefully:\n%s", TailLog(logPath, 20))
	}
}

func TestStatusIgnoresStalePidFile(t *testing.T) {
	_, cfg := startOpts(t)
	pidPath, logPath, _ := RunPaths(cfg)
	cmd := exec.Command("true")
	_ = cmd.Run()
	if err := writeRunState(pidPath, RunState{PID: cmd.Process.Pid, Addr: "127.0.0.1:1", Config: cfg, Log: logPath, StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	st, err := InstanceStatus(context.Background(), cfg, nil)
	if err != nil || st.Running || !strings.Contains(st.Detail, "exited") {
		t.Fatalf("%+v %v", st, err)
	}
}

func TestTailLog(t *testing.T) {
	p := filepath.Join(t.TempDir(), "log")
	if err := os.WriteFile(p, []byte("a\nb\nc\nd\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := TailLog(p, 2); got != "c\nd" {
		t.Fatalf("%q", got)
	}
	if TailLog(filepath.Join(t.TempDir(), "missing"), 3) != "" {
		t.Fatal("missing log must yield empty output")
	}
}
