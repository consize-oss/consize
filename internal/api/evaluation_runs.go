package api

import (
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/evaluation"
	"github.com/consize-oss/consize/internal/store"
)

type evaluationRequest struct {
	// ResourceIDs is empty to evaluate every eligible resource.
	ResourceIDs []string `json:"resource_ids"`
}

type EvaluationRunList struct {
	Runs []store.EvaluationRun `json:"runs"`
}

// EvaluationBusy names the run that is already doing the requested work.
type EvaluationBusy struct {
	Error string `json:"error"`
	Code  string `json:"code"`
	RunID string `json:"run_id"`
}

func (s *Server) evaluationRunRole(r *http.Request) string {
	if r.Method == http.MethodGet {
		return auth.RoleViewer
	}
	return auth.RoleOperator
}

func (s *Server) handleEvaluationRuns(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodGet:
		limit := 20
		if raw := r.URL.Query().Get("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 || n > 100 {
				writeError(w, http.StatusBadRequest, "limit must be between 1 and 100")
				return
			}
			limit = n
		}
		if s.runs == nil {
			writeError(w, http.StatusServiceUnavailable, "evaluation runs are unavailable")
			return
		}
		runs, err := s.runs.ListEvaluationRuns(r.Context(), false, limit)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "evaluation runs are unavailable")
			return
		}
		writeJSON(w, http.StatusOK, EvaluationRunList{Runs: runs})
	case http.MethodPost:
		var req evaluationRequest
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		if len(body) > 0 {
			if !decodeStrict(body, &req) {
				writeError(w, http.StatusBadRequest, "invalid evaluation request")
				return
			}
		}
		// An explicit empty list is a mistake, not a request for everything.
		if req.ResourceIDs != nil && len(req.ResourceIDs) == 0 || len(req.ResourceIDs) > store.MaxEvaluationResources {
			writeError(w, http.StatusBadRequest, "resource_ids must name between 1 and 500 resources, or be omitted")
			return
		}
		s.requestEvaluation(w, r, req.ResourceIDs)
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) requestEvaluation(w http.ResponseWriter, r *http.Request, resourceIDs []string) {
	if s.evaluations == nil {
		writeError(w, http.StatusServiceUnavailable, "evaluation runs are unavailable")
		return
	}
	identity, _ := auth.FromContext(r.Context())
	run, err := s.evaluations.Request(r.Context(), identity.Subject, resourceIDs)
	var failed *evaluation.Error
	switch {
	case errors.Is(err, store.ErrEvaluationBusy):
		writeJSON(w, http.StatusConflict, EvaluationBusy{Error: err.Error(), Code: "evaluation_active", RunID: run.ID})
	case errors.Is(err, evaluation.ErrNotEligible):
		writeError(w, http.StatusNotFound, "a requested resource was not found")
	case errors.As(err, &failed) && failed.Code == evaluation.CodeDisabled:
		writeError(w, http.StatusServiceUnavailable, failed.Error())
	case errors.Is(err, store.ErrEvaluationInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
	case err != nil:
		writeError(w, http.StatusServiceUnavailable, "evaluation run could not be stored")
	default:
		w.Header().Set("Location", "/api/evaluation-runs/"+run.ID)
		writeJSON(w, http.StatusAccepted, run)
	}
}

func (s *Server) handleEvaluationRun(w http.ResponseWriter, r *http.Request) {
	if s.runs == nil {
		writeError(w, http.StatusServiceUnavailable, "evaluation runs are unavailable")
		return
	}
	run, err := s.runs.GetEvaluationRun(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "evaluation run not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "evaluation runs are unavailable")
		return
	}
	writeJSON(w, http.StatusOK, run)
}
