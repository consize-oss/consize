package setup

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// RunState is persisted next to the configuration while a detached instance runs.
type RunState struct {
	PID       int       `json:"pid"`
	Addr      string    `json:"addr"`
	Config    string    `json:"config"`
	Log       string    `json:"log"`
	StartedAt time.Time `json:"started_at"`
}

// RunPaths returns the pid and log files that belong to a configuration.
func RunPaths(configPath string) (pid, log string, err error) {
	abs, err := filepath.Abs(configPath)
	if err != nil {
		return "", "", err
	}
	dir := filepath.Dir(abs)
	return filepath.Join(dir, "consize.pid"), filepath.Join(dir, "consize.log"), nil
}

// StartOptions describes a detached start.
type StartOptions struct {
	ConfigPath string
	Addr       string
	// Executable is the binary to run; defaults to the current executable.
	Executable   string
	ReadyTimeout time.Duration
	HTTPClient   *http.Client
}

// Start launches `serve` in its own session, waits until the API reports
// healthy, and records its pid. It fails, with the log tail, if the process
// exits first, and never leaves a half-started process behind.
func Start(ctx context.Context, opts StartOptions) (RunState, error) {
	if opts.ReadyTimeout <= 0 {
		opts.ReadyTimeout = 60 * time.Second
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: 2 * time.Second}
	}
	if opts.Executable == "" {
		exe, err := os.Executable()
		if err != nil {
			return RunState{}, err
		}
		opts.Executable = exe
	}
	configPath, err := filepath.Abs(opts.ConfigPath)
	if err != nil {
		return RunState{}, err
	}
	if _, port, err := net.SplitHostPort(opts.Addr); err != nil || port == "0" || port == "" {
		return RunState{}, fmt.Errorf("a concrete -addr such as 127.0.0.1:8080 is required (got %q)", opts.Addr)
	}
	pidPath, logPath, err := RunPaths(configPath)
	if err != nil {
		return RunState{}, err
	}
	if existing, err := readRunState(pidPath); err == nil {
		if processAlive(existing.PID) {
			return existing, fmt.Errorf("already running (pid %d on %s); stop it with `consize down`", existing.PID, existing.Addr)
		}
		_ = os.Remove(pidPath) // stale record from a crashed run
	}
	if err := CheckListen(opts.Addr); err != nil {
		return RunState{}, err
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return RunState{}, fmt.Errorf("open log: %w", err)
	}
	defer logFile.Close()
	cmd := exec.Command(opts.Executable, "serve", "-config", configPath, "-addr", opts.Addr)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return RunState{}, fmt.Errorf("start: %w", err)
	}
	state := RunState{PID: cmd.Process.Pid, Addr: opts.Addr, Config: configPath, Log: logPath, StartedAt: time.Now().UTC()}
	if err := writeRunState(pidPath, state); err != nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		return RunState{}, err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	deadline := time.NewTimer(opts.ReadyTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-exited:
			_ = os.Remove(pidPath)
			return RunState{}, fmt.Errorf("process exited before becoming ready; last log lines:\n%s", indent(TailLog(logPath, 15)))
		case <-ctx.Done():
			stopProcess(cmd.Process.Pid)
			_ = os.Remove(pidPath)
			return RunState{}, ctx.Err()
		case <-deadline.C:
			stopProcess(cmd.Process.Pid)
			_ = os.Remove(pidPath)
			return RunState{}, fmt.Errorf("not ready after %s; last log lines:\n%s", opts.ReadyTimeout, indent(TailLog(logPath, 15)))
		case <-tick.C:
			if probeHealth(ctx, opts.HTTPClient, opts.Addr) == nil {
				return state, nil
			}
		}
	}
}

// StatusReport describes a detached instance.
type StatusReport struct {
	Running bool      `json:"running"`
	Ready   bool      `json:"ready"`
	PID     int       `json:"pid,omitempty"`
	Addr    string    `json:"addr,omitempty"`
	URL     string    `json:"url,omitempty"`
	Since   time.Time `json:"started_at,omitempty"`
	Detail  string    `json:"detail"`
}

// InstanceStatus inspects the recorded instance without changing it.
func InstanceStatus(ctx context.Context, configPath string, client *http.Client) (StatusReport, error) {
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}
	pidPath, _, err := RunPaths(configPath)
	if err != nil {
		return StatusReport{}, err
	}
	state, err := readRunState(pidPath)
	if errors.Is(err, os.ErrNotExist) {
		return StatusReport{Detail: "not running (no detached instance recorded for this configuration)"}, nil
	}
	if err != nil {
		return StatusReport{}, fmt.Errorf("read %s: %w", pidPath, err)
	}
	r := StatusReport{PID: state.PID, Addr: state.Addr, URL: "http://" + state.Addr, Since: state.StartedAt}
	if !processAlive(state.PID) {
		r.Detail = "not running (recorded process has exited; run `consize logs` to see why)"
		return r, nil
	}
	r.Running = true
	if err := probeHealth(ctx, client, state.Addr); err != nil {
		r.Detail = "running but not healthy: " + err.Error()
		return r, nil
	}
	r.Ready, r.Detail = true, "running and healthy"
	return r, nil
}

// Stop sends SIGTERM and waits for a graceful exit, so durable work is kept.
// It never escalates to SIGKILL. Because pids can be reused, it refuses to
// signal a live process that does not answer on the recorded address unless
// force is set.
func Stop(ctx context.Context, configPath string, timeout time.Duration, force bool, client *http.Client) (RunState, error) {
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}
	pidPath, _, err := RunPaths(configPath)
	if err != nil {
		return RunState{}, err
	}
	state, err := readRunState(pidPath)
	if errors.Is(err, os.ErrNotExist) {
		return RunState{}, errors.New("not running (no detached instance recorded for this configuration)")
	}
	if err != nil {
		return RunState{}, err
	}
	if !processAlive(state.PID) {
		_ = os.Remove(pidPath)
		return state, nil
	}
	if !force && probeHealth(ctx, client, state.Addr) != nil {
		return state, fmt.Errorf("process %d is alive but does not answer on %s; not signalling it because the pid may belong to something else (use -force to override)", state.PID, state.Addr)
	}
	if err := syscall.Kill(state.PID, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return state, fmt.Errorf("signal process %d: %w", state.PID, err)
	}
	deadline := time.Now().Add(timeout)
	for processAlive(state.PID) {
		if time.Now().After(deadline) {
			return state, fmt.Errorf("process %d is still shutting down after %s; it is finishing durable work, so it was not killed. Check `consize logs` and retry", state.PID, timeout)
		}
		select {
		case <-ctx.Done():
			return state, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	_ = os.Remove(pidPath)
	return state, nil
}

func stopProcess(pid int) { _ = syscall.Kill(pid, syscall.SIGTERM) }

// TailLog returns the last n lines of a file; a missing file yields "".
func TailLog(path string, n int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	var ring []string
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 1<<20)
	for scanner.Scan() {
		ring = append(ring, scanner.Text())
		if len(ring) > n {
			ring = ring[1:]
		}
	}
	return strings.Join(ring, "\n")
}

// FollowLog streams appended lines until ctx ends.
func FollowLog(ctx context.Context, path string, w io.Writer) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	for {
		if _, err := io.Copy(w, f); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func probeHealth(ctx context.Context, client *http.Client, addr string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/api/health", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health endpoint returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func readRunState(path string) (RunState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return RunState{}, err
	}
	var s RunState
	if err := json.Unmarshal(data, &s); err != nil || s.PID == 0 {
		return RunState{}, errors.New("pid file is corrupt; remove " + path)
	}
	return s, nil
}

func writeRunState(path string, s RunState) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(data, '\n'))
}

func indent(s string) string {
	if s == "" {
		return "  (log is empty)"
	}
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = "  " + lines[i]
	}
	return strings.Join(lines, "\n")
}

// FreePort returns an available loopback address (used by tests and tooling).
func FreePort() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer ln.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	if _, err := strconv.Atoi(port); err != nil {
		return "", err
	}
	return "127.0.0.1:" + port, nil
}
