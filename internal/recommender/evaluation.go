package recommender

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/recommender/calculation"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/evidence/quality"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
	validation "k8s.io/apimachinery/pkg/util/validation"
)

const AlgorithmVersion = "2.0.0"

// Result is a decision, including a non-recommendation. A failed dimension does
// not suppress independent decisions for another container or resource kind.
type Result struct {
	Status         string                `json:"status"`
	Code           string                `json:"code"`
	Message        string                `json:"message"`
	Container      string                `json:"container,omitempty"`
	ResourceKind   string                `json:"resource_kind"`
	Quality        *quality.Assessment   `json:"quality,omitempty"`
	Confidence     *ConfidenceReport     `json:"confidence,omitempty"`
	Recommendation *store.Recommendation `json:"recommendation,omitempty"`
}
type OutcomeError struct{ Results []Result }

func (e *OutcomeError) Error() string {
	if len(e.Results) > 0 {
		return e.Results[0].Code + ": " + e.Results[0].Message
	}
	return "no actionable recommendation"
}
func (e *OutcomeError) Unwrap() error {
	for _, r := range e.Results {
		if r.Quality != nil && !r.Quality.Eligible {
			return &quality.BlockedError{Assessment: *r.Quality}
		}
	}
	return nil
}

type target struct {
	Name           string
	Request, Limit int64
	LimitPresent   bool
	Invalid        bool
}
type mappedQuantity struct{ Resource, Unit, Value string }
type mappedContainer struct {
	Name, Kind, RestartPolicy string
	Requests, Limits          []mappedQuantity
}

func validateConfig(c bootstrap.RecommenderConfig) error {
	if c.ResourceKind != "cpu" && c.ResourceKind != "memory" {
		return errors.New("resource_kind must be cpu or memory")
	}
	for _, v := range []float64{c.HeadroomRatio, c.MinReductionRatio, c.MaxReductionRatio} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return errors.New("non-finite safety configuration")
		}
	}
	if c.HeadroomRatio < 1 || c.HeadroomRatio > 100 || c.MaxReductionRatio <= 0 || c.MaxReductionRatio > .25 || c.MinReductionRatio < 0 || c.MinReductionRatio > c.MaxReductionRatio {
		return errors.New("headroom must be within [1,100], and reduction bounds within (0,0.25]")
	}
	if c.MinimumRequest <= 0 || c.MinimumChange <= 0 || c.Rounding <= 0 || c.NoChangeTolerance < 0 {
		return errors.New("minimum request/change and rounding must be positive; tolerance must be non-negative")
	}
	if c.ConfidenceProfile != "standard" && c.ConfidenceProfile != "lab" {
		return errors.New("confidence_profile must be standard or lab")
	}
	if c.LimitStrategy != "preserve" && c.LimitStrategy != "require_limit" {
		return errors.New("limit_strategy must be preserve or require_limit")
	}
	if c.MetricsPluginID == "" || c.ActionPluginID == "" {
		return errors.New("recommendation metrics and action plugin IDs must be configured explicitly")
	}
	return nil
}
func (r *HeadroomRecommender) configurations() ([]bootstrap.RecommenderConfig, error) {
	kinds := append([]string(nil), r.cfg.ResourceKinds...)
	if len(kinds) == 0 {
		kinds = []string{r.cfg.ResourceKind}
	}
	if len(kinds) > 2 {
		return nil, errors.New("at most CPU and memory may be configured")
	}
	for kind := range r.cfg.Bounds {
		if kind != "cpu" && kind != "memory" {
			return nil, errors.New("bounds key must be cpu or memory")
		}
	}
	sort.Strings(kinds)
	out := []bootstrap.RecommenderConfig{}
	seen := map[string]bool{}
	for _, kind := range kinds {
		if seen[kind] {
			return nil, errors.New("duplicate resource kind")
		}
		seen[kind] = true
		c := r.cfg
		if kind != c.ResourceKind {
			c.ResourceKind = kind
			c.MetricKey = ""
			c.CurrentRequestKey = ""
			c.CurrentLimitKey = ""
			c.MinimumRequest = 0
			c.MinimumChange = 0
			c.Rounding = 0
			c.NoChangeTolerance = 0
		}
		c = withDefaults(c)
		if bounds, ok := c.Bounds[kind]; ok {
			if bounds.MinimumRequest != 0 {
				c.MinimumRequest = bounds.MinimumRequest
			}
			if bounds.MinimumChange != 0 {
				c.MinimumChange = bounds.MinimumChange
			}
			if bounds.Rounding != 0 {
				c.Rounding = bounds.Rounding
			}
			c.NoChangeTolerance = bounds.NoChangeTolerance
		}
		if err := validateConfig(c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// Evaluate uses one explicit assessment clock and detached inputs. The trace,
// fingerprint and numeric proposal depend on the inputs, not wall-clock IDs.
func (r *HeadroomRecommender) Evaluate(ctx context.Context, in Input, now time.Time) ([]Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	configs, err := r.configurations()
	if err != nil {
		return nil, err
	}
	if in.Resource.Type != resource.TypeKubernetesDeployment {
		return nil, fmt.Errorf("unsupported resource type %q", in.Resource.Type)
	}
	b, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	if len(b) > 4<<20 {
		return nil, errors.New("recommendation input exceeds 4MiB")
	}
	var frozen Input
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.UseNumber()
	if err = decoder.Decode(&frozen); err != nil {
		return nil, err
	}
	in = frozen
	if len(in.Evidence) > 64 {
		return nil, errors.New("too many evidence snapshots")
	}
	snapshots := map[string]bool{}
	for _, s := range in.Evidence {
		key := s.PluginID
		if snapshots[key] {
			return nil, errors.New("ambiguous evidence snapshots for one provider")
		}
		snapshots[key] = true
	}
	out := []Result{}
	for _, cfg := range configs {
		targets, err := targetsFor(in.Resource, cfg)
		if err != nil {
			out = append(out, Result{Status: "blocked", Code: "invalid_container_inventory", Message: err.Error(), ResourceKind: cfg.ResourceKind})
			continue
		}
		var snap plugin.MetricsSnapshot
		for _, s := range in.Evidence {
			if s.PluginID == cfg.MetricsPluginID {
				snap = s
			}
		}
		targetCount := len(targets)
		if raw, ok := in.Resource.Metadata["mapping"].(map[string]any); ok {
			data, _ := json.Marshal(raw["containers"])
			var containers []mappedContainer
			_ = json.Unmarshal(data, &containers)
			for _, c := range containers {
				if c.Kind == "init_container" && c.RestartPolicy == "Always" {
					targetCount++
				}
			}
		}
		for _, t := range targets {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			out = append(out, evaluateTarget(in.Resource, snap, t, cfg, now, targetCount))
		}
	}
	return out, nil
}
func evaluateTarget(res resource.Resource, snapshot plugin.MetricsSnapshot, t target, c bootstrap.RecommenderConfig, now time.Time, count int) Result {
	result := Result{Container: t.Name, ResourceKind: c.ResourceKind}
	fail := func(status, code, message string) Result {
		result.Status = status
		result.Code = code
		result.Message = message
		return result
	}
	if t.Invalid || t.Request <= 0 || t.Limit < 0 || t.LimitPresent && t.Request > t.Limit {
		return fail("blocked", "invalid_current_configuration", "A positive request and a compatible limit are required.")
	}
	if c.LimitStrategy == "require_limit" && !t.LimitPresent {
		return fail("blocked", "limit_required", "This limit strategy requires an explicit limit.")
	}
	if res.LifecycleState != "" && res.LifecycleState != resource.LifecycleActive {
		return fail("blocked", "resource_inactive", "A current active resource snapshot is required.")
	}
	metric := c.MetricKey
	scoped := plugin.ContainerSignal(t.Name, metric)
	if t.Name != "" {
		found := false
		for _, record := range snapshot.Records {
			if record.Signal == scoped {
				found = true
			}
		}
		if found {
			c.MetricKey = scoped
		} else if count > 1 {
			return fail("insufficient_evidence", "container_evidence_missing", "Container-specific evidence is required; workload totals cannot be divided among containers.")
		}
	}
	confidence := AssessConfidence(c, res, snapshot, now)
	result.Confidence = &confidence
	assessment := AssessQuality(c, res, snapshot, now)
	result.Quality = &assessment
	if !assessment.Eligible {
		return fail("insufficient_evidence", "evidence_not_qualified", "Evidence must pass the configured quality gates.")
	}
	unit := "bytes"
	scale := int64(1)
	if c.ResourceKind == "cpu" {
		unit = "cores"
		scale = 1000
	}
	record, err := snapshot.Measurement(c.MetricKey, unit, now)
	if err != nil {
		return fail("insufficient_evidence", "measurement_invalid", "A usable canonical measurement with sealed provenance is required.")
	}
	if strings.HasPrefix(c.MetricKey, "container:") {
		peak, peakErr := snapshot.Measurement(quality.BaseSignal(c.MetricKey)+"_max", unit, now)
		if peakErr != nil {
			return fail("insufficient_evidence", "measurement_invalid", "A usable canonical peak measurement with sealed provenance is required.")
		}
		if record.Extensions["mapping_container"] != t.Name || peak.Extensions["mapping_container"] != t.Name {
			return fail("blocked", "container_identity_mismatch", "Evidence is not bound to the target container.")
		}
	}
	if !confidence.Eligible {
		return fail("blocked", "confidence_insufficient", "Confidence or a mandatory recommendation safety gate is not satisfied.")
	}
	proposed, bounds, err := calculate(t.Request, *record.Value, scale, c)
	if err != nil {
		return fail("blocked", "invalid_quantity", err.Error())
	}
	if proposed >= t.Request {
		return fail("no_op", "no_safe_reduction", "Usage, retained headroom and minimum request leave no safe reduction.")
	}
	change := t.Request - proposed
	if change < c.MinimumChange || change <= c.NoChangeTolerance || new(big.Rat).SetFrac(big.NewInt(change), big.NewInt(t.Request)).Cmp(rational(c.MinReductionRatio)) < 0 {
		return fail("no_op", "change_below_threshold", "The reduction is below the configured minimum change or tolerance.")
	}
	resourceID, err := store.RecommendationResourceFingerprint(res)
	if err != nil {
		return fail("blocked", "resource_snapshot_invalid", "The resource snapshot cannot be fingerprinted.")
	}
	scope := c.ResourceKind + ":" + t.Name
	configBytes, _ := json.Marshal(c)
	evidenceRefs := evidenceIDs(snapshot)
	fingerprintEvidence := append([]string(nil), evidenceRefs...)
	sort.Strings(fingerprintEvidence)
	inputBytes, _ := json.Marshal(struct {
		Resource, Version, Scope string
		Config                   json.RawMessage
		Evidence                 []string
	}{resourceID, AlgorithmVersion, scope, configBytes, fingerprintEvidence})
	sum := sha256.Sum256(inputBytes)
	trace := map[string]any{"version": AlgorithmVersion, "resource_fingerprint": resourceID, "input_fingerprint": hex.EncodeToString(sum[:]), "scope": scope, "configuration": c, "resource_snapshot": map[string]any{"identity": res.ID, "current_state": res.CurrentState, "metadata": res.Metadata, "provider_version": res.Metadata["resource_version"], "container": t.Name}, "metric": c.MetricKey, "observed": *record.Value, "observation_unit": unit, "request_unit": map[bool]string{true: "millicores", false: "bytes"}[scale == 1000], "current_request": t.Request, "proposed_request": proposed, "limit_strategy": c.LimitStrategy, "bounds_applied": bounds}
	patch := map[string]any{"resource": c.ResourceKind, "current_request": t.Request, "proposed_request": proposed, "current_limit": t.Limit, "proposed_limit": t.Limit}
	if t.Name != "" {
		patch["container"] = t.Name
	}
	current := map[string]any{"resource": c.ResourceKind, "request": t.Request, "limit": t.Limit}
	next := map[string]any{"resource": c.ResourceKind, "request": proposed, "limit": t.Limit}
	if t.Name != "" {
		current["container"] = t.Name
		next["container"] = t.Name
	}
	rec := store.Recommendation{ResourceID: res.ID, PluginID: c.ActionPluginID, AlgorithmID: BuiltInHeadroomAlgorithmID, AlgorithmVersion: AlgorithmVersion, ActionType: c.ActionType, Title: fmt.Sprintf("Reduce %s request for %s", c.ResourceKind, res.Name), Summary: "Retain configured headroom and preserve limits. Reserved capacity is not verified billing savings.", Current: current, Proposed: next, Parameters: map[string]any{"patch": patch, "proposed": next, "headroom": trace, "quality_assessment": assessment, "confidence_assessment": confidence, "verification_plan": map[string]any{"metrics_plugin_id": c.MetricsPluginID, "checks": []string{"workload health", "post-action evidence"}}, "algorithm": trace}, Confidence: confidence.Label, Risk: riskFor(res, float64(change)/float64(t.Request)), Evidence: append([]string{fmt.Sprintf("%s %s: %d → %d; limits preserved", t.Name, c.ResourceKind, t.Request, proposed)}, confidence.Reasons...), EvidenceRefs: evidenceRefs, EvidenceSnapshot: snapshot.Records, Status: store.RecommendationPending}
	result.Status = "actionable"
	result.Code = "headroom_reduction"
	result.Message = "Qualified usage supports a bounded request reduction."
	result.Recommendation = &rec
	return result
}
func rational(v float64) *big.Rat {
	r, _ := new(big.Rat).SetString(strconv.FormatFloat(v, 'f', -1, 64))
	return r
}
func calculate(current int64, observed float64, scale int64, c bootstrap.RecommenderConfig) (int64, []string, error) {
	return calculation.Calculate(current, observed, scale, calculation.Config{HeadroomRatio: c.HeadroomRatio, MaxReductionRatio: c.MaxReductionRatio, MinimumRequest: c.MinimumRequest, Rounding: c.Rounding})
}

func integer(v any) (int64, error) {
	switch x := v.(type) {
	case int64:
		return x, nil
	case int:
		return int64(x), nil
	case string:
		return strconv.ParseInt(x, 10, 64)
	case json.Number:
		return x.Int64()
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Trunc(x) != x || math.Abs(x) > 1<<53 {
			return 0, errors.New("inexact integer quantity")
		}
		return int64(x), nil
	}
	return 0, errors.New("invalid integer quantity")
}
func targetsFor(res resource.Resource, c bootstrap.RecommenderConfig) ([]target, error) {
	mapping, ok := res.Metadata["mapping"].(map[string]any)
	if !ok {
		req, e := integer(res.CurrentState[c.CurrentRequestKey])
		lim := int64(0)
		v, present := res.CurrentState[c.CurrentLimitKey]
		if present {
			var err error
			lim, err = integer(v)
			if err != nil {
				e = err
			}
		}
		return []target{{Request: req, Limit: lim, LimitPresent: present, Invalid: e != nil}}, nil
	}
	if mapping["version"] != "kubernetes-deployment-mapper-v1" {
		return nil, errors.New("unsupported container inventory version")
	}
	data, err := json.Marshal(mapping["containers"])
	if err != nil {
		return nil, err
	}
	var containers []mappedContainer
	if err = json.Unmarshal(data, &containers); err != nil {
		return nil, err
	}
	if len(containers) == 0 || len(containers) > 64 {
		return nil, errors.New("container inventory must contain between 1 and 64 entries")
	}
	out := []target{}
	seen := map[string]bool{}
	for _, container := range containers {
		if len(validation.IsDNS1123Label(container.Name)) != 0 || seen[container.Name] {
			return nil, errors.New("missing or duplicate container identity")
		}
		seen[container.Name] = true
		if container.Kind != "container" {
			continue
		}
		t := target{Name: container.Name}
		found := false
		for _, entry := range []struct {
			list  []mappedQuantity
			limit bool
		}{{container.Requests, false}, {container.Limits, true}} {
			matched := false
			for _, q := range entry.list {
				if q.Resource != c.ResourceKind {
					continue
				}
				if matched {
					t.Invalid = true
				}
				matched = true
				unit := "bytes"
				if c.ResourceKind == "cpu" {
					unit = "millicores"
				}
				n, e := integer(q.Value)
				if e != nil || q.Unit != unit {
					t.Invalid = true
				}
				if entry.limit {
					t.Limit = n
					t.LimitPresent = true
				} else {
					t.Request = n
					found = true
				}
			}
		}
		t.Invalid = t.Invalid || !found
		out = append(out, t)
	}
	if len(out) == 0 {
		return nil, errors.New("no regular containers in resource")
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
