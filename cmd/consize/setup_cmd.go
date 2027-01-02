package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/consize-oss/consize/internal/config"
	"github.com/consize-oss/consize/internal/setup"
)

// Exit codes are stable so scripts can tell failure classes apart.
const (
	exitUsage             = 2
	exitDiagnosticsFailed = 3 // a check, or an unhealthy/blocked state, failed
	exitNotRunning        = 4
)

type exitError struct {
	code int
	msg  string
}

func (e exitError) Error() string { return e.msg }

func runInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	configPath := fs.String("config", filepath.Join(".consize", "config.json"), "Where to write the configuration")
	dataDir := fs.String("data-dir", ".consize", "Directory for local state (created with mode 0700)")
	kubeconfig := fs.String("kubeconfig", "", "Absolute kubeconfig path (default: $KUBECONFIG or ~/.kube/config)")
	kubeContext := fs.String("kube-context", "", "Kubernetes context to use; never defaulted silently")
	useCurrent := fs.Bool("use-current-context", false, "Confirm that the kubeconfig current-context may be used")
	namespaces := fs.String("namespaces", "", "Comma-separated namespaces to discover (default: all)")
	clusterID := fs.String("cluster-id", "local", "Stable identity recorded for this cluster")
	prom := fs.String("prometheus-url", setup.DefaultPrometheusURL, "Prometheus base URL")
	auth := fs.Bool("auth", false, "Turn on accounts and API tokens; secrets are read from the environment")
	force := fs.Bool("force", false, "Replace a different existing configuration (a .bak copy is kept)")
	asJSON := fs.Bool("json", false, "Machine-readable output")
	if err := fs.Parse(args); err != nil {
		return exitError{exitUsage, err.Error()}
	}
	res, err := setup.Init(setup.InitOptions{
		ConfigPath: *configPath, DataDir: *dataDir, Kubeconfig: *kubeconfig, KubeContext: *kubeContext,
		UseCurrentContext: *useCurrent, ClusterID: *clusterID, Namespaces: splitList(*namespaces), PrometheusURL: *prom, EnableAuth: *auth, Force: *force,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(res)
	}
	fmt.Printf("config:     %s (%s)\n", res.ConfigPath, res.ConfigStatus)
	fmt.Printf("data dir:   %s (%s)\n", res.DataDir, res.DataDirStatus)
	fmt.Printf("kubernetes: %s\n", res.Kubernetes)
	if res.Mode != "" {
		fmt.Printf("mode:       %s\n", setup.DescribeMode(res.Mode))
	}
	for _, n := range res.Notes {
		fmt.Println("note:", n)
	}
	fmt.Println("\nNext steps:")
	for i, s := range res.NextSteps {
		fmt.Printf("  %d. %s\n", i+1, s)
	}
	return nil
}

func runDoctor(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	configPath := fs.String("config", filepath.Join(".consize", "config.json"), "Path to the Consize configuration")
	addr := fs.String("addr", "127.0.0.1:8080", "API address to check for availability (empty to skip)")
	timeout := fs.Duration("timeout", 10*time.Second, "Timeout for each networked check")
	asJSON := fs.Bool("json", false, "Machine-readable output")
	if err := fs.Parse(args); err != nil {
		return exitError{exitUsage, err.Error()}
	}
	report := setup.Doctor(ctx, setup.DoctorOptions{ConfigPath: *configPath, Addr: *addr, Timeout: *timeout})
	if *asJSON {
		if err := printJSON(report); err != nil {
			return err
		}
	} else {
		printReport(report)
	}
	if !report.OK {
		return exitError{exitDiagnosticsFailed, fmt.Sprintf("%d check(s) failed: %s", len(report.Failed()), strings.Join(report.Failed(), ", "))}
	}
	return nil
}

func printReport(r setup.Report) {
	marks := map[setup.Status]string{setup.Pass: "PASS", setup.Warn: "WARN", setup.Fail: "FAIL", setup.Skip: "SKIP"}
	for _, c := range r.Checks {
		fmt.Printf("[%s] %-10s %s\n", marks[c.Status], c.Layer, c.Message)
		if c.Remedy != "" && c.Status != setup.Pass {
			fmt.Printf("       fix: %s\n", c.Remedy)
		}
	}
	fmt.Println("\nWorkflow stages:")
	for _, s := range r.Stages {
		line := fmt.Sprintf("  %-16s %s", s.Name, s.State)
		if s.Reason != "" {
			line += " (" + s.Reason + ")"
		}
		fmt.Println(line)
	}
}

// exitCode maps an error to a process exit status.
func exitCode(err error) int {
	var ee exitError
	if errors.As(err, &ee) {
		return ee.code
	}
	return 1
}

func defaultConfigPath() string { return filepath.Join(".consize", "config.json") }

func runUp(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	configPath := fs.String("config", defaultConfigPath(), "Path to the Consize configuration")
	addr := fs.String("addr", "127.0.0.1:8080", "API listen address")
	detach := fs.Bool("detach", false, "Run in the background; logs go to consize.log next to the config")
	skip := fs.Bool("skip-doctor", false, "Skip preflight diagnostics (not recommended)")
	timeout := fs.Duration("timeout", 60*time.Second, "How long to wait for the API to become healthy when detached")
	if err := fs.Parse(args); err != nil {
		return exitError{exitUsage, err.Error()}
	}
	if *detach {
		if st, err := setup.InstanceStatus(ctx, *configPath, nil); err == nil && st.Running {
			fmt.Printf("already running (pid %d) on %s; use `consize status` or `consize down`\n", st.PID, st.URL)
			return nil
		}
	}
	if !*skip {
		report := setup.Doctor(ctx, setup.DoctorOptions{ConfigPath: *configPath, Addr: *addr})
		if !report.OK {
			printReport(report)
			return exitError{exitDiagnosticsFailed, fmt.Sprintf("preflight failed (%s); fix the failures above or pass -skip-doctor", strings.Join(report.Failed(), ", "))}
		}
		for _, c := range report.Checks {
			if c.Status == setup.Warn {
				fmt.Fprintf(os.Stderr, "warning: %s\n", c.Message)
			}
		}
	}
	accounts := false
	if cfg, err := config.LoadBootstrap(*configPath); err == nil {
		accounts = cfg.Auth.Enabled
		fmt.Printf("mode:   %s\n", setup.DescribeMode(setup.Mode(accounts)))
	}
	if !*detach {
		return serveHTTP(ctx, *configPath, *addr, "", "", false)
	}
	state, err := setup.Start(ctx, setup.StartOptions{ConfigPath: *configPath, Addr: *addr, ReadyTimeout: *timeout})
	if err != nil {
		return err
	}
	fmt.Printf("Consize API ready on http://%s (pid %d)\n", state.Addr, state.PID)
	fmt.Printf("logs:   consize logs -config %s\nstatus: consize status -config %s\nstop:   consize down -config %s\n", *configPath, *configPath, *configPath)
	fmt.Printf("frontend: CONSIZE_API_URL=http://%s npm run dev (in ui/)\n", state.Addr)
	if accounts {
		if required, err := setup.SetupRequired(ctx, "http://"+state.Addr, nil); err != nil {
			fmt.Fprintln(os.Stderr, "warning: could not check whether setup is complete; run `consize doctor`")
		} else if required {
			fmt.Printf("setup:  there is no administrator yet; run consize setup-token -config %s\n", *configPath)
		}
	}
	return nil
}

func runDown(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("down", flag.ContinueOnError)
	configPath := fs.String("config", defaultConfigPath(), "Path to the Consize configuration")
	timeout := fs.Duration("timeout", 60*time.Second, "How long to wait for graceful shutdown")
	force := fs.Bool("force", false, "Signal the recorded pid even if it does not answer on its address")
	if err := fs.Parse(args); err != nil {
		return exitError{exitUsage, err.Error()}
	}
	state, err := setup.Stop(ctx, *configPath, *timeout, *force, nil)
	if err != nil {
		if strings.HasPrefix(err.Error(), "not running") {
			return exitError{exitNotRunning, err.Error()}
		}
		return err
	}
	fmt.Printf("stopped pid %d; durable state was preserved\n", state.PID)
	return nil
}

func runStatus(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	configPath := fs.String("config", defaultConfigPath(), "Path to the Consize configuration")
	asJSON := fs.Bool("json", false, "Machine-readable output")
	if err := fs.Parse(args); err != nil {
		return exitError{exitUsage, err.Error()}
	}
	report, err := setup.InstanceStatus(ctx, *configPath, nil)
	if err != nil {
		return err
	}
	if *asJSON {
		if err := printJSON(report); err != nil {
			return err
		}
	} else {
		fmt.Println(report.Detail)
		if report.PID != 0 {
			fmt.Printf("pid %d  %s  since %s\n", report.PID, report.URL, report.Since.Local().Format(time.RFC3339))
		}
	}
	switch {
	case report.Ready:
		return nil
	case report.Running:
		return exitError{exitDiagnosticsFailed, "instance is running but not healthy"}
	}
	return exitError{exitNotRunning, "instance is not running"}
}

func runLogs(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	configPath := fs.String("config", defaultConfigPath(), "Path to the Consize configuration")
	lines := fs.Int("n", 50, "Number of trailing lines to show")
	follow := fs.Bool("f", false, "Follow new output until interrupted")
	if err := fs.Parse(args); err != nil {
		return exitError{exitUsage, err.Error()}
	}
	_, logPath, err := setup.RunPaths(*configPath)
	if err != nil {
		return err
	}
	if _, err := os.Stat(logPath); err != nil {
		return fmt.Errorf("no log at %s; logs exist only for instances started with `consize up -detach`", logPath)
	}
	if out := setup.TailLog(logPath, *lines); out != "" {
		fmt.Println(out)
	}
	if *follow {
		fctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		return setup.FollowLog(fctx, logPath, os.Stdout)
	}
	return nil
}

func runFirstRun(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("first-run", flag.ContinueOnError)
	configPath := fs.String("config", defaultConfigPath(), "Path to the Consize configuration (used to find the auth token variable)")
	addr := fs.String("addr", "127.0.0.1:8080", "Address of the running API")
	tokenEnv := fs.String("token-env", "", "Environment variable holding an admin token (default: taken from the config when auth is enabled)")
	maxResources := fs.Int("max", 3, "Maximum number of resources to request evidence for")
	wait := fs.Duration("wait", 90*time.Second, "How long to wait for each collection")
	asJSON := fs.Bool("json", false, "Machine-readable output")
	if err := fs.Parse(args); err != nil {
		return exitError{exitUsage, err.Error()}
	}
	envName := *tokenEnv
	if envName == "" {
		if cfg, err := config.LoadBootstrap(*configPath); err == nil && cfg.Auth.Enabled && len(cfg.Auth.Tokens) > 0 {
			envName = cfg.Auth.Tokens[0].TokenEnv
		}
	}
	bearer := ""
	if envName != "" {
		if bearer = os.Getenv(envName); bearer == "" {
			return fmt.Errorf("environment variable %s is not set", envName)
		}
	}
	report, err := setup.FirstRun(ctx, setup.FirstRunOptions{BaseURL: "http://" + *addr, Token: bearer, MaxResources: *maxResources, Wait: *wait})
	if err != nil {
		return err
	}
	if *asJSON {
		if err := printJSON(report); err != nil {
			return err
		}
	} else {
		fmt.Println(report.Summary)
		for _, p := range report.Providers {
			fmt.Printf("  provider %-22s %d resource(s)%s\n", p.PluginID, p.Count, map[bool]string{true: "", false: "  (scan incomplete: " + p.ErrorCode + ")"}[p.Complete])
		}
		for _, r := range report.Resources {
			fmt.Printf("  %-28s %-10s %s\n", r.Name, r.Collection, r.Detail)
		}
		for _, n := range report.Next {
			fmt.Println("next:", n)
		}
		if report.SetupRequired {
			fmt.Printf("next: create the first administrator with consize setup-token -config %s\n", *configPath)
		}
	}
	if report.State == "blocked" || report.State == "nothing_discovered" {
		return exitError{exitDiagnosticsFailed, "first run is " + report.State}
	}
	return nil
}

func splitList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}
