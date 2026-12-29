package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var scaffoldID = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,63}$`)
var modulePart = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)

func scaffold(dir, module, id, name string) error {
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(module) == "" || strings.TrimSpace(id) == "" {
		return errors.New("init requires --dir, --module, and --id")
	}
	if !scaffoldID.MatchString(id) {
		return errors.New("plugin ID must start with a lowercase letter and contain only lowercase letters, digits, dot, underscore, or hyphen")
	}
	if !validModulePath(module) {
		return errors.New("module path must contain valid slash-separated Go module path segments")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = id
	}
	if len(name) > 160 || strings.ContainsAny(name, "\r\n\x00") {
		return errors.New("display name must be at most 160 characters and contain no line breaks")
	}
	dir = filepath.Clean(dir)
	if err := os.Mkdir(dir, 0o755); err != nil {
		return fmt.Errorf("create project directory: %w", err)
	}
	created := make([]string, 0, 7)
	complete := false
	defer func() {
		if complete {
			return
		}
		for _, path := range created {
			_ = os.Remove(path)
		}
		_ = os.Remove(dir)
	}()
	files := map[string]string{
		"go.mod": scaffoldGoMod(module), "main.go": scaffoldMain,
		"plugin.go": scaffoldPlugin(id, name), "plugin_test.go": scaffoldTest,
		"README.md": scaffoldReadme(id, module), "manifest.json": scaffoldManifest(id, name),
		".gitignore": "plugin\n",
	}
	for path, contents := range files {
		file, err := os.OpenFile(filepath.Join(dir, path), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return fmt.Errorf("create %s: %w", path, err)
		}
		created = append(created, file.Name())
		_, writeErr := io.WriteString(file, contents)
		if writeErr == nil {
			writeErr = file.Sync()
		}
		closeErr := file.Close()
		if writeErr != nil {
			return fmt.Errorf("write %s: %w", path, writeErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close %s: %w", path, closeErr)
		}
	}
	complete = true
	fmt.Fprintf(os.Stdout, "created plugin project in %s\n", dir)
	fmt.Fprintln(os.Stdout, "next: cd into the directory, run go mod tidy, then go test ./...")
	return nil
}

func validModulePath(path string) bool {
	if len(path) < 3 || len(path) > 255 || strings.ContainsAny(path, "\\\r\n\x00") {
		return false
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." || !modulePart.MatchString(part) {
			return false
		}
	}
	return strings.Contains(path, ".")
}

func scaffoldGoMod(module string) string {
	return fmt.Sprintf("module %s\n\ngo 1.26.0\n\nrequire github.com/consize-oss/consize v0.3.0-alpha\n", module)
}

const scaffoldMain = `package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/plugin/marketplace"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "-manifest" {
		if err := json.NewEncoder(os.Stdout).Encode(NewPlugin().Manifest()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if err := marketplace.ServeOnce(context.Background(), os.Stdin, os.Stdout, func(json.RawMessage) (plugin.Plugin, error) {
		return NewPlugin(), nil
	}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
`

func scaffoldPlugin(id, name string) string {
	return fmt.Sprintf(`package main

import (
	"context"
	"errors"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

// Plugin is a safe starter. It reports not-ready until a real metrics source is
// configured; replace the stub before publishing or enabling this package.
type Plugin struct{}

func NewPlugin() *Plugin { return &Plugin{} }
func (*Plugin) ID() string { return %q }
func (*Plugin) Manifest() plugin.Manifest {
	return plugin.Manifest{
		ID: %q, DisplayName: %q, Version: "0.1.0", Category: plugin.CategoryMetrics,
		SupportedResourceTypes: []string{resource.TypeKubernetesDeployment},
		Capabilities: []string{plugin.CapabilityMetricsRead},
		Runtime: &plugin.RuntimeManifest{
			SDKRange: ">=1.0.0 <2.0.0", CoreRange: ">=0.3.0-alpha <1.0.0",
			Provider: %q, ConfigurationVersion: "1", Distribution: "external",
			Capabilities: []plugin.CapabilityDescriptor{{Name: plugin.CapabilityMetricsRead, Version: "1.0.0", ResourceTypes: []string{resource.TypeKubernetesDeployment}, Providers: []string{resource.ProviderKubernetes}}},
		},
	}
}
func (*Plugin) Health(context.Context) plugin.Health {
	ready := false
	return plugin.Health{Status: "unavailable", Message: "configure a metrics source before enabling this plugin", Ready: &ready, CheckedAt: time.Now().UTC()}
}
func (*Plugin) ReadMetrics(context.Context, resource.Resource) (plugin.MetricsSnapshot, error) {
	return plugin.MetricsSnapshot{}, errors.New("metrics source is not configured")
}
func (*Plugin) ReadMetricsBetween(context.Context, resource.Resource, time.Time, time.Time) (plugin.MetricsSnapshot, error) {
	return plugin.MetricsSnapshot{}, errors.New("metrics source is not configured")
}
`, id, id, name, id)
}

const scaffoldTest = `package main

import (
	"testing"

	"github.com/consize-oss/consize/pkg/plugin/contracttest"
)

func TestPluginContract(t *testing.T) {
	contracttest.Test(t, contracttest.Suite{Plugin: NewPlugin()})
}
`

func scaffoldReadme(id, module string) string {
	return fmt.Sprintf(`# %s

Starter project for a Consize plugin. The generated implementation is deliberately
not ready: connect a real metrics source, add focused tests, and update the
manifest before building or publishing it.

## Develop

`+"```sh"+`
go mod tidy
go test ./...
go build -o plugin .
./plugin -manifest
`+"```"+`

The project uses the public Go APIs under `+"`github.com/consize-oss/consize/pkg/plugin`"+`
and `+"`pkg/resource`"+`. Do not import `+"`internal/`"+` packages. Keep credentials out of
plugin configuration and logs; use host-provided secret references.

The module path is `+"`%s`"+`. The generated plugin ID is `+"`%s`"+`. Runtime SDK and
core compatibility ranges are declared in `+"`manifest.json`"+` and `+"`plugin.go`"+`.
`, id, module, id)
}

func scaffoldManifest(id, name string) string {
	return fmt.Sprintf(`{
  "id": %q,
  "display_name": %q,
  "version": "0.1.0",
  "category": "metrics",
  "supported_resource_types": ["kubernetes.deployment"],
  "supported_action_types": [],
  "capabilities": ["metrics.read"],
  "can_mutate_infrastructure": false,
  "requires_approval": false,
  "runtime": {
    "sdk_range": ">=1.0.0 <2.0.0",
    "core_range": ">=0.3.0-alpha <1.0.0",
    "provider": %q,
    "configuration_version": "1",
    "distribution": "external",
    "capabilities": [{"name": "metrics.read", "version": "1.0.0", "resource_types": ["kubernetes.deployment"], "providers": ["kubernetes"]}]
  }
}
`, id, name, id)
}
