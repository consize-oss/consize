package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/collection"
	"github.com/consize-oss/consize/internal/discovery"
	"github.com/consize-oss/consize/internal/evaluation"
	"github.com/consize-oss/consize/internal/orchestrator"
	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/preflight"
	"github.com/consize-oss/consize/internal/recommender"
	"github.com/consize-oss/consize/internal/safety"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/internal/verification"
	"github.com/consize-oss/consize/pkg/evidence/quality"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

type Server struct {
	discoveryScheduler *discovery.Scheduler
	collector          *collection.Collector
	inventoryKey       [32]byte
	inventoryNow       func() time.Time
	verificationNow    func() time.Time
	controller         *safety.Controller
	auth               *auth.Authorizer
	audit              *audit.Writer
	actionMu           sync.Mutex
	preflightTTL       time.Duration
	preflights         *preflight.Manager
	st                 store.Store
	plugins            *plugin.Manager
	policies           *policy.Engine
	cfg                bootstrap.Config
	recommendationTTL  time.Duration
	evaluator          *evaluation.Evaluator
	runs               store.EvaluationRunStore
	evaluations        *evaluation.Runner
}

var requestSequence atomic.Uint64

type Dashboard struct {
	Verification    bootstrap.VerificationConfig `json:"verification"`
	Jobs            []store.Job                  `json:"jobs"`
	Stats           Stats                        `json:"stats"`
	Resources       []resource.Resource          `json:"resources"`
	Recommendations []store.Recommendation       `json:"recommendations"`
	Plugins         []PluginStatus               `json:"plugins"`
	Actions         []store.ActionEvent          `json:"actions"`
	ActionRecords   []store.Action               `json:"action_records"`
	Policy          PolicySummary                `json:"policy"`
}

type Stats struct {
	ProjectedSavingsMonthly float64 `json:"projected_savings_monthly"`
	VerifiedSavingsMonthly  float64 `json:"verified_savings_monthly"`
	PendingApprovals        int     `json:"pending_approvals"`
	RollbackRate            float64 `json:"rollback_rate"`
	OpenRecommendations     int     `json:"open_recommendations"`
	ExecutedActions         int     `json:"executed_actions"`
	// The three counts below are distinct jobs, from durable job state.
	// CompletedChanges were applied and have ended; it is the denominator of
	// RollbackRate. None of them says anything about billing.
	CompletedChanges  int `json:"completed_changes"`
	VerifiedChanges   int `json:"verified_changes"`
	RolledBackChanges int `json:"rolled_back_changes"`
}

type PluginStatus struct {
	Runtime  *plugin.InstanceStatus `json:"runtime,omitempty"`
	Manifest plugin.Manifest        `json:"manifest"`
	Health   plugin.Health          `json:"health"`
	// Distribution is set only for plugins installed from a signed package.
	Distribution *plugin.Distribution `json:"distribution,omitempty"`
}

type PolicySummary struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Mode          string `json:"mode"`
	Verification  string `json:"verification"`
	ApprovalModel string `json:"approval_model"`
}

type actionRequest struct {
	Mode string `json:"mode"`
}

func NewServer(st store.Store, plugins *plugin.Manager, policies *policy.Engine, cfg bootstrap.Config) (*Server, error) {
	if err := bootstrap.ValidateCapabilities(plugins, cfg); err != nil {
		return nil, err
	}
	recommendationTTL, err := cfg.Recommender.TTL()
	if err != nil {
		return nil, err
	}
	if err := recommender.Register(plugins, cfg.Recommender); err != nil {
		return nil, err
	}
	authorizer, err := auth.New(cfg.Auth)
	if err != nil {
		return nil, err
	}
	preflightTTL, err := cfg.Preflight.Duration()
	if err != nil {
		return nil, err
	}
	s := &Server{preflightTTL: preflightTTL, st: st, plugins: plugins, policies: policies, cfg: cfg, auth: authorizer, recommendationTTL: recommendationTTL}
	if _, err := rand.Read(s.inventoryKey[:]); err != nil {
		return nil, fmt.Errorf("initialize inventory cursor key: %w", err)
	}
	s.inventoryNow = time.Now
	s.verificationNow = time.Now
	s.preflights = preflight.NewManager(st, preflightTTL)
	if auditStore, ok := st.(audit.Store); ok {
		s.audit = audit.NewWriter(auditStore)
	}
	s.evaluator = &evaluation.Evaluator{Store: st, Plugins: plugins, Config: &s.cfg, TTL: recommendationTTL, Audit: s.audit}
	if runs, ok := st.(store.EvaluationRunStore); ok {
		s.runs = runs
		s.evaluations, err = evaluation.NewRunner(runs, s.evaluator)
		if err != nil {
			return nil, err
		}
	}
	if durable, ok := st.(store.JobStore); ok {
		s.controller = safety.New(durable, plugins, policies, cfg.Verification, cfg.Recommender)
		if err := s.controller.ConfigureWorker(cfg.Worker); err != nil {
			return nil, err
		}
		if err := s.controller.ConfigurePreflight(cfg.Preflight); err != nil {
			return nil, err
		}
	}
	if cs, ok := st.(store.CollectionStore); ok {
		cc := cfg.Collection
		if cc.PluginID == "" {
			cc.PluginID = cfg.Recommender.MetricsPluginID
		}
		if cc.Window == "" {
			cc.Window = cfg.Prometheus.Window
		}
		s.collector, err = collection.New(cs, st, plugins, collection.Settings{Config: cc, ProviderConfig: struct {
			Prometheus bootstrap.PrometheusConfig
			External   any
		}{cfg.Prometheus, cfg.ExternalPlugins}, Quality: cfg.Recommender.Quality})
		if err != nil {
			return nil, err
		}
	} else if cfg.Collection.Enabled {
		return nil, fmt.Errorf("durable collection store unavailable")
	}
	if ds, ok := st.(store.DiscoveryRunStore); ok {
		s.discoveryScheduler, err = discovery.NewScheduler(ds, plugins, cfg.Discovery)
		if err != nil {
			return nil, err
		}
	} else if cfg.Discovery.Enabled {
		return nil, fmt.Errorf("durable discovery store unavailable")
	}
	return s, nil
}

func (s *Server) RunWorker(ctx context.Context) error {
	if s.controller == nil {
		return fmt.Errorf("durable worker store unavailable")
	}
	workers := []func(context.Context) error{s.controller.Run, s.runRecommendationMaintenance}
	if s.collector != nil {
		workers = append(workers, s.collector.Run)
	}
	if s.evaluations != nil {
		workers = append(workers, s.evaluations.Run)
	}
	if s.discoveryScheduler != nil {
		workers = append(workers, s.discoveryScheduler.Run)
	}
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, len(workers))
	for _, run := range workers {
		go func(run func(context.Context) error) { done <- run(workerCtx) }(run)
	}
	first := <-done
	cancel()
	for i := 1; i < len(workers); i++ {
		if err := <-done; first == nil {
			first = err
		}
	}
	return first
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", s.withCORS(s.handleHealth))
	mux.HandleFunc("/api/dashboard", s.protect(auth.RoleViewer, s.handleDashboard))
	mux.HandleFunc("/api/resources", s.protect(s.resourceRole, s.handleResources))
	mux.HandleFunc("/api/resources/inventory", s.protect(auth.RoleViewer, s.handleInventory))
	mux.HandleFunc("/api/discovery/runs", s.protect(auth.RoleAdmin, s.handleDiscoveryRuns))
	mux.HandleFunc("/api/discovery", s.protect(auth.RoleAdmin, s.handleDiscovery))
	mux.HandleFunc("/api/evidence/collections", s.protect(auth.RoleOperator, s.handleCollections))
	mux.HandleFunc("/api/evidence/quality", s.protect(auth.RoleOperator, s.handleEvidenceQuality))
	mux.HandleFunc("/api/plugins", s.protect(auth.RoleViewer, s.handlePlugins))
	mux.HandleFunc("/api/recommendations", s.protect(auth.RoleViewer, s.handleRecommendationList))
	mux.HandleFunc("/api/recommendations/generate", s.protect(auth.RoleOperator, s.handleGenerateRecommendation))
	mux.HandleFunc("/api/recommendations/{id}", s.protect(auth.RoleViewer, method(http.MethodGet, s.handleRecommendationDetail)))
	mux.HandleFunc("/api/recommendations/{id}/accept", s.protect(auth.RoleOperator, method(http.MethodPost, s.handleAccept)))
	mux.HandleFunc("/api/recommendations/{id}/reject", s.protect(auth.RoleOperator, method(http.MethodPost, s.handleReject)))
	mux.HandleFunc("/api/recommendations/{id}/regenerate", s.protect(auth.RoleOperator, method(http.MethodPost, s.handleRegenerate)))
	mux.HandleFunc("/api/evaluation-runs", s.protect(s.evaluationRunRole, s.handleEvaluationRuns))
	mux.HandleFunc("/api/evaluation-runs/{id}", s.protect(auth.RoleViewer, method(http.MethodGet, s.handleEvaluationRun)))
	mux.HandleFunc("/api/recommendations/", s.protect(s.recommendationRole, s.handleRecommendationAction))
	mux.HandleFunc("/api/actions", s.protect(auth.RoleViewer, s.handleActions))
	mux.HandleFunc("/api/action-records", s.protect(auth.RoleViewer, s.handleActionRecords))
	mux.HandleFunc("/api/audit/export", s.protect(auth.RoleViewer, s.handleAuditExport))
	mux.HandleFunc("/api/audit/health", s.protect(auth.RoleViewer, s.handleAuditHealth))
	mux.HandleFunc("/api/audit/integrity", s.protect(auth.RoleViewer, s.handleAuditIntegrity))
	mux.HandleFunc("/api/audit", s.protect(auth.RoleViewer, s.handleAudit))
	mux.HandleFunc("/api/jobs", s.protect(auth.RoleViewer, s.handleJobs))
	mux.HandleFunc("/api/verifications", s.protect(auth.RoleViewer, method(http.MethodGet, s.handleVerifications)))
	mux.HandleFunc("/api/verifications/outcomes", s.protect(auth.RoleViewer, method(http.MethodGet, s.handleVerificationOutcomes)))
	mux.HandleFunc("/api/verifications/health", s.protect(auth.RoleViewer, method(http.MethodGet, s.handleVerificationHealth)))
	mux.HandleFunc("/api/verifications/{job_id}", s.protect(auth.RoleViewer, method(http.MethodGet, s.handleVerification)))
	mux.HandleFunc("/api/verifications/{job_id}/attempts", s.protect(auth.RoleViewer, method(http.MethodGet, s.handleVerificationAttempts)))
	s.registerSafety(mux)
	return s.logRequests(mux)
}

func (s *Server) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	results, err := discovery.NewWithConfig(s.st, s.plugins, s.cfg.Discovery).Run(r.Context())
	if err != nil {
		if errors.Is(err, store.ErrDiscoveryBusy) || errors.Is(err, store.ErrJobBusy) {
			writeError(w, 409, "discovery scope already running")
			return
		}
		writeError(w, http.StatusBadGateway, "discovery did not complete; inspect durable discovery runs")
		return
	}
	if err := s.writeAudit(r.Context(), "discovery", results); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"providers": results})
}

func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	st, ok := s.st.(store.JobStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "job store unavailable")
		return
	}
	jobs, err := st.ListJobs(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": jobs, "worker": store.SummarizeJobs(jobs, time.Now().UTC())})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if err := s.st.Health(r.Context()); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "unhealthy", "store": "unavailable", "error": err.Error()})
		return
	}
	statuses, err := s.pluginStatuses(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "unhealthy", "store": "healthy", "error": err.Error()})
		return
	}
	status := "healthy"
	if len(statuses) == 0 {
		status = "degraded"
	}
	for _, candidate := range statuses {
		if candidate.Health.Status != "healthy" {
			status = "degraded"
			break
		}
	}
	response := map[string]any{
		"status":         status,
		"store":          "healthy",
		"durable_worker": s.controller != nil,
		"plugins":        statuses,
		"diagnostics":    bootstrap.CapabilityDiagnostics(s.plugins, s.cfg),
	}
	if diagnostics, ok := s.st.(store.DiagnosticsStore); ok {
		response["storage"] = diagnostics.StorageDiagnostics(r.Context())
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	dashboard, err := s.dashboard(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, dashboard)
}

func (s *Server) handleResources(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if len(r.URL.Query()) > 0 {
			query, err := parseResourceQuery(r.URL.Query())
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			page, err := s.st.ListResourcePage(r.Context(), query)
			if err != nil {
				status := http.StatusInternalServerError
				if errors.Is(err, resource.ErrInvalidQuery) {
					status = http.StatusBadRequest
				}
				writeError(w, status, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, page)
			return
		}
		resources, err := s.st.ListResources(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"resources": resources})
	case http.MethodPost:
		var res resource.Resource
		if err := json.NewDecoder(r.Body).Decode(&res); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		out, err := s.st.UpsertResource(r.Context(), res)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, out)
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handlePlugins(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	plugins, err := s.pluginStatuses(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"plugins": plugins})
}

func (s *Server) handleActions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	actions, err := s.st.ListActionEvents(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"actions": actions})
}

func (s *Server) handleActionRecords(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	actions, err := s.st.ListActions(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"actions": actions})
}

func (s *Server) handleGenerateRecommendation(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	resourceID := r.URL.Query().Get("resource_id")
	if resourceID == "" {
		writeError(w, http.StatusBadRequest, "resource_id is required")
		return
	}
	res, err := s.st.GetResource(r.Context(), resourceID)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	result, err := s.evaluator.Assess(r.Context(), res)
	if err != nil {
		writeEvaluationError(w, err)
		return
	}
	snapshot, evaluations, recs := result.Snapshot, result.Evaluations, result.Proposals
	if len(recs) == 0 {
		for _, v := range evaluations {
			if v.Quality != nil && !v.Quality.Eligible || v.Code == "confidence_insufficient" {
				// Nothing is stored, but the reason for withholding is audited.
				if _, err := s.evaluator.Save(r.Context(), res, result, correlationFromContext(r.Context())); err != nil {
					writeEvaluationError(w, err)
					return
				}
				w.Header().Set("Cache-Control", "no-store")
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": v.Message, "quality": v.Quality, "confidence": v.Details["confidence"], "evaluations": evaluations})
				return
			}
		}
	}
	created, err := s.evaluator.Save(r.Context(), res, result, correlationFromContext(r.Context()))
	if err != nil {
		writeEvaluationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recommendations": created, "evidence": snapshot, "evaluations": evaluations})
}

// writeEvaluationError keeps the statuses the generate endpoint has always used.
func writeEvaluationError(w http.ResponseWriter, err error) {
	var blocked *quality.BlockedError
	if errors.As(err, &blocked) {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": blocked.Error(), "quality": blocked.Assessment})
		return
	}
	status := http.StatusBadRequest
	var failed *evaluation.Error
	if errors.As(err, &failed) {
		switch failed.Code {
		case evaluation.CodeDisabled, evaluation.CodeNoMetricsPlugin:
			status = http.StatusServiceUnavailable
		case evaluation.CodeMetrics, evaluation.CodePricing:
			status = http.StatusBadGateway
		case evaluation.CodeAudit:
			writeError(w, http.StatusServiceUnavailable, "recommendation audit could not be persisted")
			return
		}
	}
	writeError(w, status, err.Error())
}

func (s *Server) handleRecommendationAction(w http.ResponseWriter, r *http.Request) {
	s.actionMu.Lock()
	defer s.actionMu.Unlock()
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id, op, err := parseRecommendationPath(r.URL.Path)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	mode := "dry_run"
	if op == "execute" {
		mode = "approved"
	}
	var req actionRequest
	if r.Body != nil {
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&req); err != nil && err != io.EOF {
			writeError(w, http.StatusBadRequest, "invalid action request")
			return
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			writeError(w, http.StatusBadRequest, "expected one JSON object")
			return
		}
	}
	if req.Mode != "" && op == "execute" {
		mode = req.Mode
	}
	identity, ok := auth.FromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "authenticated identity is unavailable")
		return
	}
	actor := identity.Subject
	if op == "cancel" {
		st, ok := s.st.(store.JobStore)
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "job store unavailable")
			return
		}
		job, err := st.CancelJob(r.Context(), id, actor)
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "job not found")
			return
		}
		if errors.Is(err, store.ErrCannotCancel) {
			writeError(w, http.StatusConflict, "Job has been claimed or dispatched; cancellation cannot guarantee no mutation")
			return
		}
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "cancellation could not be persisted")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"job": job})
		return
	}
	if op == "recover" {
		if req.Mode != "approved" || s.controller == nil {
			writeError(w, http.StatusBadRequest, "recovery requires explicit approval and durable controller")
			return
		}
		job, err := s.controller.Recover(r.Context(), id, actor)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"job": job})
		return
	}
	if op == "reconcile" {
		if s.controller == nil {
			writeError(w, http.StatusServiceUnavailable, "durable worker unavailable")
			return
		}
		result, err := s.controller.Reconcile(r.Context(), id, actor)
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "job not found")
			return
		}
		if errors.Is(err, store.ErrJobBusy) || errors.Is(err, store.ErrJobChanged) {
			writeError(w, http.StatusConflict, "job changed or is owned by a worker; reload its current state before retrying reconciliation")
			return
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := s.writeAudit(r.Context(), "reconciliation", result); err != nil {
			writeError(w, http.StatusServiceUnavailable, "reconciliation audit could not be persisted")
			return
		}
		writeJSON(w, http.StatusOK, result)
		return
	}
	if op == "execute" {
		if mode != "approved" {
			writeError(w, http.StatusBadRequest, "execution requires explicit approved mode")
			return
		}
		if s.controller == nil {
			writeError(w, http.StatusServiceUnavailable, "durable worker unavailable")
			return
		}
		job, err := s.controller.Submit(r.Context(), id, actor, r.Header.Get("Idempotency-Key"))
		if errors.Is(err, safety.ErrReviewRequired) {
			writeConflict(w, http.StatusConflict, "review_required", err.Error())
			return
		}
		if errors.Is(err, safety.ErrCancelled) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"job": job})
		return
	}
	out, err := orchestrator.New(s.st, s.plugins, s.policies).WithPreflightTTL(s.preflightTTL).ExecuteRecommendation(r.Context(), id, mode, actor, r.Header.Get("Idempotency-Key"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.writeAudit(r.Context(), "action", out); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) dashboard(ctx context.Context) (Dashboard, error) {
	var jobs []store.Job
	if st, ok := s.st.(store.JobStore); ok {
		var err error
		jobs, err = st.ListJobs(ctx)
		if err != nil {
			return Dashboard{}, err
		}
	}
	resources, err := s.st.ListResources(ctx)
	if err != nil {
		return Dashboard{}, err
	}
	recs, err := s.st.ListRecommendations(ctx)
	if err != nil {
		return Dashboard{}, err
	}
	actions, err := s.st.ListActionEvents(ctx)
	if err != nil {
		return Dashboard{}, err
	}
	actionRecords, err := s.st.ListActions(ctx)
	if err != nil {
		return Dashboard{}, err
	}
	plugins, err := s.pluginStatuses(ctx)
	if err != nil {
		return Dashboard{}, err
	}
	return Dashboard{
		Verification:    s.cfg.Verification,
		Jobs:            jobs,
		Stats:           stats(recs, actions, jobs),
		Resources:       resources,
		Recommendations: recs,
		Plugins:         plugins,
		Actions:         actions,
		ActionRecords:   actionRecords,
		Policy:          s.policySummary(),
	}, nil
}

func (s *Server) pluginStatuses(ctx context.Context) ([]PluginStatus, error) {
	manifests := s.plugins.Manifests()
	out := make([]PluginStatus, 0, len(manifests))
	for _, manifest := range manifests {
		health, err := s.plugins.Health(ctx, manifest.ID)
		if err != nil {
			return nil, err
		}
		var runtime *plugin.InstanceStatus
		for _, status := range s.plugins.InstanceStatuses() {
			if status.Identity.InstanceID == manifest.ID {
				copy := status
				runtime = &copy
				break
			}
		}
		out = append(out, PluginStatus{Manifest: manifest, Health: health, Runtime: runtime, Distribution: s.plugins.Distribution(manifest.ID)})
	}
	return out, nil
}

func stats(recs []store.Recommendation, actions []store.ActionEvent, jobs []store.Job) Stats {
	var out Stats
	for _, rec := range recs {
		if !store.RecommendationTerminal(rec.Status) && rec.Status != store.RecommendationExecuting {
			out.ProjectedSavingsMonthly += rec.EstimatedSavingsMonthly
			out.OpenRecommendations++
		}
		// Health verification alone does not establish realized billing savings.
		if rec.Status == store.RecommendationPending || rec.Status == store.RecommendationPlanned {
			out.PendingApprovals++
		}
	}
	applied := map[int64]bool{}
	for _, action := range actions {
		if action.Result == string(store.ActionExecuting) || action.Result == "waiting_rollout" || action.Result == "verifying" || action.Result == "verified" {
			applied[action.RecommendationID] = true
		}
	}
	out.ExecutedActions = len(applied)
	changes := countChanges(jobs)
	out.CompletedChanges, out.VerifiedChanges = changes.CompletedChanges, changes.VerifiedChanges
	out.RolledBackChanges, out.RollbackRate = changes.RolledBackChanges, changes.RollbackRate
	return out
}

// passedAllChecks is false when a job was accepted despite an advisory warning.
func passedAllChecks(job store.Job) bool {
	if run := job.VerificationRun; run != nil {
		return run.Outcome == verification.OutcomePassed
	}
	return job.Result != nil && job.Result.Status == verification.StatusPassed && job.Result.Outcome != verification.OutcomeWarning
}

func parseRecommendationPath(path string) (int64, string, error) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) != 4 || parts[0] != "api" || parts[1] != "recommendations" {
		return 0, "", fmt.Errorf("unknown recommendation route")
	}
	id, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || id <= 0 {
		return 0, "", fmt.Errorf("invalid recommendation id")
	}
	if parts[3] != "plan" && parts[3] != "execute" && parts[3] != "recover" && parts[3] != "cancel" && parts[3] != "reconcile" {
		return 0, "", fmt.Errorf("unknown recommendation operation")
	}
	return id, parts[3], nil
}

func requestActor(ctx context.Context) audit.Actor {
	if identity, ok := auth.FromContext(ctx); ok {
		return audit.Actor{Type: "user", ID: identity.Subject}
	}
	return audit.Actor{Type: "service", ID: "consize-api"}
}

func (s *Server) writeAudit(ctx context.Context, recordType string, payload any) error {
	correlationID := correlationFromContext(ctx)
	actor := requestActor(ctx)
	if s.audit == nil {
		return fmt.Errorf("required audit writer unavailable")
	}
	family := audit.FamilyAction
	reasonCode := "action_complete"
	summary := "Governed action completed"
	details := map[string]any{"operation": recordType, "status": "completed"}
	if recordType == "discovery" {
		family = audit.FamilyDiscovery
		reasonCode = "discovery_complete"
		summary = "Infrastructure discovery completed"
	} else if recordType == "reconciliation" {
		reasonCode = "action_reconciled"
		summary = "Unresolved action reconciled"
		if result, ok := payload.(safety.Reconciliation); ok {
			details["operation"] = "targeted_reconcile"
			details["target"] = fmt.Sprintf("job:%d", result.Job.ID)
			details["observed"] = result.ObservedState
			details["status"] = result.RestorationHealth
		}
	}
	_, err := s.audit.Append(ctx, audit.Input{
		IdempotencyKey: correlationID + ":" + recordType + ":completed",
		Type:           recordType + ".completed", Family: family, Kind: audit.KindOutcome,
		Actor: actor, Source: "api", CorrelationID: correlationID,
		Result: audit.ResultSucceeded, Severity: audit.SeverityInfo,
		Visibility: audit.VisibilitySummary, ReasonCode: reasonCode, Summary: summary,
		Details: details,
	})
	if err != nil {
		return fmt.Errorf("persist required audit event: %w", err)
	}
	if s.cfg.Audit.Path == "" {
		return nil
	}
	sink, err := audit.NewJSONLSink(s.cfg.Audit.Path)
	if err != nil {
		return err
	}
	return sink.Write(recordType, payload)
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	query, err := auditQuery(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	page, err := s.auditStore().QueryAuditEvents(r.Context(), query)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleAuditExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	query, err := auditQuery(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	query.Limit = 500
	tmp, err := os.CreateTemp("", "consize-audit-export-*.jsonl")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "prepare audit export")
		return
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	for {
		page, queryErr := s.auditStore().QueryAuditEvents(r.Context(), query)
		if queryErr != nil {
			writeError(w, http.StatusServiceUnavailable, queryErr.Error())
			return
		}
		if err := audit.ExportJSONL(tmp, page.Events); err != nil {
			writeError(w, http.StatusInternalServerError, "prepare audit export")
			return
		}
		if page.NextCursor == "" {
			break
		}
		query.After = page.NextCursor
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		writeError(w, http.StatusInternalServerError, "prepare audit export")
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Content-Disposition", `attachment; filename="consize-audit.jsonl"`)
	if _, err := io.Copy(w, tmp); err != nil {
		slog.Error("audit export failed", "error", err)
	}
}

func (s *Server) handleAuditHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	health := s.auditStore().AuditHealth(r.Context())
	status := http.StatusOK
	if !health.Healthy {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, health)
}

func (s *Server) handleAuditIntegrity(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	report := s.auditStore().CheckAuditIntegrity(r.Context())
	status := http.StatusOK
	if !report.Valid {
		status = http.StatusConflict
	}
	writeJSON(w, status, report)
}

func (s *Server) auditStore() audit.Store {
	if store, ok := s.st.(audit.Store); ok {
		return store
	}
	return unavailableAuditStore{}
}

type unavailableAuditStore struct{}

func (unavailableAuditStore) AppendAuditEvent(context.Context, audit.Event) (audit.Event, error) {
	return audit.Event{}, fmt.Errorf("audit store unavailable")
}
func (unavailableAuditStore) QueryAuditEvents(context.Context, audit.Query) (audit.Page, error) {
	return audit.Page{}, fmt.Errorf("audit store unavailable")
}
func (unavailableAuditStore) AuditHealth(context.Context) audit.Health {
	return audit.Health{Healthy: false, PersistenceFailures: 1, LastError: "audit store unavailable"}
}
func (unavailableAuditStore) CheckAuditIntegrity(context.Context) audit.IntegrityReport {
	return audit.IntegrityReport{Valid: false, InvalidEvents: []string{"audit_store_unavailable"}}
}
func (unavailableAuditStore) CleanupAuditEvents(context.Context, time.Time, map[string]bool) (int, error) {
	return 0, fmt.Errorf("audit store unavailable")
}

func auditQuery(r *http.Request) (audit.Query, error) {
	values := r.URL.Query()
	query := audit.Query{
		ResourceID: values.Get("resource_id"), WorkflowID: values.Get("workflow_id"),
		CorrelationID: values.Get("correlation_id"), Family: values.Get("family"),
		Result: values.Get("result"), Severity: values.Get("severity"), ActorID: values.Get("actor_id"),
		PluginID: values.Get("plugin_id"), After: values.Get("cursor"), SummaryOnly: values.Get("view") == "summary",
	}
	if view := values.Get("view"); view != "" && view != "summary" && view != "detail" {
		return query, fmt.Errorf("view must be summary or detail")
	}
	if query.After != "" {
		if _, err := audit.DecodeCursor(query.After); err != nil {
			return query, err
		}
	}
	if raw := values.Get("limit"); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 500 {
			return query, fmt.Errorf("limit must be between 1 and 500")
		}
		query.Limit = limit
	}
	for name, target := range map[string]*time.Time{"from": &query.From, "to": &query.To} {
		if value := values.Get(name); value != "" {
			parsed, err := time.Parse(time.RFC3339, value)
			if err != nil {
				return query, fmt.Errorf("%s must be RFC3339", name)
			}
			*target = parsed.UTC()
		}
	}
	if !query.From.IsZero() && !query.To.IsZero() && !query.From.Before(query.To) {
		return query, fmt.Errorf("from must be before to")
	}
	if err := query.Validate(); err != nil {
		return query, err
	}
	return query, nil
}

func (s *Server) withCORS(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" {
			allowed := []string{"http://127.0.0.1:3030", "http://localhost:3030", "http://127.0.0.1:3031", "http://localhost:3031", "http://127.0.0.1:3000", "http://localhost:3000"}
			if len(s.cfg.AllowedOrigins) > 0 {
				allowed = s.cfg.AllowedOrigins
			}
			matched := false
			for _, candidate := range allowed {
				if origin == candidate {
					matched = true
					break
				}
			}
			if !matched {
				writeError(w, http.StatusForbidden, "browser origin is not allowed")
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
		}
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
		w.Header().Set("Access-Control-Allow-Methods", "GET,POST,OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next(w, r)
	}
}

func (s *Server) protect(requiredRole any, next http.HandlerFunc) http.HandlerFunc {
	return s.withCORS(func(w http.ResponseWriter, r *http.Request) {
		var role string
		switch required := requiredRole.(type) {
		case string:
			role = required
		case func(*http.Request) string:
			role = required(r)
		default:
			writeError(w, http.StatusInternalServerError, "route authorization is misconfigured")
			return
		}
		authorized, _, err := s.auth.Authorize(r, role)
		if err != nil {
			status := http.StatusUnauthorized
			if _, authErr := s.auth.Authenticate(r); authErr == nil {
				status = http.StatusForbidden
			}
			writeError(w, status, err.Error())
			return
		}
		identity, _ := auth.FromContext(authorized.Context())
		invocation := plugin.InvocationIdentity{CorrelationID: correlationFromContext(authorized.Context()), Actor: identity.Subject}
		ctx := plugin.WithInvocation(authorized.Context(), invocation)
		next(w, authorized.WithContext(audit.WithActor(ctx, requestActor(ctx))))
	})
}

func (s *Server) resourceRole(r *http.Request) string {
	if r.Method == http.MethodGet {
		return auth.RoleViewer
	}
	return auth.RoleAdmin
}

func (s *Server) recommendationRole(r *http.Request) string {
	// Decide from the operation the handler will run, not from the raw path,
	// which the parser normalizes.
	if _, op, err := parseRecommendationPath(r.URL.Path); err == nil && op == "recover" {
		return auth.RoleAdmin
	}
	return auth.RoleOperator
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		requestID := r.Header.Get("X-Request-ID")
		if requestID == "" {
			requestID = fmt.Sprintf("req-%d", requestSequence.Add(1))
		}
		w.Header().Set("X-Request-ID", requestID)
		recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		r = r.WithContext(audit.WithCorrelation(context.WithValue(r.Context(), requestIDContextKey{}, requestID), requestID))
		next.ServeHTTP(recorder, r)
		slog.Info("http request", "request_id", requestID, "method", r.Method, "path", r.URL.Path, "status", recorder.status, "duration_ms", time.Since(started).Milliseconds())
	})
}

type requestIDContextKey struct{}

func correlationFromContext(ctx context.Context) string {
	if value, ok := ctx.Value(requestIDContextKey{}).(string); ok && value != "" {
		return value
	}
	return fmt.Sprintf("req-%d", requestSequence.Add(1))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func (s *Server) policySummary() PolicySummary {
	summary := PolicySummary{
		ID:            policy.FoundationPolicyID,
		Name:          "OSS Foundation Policy",
		Mode:          "Production approval required",
		Verification:  "Metrics-based when configured",
		ApprovalModel: "Review then explicitly approve; policy-controlled rollback",
	}
	if s.policies != nil && s.policies.Digest() != "" {
		summary.ID, summary.Name, summary.Mode = policy.FilePolicyID, "Local policy file", "Defined by local policy rules"
	}
	return summary
}
