package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/preflight"
	"github.com/consize-oss/consize/internal/recommendation"
	"github.com/consize-oss/consize/internal/safety"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

// Policy states of the safety view. "Not evaluated" and "evaluating" belong to
// the client: every response here carries an evaluation.
const (
	PolicyAllowed        = "allowed"
	PolicyConstrained    = "constrained"
	PolicyReviewRequired = "review_required"
	PolicyDenied         = "denied"
)

// Preflight states of the safety view.
const (
	PreflightNotRun      = "not_run"
	PreflightRunning     = "running"
	PreflightPassed      = "passed"
	PreflightWarning     = "warning"
	PreflightBlocked     = "blocked"
	PreflightExpired     = "expired"
	PreflightStale       = "stale"
	PreflightFailed      = "failed"
	PreflightUnavailable = "unavailable"
)

// PolicyList is the active policy set and what can enforce it.
type PolicyList struct {
	Policies []policy.Summary `json:"policies"`
	Health   SafetyHealth     `json:"health"`
}

type SafetyHealth struct {
	ReloadSupported  bool               `json:"reload_supported"`
	PreflightHistory bool               `json:"preflight_history"`
	DurableWorker    bool               `json:"durable_worker"`
	Verification     bool               `json:"verification_enabled"`
	ActionPlugins    []ActionCapability `json:"action_plugins"`
}

type ActionCapability struct {
	PluginID  string `json:"plugin_id"`
	Preflight bool   `json:"preflight"`
}

type PolicyValidation struct {
	Valid        bool     `json:"valid"`
	ConfigDigest string   `json:"config_digest,omitempty"`
	Rules        int      `json:"rules"`
	Warnings     []string `json:"warnings"`
	Error        string   `json:"error,omitempty"`
}

// Conflict is the body of a refused request. Code is stable; Error is for
// people.
type Conflict struct {
	Error     string           `json:"error"`
	Code      string           `json:"code"`
	Revision  string           `json:"revision,omitempty"`
	NextSteps []string         `json:"next_steps,omitempty"`
	Decision  *policy.Decision `json:"decision,omitempty"`
}

// SafetyView is everything a client needs to show and offer actions for one
// recommendation. Clients must not derive modes or states themselves.
type SafetyView struct {
	RecommendationID     int64        `json:"recommendation_id"`
	RecommendationStatus string       `json:"recommendation_status"`
	ResourceID           string       `json:"resource_id"`
	Revision             string       `json:"revision"`
	EvaluatedAt          time.Time    `json:"evaluated_at"`
	Modes                []SafetyMode `json:"modes"`
}

type SafetyMode struct {
	Mode        string          `json:"mode"`
	Available   bool            `json:"available"`
	ReasonCodes []string        `json:"reason_codes"`
	NextSteps   []string        `json:"next_steps"`
	Policy      SafetyPolicy    `json:"policy"`
	Preflight   SafetyPreflight `json:"preflight"`
}

type SafetyPolicy struct {
	State    string          `json:"state"`
	Decision policy.Decision `json:"decision"`
}

type SafetyPreflight struct {
	State        string               `json:"state"`
	StaleReasons []string             `json:"stale_reasons"`
	Operation    *preflight.Operation `json:"operation,omitempty"`
}

type PreflightList struct {
	Operations []preflight.Operation `json:"operations"`
	// Truncated means older operations were too many to read.
	Truncated bool `json:"truncated"`
}

type preflightRequest struct {
	Mode             string `json:"mode"`
	ExpectedRevision string `json:"expected_revision"`
}

var safetyModes = []string{policy.ModeDryRun, policy.ModeApproved}

// Reason codes that make a mode unavailable, with what to do about each.
var nextSteps = map[string]string{
	"recommendation_not_actionable": "Generate a new recommendation for this resource.",
	"recommendation_expired":        "Generate a new recommendation from current evidence.",
	"execution_in_progress":         "Follow the running job before requesting another change.",
	"stale_resource":                "Run discovery, then generate a new recommendation.",
	"action_plugin_unavailable":     "Configure an action plugin that supports this resource and action.",
	"preflight_unsupported":         "Use an action plugin that implements live preflight.",
	"rollback_unsupported":          "Use an action plugin that implements inspection, readiness and rollback.",
	"low_confidence":                "Collect more evidence; execution needs medium or high confidence.",
	"review_required":               "Accept the recommendation, then execute it.",
	"revision_conflict":             "Reload the recommendation and review it before retrying.",
	"resource_missing":              "Run discovery and confirm the workload exists.",
	"evidence_not_qualified":        "Collect more evidence, then try again.",
	"evidence_changed":              "Regenerate the recommendation from current evidence.",
	"proposal_no_longer_supported":  "Regenerate the recommendation from current evidence.",
	"confidence_insufficient":       "Collect more evidence, then try again.",
	"verification_disabled":         "Enable metrics verification.",
	"worker_unavailable":            "Configure a durable state store.",
	safety.BlockerVerification:      "Fix the verification settings; see the verification reference.",
	safety.BlockerMetrics:           "Configure a metrics plugin that supports time windows for this resource.",
	safety.BlockerResourceBusy:      "Finish or reconcile the other action on this resource first.",
	safety.BlockerPlugin:            "Activate a trusted release of the action and metrics plugins.",
	"policy_denied":                 "Read the decision reasons; change the recommendation or ask a policy owner.",
	"policy_recommend_only":         "Policy allows advice only; apply the change outside Consize if appropriate.",
}

func (s *Server) registerSafety(mux *http.ServeMux) {
	mux.HandleFunc("/api/policies", s.protect(auth.RoleViewer, method(http.MethodGet, s.handlePolicies)))
	mux.HandleFunc("/api/policies/{id}", s.protect(auth.RoleViewer, method(http.MethodGet, s.handlePolicy)))
	mux.HandleFunc("/api/policies/validate", s.protect(auth.RoleAdmin, method(http.MethodPost, s.handlePolicyValidate)))
	mux.HandleFunc("/api/policies/reload", s.protect(auth.RoleAdmin, method(http.MethodPost, s.handlePolicyReload)))
	mux.HandleFunc("/api/recommendations/{id}/safety", s.protect(auth.RoleViewer, method(http.MethodGet, s.handleSafety)))
	mux.HandleFunc("/api/recommendations/{id}/evaluate", s.protect(auth.RoleOperator, method(http.MethodPost, s.handleEvaluate)))
	mux.HandleFunc("/api/recommendations/{id}/preflight", s.protect(auth.RoleOperator, method(http.MethodPost, s.handlePreflightStart)))
	mux.HandleFunc("/api/recommendations/{id}/preflights", s.protect(auth.RoleViewer, method(http.MethodGet, s.handlePreflightList)))
	mux.HandleFunc("/api/preflights/{id}", s.protect(auth.RoleViewer, method(http.MethodGet, s.handlePreflight)))
	mux.HandleFunc("/api/preflights/{id}/cancel", s.protect(auth.RoleOperator, method(http.MethodPost, s.handlePreflightCancel)))
}

func method(want string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != want {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next(w, r)
	}
}

func writeConflict(w http.ResponseWriter, status int, code, message string) {
	c := Conflict{Error: message, Code: code}
	if step := nextSteps[code]; step != "" {
		c.NextSteps = []string{step}
	}
	writeJSON(w, status, c)
}

func (s *Server) safetyHealth() SafetyHealth {
	h := SafetyHealth{ReloadSupported: s.policies.Active().Source == policy.SourceFile, PreflightHistory: s.preflights != nil, DurableWorker: s.controller != nil, Verification: s.cfg.Verification.Enabled, ActionPlugins: []ActionCapability{}}
	for _, m := range s.plugins.Manifests() {
		if m.Category == plugin.CategoryAction {
			h.ActionPlugins = append(h.ActionPlugins, ActionCapability{PluginID: m.ID, Preflight: slices.Contains(m.Capabilities, plugin.CapabilityActionPreflight)})
		}
	}
	return h
}

func (s *Server) handlePolicies(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, PolicyList{Policies: []policy.Summary{s.policies.Active()}, Health: s.safetyHealth()})
}

func (s *Server) handlePolicy(w http.ResponseWriter, r *http.Request) {
	active := s.policies.Active()
	if r.PathValue("id") != active.PolicyID {
		writeError(w, http.StatusNotFound, "policy not found")
		return
	}
	writeJSON(w, http.StatusOK, active)
}

// handlePolicyValidate checks a proposed document. It activates nothing.
func (s *Server) handlePolicyValidate(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "policy document exceeds 1 MiB")
		return
	}
	out := PolicyValidation{Warnings: []string{}}
	digest, rules, err := policy.Check(data)
	if err != nil {
		out.Error = err.Error()
		writeJSON(w, http.StatusOK, out)
		return
	}
	out.Valid, out.ConfigDigest, out.Rules = true, digest, len(rules)
	resources, err := s.st.ListResources(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "inventory is unavailable")
		return
	}
	out.Warnings = append(out.Warnings, policy.Unmatched(rules, resources)...)
	writeJSON(w, http.StatusOK, out)
}

// handlePolicyReload re-reads the configured file. The caller supplies no
// content or path. Other processes, such as a separate worker, are not touched.
func (s *Server) handlePolicyReload(w http.ResponseWriter, r *http.Request) {
	if s.policies.Active().Source != policy.SourceFile {
		writeConflict(w, http.StatusConflict, "policy_not_file", "no policy file is configured")
		return
	}
	if s.audit == nil {
		writeError(w, http.StatusServiceUnavailable, "audit store unavailable")
		return
	}
	// Who asked is recorded before anything changes.
	identity, _ := auth.FromContext(r.Context())
	correlation := correlationFromContext(r.Context())
	if _, err := s.audit.Append(r.Context(), audit.Input{
		IdempotencyKey: correlation + ":policy_reload:" + identity.Subject + ":" + strconv.FormatInt(time.Now().UnixNano(), 10),
		Type:           "policy.reload_requested", Family: audit.FamilyPolicy, Kind: audit.KindObservation,
		Actor: audit.Actor{Type: "user", ID: identity.Subject}, Source: "api", CorrelationID: correlation,
		Result: audit.ResultRequested, Severity: audit.SeverityInfo, Visibility: audit.VisibilitySummary,
		ReasonCode: "policy_reload_requested", Summary: "Policy reload requested",
	}); err != nil {
		writeError(w, http.StatusServiceUnavailable, "policy reload could not be audited")
		return
	}
	if err := s.policies.Reload(r.Context()); err != nil {
		writeConflict(w, http.StatusUnprocessableEntity, "policy_invalid", "previous policy set stays active: "+policy.PublicError(err))
		return
	}
	writeJSON(w, http.StatusOK, s.policies.Active())
}

// subject is a recommendation with what would act on it.
type subject struct {
	rec    store.Recommendation
	res    resource.Resource
	action plugin.ActionPlugin
}

func (s *Server) subject(w http.ResponseWriter, r *http.Request) (subject, bool) {
	var out subject
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "recommendation not found")
		return out, false
	}
	out.rec, err = s.st.GetRecommendation(r.Context(), id)
	if err == nil {
		out.res, err = s.st.GetResource(r.Context(), out.rec.ResourceID)
	}
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "recommendation or its resource not found")
		return out, false
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "state store unavailable")
		return out, false
	}
	if action, err := s.plugins.ActionPlugin(out.rec.PluginID, out.res.Type, out.rec.ActionType); err == nil {
		out.action = action
	}
	return out, true
}

// policyRequest is the input submission or a dry run would be evaluated with.
func (t subject) policyRequest(mode, actor string) policy.Request {
	var manifest plugin.Manifest
	if t.action != nil {
		manifest = t.action.Manifest()
	}
	request := safety.PolicyRequest(t.rec, t.res, manifest, actor)
	request.Mode = mode
	return request
}

// revision changes whenever something a decision or report depends on does.
func (s *Server) revision(t subject) string {
	version, artifact := "", ""
	if t.action != nil {
		version = t.action.Manifest().Version
		if identity, ok := t.action.(plugin.ArtifactIdentity); ok {
			artifact = identity.ArtifactDigest()
		}
	}
	data, _ := json.Marshal([]any{t.rec.ID, t.rec.Status, t.rec.Accepted(), t.rec.Parameters, t.rec.ExpiresAt, t.res.Environment, t.res.Owner, t.res.Criticality, t.res.Labels, t.res.Metadata["uid"], t.res.Metadata["resource_version"], s.policies.Active().ConfigDigest, version, artifact})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:16])
}

// unavailable lists why a mode cannot be offered. Submission repeats these
// checks itself; this only tells a client what to offer.
func (s *Server) unavailable(ctx context.Context, t subject, mode string, decision policy.Decision) ([]string, error) {
	out := []string{}
	switch {
	case t.rec.Status == store.RecommendationApproved || t.rec.Status == store.RecommendationExecuting:
		out = append(out, "execution_in_progress")
	case store.RecommendationTerminal(t.rec.Status):
		out = append(out, "recommendation_not_actionable")
	case !t.rec.ExpiresAt.IsZero() && !time.Now().Before(t.rec.ExpiresAt):
		out = append(out, "recommendation_expired")
	}
	if store.ValidateRecommendationResource(t.rec, t.res) != nil {
		out = append(out, "stale_resource")
	}
	if t.action == nil {
		out = append(out, "action_plugin_unavailable")
	} else if _, ok := t.action.(plugin.PreflightActionPlugin); !ok {
		out = append(out, "preflight_unsupported")
	}
	if decision.Decision == policy.DecisionBlocked {
		out = append(out, "policy_denied")
	}
	if mode != policy.ModeApproved {
		return out, nil
	}
	if decision.Decision == policy.DecisionRecommendOnly {
		out = append(out, "policy_recommend_only")
	}
	if t.rec.Confidence != "medium" && t.rec.Confidence != "high" {
		out = append(out, "low_confidence")
	}
	if !t.rec.Accepted() && recommendation.Assessable(t.rec.Status) {
		out = append(out, "review_required")
	}
	if t.action != nil {
		if _, ok := t.action.(plugin.RecoverableActionPlugin); !ok {
			out = append(out, "rollback_unsupported")
		}
	}
	if !s.cfg.Verification.Enabled {
		out = append(out, "verification_disabled")
	}
	if durable, ok := s.st.(store.JobStore); !ok || s.controller == nil || !durable.Durable() {
		out = append(out, "worker_unavailable")
		return out, nil
	}
	if !s.cfg.Verification.Enabled {
		return out, nil
	}
	blockers, err := s.controller.SubmitBlockers(ctx, t.res, t.rec.PluginID)
	return append(out, blockers...), err
}

func policyState(d policy.Decision) string {
	switch d.Outcome {
	case policy.OutcomeAllowed:
		return PolicyAllowed
	case policy.OutcomeAllowedWithConstraints:
		return PolicyConstrained
	case policy.OutcomeReviewRequired:
		return PolicyReviewRequired
	}
	return PolicyDenied
}

// staleReasons compares a report with what is true now.
func (s *Server) staleReasons(t subject, report preflight.Report) []string {
	out := []string{}
	current := s.policies.Preview(t.policyRequest(report.Mode, report.Actor))
	if current.ConfigDigest != report.Policy.ConfigDigest {
		out = append(out, "policy_changed")
	}
	if current.InputDigest != report.Policy.InputDigest {
		out = append(out, "inputs_changed")
	}
	if t.action == nil || t.action.Manifest().Version != report.PluginVersion {
		out = append(out, "plugin_changed")
	} else if identity, ok := t.action.(plugin.ArtifactIdentity); ok && identity.ArtifactDigest() != report.PluginArtifactDigest {
		out = append(out, "plugin_changed")
	}
	if resourceChanged(t, report) {
		out = append(out, "resource_changed")
	}
	return out
}

func resourceChanged(t subject, report preflight.Report) bool {
	if store.ValidateRecommendationResource(t.rec, t.res) != nil {
		return true
	}
	differs := func(key string) bool {
		observed, _ := report.Target[key].(string)
		current, _ := t.res.Metadata[key].(string)
		return observed != "" && current != "" && observed != current
	}
	// Inventory may lag the cluster, so a different version counts only if it
	// was observed after the report.
	return differs("uid") || differs("resource_version") && t.res.ObservedAt.After(report.CreatedAt)
}

func (s *Server) preflightState(t subject, latest *preflight.Operation) SafetyPreflight {
	out := SafetyPreflight{State: PreflightNotRun, StaleReasons: []string{}, Operation: latest}
	if latest == nil {
		if _, ok := t.action.(plugin.PreflightActionPlugin); !ok || s.preflights == nil {
			out.State = PreflightUnavailable
		}
		return out
	}
	switch latest.Status {
	case preflight.OperationRunning:
		out.State = PreflightRunning
		return out
	case preflight.OperationCompleted:
	default:
		out.State = PreflightFailed
		return out
	}
	report := *latest.Report
	out.StaleReasons = s.staleReasons(t, report)
	switch {
	case report.Expired(time.Now()):
		out.State = PreflightExpired
	case len(out.StaleReasons) > 0:
		out.State = PreflightStale
	case report.Status != preflight.StatusPassed:
		out.State = PreflightBlocked
	case slices.ContainsFunc(report.Checks, func(c plugin.PreflightCheck) bool { return c.Status != plugin.CheckPassed }):
		out.State = PreflightWarning
	default:
		out.State = PreflightPassed
	}
	return out
}

func (s *Server) history(ctx context.Context, id int64) ([]preflight.Operation, bool, error) {
	if s.preflights == nil {
		return []preflight.Operation{}, false, nil
	}
	return s.preflights.List(ctx, id)
}

// view builds the safety view. decide is Preview for reads, and a recording
// evaluation when an operator asks for one.
func (s *Server) view(w http.ResponseWriter, r *http.Request, t subject, decide func(policy.Request) policy.Decision) {
	identity, _ := auth.FromContext(r.Context())
	operations, _, err := s.history(r.Context(), t.rec.ID)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "preflight history is unavailable")
		return
	}
	out := SafetyView{RecommendationID: t.rec.ID, RecommendationStatus: string(t.rec.Status), ResourceID: t.res.ID, Revision: s.revision(t), EvaluatedAt: time.Now().UTC(), Modes: []SafetyMode{}}
	for _, mode := range safetyModes {
		decision := decide(t.policyRequest(mode, identity.Subject))
		reasons, err := s.unavailable(r.Context(), t, mode, decision)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "job store unavailable")
			return
		}
		var latest *preflight.Operation
		if i := slices.IndexFunc(operations, func(o preflight.Operation) bool { return o.Mode == mode }); i >= 0 {
			latest = &operations[i]
		}
		item := SafetyMode{Mode: mode, Available: len(reasons) == 0, ReasonCodes: reasons, NextSteps: []string{}, Policy: SafetyPolicy{State: policyState(decision), Decision: decision}, Preflight: s.preflightState(t, latest)}
		for _, reason := range reasons {
			item.NextSteps = append(item.NextSteps, nextSteps[reason])
		}
		out.Modes = append(out.Modes, item)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSafety(w http.ResponseWriter, r *http.Request) {
	if t, ok := s.subject(w, r); ok {
		s.view(w, r, t, s.policies.Preview)
	}
}

func (s *Server) handleEvaluate(w http.ResponseWriter, r *http.Request) {
	if t, ok := s.subject(w, r); ok {
		s.view(w, r, t, func(request policy.Request) policy.Decision {
			return s.policies.EvaluateRequest(r.Context(), request)
		})
	}
}

func (s *Server) handlePreflightStart(w http.ResponseWriter, r *http.Request) {
	var req preflightRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid preflight request")
		return
	}
	if _, err := decoder.Token(); err != io.EOF {
		writeError(w, http.StatusBadRequest, "expected one JSON object")
		return
	}
	if req.Mode == policy.ModeAuto {
		writeConflict(w, http.StatusConflict, "unsupported_mode", "automatic execution is not offered")
		return
	}
	if !slices.Contains(safetyModes, req.Mode) {
		writeError(w, http.StatusBadRequest, "mode must be dry_run or approved")
		return
	}
	if s.preflights == nil {
		writeError(w, http.StatusServiceUnavailable, "preflight history is unavailable")
		return
	}
	t, ok := s.subject(w, r)
	if !ok {
		return
	}
	revision := s.revision(t)
	if req.ExpectedRevision != "" && req.ExpectedRevision != revision {
		writeJSON(w, http.StatusConflict, Conflict{Error: "the recommendation, resource, policy or plugin changed", Code: "revision_conflict", Revision: revision, NextSteps: []string{"Reload the safety view and review it before retrying."}})
		return
	}
	identity, _ := auth.FromContext(r.Context())
	actor := identity.Subject
	decision := s.policies.EvaluateRequest(r.Context(), t.policyRequest(req.Mode, actor))
	reasons, err := s.unavailable(r.Context(), t, req.Mode, decision)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "job store unavailable")
		return
	}
	// A preflight changes nothing, so only what stops the checks refuses it.
	reasons = slices.DeleteFunc(reasons, func(code string) bool {
		return code == "review_required" || code == safety.BlockerResourceBusy || code == safety.BlockerMetrics || code == safety.BlockerVerification || code == safety.BlockerPlugin
	})
	if len(reasons) > 0 {
		c := Conflict{Error: "preflight is not available for this mode: " + strings.Join(reasons, ", "), Code: reasons[0], Revision: revision, Decision: &decision}
		for _, reason := range reasons {
			c.NextSteps = append(c.NextSteps, nextSteps[reason])
		}
		writeJSON(w, http.StatusConflict, c)
		return
	}
	// unavailable has established that the plugin exists and can preflight.
	checker := t.action.(plugin.PreflightActionPlugin)
	stage := preflight.StageDryRun
	if req.Mode == policy.ModeApproved {
		stage = preflight.StageOnDemand
	}
	request := preflight.Binding{RecommendationID: t.rec.ID, ResourceID: t.res.ID, Mode: req.Mode, Actor: actor, Stage: stage, PluginID: checker.ID(), Policy: decision}
	operation, err := s.preflights.Start(r.Context(), fmt.Sprintf("%d:%s:%s:%s", t.rec.ID, req.Mode, revision, actor), request, prepare(checker, t, request))
	if errors.Is(err, preflight.ErrBusy) {
		w.Header().Set("Retry-After", "5")
		writeConflict(w, http.StatusTooManyRequests, "preflight_busy", "too many preflight operations are running")
		return
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "preflight could not be started and audited")
		return
	}
	w.Header().Set("Location", "/api/preflights/"+operation.ID)
	writeJSON(w, http.StatusAccepted, operation)
}

// prepare plans the change as submission would, without applying anything.
func prepare(checker plugin.PreflightActionPlugin, t subject, binding preflight.Binding) preflight.Prepare {
	return func(ctx context.Context) (preflight.Binding, func(context.Context) ([]plugin.PreflightCheck, error), error) {
		plan, err := checker.Plan(ctx, plugin.ActionInput{Resource: t.res, ActionType: t.rec.ActionType, Mode: binding.Mode, Actor: binding.Actor, Parameters: t.rec.Parameters})
		if err == nil && (plan.PluginID != checker.ID() || plan.ResourceID != t.res.ID || plan.ActionType != t.rec.ActionType) {
			err = errors.New("action plugin returned a mismatched plan")
		}
		if err != nil {
			return binding, nil, preflight.Failure{Code: "plan_rejected", Cause: err}
		}
		plan.PluginVersion = checker.Manifest().Version
		if identity, ok := checker.(plugin.ArtifactIdentity); ok {
			plan.PluginArtifactDigest = identity.ArtifactDigest()
		}
		binding.PluginVersion, binding.PluginArtifactDigest, binding.PlanDigest = plan.PluginVersion, plan.PluginArtifactDigest, preflight.PlanDigest(plan)
		return binding, func(ctx context.Context) ([]plugin.PreflightCheck, error) { return checker.Preflight(ctx, plan) }, nil
	}
}

func (s *Server) handlePreflightList(w http.ResponseWriter, r *http.Request) {
	t, ok := s.subject(w, r)
	if !ok {
		return
	}
	operations, truncated, err := s.history(r.Context(), t.rec.ID)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "preflight history is unavailable")
		return
	}
	writeJSON(w, http.StatusOK, PreflightList{Operations: operations, Truncated: truncated})
}

func (s *Server) operation(w http.ResponseWriter, r *http.Request) (preflight.Operation, bool) {
	if s.preflights == nil {
		writeError(w, http.StatusServiceUnavailable, "preflight history is unavailable")
		return preflight.Operation{}, false
	}
	operation, err := s.preflights.Get(r.Context(), r.PathValue("id"))
	if errors.Is(err, preflight.ErrOperationNotFound) {
		writeError(w, http.StatusNotFound, err.Error())
		return operation, false
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "preflight history is unavailable")
		return operation, false
	}
	return operation, true
}

func (s *Server) handlePreflight(w http.ResponseWriter, r *http.Request) {
	if operation, ok := s.operation(w, r); ok {
		writeJSON(w, http.StatusOK, operation)
	}
}

func (s *Server) handlePreflightCancel(w http.ResponseWriter, r *http.Request) {
	operation, ok := s.operation(w, r)
	if !ok {
		return
	}
	identity, _ := auth.FromContext(r.Context())
	err := s.preflights.Cancel(r.Context(), operation.ID, identity.Subject)
	if errors.Is(err, preflight.ErrNotRunning) {
		writeConflict(w, http.StatusConflict, "preflight_not_running", "preflight has finished or is running elsewhere")
		return
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "preflight was cancelled but the request could not be audited")
		return
	}
	writeJSON(w, http.StatusAccepted, operation)
}
