package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// FirstRunOptions drives the guided first discovery and evidence collection.
type FirstRunOptions struct {
	// BaseURL is the running API, e.g. http://127.0.0.1:8080.
	BaseURL string
	// Token is a bearer token; empty when the API runs without auth.
	Token string
	// MaxResources bounds how many discovered resources get a collection request.
	MaxResources int
	// Wait bounds how long to wait for each collection to finish.
	Wait   time.Duration
	Client *http.Client
}

// ProviderSummary is one discovery provider's outcome.
type ProviderSummary struct {
	PluginID  string `json:"plugin_id"`
	Count     int    `json:"count"`
	Complete  bool   `json:"complete"`
	ErrorCode string `json:"error_code,omitempty"`
}

// ResourceOutcome is the evidence result for one resource.
type ResourceOutcome struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Collection string `json:"collection"` // succeeded | degraded | failed | pending | rejected | timed_out
	Quality    string `json:"quality,omitempty"`
	Eligible   bool   `json:"eligible"`
	Detail     string `json:"detail"`
}

// FirstRunReport is the machine-readable result.
type FirstRunReport struct {
	SchemaVersion string            `json:"schema_version"`
	Providers     []ProviderSummary `json:"providers"`
	Discovered    int               `json:"discovered"`
	Resources     []ResourceOutcome `json:"resources"`
	State         string            `json:"state"` // ready | waiting_for_history | nothing_discovered | blocked
	Summary       string            `json:"summary"`
	Next          []string          `json:"next_steps"`
	// SetupRequired means accounts are on and there is no administrator yet.
	SetupRequired bool `json:"setup_required,omitempty"`
}

type apiError struct {
	status int
	msg    string
}

func (e apiError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.status, e.msg) }

// FirstRun runs real discovery, then real evidence collection, against the
// configured systems. It never fabricates results: when history is too short
// it reports waiting, not a recommendation.
func FirstRun(ctx context.Context, opts FirstRunOptions) (FirstRunReport, error) {
	if opts.Client == nil {
		opts.Client = &http.Client{Timeout: 60 * time.Second}
	}
	if opts.MaxResources <= 0 {
		opts.MaxResources = 3
	}
	if opts.Wait <= 0 {
		opts.Wait = 90 * time.Second
	}
	c := apiClient{base: opts.BaseURL, bearer: opts.Token, http: opts.Client}
	report := FirstRunReport{SchemaVersion: "consize.first-run/v1", Providers: []ProviderSummary{}, Resources: []ResourceOutcome{}}

	if err := probeHealth(ctx, opts.Client, trimScheme(opts.BaseURL)); err != nil {
		return report, fmt.Errorf("the API is not reachable at %s (%v); start it with `consize up`", opts.BaseURL, err)
	}

	// Older servers have no status endpoint, and discovery does not need it.
	report.SetupRequired, _ = SetupRequired(ctx, opts.BaseURL, opts.Client)

	var discovery struct {
		Providers []struct {
			PluginID string `json:"plugin_id"`
			Count    int    `json:"count"`
			Scan     *struct {
				Complete  bool   `json:"complete"`
				ErrorCode string `json:"error_code"`
			} `json:"scan"`
		} `json:"providers"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/discovery", nil, &discovery); err != nil {
		return report, explainDiscoveryError(err)
	}
	for _, p := range discovery.Providers {
		s := ProviderSummary{PluginID: p.PluginID, Count: p.Count, Complete: true}
		if p.Scan != nil {
			s.Complete, s.ErrorCode = p.Scan.Complete, p.Scan.ErrorCode
		}
		report.Discovered += p.Count
		report.Providers = append(report.Providers, s)
	}
	if report.Discovered == 0 {
		report.State = "nothing_discovered"
		report.Summary = "Discovery completed but found no resources."
		report.Next = []string{
			"check kubernetes.discovery.namespaces and label_selector in the config (an empty scope means all namespaces)",
			"confirm the identity can list Deployments: kubectl auth can-i list deployments --all-namespaces",
			"rerun `consize doctor` to see which layer is blocked",
		}
		return report, nil
	}

	var inventory struct {
		Resources []struct {
			Resource struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"resource"`
		} `json:"resources"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/resources/inventory", nil, &inventory); err != nil {
		return report, fmt.Errorf("read inventory: %w", err)
	}
	for i, row := range inventory.Resources {
		if i >= opts.MaxResources {
			break
		}
		report.Resources = append(report.Resources, c.collect(ctx, row.Resource.ID, row.Resource.Name, opts.Wait))
	}

	ready, waiting, failed := 0, 0, 0
	for _, r := range report.Resources {
		switch {
		case r.Eligible:
			ready++
		case r.Collection == "failed" || r.Collection == "rejected" || r.Collection == "timed_out":
			failed++
		default:
			waiting++
		}
	}
	switch {
	case ready > 0:
		report.State = "ready"
		report.Summary = fmt.Sprintf("%d resource(s) discovered; evidence is sufficient for %d of the %d checked.", report.Discovered, ready, len(report.Resources))
		report.Next = []string{"open the UI and review recommendations; nothing is applied without explicit approval"}
	case failed > 0 && waiting == 0:
		report.State = "blocked"
		report.Summary = fmt.Sprintf("%d resource(s) discovered, but evidence collection did not succeed.", report.Discovered)
		report.Next = []string{"rerun `consize doctor` and fix any prometheus failures", "see `consize logs` for the collection error"}
	default:
		report.State = "waiting_for_history"
		report.Summary = fmt.Sprintf("%d resource(s) discovered. Evidence is collected but not yet sufficient for a recommendation.", report.Discovered)
		report.Next = []string{"no recommendation is produced from weak evidence; rerun `consize first-run` once Prometheus has covered the configured window"}
	}
	return report, nil
}

func (c apiClient) collect(ctx context.Context, id, name string, wait time.Duration) ResourceOutcome {
	out := ResourceOutcome{ID: id, Name: name}
	var op struct {
		ID string `json:"id"`
	}
	err := c.do(ctx, http.MethodPost, "/api/evidence/collections", map[string]string{"resource_id": id}, &op)
	if err != nil {
		out.Collection, out.Detail = "rejected", describeCollectionError(err)
		return out
	}
	deadline := time.Now().Add(wait)
	for {
		var col struct {
			State     string `json:"state"`
			ErrorCode string `json:"error_code"`
			Assess    *struct {
				State    string `json:"state"`
				Eligible bool   `json:"eligible"`
			} `json:"assessment"`
		}
		if err := c.do(ctx, http.MethodGet, "/api/evidence/collections?id="+url.QueryEscape(op.ID), nil, &col); err != nil {
			out.Collection, out.Detail = "failed", err.Error()
			return out
		}
		if col.State == "succeeded" || col.State == "degraded" || col.State == "failed" {
			out.Collection = col.State
			if col.Assess != nil {
				out.Quality, out.Eligible = col.Assess.State, col.Assess.Eligible
			}
			switch {
			case col.State == "failed":
				out.Detail = "collection failed (" + col.ErrorCode + ")"
			case out.Eligible:
				out.Detail = "evidence meets the quality gates"
			default:
				out.Detail = "collected, but evidence does not yet meet the quality gates (" + out.Quality + ")"
			}
			return out
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			out.Collection, out.Detail = "timed_out", "collection is still "+col.State+"; check again with GET /api/evidence/collections"
			return out
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

type apiClient struct {
	base, bearer string
	http         *http.Client
}

func (c apiClient) do(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		return apiError{status: resp.StatusCode, msg: e.Error}
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

func explainDiscoveryError(err error) error {
	if e, ok := err.(apiError); ok {
		switch e.status {
		case http.StatusUnauthorized, http.StatusForbidden:
			return fmt.Errorf("discovery was refused (%s); this API has auth enabled, so pass an API token that may run discovery with -token-env", e)
		case http.StatusConflict:
			return fmt.Errorf("a discovery run is already in progress; wait for it and rerun")
		case http.StatusBadGateway:
			return fmt.Errorf("discovery did not complete. If Kubernetes is disabled in your config, enable it with `consize init -kube-context NAME -force`; otherwise run `consize doctor` to find the failing layer")
		}
	}
	return fmt.Errorf("discovery failed: %w", err)
}

func describeCollectionError(err error) string {
	if e, ok := err.(apiError); ok {
		switch e.status {
		case http.StatusConflict:
			return "another collection for this resource is already pending"
		case http.StatusBadRequest:
			return "resource or window is not eligible for collection"
		case http.StatusServiceUnavailable:
			return "collection is unavailable; durable storage and a metrics plugin are required"
		}
	}
	return err.Error()
}

func trimScheme(base string) string {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return base
	}
	return u.Host
}
