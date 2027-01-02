// Package setup implements first-run bootstrap and preflight diagnostics.
//
// It never creates operational data (resources, recommendations, audit
// history) and never writes secret values: credentials are referenced by
// environment-variable name only.
package setup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"k8s.io/client-go/tools/clientcmd"

	"github.com/consize-oss/consize/internal/config"
)

// DefaultAdminTokenEnv names the variable that must hold the API admin token.
const DefaultAdminTokenEnv = "CONSIZE_ADMIN_TOKEN"

// DefaultPrometheusURL is a loopback placeholder; init does not assume a real endpoint.
const DefaultPrometheusURL = "http://127.0.0.1:9090"

// InitOptions describes the configuration to generate. Zero values are safe.
type InitOptions struct {
	// ConfigPath is where the configuration is written.
	ConfigPath string
	// DataDir holds local state; it is created with owner-only permissions.
	DataDir string
	// Kubeconfig is an absolute path. Empty resolves $KUBECONFIG or ~/.kube/config.
	Kubeconfig string
	// KubeContext is the explicitly selected context.
	KubeContext string
	// UseCurrentContext confirms that the kubeconfig current-context may be used.
	UseCurrentContext bool
	// ClusterID is the stable identity recorded for this cluster.
	ClusterID string
	// PrometheusURL is the evidence source.
	PrometheusURL string
	// Namespaces limits Kubernetes discovery; empty means all namespaces.
	Namespaces []string
	// EnableAuth turns on accounts and API tokens. Secrets are read from the
	// environment. Without it Consize runs in developer mode: no sign-in, and
	// serve refuses any address that is not loopback.
	EnableAuth bool
	// Force replaces a differing existing configuration (after saving a .bak copy).
	Force bool
}

// InitResult reports what init did, for human and machine output.
type InitResult struct {
	SchemaVersion string   `json:"schema_version"`
	ConfigPath    string   `json:"config_path"`
	ConfigStatus  string   `json:"config_status"` // created | unchanged | kept_existing | replaced
	DataDir       string   `json:"data_dir"`
	DataDirStatus string   `json:"data_dir_status"` // created | existing
	Kubernetes    string   `json:"kubernetes"`      // enabled:<context> | disabled
	Mode          string   `json:"mode"`            // developer | accounts
	Notes         []string `json:"notes,omitempty"`
	NextSteps     []string `json:"next_steps"`
}

// Init writes a configuration skeleton and prepares the data directory.
// Repeated runs with the same options are no-ops.
func Init(opts InitOptions) (InitResult, error) {
	if opts.ConfigPath == "" {
		return InitResult{}, errors.New("config path is required")
	}
	if opts.DataDir == "" {
		return InitResult{}, errors.New("data directory is required")
	}
	if opts.PrometheusURL == "" {
		opts.PrometheusURL = DefaultPrometheusURL
	}
	if opts.ClusterID == "" {
		opts.ClusterID = "local"
	}
	dataDir, err := filepath.Abs(opts.DataDir)
	if err != nil {
		return InitResult{}, err
	}
	configPath, err := filepath.Abs(opts.ConfigPath)
	if err != nil {
		return InitResult{}, err
	}
	res := InitResult{SchemaVersion: SchemaVersion, ConfigPath: configPath, DataDir: dataDir, Mode: Mode(opts.EnableAuth)}

	kube, notes, err := resolveKubernetes(opts)
	if err != nil {
		return res, err
	}
	res.Notes = append(res.Notes, notes...)
	if kube["enabled"] == true {
		res.Kubernetes = "enabled:" + kube["context"].(string)
	} else {
		res.Kubernetes = "disabled"
	}

	data, err := renderConfig(opts, filepath.Join(dataDir, "state.json"), kube)
	if err != nil {
		return res, err
	}

	switch _, statErr := os.Stat(dataDir); {
	case statErr == nil:
		res.DataDirStatus = "existing"
		if info, _ := os.Stat(dataDir); info != nil && info.Mode().Perm()&0o077 != 0 {
			res.Notes = append(res.Notes, fmt.Sprintf("data directory %s is accessible by other users; run: chmod 700 %s", dataDir, dataDir))
		}
	case errors.Is(statErr, os.ErrNotExist):
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return res, fmt.Errorf("create data directory: %w", err)
		}
		res.DataDirStatus = "created"
	default:
		return res, fmt.Errorf("inspect data directory: %w", statErr)
	}

	existing, readErr := os.ReadFile(configPath)
	switch {
	case errors.Is(readErr, os.ErrNotExist):
		if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
			return res, fmt.Errorf("create config directory: %w", err)
		}
		if err := writeFileAtomic(configPath, data); err != nil {
			return res, err
		}
		res.ConfigStatus = "created"
	case readErr != nil:
		return res, fmt.Errorf("read existing configuration: %w", readErr)
	case bytes.Equal(existing, data):
		res.ConfigStatus = "unchanged"
	case opts.Force:
		if err := writeFileAtomic(configPath+".bak", existing); err != nil {
			return res, fmt.Errorf("back up existing configuration: %w", err)
		}
		if err := writeFileAtomic(configPath, data); err != nil {
			return res, err
		}
		res.ConfigStatus = "replaced"
		res.Notes = append(res.Notes, "previous configuration saved to "+configPath+".bak")
	default:
		res.ConfigStatus = "kept_existing"
		if loaded, err := config.LoadBootstrap(configPath); err == nil {
			res.Mode = Mode(loaded.Auth.Enabled)
		}
		res.Notes = append(res.Notes, "an existing, different configuration was left untouched; use -force to replace it (a .bak copy is kept)")
	}

	accounts := res.Mode == ModeAccounts
	if accounts {
		res.NextSteps = append(res.NextSteps,
			"create two secrets, once, and keep them in your password manager: `openssl rand -base64 32` for the encryption key, `openssl rand -hex 32` for the API token",
			"before every start, export CONSIZE_DATABASE_URL (PostgreSQL), "+IdentityKeyEnv+" (the encryption key) and "+DefaultAdminTokenEnv+" (the API token)",
		)
		res.Notes = append(res.Notes, "always use the same encryption key: if it is lost or replaced, two-factor codes stop working")
	}
	res.NextSteps = append(res.NextSteps,
		"consize doctor -config "+configPath,
		"consize up -config "+configPath,
	)
	if accounts {
		res.NextSteps = append(res.NextSteps, "consize setup-token -config "+configPath+"   # creates the first administrator")
	}
	return res, nil
}

const (
	ModeDeveloper = "developer"
	ModeAccounts  = "accounts"
)

// Mode names how people reach an installation.
func Mode(authEnabled bool) string {
	if authEnabled {
		return ModeAccounts
	}
	return ModeDeveloper
}

// DescribeMode explains a mode in one line.
func DescribeMode(mode string) string {
	if mode == ModeAccounts {
		return "accounts (people sign in)"
	}
	return "developer (no sign-in, this machine only)"
}

func resolveKubernetes(opts InitOptions) (map[string]any, []string, error) {
	kubeconfig := opts.Kubeconfig
	if kubeconfig == "" {
		if env := os.Getenv("KUBECONFIG"); env != "" {
			kubeconfig = filepath.SplitList(env)[0]
		} else if home, err := os.UserHomeDir(); err == nil {
			kubeconfig = filepath.Join(home, ".kube", "config")
		}
	}
	disabled := map[string]any{"enabled": false}
	if kubeconfig == "" {
		return disabled, []string{"no kubeconfig found; Kubernetes discovery is disabled until you set kubernetes.kubeconfig and kubernetes.context"}, nil
	}
	if !filepath.IsAbs(kubeconfig) {
		abs, err := filepath.Abs(kubeconfig)
		if err != nil {
			return nil, nil, err
		}
		kubeconfig = abs
	}
	loaded, err := clientcmd.LoadFromFile(kubeconfig)
	if err != nil {
		if opts.KubeContext != "" {
			return nil, nil, fmt.Errorf("kubeconfig %s cannot be read: %w", kubeconfig, err)
		}
		return disabled, []string{fmt.Sprintf("kubeconfig %s is not readable; Kubernetes discovery is disabled", kubeconfig)}, nil
	}
	contextName := opts.KubeContext
	var notes []string
	switch {
	case contextName != "":
	case opts.UseCurrentContext && loaded.CurrentContext != "":
		contextName = loaded.CurrentContext
	default:
		hint := "pass -kube-context NAME"
		if loaded.CurrentContext != "" {
			hint = fmt.Sprintf("the kubeconfig current-context is %q; confirm it with -use-current-context or choose another with -kube-context", loaded.CurrentContext)
		}
		return disabled, []string{"Kubernetes discovery is disabled because no context was explicitly selected: " + hint}, nil
	}
	ctxEntry, ok := loaded.Contexts[contextName]
	if !ok {
		return nil, nil, fmt.Errorf("context %q does not exist in %s", contextName, kubeconfig)
	}
	if cluster, ok := loaded.Clusters[ctxEntry.Cluster]; ok {
		notes = append(notes, fmt.Sprintf("selected context %q targets %s", contextName, cluster.Server))
	}
	notes = append(notes, "the Kubernetes connection is read-only; set kubernetes.write_auth to apply changes")
	return map[string]any{"enabled": true, "kubeconfig": kubeconfig, "context": contextName}, notes, nil
}

func renderConfig(opts InitOptions, statePath string, kube map[string]any) ([]byte, error) {
	kube["cluster_id"] = opts.ClusterID
	kube["location"] = "local"
	if len(opts.Namespaces) > 0 {
		kube["discovery"] = map[string]any{"namespaces": opts.Namespaces}
	}
	cfg := map[string]any{
		"state_path":      statePath,
		"allowed_origins": []string{"http://localhost:3000", "http://127.0.0.1:3000"},
		"kubernetes":      kube,
		"prometheus": map[string]any{
			"enabled":  true,
			"base_url": opts.PrometheusURL,
			"window":   "24h",
			"step":     "5m",
		},
		// Conservative defaults: recommendations stay advisory and any applied
		// change is verified and rolled back on regression.
		"recommender": map[string]any{
			// Recommendations bind to the Kubernetes action plugin; without a
			// selected cluster they stay off rather than failing startup.
			"enabled":             kube["enabled"] == true,
			"metrics_plugin_id":   "prometheus-metrics",
			"action_plugin_id":    "kubernetes-action",
			"action_type":         "k8s.patch_resources",
			"resource_kind":       "memory",
			"metric_key":          "memory_working_set_bytes_p95",
			"current_request_key": "memory_request_bytes",
			"current_limit_key":   "memory_limit_bytes",
			"headroom_ratio":      1.5,
			"min_reduction_ratio": 0.1,
		},
		"verification": map[string]any{
			"enabled":                       true,
			"metrics_plugin_id":             "prometheus-metrics",
			"wait":                          "5m",
			"rollback_on_failure":           true,
			"rollback_on_timeout":           true,
			"max_restart_increase":          0,
			"max_memory_p95_increase_ratio": 1.25,
			"max_cpu_p95_increase_ratio":    1.5,
		},
		"audit": map[string]any{"path": filepath.Join(filepath.Dir(statePath), "audit.jsonl")},
		"auth":  map[string]any{"enabled": false},
	}
	if opts.EnableAuth {
		cfg["auth"] = map[string]any{
			"enabled": true,
			// The ID matches the default for the environment variable, so moving
			// between the two keeps stored secrets readable.
			"encryption_keys": []map[string]string{{"id": DefaultIdentityKeyID, "env": IdentityKeyEnv}},
			"tokens":          []map[string]string{{"subject": "local-admin", "role": "admin", "token_env": DefaultAdminTokenEnv}},
		}
	}
	if kube["enabled"] != true {
		// Without a cluster there is nothing to act on, so verification stays off too.
		cfg["verification"].(map[string]any)["enabled"] = false
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(cfg); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".consize-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}
