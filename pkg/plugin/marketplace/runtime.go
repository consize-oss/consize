package marketplace

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sync"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

type Request struct {
	Invocation *plugin.InvocationIdentity `json:"invocation,omitempty"`
	Protocol   int                        `json:"protocol"`
	Method     string                     `json:"method"`
	Config     json.RawMessage            `json:"config"`
	Input      plugin.ActionInput         `json:"input"`
	Plan       plugin.ActionPlan          `json:"plan"`
	Resource   resource.Resource          `json:"resource"`
	Start      time.Time                  `json:"start"`
	End        time.Time                  `json:"end"`
}
type Response struct {
	Preflight []plugin.PreflightCheck `json:"preflight,omitempty"`
	Protocol  int                     `json:"protocol"`
	Result    json.RawMessage         `json:"result,omitempty"`
	Error     string                  `json:"error,omitempty"`
	// Denial is set when the provider refused the plugin's identity, so the
	// host ends the attempt instead of retrying it.
	Denial *plugin.FailureDetails `json:"denial,omitempty"`
}

// ExternalConfig selects either one installed Directory, or the active version
// of PluginID under Root.
type ExternalConfig struct {
	Directory     string `json:"directory,omitempty"`
	Root          string `json:"root,omitempty"`
	PluginID      string `json:"plugin_id,omitempty"`
	PublicKeyPath string `json:"public_key_path"`
	// PreviousPublicKeyPaths lists a publisher's earlier keys. They only verify a
	// release that already made a change, so it can be inspected and rolled back.
	PreviousPublicKeyPaths []string        `json:"previous_public_key_paths,omitempty"`
	Config                 json.RawMessage `json:"config"`
}

type remote struct {
	candidate         bool
	retained          bool
	root              string
	keyPath           string
	previousKeyPaths  []string
	negotiation       sync.Mutex
	negotiated        bool
	runtimeMetadata   bool
	executionEnvelope bool
	digest            string
	directory         string
	key               ed25519.PublicKey
	manifest          plugin.Manifest
	config            json.RawMessage
}

func Load(cfg ExternalConfig) (*remote, error) {
	digest := ""
	if cfg.Root != "" || cfg.PluginID != "" {
		if cfg.Directory != "" || cfg.Root == "" || cfg.PluginID == "" {
			return nil, errors.New("external plugin needs either directory, or root with plugin_id")
		}
		root, err := filepath.Abs(cfg.Root)
		if err != nil {
			return nil, err
		}
		state, err := ReadState(root, cfg.PluginID)
		if err != nil {
			return nil, err
		}
		if state.Active == nil {
			return nil, errors.New("plugin has no activated version")
		}
		// A disabled plugin still loads, even if its active version was removed,
		// so that changes it already made can be recovered.
		directory := versionDirectory(root, cfg.PluginID, state.Active.Version)
		if state.Disabled {
			directory = locate(root, cfg.PluginID, state.Active.Version)
		}
		cfg.Directory, digest = directory, state.Active.SHA256
	}
	p, err := load(cfg, false)
	if err != nil {
		return nil, err
	}
	if digest != "" && (p.digest != digest || p.manifest.ID != cfg.PluginID) {
		return nil, errors.New("active version does not match its recorded digest")
	}
	return p, nil
}

// load verifies the signed release and handshakes with it. A candidate is being
// checked for activation and may run while the plugin is disabled.
func load(cfg ExternalConfig, candidate bool) (*remote, error) {
	key, err := PublicKey(cfg.PublicKeyPath)
	if err != nil {
		return nil, err
	}
	// Resolve "dir/", "dir/." and links so the state file is looked up beside
	// the real install directory.
	directory, err := filepath.Abs(cfg.Directory)
	if err != nil {
		return nil, err
	}
	if directory, err = filepath.EvalSymlinks(directory); err != nil {
		return nil, err
	}
	root := filepath.Dir(directory)
	retired := filepath.Base(root) == retiredDirectory
	if retired {
		root = filepath.Dir(root)
	}
	r, _, err := Installed(directory, key)
	if err != nil {
		return nil, err
	}
	p := &remote{keyPath: cfg.PublicKeyPath, previousKeyPaths: cfg.PreviousPublicKeyPaths, candidate: candidate, retained: retired, root: root, directory: directory, key: key, manifest: r.Manifest, config: cfg.Config, digest: r.SHA256}
	if !candidate {
		// Register from the signed manifest without running a blocked plugin, so
		// one disabled plugin does not stop the whole process from starting.
		switch err := p.AllCallsBlocked(); {
		case errors.Is(err, ErrDisabled), errors.Is(err, ErrRevoked):
			return p, nil
		case err != nil:
			return nil, err
		}
	}
	if err = p.negotiate(context.Background()); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *remote) negotiate(ctx context.Context) error {
	p.negotiation.Lock()
	defer p.negotiation.Unlock()
	if p.negotiated {
		return nil
	}
	var handshake struct {
		RuntimeMetadata   bool            `json:"runtime_metadata"`
		ExecutionEnvelope bool            `json:"execution_envelope"`
		Preflight         bool            `json:"preflight"`
		Manifest          plugin.Manifest `json:"manifest"`
		Recovery          bool            `json:"recovery"`
		Windowed          bool            `json:"windowed"`
	}
	if err := p.call(ctx, Request{Method: "handshake"}, &handshake); err != nil {
		return err
	}
	if !reflect.DeepEqual(handshake.Manifest, p.manifest) || (p.manifest.Category == plugin.CategoryAction && (!handshake.Recovery || !handshake.Preflight)) || (p.manifest.Category == plugin.CategoryMetrics && !handshake.Windowed) {
		return errors.New("plugin handshake does not match signed contract")
	}
	p.executionEnvelope = handshake.ExecutionEnvelope
	p.runtimeMetadata = handshake.RuntimeMetadata
	p.negotiated = true
	return nil
}

// state returns the zero value for a plugin that has no state file.
func (p *remote) state() (State, error) {
	s, err := ReadState(p.root, p.manifest.ID)
	if errors.Is(err, ErrNoState) {
		return State{}, nil
	}
	return s, err
}

// NewChangesBlocked reports why this plugin may not start new work.
func (p *remote) NewChangesBlocked() error {
	s, err := p.state()
	if err != nil {
		return err
	}
	if s.Disabled {
		return ErrDisabled
	}
	revoked, err := revocations(p.root, p.manifest.ID)
	if err != nil {
		return err
	}
	if v, ok := revoked[p.digest]; ok {
		return revocationError(v)
	}
	return nil
}

// AllCallsBlocked reports why this plugin may not even inspect or roll back.
func (p *remote) AllCallsBlocked() error {
	s, err := p.state()
	if err != nil {
		return err
	}
	if s.Disabled && s.BlockAll {
		return ErrDisabled
	}
	revoked, err := revocations(p.root, p.manifest.ID)
	if err != nil {
		return err
	}
	if v, ok := revoked[p.digest]; ok && v.BlockAll {
		return revocationError(v)
	}
	return nil
}

// Retained loads an earlier release, installed or removed, so that a change it
// made can still be inspected and rolled back.
func (p *Action) Retained(version, digest string) (plugin.ActionPlugin, error) {
	if !identifier.MatchString(version) {
		return nil, errors.New("invalid plugin version")
	}
	directory := locate(p.root, p.manifest.ID, version)
	key, err := p.signingKey(directory, version, digest)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", plugin.ErrReleaseUnavailable, err)
	}
	// A failure from here on, such as a slow handshake, can be retried.
	old, err := load(ExternalConfig{Directory: directory, PublicKeyPath: key, Config: p.config}, false)
	if err != nil {
		return nil, err
	}
	old.retained = true
	return &Action{old}, nil
}

// signingKey returns the trusted key that verifies the captured release in
// directory. The digest limits an earlier key to the exact captured binary.
func (p *remote) signingKey(directory, version, digest string) (string, error) {
	var failure error
	for _, path := range append([]string{p.keyPath}, p.previousKeyPaths...) {
		key, err := PublicKey(path)
		if err != nil {
			failure = errors.Join(failure, err)
			continue
		}
		r, _, err := Installed(directory, key)
		if err != nil {
			failure = errors.Join(failure, err)
			continue
		}
		if r.Manifest.ID != p.manifest.ID || r.Manifest.Version != version || r.SHA256 != digest {
			return "", errors.New("installed release does not match the captured release")
		}
		return path, nil
	}
	return "", failure
}

func Register(manager *plugin.Manager, cfg ExternalConfig) error {
	p, err := Load(cfg)
	if err != nil {
		return err
	}
	if p.manifest.Category == plugin.CategoryAction {
		return manager.RegisterAction(&Action{p})
	}
	return manager.RegisterMetrics(&Metrics{p})
}

type limitedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.Len() {
		return 0, errors.New("plugin output exceeds limit")
	}
	return b.Buffer.Write(p)
}

// Protocol v1 originally had no execution envelope. Negotiate this additive field
// before sending it to an older executable whose decoder rejects unknown fields.
func (p *remote) prepareRequest(req Request) Request {
	req.Protocol, req.Config = Protocol, p.config
	if !p.runtimeMetadata {
		req.Invocation = nil
		req.Plan.Runtime = nil
		req.Plan.ResourceScope = nil
		req.Resource.Producer = nil
		req.Input.Resource.Producer = nil
	}
	if !p.executionEnvelope {
		req.Plan.Execution = nil
	}
	return req
}

func (p *remote) call(ctx context.Context, req Request, out any) error {
	retained := p.retained
	r, path, err := Installed(p.directory, p.key)
	// A running process may still hold a release that has since been removed.
	if errors.Is(err, os.ErrNotExist) {
		r, path, err = Installed(retiredPath(p.directory), p.key)
		retained = true
	}
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(r.Manifest, p.manifest) || r.SHA256 != p.digest {
		return errors.New("installed release changed; restart with explicit configuration")
	}
	if !p.candidate {
		if err := p.AllCallsBlocked(); err != nil {
			return err
		}
		if req.Method == "plan" || req.Method == "execute" || req.Method == "metrics" {
			if err := p.NewChangesBlocked(); err != nil {
				return err
			}
			if retained {
				return ErrRetained
			}
		}
	}
	if req.Method != "handshake" {
		if err := p.negotiate(ctx); err != nil {
			return err
		}
	}
	if p.runtimeMetadata {
		identity := plugin.InvocationFrom(ctx)
		req.Invocation = &identity
	}
	req = p.prepareRequest(req)
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if len(b) > 8<<20 {
		return errors.New("plugin request too large")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path)
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdin = bytes.NewReader(b)
	// Credentials are passed explicitly through config; do not inherit API process secrets.
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + os.Getenv("HOME"), "TMPDIR=" + os.TempDir()}
	stdout := &limitedBuffer{limit: 16 << 20}
	stderr := &limitedBuffer{limit: 64 << 10}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err = cmd.Run(); err != nil {
		return fmt.Errorf("plugin %s %s failed: %w", p.manifest.ID, req.Method, err)
	}
	var response Response
	dec := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
	if err = dec.Decode(&response); err != nil {
		return fmt.Errorf("invalid plugin response: %w", err)
	}
	var extra any
	if err = dec.Decode(&extra); err != io.EOF {
		return errors.New("plugin wrote multiple responses")
	}
	if response.Protocol != Protocol {
		return errors.New("plugin response protocol mismatch")
	}
	if response.Error != "" {
		return responseError(p.manifest.ID, response)
	}
	if out == nil {
		return nil
	}
	dec = json.NewDecoder(bytes.NewReader(response.Result))
	dec.UseNumber()
	return dec.Decode(out)
}
func responseError(pluginID string, response Response) error {
	if len(response.Preflight) > 0 {
		return &plugin.PreflightError{Checks: response.Preflight}
	}
	if response.Denial != nil {
		details := plugin.SafeFailureDetails(*response.Denial)
		denial := &plugin.RuntimeError{Code: plugin.FailureInvalidRequest, Provider: &details}
		if plugin.ProviderDenied(denial) {
			return fmt.Errorf("plugin %s: %w", pluginID, denial)
		}
	}
	return fmt.Errorf("plugin %s: %s", pluginID, response.Error)
}
func (p *remote) ID() string                { return p.manifest.ID }
func (p *remote) ArtifactDigest() string    { return p.digest }
func (p *remote) Manifest() plugin.Manifest { return p.manifest }
func (p *remote) Health(ctx context.Context) plugin.Health {
	var h plugin.Health
	if err := p.call(ctx, Request{Method: "health"}, &h); err != nil {
		return plugin.Health{Status: "unhealthy", Message: err.Error(), CheckedAt: time.Now().UTC()}
	}
	if !p.candidate && h.Status == "healthy" {
		if err := p.NewChangesBlocked(); err != nil {
			h.Status, h.Message = "degraded", "blocked for new changes: "+err.Error()
		}
	}
	return h
}

type Action struct{ *remote }

func (p *Action) Preflight(ctx context.Context, plan plugin.ActionPlan) ([]plugin.PreflightCheck, error) {
	var out []plugin.PreflightCheck
	err := p.call(ctx, Request{Method: "preflight", Plan: plan}, &out)
	return out, err
}

func (p *Action) Plan(ctx context.Context, input plugin.ActionInput) (plugin.ActionPlan, error) {
	var out plugin.ActionPlan
	err := p.call(ctx, Request{Method: "plan", Input: input}, &out)
	return out, err
}
func (p *Action) Execute(ctx context.Context, plan plugin.ActionPlan) (plugin.ActionResult, error) {
	var out plugin.ActionResult
	err := p.call(ctx, Request{Method: "execute", Plan: plan}, &out)
	return out, err
}
func (p *Action) Inspect(ctx context.Context, plan plugin.ActionPlan) (string, error) {
	var out string
	err := p.call(ctx, Request{Method: "inspect", Plan: plan}, &out)
	return out, err
}
func (p *Action) Rollback(ctx context.Context, plan plugin.ActionPlan) (plugin.ActionResult, error) {
	var out plugin.ActionResult
	err := p.call(ctx, Request{Method: "rollback", Plan: plan}, &out)
	return out, err
}
func (p *Action) Ready(ctx context.Context, plan plugin.ActionPlan) error {
	return p.call(ctx, Request{Method: "ready", Plan: plan}, nil)
}

type Metrics struct{ *remote }

func (p *Metrics) ReadMetrics(ctx context.Context, res resource.Resource) (plugin.MetricsSnapshot, error) {
	var out plugin.MetricsSnapshot
	err := p.call(ctx, Request{Method: "metrics", Resource: res}, &out)
	return out, err
}
func (p *Metrics) ReadMetricsBetween(ctx context.Context, res resource.Resource, start, end time.Time) (plugin.MetricsSnapshot, error) {
	var out plugin.MetricsSnapshot
	err := p.call(ctx, Request{Method: "metrics_between", Resource: res, Start: start, End: end}, &out)
	return out, err
}

// ServeOnce is the SDK entry point for packaged plugins. Logs belong on stderr.
func ServeOnce(ctx context.Context, in io.Reader, out io.Writer, factory func(json.RawMessage) (plugin.Plugin, error)) error {
	var req Request
	b, err := io.ReadAll(io.LimitReader(in, (8<<20)+1))
	if err != nil {
		return err
	}
	if len(b) > 8<<20 {
		return errors.New("plugin request too large")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	if err = dec.Decode(&req); err != nil {
		return err
	}
	var extra any
	if err = dec.Decode(&extra); err != io.EOF {
		return errors.New("expected one request")
	}
	var result any
	if req.Protocol != Protocol {
		err = errors.New("unsupported protocol")
	} else {
		var p plugin.Plugin
		if req.Invocation != nil {
			ctx = plugin.WithInvocation(ctx, *req.Invocation)
		}
		p, err = factory(req.Config)
		if err == nil {
			action, actionOK := p.(plugin.RecoverableActionPlugin)
			preflight, preflightOK := p.(plugin.PreflightActionPlugin)
			metrics, metricsOK := p.(plugin.WindowedMetricsPlugin)
			switch req.Method {
			case "handshake":
				result = struct {
					RuntimeMetadata   bool            `json:"runtime_metadata"`
					ExecutionEnvelope bool            `json:"execution_envelope"`
					Preflight         bool            `json:"preflight"`
					Manifest          plugin.Manifest `json:"manifest"`
					Recovery          bool            `json:"recovery"`
					Windowed          bool            `json:"windowed"`
				}{true, true, preflightOK, p.Manifest(), actionOK, metricsOK}
			case "preflight":
				if preflightOK {
					result, err = preflight.Preflight(ctx, req.Plan)
				} else {
					err = errors.New("live preflight contract required")
				}
			case "health":
				result = p.Health(ctx)
			case "plan":
				if actionOK {
					result, err = action.Plan(ctx, req.Input)
				} else {
					err = errors.New("recovery action contract required")
				}
			case "execute":
				if actionOK {
					result, err = action.Execute(ctx, req.Plan)
				} else {
					err = errors.New("unsupported execute")
				}
			case "inspect":
				if actionOK {
					result, err = action.Inspect(ctx, req.Plan)
				} else {
					err = errors.New("unsupported inspect")
				}
			case "rollback":
				if actionOK {
					result, err = action.Rollback(ctx, req.Plan)
				} else {
					err = errors.New("unsupported rollback")
				}
			case "ready":
				if actionOK {
					err = action.Ready(ctx, req.Plan)
				} else {
					err = errors.New("unsupported readiness")
				}
			case "metrics":
				if metricsOK {
					result, err = metrics.ReadMetrics(ctx, req.Resource)
				} else {
					err = errors.New("windowed metrics contract required")
				}
			case "metrics_between":
				if metricsOK {
					result, err = metrics.ReadMetricsBetween(ctx, req.Resource, req.Start, req.End)
				} else {
					err = errors.New("unsupported windowed metrics")
				}
			default:
				err = errors.New("unknown plugin method")
			}
		}
	}
	response := Response{Protocol: Protocol}
	if err != nil {
		response.Error = err.Error()
		var blocked *plugin.PreflightError
		if errors.As(err, &blocked) {
			response.Preflight = blocked.Checks
		}
		var failure *plugin.RuntimeError
		if plugin.ProviderDenied(err) && errors.As(err, &failure) {
			details := plugin.SafeFailureDetails(*failure.Provider)
			response.Denial = &details
		}
	} else {
		response.Result, err = json.Marshal(result)
		if err != nil {
			return err
		}
	}
	return json.NewEncoder(out).Encode(response)
}
