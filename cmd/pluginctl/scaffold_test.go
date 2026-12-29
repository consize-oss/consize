package main

import (
	"encoding/json"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"testing"

	"github.com/consize-oss/consize/pkg/plugin"
)

func TestScaffoldCreatesValidPublicPluginProject(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new-plugin")
	if err := scaffold(dir, "example.com/team/metrics", "team.metrics", "Team Metrics"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"go.mod", "main.go", "plugin.go", "plugin_test.go", "README.md", "manifest.json", ".gitignore"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("missing generated file %s: %v", name, err)
		}
	}
	for _, name := range []string{"main.go", "plugin.go", "plugin_test.go"} {
		if _, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, name), nil, parser.AllErrors); err != nil {
			t.Errorf("generated %s is not valid Go: %v", name, err)
		}
	}
	var manifest plugin.Manifest
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &manifest); err != nil {
		t.Fatal(err)
	}
	if err := plugin.ValidateRuntimeManifest(manifest); err != nil {
		t.Fatalf("generated manifest is invalid: %v", err)
	}
}

func TestScaffoldNeverOverwritesExistingDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "existing")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(marker, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := scaffold(dir, "example.com/plugin", "team.plugin", "Plugin"); err == nil {
		t.Fatal("expected existing destination to be rejected")
	}
	b, err := os.ReadFile(marker)
	if err != nil || string(b) != "keep" {
		t.Fatalf("existing contents changed: %q, %v", b, err)
	}
}

func TestScaffoldRejectsInvalidInputsBeforeCreatingDirectory(t *testing.T) {
	for _, tc := range []struct{ module, id string }{{"example.com/plugin", "../escape"}, {"example.com//plugin", "ok"}, {"not-a-domain/plugin", "ok"}} {
		dir := filepath.Join(t.TempDir(), "new")
		if err := scaffold(dir, tc.module, tc.id, "name"); err == nil {
			t.Errorf("accepted invalid module=%q id=%q", tc.module, tc.id)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("invalid input created directory: %v", err)
		}
	}
}
