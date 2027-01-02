package setup

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8s "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/config"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
)

// SchemaVersion identifies the machine-readable output contract.
const SchemaVersion = "consize.diagnostics/v1"

type Status string

const (
	Pass Status = "pass"
	Warn Status = "warn"
	Fail Status = "fail"
	Skip Status = "skip"
)

// Layers distinguish where a failure happened.
const (
	LayerConfig     = "config"
	LayerSecrets    = "secrets"
	LayerAuth       = "auth"
	LayerStorage    = "storage"
	LayerKubernetes = "kubernetes"
	LayerPrometheus = "prometheus"
	LayerPlugins    = "plugins"
	LayerNetwork    = "network"
)

// Check is one diagnostic result. Messages never contain secret values.
type Check struct {
	ID      string `json:"id"`
	Layer   string `json:"layer"`
	Status  Status `json:"status"`
	Message string `json:"message"`
	Remedy  string `json:"remedy,omitempty"`
}

// Stage states which workflow stages can run with the current setup.
type Stage struct {
	Name   string `json:"name"`
	State  string `json:"state"` // available | blocked | disabled
	Reason string `json:"reason,omitempty"`
}

type Report struct {
	SchemaVersion string    `json:"schema_version"`
	GeneratedAt   time.Time `json:"generated_at"`
	ConfigPath    string    `json:"config_path"`
	OK            bool      `json:"ok"`
	Checks        []Check   `json:"checks"`
	Stages        []Stage   `json:"stages"`
}

// Failed lists failing check IDs.
func (r Report) Failed() []string {
	var ids []string
	for _, c := range r.Checks {
		if c.Status == Fail {
			ids = append(ids, c.ID)
		}
	}
	return ids
}

// DoctorOptions controls a diagnostic run.
type DoctorOptions struct {
	ConfigPath string
	// Addr, when set, is checked for availability (the address serve would bind).
	Addr string
	// Timeout bounds each networked check.
	Timeout time.Duration
	// Getenv overrides os.Getenv (tests).
	Getenv func(string) string
	// HTTPClient overrides the client used for direct Prometheus queries (tests).
	HTTPClient *http.Client
	// RootCAs overrides who may sign the public address's certificate (tests).
	RootCAs *x509.CertPool
}

type doctor struct {
	opts   DoctorOptions
	report Report
	cfg    bootstrap.Config
	status map[string]Status
}

// Doctor runs preflight diagnostics. It never mutates state: durable stores are
// inspected read-only and plugins are built against an in-memory journal.
func Doctor(ctx context.Context, opts DoctorOptions) Report {
	if opts.Timeout <= 0 {
		opts.Timeout = 10 * time.Second
	}
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: opts.Timeout}
	}
	d := &doctor{opts: opts, status: map[string]Status{}, report: Report{
		SchemaVersion: SchemaVersion, GeneratedAt: time.Now().UTC(), ConfigPath: opts.ConfigPath,
	}}
	if d.checkConfig() {
		d.checkSecrets()
		d.checkAuth()
		d.checkStorage(ctx)
		d.checkAccounts(ctx)
		d.checkKubeconfig()
		d.checkPlugins(ctx)
		d.checkPrometheusCoverage(ctx)
	}
	d.checkPort()
	d.report.Stages = d.stages()
	d.report.OK = len(d.report.Failed()) == 0
	return d.report
}

func (d *doctor) add(id, layer string, status Status, message, remedy string) {
	d.status[id] = status
	d.report.Checks = append(d.report.Checks, Check{ID: id, Layer: layer, Status: status, Message: message, Remedy: remedy})
}

func (d *doctor) checkConfig() bool {
	if d.opts.ConfigPath == "" {
		d.add("config.load", LayerConfig, Fail, "no configuration path given", "run `consize init`, then pass -config PATH")
		return false
	}
	cfg, err := config.LoadBootstrap(d.opts.ConfigPath)
	if err != nil {
		d.add("config.load", LayerConfig, Fail, "configuration cannot be loaded: "+scrub(err), "fix the reported field; unknown fields are rejected. Regenerate with `consize init -force` if unsure")
		return false
	}
	d.cfg = cfg
	d.add("config.load", LayerConfig, Pass, "configuration is valid", "")
	return true
}

func (d *doctor) checkSecrets() {
	raw, err := os.ReadFile(d.opts.ConfigPath)
	if err != nil {
		return
	}
	if paths := FindPlaintextSecrets(raw); len(paths) > 0 {
		d.add("config.secrets", LayerSecrets, Fail,
			"configuration embeds credentials at: "+strings.Join(paths, ", "),
			"move each value into an environment variable and reference it with a *_env field or CONSIZE_DATABASE_URL")
		return
	}
	d.add("config.secrets", LayerSecrets, Pass, "no plaintext credentials found in configuration", "")
}

func (d *doctor) checkAuth() {
	if _, err := session.NewTransport(d.cfg.Auth); err != nil {
		d.add("auth.address", LayerAuth, Fail, err.Error(), "correct auth.public_url or auth.trusted_proxies in the configuration")
	}
	if !d.cfg.Auth.Enabled {
		d.add("auth.tokens", LayerAuth, Warn, "developer mode: authentication is off, so anything that can reach Consize on this machine has full access", "turn on accounts before anyone else uses it: `consize init -auth -force`")
		if host, _, err := net.SplitHostPort(d.opts.Addr); err == nil && !loopbackName(host) {
			d.add("auth.exposure", LayerAuth, Fail, "authentication is off, so Consize does not listen on "+d.opts.Addr, "listen on 127.0.0.1, or turn on accounts with `consize init -auth -force`")
		}
		return
	}
	var missing, short []string
	for _, t := range d.cfg.Auth.Tokens {
		switch value := d.opts.Getenv(t.TokenEnv); {
		case value == "":
			missing = append(missing, t.TokenEnv)
		case len(value) < auth.MinTokenLength:
			short = append(short, t.TokenEnv)
		}
	}
	// With a database, people and service credentials can replace every token.
	if len(d.cfg.Auth.Tokens) == 0 && (d.cfg.DatabaseURL != "" || d.opts.Getenv("CONSIZE_DATABASE_URL") != "") {
		d.add("auth.tokens", LayerAuth, Pass, "no tokens are configured; sign-in uses accounts and service credentials", "")
		return
	}
	if len(d.cfg.Auth.Tokens) == 0 {
		d.add("auth.tokens", LayerAuth, Fail, "auth is enabled but no tokens are configured", "add an entry with subject, role and token_env")
		return
	}
	if len(missing) > 0 {
		d.add("auth.tokens", LayerAuth, Fail, "token environment variables are not set: "+strings.Join(missing, ", "), "export each variable before starting Consize")
		return
	}
	if len(short) > 0 {
		d.add("auth.tokens", LayerAuth, Fail, fmt.Sprintf("tokens must be at least %d characters: %s", auth.MinTokenLength, strings.Join(short, ", ")), "create a token with `openssl rand -hex 32`")
		return
	}
	d.add("auth.tokens", LayerAuth, Pass, "all configured token variables are set", "")
	canChange := slices.ContainsFunc(d.cfg.Auth.Tokens, func(t auth.TokenConfig) bool {
		return auth.Identity{Role: t.Role, Kind: auth.KindToken}.Can(auth.PermissionRequestChanges)
	})
	if !canChange {
		d.add("auth.changes", LayerAuth, Warn, "no configured token can run changes; the admin role does not include it", "add a token with the operator role if Consize should apply changes")
	}
}

func loopbackName(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

func (d *doctor) checkStorage(ctx context.Context) {
	databaseURL := d.databaseURL()
	var (
		diag store.StorageDiagnostics
		err  error
	)
	switch {
	case databaseURL != "":
		cctx, cancel := context.WithTimeout(ctx, d.opts.Timeout)
		defer cancel()
		diag, err = store.InspectPostgres(cctx, databaseURL)
		if err != nil {
			d.add("storage.database", LayerStorage, Fail, "database check failed: "+scrub(err, databaseURL), "verify CONSIZE_DATABASE_URL, network access and credentials; run `consize storage status` for details")
			return
		}
	case d.cfg.StatePath != "":
		if _, statErr := os.Stat(d.cfg.StatePath); errors.Is(statErr, os.ErrNotExist) {
			d.add("storage.state", LayerStorage, Pass, "no state file yet; it is created on first start (no seeded data)", "")
			return
		}
		diag, err = store.InspectDurable(d.cfg.StatePath)
		if err != nil {
			d.add("storage.state", LayerStorage, Fail, "state file is invalid: "+scrub(err), "restore a backup with `consize storage restore` or move the file aside")
			return
		}
	default:
		d.add("storage.state", LayerStorage, Warn, "no persistent storage configured; state lives in memory and is lost on restart", "set state_path (local) or CONSIZE_DATABASE_URL (production)")
		return
	}
	switch diag.MigrationStatus {
	case store.MigrationCurrent:
		d.add("storage.schema", LayerStorage, Pass, fmt.Sprintf("%s storage schema is current (v%d)", diag.Backend, diag.CurrentVersion), "")
	case store.MigrationPending:
		d.add("storage.schema", LayerStorage, Warn, fmt.Sprintf("%s storage needs migration (v%d -> v%d); it is applied on first start", diag.Backend, diag.CurrentVersion, diag.TargetVersion), "back up first: `consize storage backup`, then `consize storage migrate`")
	default:
		d.add("storage.schema", LayerStorage, Fail, "storage schema is "+diag.MigrationStatus, "restore from backup")
	}
}

func (d *doctor) checkKubeconfig() {
	k := d.cfg.Kubernetes
	if !k.Enabled {
		d.add("kubernetes.config", LayerKubernetes, Skip, "Kubernetes is disabled in configuration", "")
		return
	}
	if k.WriteAuth == nil && k.DiscoveryAuth == nil {
		d.add("kubernetes.write_identity", LayerKubernetes, Warn, "the connection is read-only: changes are refused because kubernetes.write_auth is not set", "to apply changes, set kubernetes.write_auth to a separate identity; see examples/rbac/kubernetes-write.yaml")
	}
	if k.Kubeconfig == "" {
		d.add("kubernetes.config", LayerKubernetes, Warn, "kubernetes.kubeconfig is empty; in-cluster credentials will be used", "set an absolute kubeconfig path when running outside a cluster")
		return
	}
	loaded, err := clientcmd.LoadFromFile(k.Kubeconfig)
	if err != nil {
		d.add("kubernetes.config", LayerKubernetes, Fail, "kubeconfig cannot be read: "+scrub(err), "check the path and file permissions")
		return
	}
	if k.Context == "" {
		d.add("kubernetes.context", LayerKubernetes, Warn,
			fmt.Sprintf("kubernetes.context is unset, so the kubeconfig current-context %q would be used implicitly", loaded.CurrentContext),
			"set kubernetes.context explicitly so actions can never target the wrong cluster")
		return
	}
	entry, ok := loaded.Contexts[k.Context]
	if !ok {
		d.add("kubernetes.context", LayerKubernetes, Fail, fmt.Sprintf("context %q does not exist in the kubeconfig", k.Context), "list contexts with `kubectl config get-contexts` and correct kubernetes.context")
		return
	}
	server := ""
	if c, ok := loaded.Clusters[entry.Cluster]; ok {
		server = c.Server
	}
	d.add("kubernetes.context", LayerKubernetes, Pass, fmt.Sprintf("context %q targets %s; confirm this is the intended cluster (cluster_id %q)", k.Context, server, k.ClusterID), "")
}

func (d *doctor) checkPlugins(ctx context.Context) {
	mem := store.NewMemory()
	manager := plugin.NewManager()
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), d.opts.Timeout)
		defer cancel()
		_ = manager.Shutdown(sctx)
		_ = mem.Close()
	}()
	if err := manager.SetJournal(ctx, mem); err != nil {
		d.add("plugins.register", LayerPlugins, Fail, "plugin runtime failed to start: "+scrub(err), "")
		return
	}
	rctx, cancel := context.WithTimeout(ctx, d.opts.Timeout)
	err := bootstrap.RegisterConfiguredPlugins(rctx, manager, d.cfg)
	cancel()
	if err != nil {
		// Required plugins are health-checked when installed, so a down dependency
		// surfaces here. Probe each dependency directly to name the failing layer.
		attributedProm := d.probePrometheus(ctx)
		attributedKube := d.probeKubernetes(ctx)
		if attributedProm || attributedKube {
			d.add("plugins.register", LayerPlugins, Fail, "plugins were not registered because a required dependency is unavailable", "fix the failing dependency above, then rerun `consize doctor`")
		} else {
			d.add("plugins.register", LayerPlugins, Fail, "plugins cannot be registered: "+scrub(err), "check plugin versions, instance configuration and capability bindings (recommender/verification plugin IDs); a required cluster that is unreachable also fails here")
		}
		return
	}
	d.add("plugins.register", LayerPlugins, Pass, fmt.Sprintf("%d plugin(s) registered and compatible", len(manager.Manifests())), "")
	for _, manifest := range manager.Manifests() {
		hctx, hcancel := context.WithTimeout(ctx, d.opts.Timeout)
		health, err := manager.Health(hctx, manifest.ID)
		hcancel()
		layer := LayerPlugins
		switch {
		case strings.Contains(manifest.ID, "kubernetes"):
			layer = LayerKubernetes
		case strings.Contains(manifest.ID, "prometheus"):
			layer = LayerPrometheus
		}
		id := "health." + manifest.ID
		switch {
		case err != nil:
			d.add(id, layer, Fail, "health check could not run: "+scrub(err), "check the plugin configuration and that the target system is reachable")
		case health.Status == "healthy":
			d.add(id, layer, Pass, health.Message, "")
		case health.Status == "degraded":
			d.add(id, layer, Warn, health.Message, "inspect provider diagnostics with `consize health`")
		default:
			d.add(id, layer, Fail, health.Message, remedyFor(layer))
		}
	}
	for _, note := range bootstrap.CapabilityDiagnostics(manager, d.cfg) {
		d.add("capability."+slug(note), LayerPlugins, Warn, note, "")
	}
}

func remedyFor(layer string) string {
	switch layer {
	case LayerKubernetes:
		return "verify the cluster is reachable and the identity can list Deployments, Pods and Namespaces (see examples/rbac)"
	case LayerPrometheus:
		return "verify prometheus.base_url is reachable from this machine; for a cluster Prometheus run `kubectl port-forward` first"
	}
	return "check the plugin configuration"
}

// probeKubernetes separates an unreachable cluster from an identity that lacks
// permission, using the same call discovery makes. It reports whether it found
// the failing dependency.
func (d *doctor) probeKubernetes(ctx context.Context) bool {
	k := d.cfg.Kubernetes
	if !k.Enabled || k.Kubeconfig == "" || d.status["kubernetes.config"] == Fail || d.status["kubernetes.context"] == Fail {
		return false
	}
	rest, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: k.Kubeconfig},
		&clientcmd.ConfigOverrides{CurrentContext: k.Context},
	).ClientConfig()
	if err != nil {
		return false
	}
	rest.Timeout = d.opts.Timeout
	client, err := k8s.NewForConfig(rest)
	if err != nil {
		return false
	}
	lctx, cancel := context.WithTimeout(ctx, d.opts.Timeout)
	defer cancel()
	_, err = client.AppsV1().Deployments(metav1.NamespaceAll).List(lctx, metav1.ListOptions{Limit: 1})
	const id = "health.kubernetes-action"
	switch {
	case err == nil:
		return false
	case apierrors.IsForbidden(err):
		d.add(id, LayerKubernetes, Fail, fmt.Sprintf("the identity in context %q is forbidden from listing Deployments on %s", k.Context, rest.Host), "grant read access to Deployments in the namespaces you scope discovery to; start from examples/rbac/kubernetes-discovery.yaml (use the cluster-wide variant only for intentional all-namespace discovery)")
	case apierrors.IsUnauthorized(err):
		d.add(id, LayerKubernetes, Fail, fmt.Sprintf("the credentials in context %q were rejected by %s", k.Context, rest.Host), "refresh credentials (for example `kubectl config view --minify` and re-login), then rerun")
	default:
		d.add(id, LayerKubernetes, Fail, "the Kubernetes API is unreachable at "+rest.Host, "check the cluster endpoint, VPN or network, and that the context points at the intended cluster")
	}
	return true
}

// probePrometheus reports whether Prometheus itself is the failing dependency.
func (d *doctor) probePrometheus(ctx context.Context) bool {
	p := d.cfg.Prometheus
	if !p.Enabled || p.BaseURL == "" {
		return false
	}
	u, err := url.Parse(strings.TrimRight(p.BaseURL, "/") + "/-/ready")
	if err != nil {
		d.add("health.prometheus-metrics", LayerPrometheus, Fail, "prometheus.base_url is not a valid URL", "set prometheus.base_url to e.g. http://127.0.0.1:9090")
		return true
	}
	rctx, cancel := context.WithTimeout(ctx, d.opts.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false
	}
	resp, err := d.opts.HTTPClient.Do(req)
	if err != nil {
		d.add("health.prometheus-metrics", LayerPrometheus, Fail, "Prometheus is unreachable at "+u.Host, remedyFor(LayerPrometheus))
		return true
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		d.add("health.prometheus-metrics", LayerPrometheus, Fail, fmt.Sprintf("Prometheus at %s rejected the request (HTTP %d)", u.Host, resp.StatusCode), "configure prometheus.transport.auth with a token environment variable")
		return true
	}
	if resp.StatusCode != http.StatusOK {
		d.add("health.prometheus-metrics", LayerPrometheus, Fail, fmt.Sprintf("Prometheus at %s is not ready (HTTP %d)", u.Host, resp.StatusCode), "wait for Prometheus to finish starting, then rerun")
		return true
	}
	return false
}

// checkPrometheusCoverage confirms that the metrics Consize relies on exist.
func (d *doctor) checkPrometheusCoverage(ctx context.Context) {
	p := d.cfg.Prometheus
	if !p.Enabled || p.BaseURL == "" {
		return
	}
	if d.status["health.prometheus-metrics"] != Pass {
		d.add("prometheus.metrics", LayerPrometheus, Skip, "metric coverage not checked because Prometheus is not healthy", "")
		return
	}
	for _, metric := range []string{"container_memory_working_set_bytes", "kube_pod_container_status_restarts_total"} {
		count, status, err := d.instantCount(ctx, p.BaseURL, "count("+metric+")", p.Transport.HeaderEnv)
		id := "prometheus.metric." + metric
		switch {
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			d.add(id, LayerPrometheus, Warn, "metric coverage not checked: Prometheus requires credentials this check does not use", "run `consize health` to confirm plugin access")
			return
		case err != nil:
			d.add(id, LayerPrometheus, Fail, "metric query failed: "+scrub(err), "confirm Prometheus supports the query API")
		case count == 0:
			d.add(id, LayerPrometheus, Fail, metric+" has no series", metricRemedy(metric))
		default:
			d.add(id, LayerPrometheus, Pass, fmt.Sprintf("%s present (%d series)", metric, count), "")
		}
	}
}

func metricRemedy(metric string) string {
	if strings.HasPrefix(metric, "kube_") {
		return "install kube-state-metrics and make Prometheus scrape it"
	}
	return "make Prometheus scrape cAdvisor (kubelet /metrics/cadvisor)"
}

func (d *doctor) instantCount(ctx context.Context, base, query string, headerEnv map[string]string) (int, int, error) {
	u, err := url.Parse(strings.TrimRight(base, "/") + "/api/v1/query")
	if err != nil {
		return 0, 0, err
	}
	q := u.Query()
	q.Set("query", query)
	u.RawQuery = q.Encode()
	rctx, cancel := context.WithTimeout(ctx, d.opts.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, 0, err
	}
	for header, env := range headerEnv {
		if v := d.opts.Getenv(env); v != "" {
			req.Header.Set(header, v)
		}
	}
	resp, err := d.opts.HTTPClient.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, resp.StatusCode, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var body struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Value [2]any `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil || body.Status != "success" {
		return 0, resp.StatusCode, errors.New("unexpected Prometheus response")
	}
	if len(body.Data.Result) == 0 {
		return 0, resp.StatusCode, nil
	}
	var n int
	if s, ok := body.Data.Result[0].Value[1].(string); ok {
		fmt.Sscanf(s, "%d", &n)
	}
	return n, resp.StatusCode, nil
}

func (d *doctor) checkPort() {
	if d.opts.Addr == "" {
		return
	}
	if err := CheckListen(d.opts.Addr); err != nil {
		d.add("network.port", LayerNetwork, Fail, err.Error(), "choose a free port with -addr 127.0.0.1:PORT")
		return
	}
	d.add("network.port", LayerNetwork, Pass, d.opts.Addr+" is available", "")
}

// CheckListen reports a clear error when addr cannot be bound.
func CheckListen(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		switch {
		case errors.Is(err, syscall.EADDRINUSE):
			return fmt.Errorf("address %s is already in use", addr)
		case errors.Is(err, syscall.EACCES):
			return fmt.Errorf("permission denied binding %s", addr)
		}
		return fmt.Errorf("cannot listen on %s: %w", addr, err)
	}
	return ln.Close()
}

// stages derives which workflow stages can run from the check results.
func (d *doctor) stages() []Stage {
	ok := func(ids ...string) (bool, string) {
		for _, id := range ids {
			if d.status[id] == Fail {
				return false, id + " failed"
			}
		}
		return true, ""
	}
	cfgOK, _ := ok("config.load", "config.secrets")
	storageOK, why := ok("storage.state", "storage.database", "storage.schema")
	k8sOK := d.status["health.kubernetes-action"] == Pass || d.status["health.kubernetes-action"] == Warn
	promOK := d.status["health.prometheus-metrics"] == Pass || d.status["health.prometheus-metrics"] == Warn
	stage := func(name string, enabled, ready bool, reason string) Stage {
		switch {
		case !cfgOK:
			return Stage{Name: name, State: "blocked", Reason: "configuration is invalid"}
		case !enabled:
			return Stage{Name: name, State: "disabled", Reason: "disabled in configuration"}
		case !ready:
			return Stage{Name: name, State: "blocked", Reason: reason}
		}
		return Stage{Name: name, State: "available"}
	}
	storageReason := why
	return []Stage{
		stage("discovery", d.cfg.Kubernetes.Enabled, k8sOK && storageOK, firstNonEmpty(reasonIf(!k8sOK, "Kubernetes is not healthy"), storageReason)),
		stage("evidence", d.cfg.Prometheus.Enabled, promOK && storageOK, firstNonEmpty(reasonIf(!promOK, "Prometheus is not healthy"), storageReason)),
		stage("recommendations", d.cfg.Recommender.Enabled, promOK && storageOK, firstNonEmpty(reasonIf(!promOK, "needs Prometheus evidence"), storageReason)),
		stage("actions", d.cfg.Recommender.Enabled && d.cfg.Kubernetes.Enabled, k8sOK && storageOK && d.status["auth.tokens"] != Fail, firstNonEmpty(reasonIf(!k8sOK, "Kubernetes is not healthy"), reasonIf(d.status["auth.tokens"] == Fail, "auth tokens are missing"), storageReason)),
		stage("verification", d.cfg.Verification.Enabled, promOK && storageOK, firstNonEmpty(reasonIf(!promOK, "needs Prometheus metrics"), storageReason)),
	}
}

func reasonIf(cond bool, reason string) string {
	if cond {
		return reason
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func slug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
		if b.Len() >= 40 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}

// scrub removes known secret-bearing substrings from an error message.
func scrub(err error, secrets ...string) string {
	msg := err.Error()
	for _, s := range secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "[redacted]")
		}
		if u, perr := url.Parse(s); perr == nil && u.User != nil {
			if pw, ok := u.User.Password(); ok && pw != "" {
				msg = strings.ReplaceAll(msg, pw, "[redacted]")
			}
		}
	}
	return msg
}
