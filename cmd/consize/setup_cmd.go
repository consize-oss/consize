package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/consize-oss/consize/internal/setup"
)

// Exit codes are stable so scripts can tell failure classes apart.
const (
	exitDiagnosticsFailed = 3
	exitUsage             = 2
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
	clusterID := fs.String("cluster-id", "local", "Stable identity recorded for this cluster")
	prom := fs.String("prometheus-url", setup.DefaultPrometheusURL, "Prometheus base URL")
	auth := fs.Bool("auth", false, "Enable bearer-token API authentication (token read from "+setup.DefaultAdminTokenEnv+")")
	force := fs.Bool("force", false, "Replace a different existing configuration (a .bak copy is kept)")
	asJSON := fs.Bool("json", false, "Machine-readable output")
	if err := fs.Parse(args); err != nil {
		return exitError{exitUsage, err.Error()}
	}
	res, err := setup.Init(setup.InitOptions{
		ConfigPath: *configPath, DataDir: *dataDir, Kubeconfig: *kubeconfig, KubeContext: *kubeContext,
		UseCurrentContext: *useCurrent, ClusterID: *clusterID, PrometheusURL: *prom, EnableAuth: *auth, Force: *force,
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
