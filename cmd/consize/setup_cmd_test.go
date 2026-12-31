package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestServeReportsPortCollisionClearly(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = serveHTTP(ctx, "", ln.Addr().String(), "", "", false)
	if err == nil || !strings.Contains(err.Error(), "already in use") || !strings.Contains(err.Error(), "-addr") {
		t.Fatalf("expected an actionable port collision error, got %v", err)
	}
}

func TestExitCodesDistinguishFailureClasses(t *testing.T) {
	dir := t.TempDir()
	if code := exitCode(runInit([]string{"-no-such-flag"})); code != exitUsage {
		t.Fatalf("usage error exit code %d", code)
	}
	missing := filepath.Join(dir, "absent.json")
	err := runDoctor(context.Background(), []string{"-config", missing, "-addr", ""})
	if code := exitCode(err); code != exitDiagnosticsFailed {
		t.Fatalf("failed diagnostics exit code %d (%v)", code, err)
	}
	if code := exitCode(errors.New("other")); code != 1 {
		t.Fatalf("generic failure exit code %d", code)
	}
}

func TestInitThenDoctorHasNoSeededState(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	data := filepath.Join(dir, "data")
	args := []string{"-config", cfg, "-data-dir", data, "-kubeconfig", filepath.Join(dir, "none"), "-json"}
	for i := 0; i < 2; i++ {
		if err := runInit(args); err != nil {
			t.Fatalf("run %d: %v", i+1, err)
		}
	}
	entries, err := os.ReadDir(data)
	if err != nil || len(entries) != 0 {
		t.Fatalf("clean install must not contain state: %v %v", entries, err)
	}
}
