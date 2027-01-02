package setup

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/config"
)

var testKubeconfig = "apiVersion: " + "v1" + `
kind: Config
current-context: prod
clusters:
- name: prod
  cluster: {server: "https://prod.example:6443"}
- name: lab
  cluster: {server: "https://127.0.0.1:6443"}
contexts:
- name: prod
  context: {cluster: prod, user: u}
- name: lab
  context: {cluster: lab, user: u}
users:
- name: u
  user: {token: "test-token-value"}
`

func writeKubeconfig(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "kubeconfig")
	if err := os.WriteFile(p, []byte(testKubeconfig), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func initOpts(dir string) InitOptions {
	return InitOptions{ConfigPath: filepath.Join(dir, "cfg", "config.json"), DataDir: filepath.Join(dir, "data"), Kubeconfig: filepath.Join(dir, "missing-kubeconfig")}
}

func TestInitIsIdempotentAndSafe(t *testing.T) {
	dir := t.TempDir()
	opts := initOpts(dir)
	first, err := Init(opts)
	if err != nil {
		t.Fatal(err)
	}
	if first.ConfigStatus != "created" || first.DataDirStatus != "created" {
		t.Fatalf("first run: %+v", first)
	}
	second, err := Init(opts)
	if err != nil {
		t.Fatal(err)
	}
	if second.ConfigStatus != "unchanged" || second.DataDirStatus != "existing" {
		t.Fatalf("second run must be a no-op: %+v", second)
	}
	if info, _ := os.Stat(opts.ConfigPath); info.Mode().Perm() != 0o600 {
		t.Fatalf("config mode %v", info.Mode().Perm())
	}
	if info, _ := os.Stat(opts.DataDir); info.Mode().Perm() != 0o700 {
		t.Fatalf("data dir mode %v", info.Mode().Perm())
	}
	// The generated file must load under the strict production loader.
	if _, err := config.LoadBootstrap(opts.ConfigPath); err != nil {
		t.Fatalf("generated config rejected: %v", err)
	}
	raw, _ := os.ReadFile(opts.ConfigPath)
	if paths := FindPlaintextSecrets(raw); len(paths) != 0 {
		t.Fatalf("generated config embeds secrets: %v", paths)
	}
	// No operational data is seeded.
	if entries, _ := os.ReadDir(opts.DataDir); len(entries) != 0 {
		t.Fatalf("init must not create state, found %d entries", len(entries))
	}
}

func TestInitKeepsDifferingConfigUnlessForced(t *testing.T) {
	dir := t.TempDir()
	opts := initOpts(dir)
	if _, err := Init(opts); err != nil {
		t.Fatal(err)
	}
	custom := []byte(`{"state_path":"/custom"}`)
	if err := os.WriteFile(opts.ConfigPath, custom, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := Init(opts)
	if err != nil || res.ConfigStatus != "kept_existing" {
		t.Fatalf("%+v %v", res, err)
	}
	if got, _ := os.ReadFile(opts.ConfigPath); string(got) != string(custom) {
		t.Fatal("existing configuration was modified without -force")
	}
	opts.Force = true
	res, err = Init(opts)
	if err != nil || res.ConfigStatus != "replaced" {
		t.Fatalf("%+v %v", res, err)
	}
	if bak, _ := os.ReadFile(opts.ConfigPath + ".bak"); string(bak) != string(custom) {
		t.Fatal("previous configuration was not preserved")
	}
}

func TestInitNeverDefaultsKubernetesContext(t *testing.T) {
	dir := t.TempDir()
	opts := initOpts(dir)
	opts.Kubeconfig = writeKubeconfig(t, dir)

	res, err := Init(opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Kubernetes != "disabled" {
		t.Fatalf("an unconfirmed current-context must not be used: %s", res.Kubernetes)
	}

	opts.UseCurrentContext, opts.Force = true, true
	res, err = Init(opts)
	if err != nil || res.Kubernetes != "enabled:prod" {
		t.Fatalf("%+v %v", res, err)
	}

	opts.KubeContext = "lab"
	if res, err = Init(opts); err != nil || res.Kubernetes != "enabled:lab" {
		t.Fatalf("%+v %v", res, err)
	}

	opts.KubeContext = "typo"
	if _, err = Init(opts); err == nil || !strings.Contains(err.Error(), "typo") {
		t.Fatalf("unknown context must fail clearly: %v", err)
	}
	raw, _ := os.ReadFile(opts.ConfigPath)
	if strings.Contains(string(raw), "test-token-value") {
		t.Fatal("kubeconfig credentials leaked into configuration")
	}
}

func TestInitAuthIsOptInAndReferencesEnvironment(t *testing.T) {
	dir := t.TempDir()
	opts := initOpts(dir)
	opts.EnableAuth = true
	res, err := Init(opts)
	if err != nil {
		t.Fatal(err)
	}
	steps := strings.Join(res.NextSteps, "\n")
	for _, want := range []string{"CONSIZE_DATABASE_URL", IdentityKeyEnv, DefaultAdminTokenEnv, "consize setup-token -config "} {
		if !strings.Contains(steps, want) {
			t.Errorf("next steps do not mention %s:\n%s", want, steps)
		}
	}
	// A key made by the same command that starts Consize would be a new one each time.
	if res.Mode != ModeAccounts || strings.Contains(steps, "$(openssl") {
		t.Errorf("mode %q, steps:\n%s", res.Mode, steps)
	}
	cfg, err := config.LoadBootstrap(opts.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Auth.Enabled || cfg.Auth.Tokens[0].TokenEnv != DefaultAdminTokenEnv || len(cfg.Auth.EncryptionKeys) != 1 || cfg.Auth.EncryptionKeys[0].Env != IdentityKeyEnv {
		t.Fatalf("%+v", cfg.Auth)
	}
	// Running init again for the other mode keeps the file and reports its mode.
	opts.EnableAuth = false
	if res, err = Init(opts); err != nil || res.ConfigStatus != "kept_existing" || res.Mode != ModeAccounts {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestFindPlaintextSecretsReportsPathsNotValues(t *testing.T) {
	raw := []byte(`{
	  "database_url": "postgres://user:hunter2@db/consize",
	  "prometheus": {"base_url": "http://prom:9090", "transport": {"header_env": {"Authorization": "PROM_TOKEN"}}},
	  "auth": {"tokens": [{"subject": "a", "token": "abc123", "token_env": "OK_ENV"}]}
	}`)
	got := strings.Join(FindPlaintextSecrets(raw), ",")
	if got != "$.auth.tokens[0].token,$.database_url" {
		t.Fatalf("got %q", got)
	}
	if strings.Contains(got, "hunter2") || strings.Contains(got, "abc123") {
		t.Fatal("values must never be reported")
	}
}

func writeConfig(t *testing.T, dir string, cfg map[string]any) string {
	t.Helper()
	p := filepath.Join(dir, "config.json")
	data, _ := json.Marshal(cfg)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func find(r Report, id string) (Check, bool) {
	for _, c := range r.Checks {
		if c.ID == id {
			return c, true
		}
	}
	return Check{}, false
}

func stage(r Report, name string) Stage {
	for _, s := range r.Stages {
		if s.Name == name {
			return s
		}
	}
	return Stage{}
}

func TestDoctorMissingAndInvalidConfig(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r := Doctor(ctx, DoctorOptions{})
	if c, _ := find(r, "config.load"); c.Status != Fail || r.OK {
		t.Fatalf("%+v", r)
	}
	bad := writeConfig(t, dir, map[string]any{"definitely_unknown_field": true})
	r = Doctor(ctx, DoctorOptions{ConfigPath: bad})
	if c, _ := find(r, "config.load"); c.Status != Fail || !strings.Contains(c.Message, "definitely_unknown_field") {
		t.Fatalf("unknown fields must be rejected by name: %+v", c)
	}
	if s := stage(r, "evidence"); s.State != "blocked" {
		t.Fatalf("stages must be blocked on invalid config: %+v", s)
	}
}

func TestDoctorFailsOnEmbeddedSecretsWithoutPrintingThem(t *testing.T) {
	dir := t.TempDir()
	p := writeConfig(t, dir, map[string]any{"database_url": "postgres://u:hunter2@127.0.0.1:1/x"})
	r := Doctor(context.Background(), DoctorOptions{ConfigPath: p, Timeout: time.Second})
	if c, _ := find(r, "config.secrets"); c.Status != Fail {
		t.Fatalf("%+v", c)
	}
	out, _ := json.Marshal(r)
	if strings.Contains(string(out), "hunter2") {
		t.Fatal("diagnostics leaked a credential")
	}
}

func TestDoctorAuthTokenVariables(t *testing.T) {
	dir := t.TempDir()
	p := writeConfig(t, dir, map[string]any{"auth": map[string]any{"enabled": true, "tokens": []map[string]string{{"subject": "a", "role": "admin", "token_env": "MY_TOKEN"}}}})
	missing := Doctor(context.Background(), DoctorOptions{ConfigPath: p, Getenv: func(string) string { return "" }})
	if c, _ := find(missing, "auth.tokens"); c.Status != Fail || !strings.Contains(c.Message, "MY_TOKEN") {
		t.Fatalf("%+v", c)
	}
	set := Doctor(context.Background(), DoctorOptions{ConfigPath: p, Getenv: func(k string) string {
		if k == "MY_TOKEN" {
			return "s3cret-value-that-is-long-enough"
		}
		return ""
	}})
	short := Doctor(context.Background(), DoctorOptions{ConfigPath: p, Getenv: func(string) string { return "tiny-value" }})
	if c, _ := find(short, "auth.tokens"); c.Status != Fail || !strings.Contains(c.Message, "MY_TOKEN") || strings.Contains(c.Message, "tiny-value") {
		t.Fatalf("%+v", c)
	}
	c, _ := find(set, "auth.tokens")
	if c.Status != Pass || strings.Contains(c.Message, "s3cret") {
		t.Fatalf("%+v", c)
	}
}

func TestDoctorStorageStates(t *testing.T) {
	dir := t.TempDir()
	// Fresh state path: pending creation, not a failure.
	p := writeConfig(t, dir, map[string]any{"state_path": filepath.Join(dir, "state.json")})
	r := Doctor(context.Background(), DoctorOptions{ConfigPath: p})
	if c, _ := find(r, "storage.schema"); c.Status == Fail {
		t.Fatalf("%+v", c)
	}
	// Corrupt state file is a storage-layer failure.
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	r = Doctor(context.Background(), DoctorOptions{ConfigPath: p})
	c, _ := find(r, "storage.state")
	if c.Status != Fail || c.Layer != LayerStorage {
		t.Fatalf("%+v", c)
	}
	// No storage configured: honest warning.
	mem := writeConfig(t, t.TempDir(), map[string]any{})
	r = Doctor(context.Background(), DoctorOptions{ConfigPath: mem})
	if c, _ := find(r, "storage.state"); c.Status != Warn {
		t.Fatalf("%+v", c)
	}
}

func TestDoctorKubernetesContextChecks(t *testing.T) {
	dir := t.TempDir()
	kube := writeKubeconfig(t, dir)
	cfg := func(contextName string) map[string]any {
		k := map[string]any{"enabled": true, "kubeconfig": kube, "cluster_id": "c", "location": "l"}
		if contextName != "" {
			k["context"] = contextName
		}
		return map[string]any{"kubernetes": k}
	}
	// Wrong context.
	r := Doctor(context.Background(), DoctorOptions{ConfigPath: writeConfig(t, t.TempDir(), cfg("nope")), Timeout: time.Second})
	if c, _ := find(r, "kubernetes.context"); c.Status != Fail || !strings.Contains(c.Message, "nope") {
		t.Fatalf("%+v", c)
	}
	// Implicit current-context is flagged, and the identity is displayed.
	r = Doctor(context.Background(), DoctorOptions{ConfigPath: writeConfig(t, t.TempDir(), cfg("")), Timeout: time.Second})
	if c, _ := find(r, "kubernetes.context"); c.Status != Warn || !strings.Contains(c.Message, "prod") {
		t.Fatalf("%+v", c)
	}
	// Explicit context shows the target server, never credentials.
	r = Doctor(context.Background(), DoctorOptions{ConfigPath: writeConfig(t, t.TempDir(), cfg("lab")), Timeout: time.Second})
	c, _ := find(r, "kubernetes.context")
	if c.Status != Pass || !strings.Contains(c.Message, "127.0.0.1:6443") {
		t.Fatalf("%+v", c)
	}
	out, _ := json.Marshal(r)
	if strings.Contains(string(out), "test-token-value") {
		t.Fatal("diagnostics leaked kubeconfig credentials")
	}
	// Unreadable kubeconfig.
	bad := map[string]any{"kubernetes": map[string]any{"enabled": true, "kubeconfig": filepath.Join(dir, "absent"), "cluster_id": "c", "location": "l"}}
	r = Doctor(context.Background(), DoctorOptions{ConfigPath: writeConfig(t, t.TempDir(), bad), Timeout: time.Second})
	if c, _ := find(r, "kubernetes.config"); c.Status != Fail || c.Layer != LayerKubernetes {
		t.Fatalf("%+v", c)
	}
}

func TestDoctorPortCollisionIsDistinct(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	p := writeConfig(t, t.TempDir(), map[string]any{})
	r := Doctor(context.Background(), DoctorOptions{ConfigPath: p, Addr: ln.Addr().String()})
	c, _ := find(r, "network.port")
	if c.Status != Fail || c.Layer != LayerNetwork || !strings.Contains(c.Message, "already in use") {
		t.Fatalf("%+v", c)
	}
	free := Doctor(context.Background(), DoctorOptions{ConfigPath: p, Addr: "127.0.0.1:0"})
	if c, _ := find(free, "network.port"); c.Status != Pass {
		t.Fatalf("%+v", c)
	}
}

func fakePrometheus(t *testing.T, series map[string]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/-/ready" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/query_range") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[1,"1"],[2,"1"]]}]}}`))
			return
		}
		q := r.URL.Query().Get("query")
		value := "0"
		for metric, count := range series {
			if strings.Contains(q, metric) {
				value = count
			}
		}
		w.Header().Set("Content-Type", "application/json")
		result := `[]`
		if value != "0" {
			result = `[{"metric":{},"value":[1,"` + value + `"]}]`
		}
		if q == "1" {
			result = `[{"metric":{},"value":[1,"1"]}]`
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":` + result + `}}`))
	}))
}

func promConfig(url string) map[string]any {
	return map[string]any{"prometheus": map[string]any{
		"enabled": true, "base_url": url, "window": "1h", "step": "1m",
	}}
}

func TestDoctorPrometheusUnavailable(t *testing.T) {
	srv := fakePrometheus(t, nil)
	url := srv.URL
	srv.Close()
	r := Doctor(context.Background(), DoctorOptions{ConfigPath: writeConfig(t, t.TempDir(), promConfig(url)), Timeout: 2 * time.Second})
	c, ok := find(r, "health.prometheus-metrics")
	if !ok || c.Status != Fail || c.Layer != LayerPrometheus {
		t.Fatalf("%+v ok=%v checks=%+v", c, ok, r.Checks)
	}
	if s := stage(r, "evidence"); s.State != "blocked" {
		t.Fatalf("evidence must be blocked: %+v", s)
	}
}

func TestDoctorPrometheusMissingMetrics(t *testing.T) {
	srv := fakePrometheus(t, map[string]string{"container_memory_working_set_bytes": "12"})
	defer srv.Close()
	r := Doctor(context.Background(), DoctorOptions{ConfigPath: writeConfig(t, t.TempDir(), promConfig(srv.URL)), Timeout: 2 * time.Second})
	if c, _ := find(r, "prometheus.metric.container_memory_working_set_bytes"); c.Status != Pass {
		t.Fatalf("%+v", c)
	}
	c, _ := find(r, "prometheus.metric.kube_pod_container_status_restarts_total")
	if c.Status != Fail || !strings.Contains(c.Remedy, "kube-state-metrics") {
		t.Fatalf("missing metric must be diagnosed with a remedy: %+v", c)
	}
	if r.OK {
		t.Fatal("report must not be OK with a missing metric")
	}
}

func TestReportMachineReadableSchema(t *testing.T) {
	r := Doctor(context.Background(), DoctorOptions{ConfigPath: writeConfig(t, t.TempDir(), map[string]any{})})
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var generic map[string]any
	if err := json.Unmarshal(data, &generic); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"schema_version", "generated_at", "config_path", "ok", "checks", "stages"} {
		if _, ok := generic[key]; !ok {
			t.Fatalf("missing %q in %s", key, data)
		}
	}
	if generic["schema_version"] != SchemaVersion {
		t.Fatalf("schema version %v", generic["schema_version"])
	}
	for _, c := range generic["checks"].([]any) {
		m := c.(map[string]any)
		for _, key := range []string{"id", "layer", "status", "message"} {
			if m[key] == nil || m[key] == "" {
				t.Fatalf("check without %q: %v", key, m)
			}
		}
	}
}

func TestGeneratedConfigWithoutKubernetesStartsCleanly(t *testing.T) {
	srv := fakePrometheus(t, map[string]string{"container_memory_working_set_bytes": "5", "kube_pod_container_status_restarts_total": "5"})
	defer srv.Close()
	dir := t.TempDir()
	opts := initOpts(dir)
	opts.PrometheusURL = srv.URL
	if _, err := Init(opts); err != nil {
		t.Fatal(err)
	}
	r := Doctor(context.Background(), DoctorOptions{ConfigPath: opts.ConfigPath, Timeout: 3 * time.Second})
	if !r.OK {
		t.Fatalf("a freshly initialized install must pass doctor: %+v", r.Checks)
	}
	if s := stage(r, "evidence"); s.State != "available" {
		t.Fatalf("%+v", s)
	}
	if s := stage(r, "actions"); s.State != "disabled" {
		t.Fatalf("%+v", s)
	}
}

func TestGeneratedConfigWithKubernetesEnablesWorkflow(t *testing.T) {
	dir := t.TempDir()
	opts := initOpts(dir)
	opts.Kubeconfig, opts.KubeContext = writeKubeconfig(t, dir), "lab"
	if _, err := Init(opts); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadBootstrap(opts.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Kubernetes.Enabled || !cfg.Recommender.Enabled || !cfg.Verification.Enabled || cfg.Kubernetes.Context != "lab" {
		t.Fatalf("%+v", cfg)
	}
	if !cfg.Verification.RollbackOnFailure || !cfg.Verification.RollbackOnTimeout {
		t.Fatal("rollback must be on by default")
	}
}

// fakeKubeAPI answers like a cluster whose identity lacks list permissions.
func fakeKubeAPI(t *testing.T, status int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/version" || r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			_, _ = w.Write([]byte(`{"major":"1","minor":"31","gitVersion":"v1.31.0"}`))
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"forbidden: User \"consize\" cannot list resource","reason":"Forbidden","code":403}`))
	}))
}

func kubeConfigFor(t *testing.T, server string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "kubeconfig")
	body := "apiVersion: " + "v1\nkind: Config\ncurrent-context: lab\nclusters:\n- name: lab\n  cluster: {server: \"" + server + "\"}\ncontexts:\n- name: lab\n  context: {cluster: lab, user: u}\nusers:\n- name: u\n  user: {token: \"test-token-rbac\"}\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDoctorDistinguishesInsufficientRBACFromUnreachableCluster(t *testing.T) {
	prom := fakePrometheus(t, map[string]string{"container_memory_working_set_bytes": "5", "kube_pod_container_status_restarts_total": "5"})
	defer prom.Close()
	for name, tc := range map[string]struct {
		up     bool
		status int
		want   string
	}{"forbidden": {true, http.StatusForbidden, "forbidden from listing"}, "unreachable": {false, 0, "unreachable"}} {
		t.Run(name, func(t *testing.T) {
			server := "http://127.0.0.1:1"
			if tc.up {
				api := fakeKubeAPI(t, tc.status)
				defer api.Close()
				server = api.URL
			}
			cfg := promConfig(prom.URL)
			cfg["kubernetes"] = map[string]any{"enabled": true, "kubeconfig": kubeConfigFor(t, server), "context": "lab", "cluster_id": "c", "location": "l"}
			cfg["recommender"] = map[string]any{"enabled": true, "metrics_plugin_id": "prometheus-metrics", "action_plugin_id": "kubernetes-action", "action_type": "k8s.patch_resources", "resource_kind": "memory", "metric_key": "memory_working_set_bytes_p95", "current_request_key": "memory_request_bytes", "current_limit_key": "memory_limit_bytes", "headroom_ratio": 1.5, "min_reduction_ratio": 0.1}
			r := Doctor(context.Background(), DoctorOptions{ConfigPath: writeConfig(t, t.TempDir(), cfg), Timeout: 5 * time.Second})
			if r.OK {
				t.Fatalf("a cluster the identity cannot use must not pass: %+v", r.Checks)
			}
			var kube *Check
			for i, c := range r.Checks {
				if c.Layer == LayerKubernetes && c.Status != Pass && c.Status != Skip {
					kube = &r.Checks[i]
				}
			}
			if kube == nil {
				t.Fatalf("failure must be attributed to the kubernetes layer: %+v", r.Checks)
			}
			out, _ := json.Marshal(r)
			if strings.Contains(string(out), "test-token-rbac") {
				t.Fatal("diagnostics leaked the kubeconfig token")
			}
			if s := stage(r, "actions"); s.State != "blocked" {
				t.Fatalf("actions must be blocked: %+v", s)
			}
			if !strings.Contains(kube.Message, tc.want) {
				t.Fatalf("expected %q in %q", tc.want, kube.Message)
			}
		})
	}
}

func TestInitScopesDiscoveryToNamespaces(t *testing.T) {
	dir := t.TempDir()
	opts := initOpts(dir)
	opts.Kubeconfig, opts.KubeContext = writeKubeconfig(t, dir), "lab"
	opts.Namespaces = []string{"consize-demo"}
	if _, err := Init(opts); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadBootstrap(opts.ConfigPath)
	if err != nil || len(cfg.Kubernetes.Discovery.Namespaces) != 1 || cfg.Kubernetes.Discovery.Namespaces[0] != "consize-demo" {
		t.Fatalf("%+v %v", cfg.Kubernetes.Discovery, err)
	}
}
