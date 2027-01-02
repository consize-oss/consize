package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/evaluation"
	"github.com/consize-oss/consize/internal/recommendation"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/resource"
)

// RecommendationDetail is everything a client needs to explain one proposal.
// Clients must not derive states or operations themselves.
type RecommendationDetail struct {
	recommendation.Ranked
	// Revision must be sent back with accept and reject.
	Revision string `json:"revision"`
	// Resource is absent when the registry no longer holds it.
	Resource       *resource.Resource        `json:"resource,omitempty"`
	Operations     []RecommendationOperation `json:"operations"`
	RankingVersion string                    `json:"ranking_version"`
	EvaluatedAt    time.Time                 `json:"evaluated_at"`
}

// RecommendationOperation says whether a next step is offered. The operation
// repeats its own checks, and accept also rechecks current evidence.
type RecommendationOperation struct {
	Operation   string   `json:"operation"`
	Available   bool     `json:"available"`
	ReasonCodes []string `json:"reason_codes"`
}

type reviewRequest struct {
	ExpectedRevision string `json:"expected_revision"`
	Reason           string `json:"reason"`
	Note             string `json:"note"`
}

func recommendationID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "recommendation not found")
		return 0, false
	}
	return id, true
}

// loadRecommendation also returns the resource, or nil when it is gone.
func (s *Server) loadRecommendation(w http.ResponseWriter, r *http.Request) (store.Recommendation, *resource.Resource, bool) {
	id, ok := recommendationID(w, r)
	if !ok {
		return store.Recommendation{}, nil, false
	}
	rec, err := s.st.GetRecommendation(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "recommendation not found")
		return rec, nil, false
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "state store unavailable")
		return rec, nil, false
	}
	res, err := s.st.GetResource(r.Context(), rec.ResourceID)
	if errors.Is(err, store.ErrNotFound) {
		return rec, nil, true
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "state store unavailable")
		return rec, nil, false
	}
	return rec, &res, true
}

func (s *Server) detail(ctx context.Context, rec store.Recommendation, res *resource.Resource) RecommendationDetail {
	now := s.inventoryNow().UTC()
	candidate := s.candidate(ctx, rec, res)
	ranked := recommendation.Rank([]recommendation.Candidate{candidate}, s.rankOptions(now))[0]
	// A position only means something within a list.
	ranked.Ranking.Position = 0

	review := []string{}
	if !recommendation.Assessable(rec.Status) {
		review = append(review, "recommendation_not_actionable")
	}
	accept := append([]string{}, review...)
	if len(review) == 0 {
		switch {
		case res == nil:
			accept = append(accept, "resource_missing")
		case store.StaleReason(rec, *res, s.recommendationTTL, now) != "":
			accept = append(accept, store.StaleReason(rec, *res, s.recommendationTTL, now))
		}
		if !confident(rec) {
			accept = append(accept, "low_confidence")
		}
		if ranked.Policy != nil && ranked.Policy.Decision == "blocked" {
			accept = append(accept, "policy_denied")
		}
		if rec.Accepted() {
			accept = append(accept, "already_accepted")
		}
	}
	regenerate := []string{}
	switch {
	case res == nil || res.LifecycleState == resource.LifecycleDeleted:
		regenerate = append(regenerate, "resource_missing")
	case !s.cfg.Recommender.Enabled || s.evaluations == nil:
		regenerate = append(regenerate, "evaluation_unavailable")
	}
	execute := append([]string{}, ranked.Actionability.Reasons...)
	if ranked.Actionability.State != recommendation.Actionable {
		if len(execute) == 0 {
			execute = append(execute, "recommendation_not_actionable")
		}
	} else if !rec.Accepted() {
		execute = append(execute, "review_required")
	}
	operation := func(name string, reasons []string) RecommendationOperation {
		return RecommendationOperation{Operation: name, Available: len(reasons) == 0, ReasonCodes: reasons}
	}
	return RecommendationDetail{
		Ranked: ranked, Revision: store.RecommendationRevision(rec), Resource: res, EvaluatedAt: now, RankingVersion: recommendation.RankVersion,
		Operations: []RecommendationOperation{
			operation("accept", accept), operation("reject", review), operation("regenerate", regenerate), operation("execute", execute),
		},
	}
}

func confident(rec store.Recommendation) bool {
	return rec.Confidence == "medium" || rec.Confidence == "high"
}

func (s *Server) handleRecommendationDetail(w http.ResponseWriter, r *http.Request) {
	rec, res, ok := s.loadRecommendation(w, r)
	if ok {
		writeJSON(w, http.StatusOK, s.detail(r.Context(), rec, res))
	}
}

func decodeBody(w http.ResponseWriter, r *http.Request, into any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return false
	}
	if _, err := decoder.Token(); err != io.EOF {
		writeError(w, http.StatusBadRequest, "expected one JSON object")
		return false
	}
	return true
}

func decodeStrict(body []byte, into any) bool {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return false
	}
	_, err := decoder.Token()
	return err == io.EOF
}

func (s *Server) handleAccept(w http.ResponseWriter, r *http.Request) {
	// Accepting is what lets a change run, so a service credential, which never
	// approves one, cannot. It may still reject.
	if identity, _ := auth.FromContext(r.Context()); identity.Kind == auth.KindService {
		s.recordDenial(r, "/api/recommendations/{id}/accept", auth.PermissionApproveChanges)
		writeConflict(w, http.StatusForbidden, "permission_denied", "a service credential cannot accept a recommendation; a person does that")
		return
	}
	s.review(w, r, store.ReviewAccepted)
}

func (s *Server) handleReject(w http.ResponseWriter, r *http.Request) {
	s.review(w, r, store.ReviewRejected)
}

func (s *Server) review(w http.ResponseWriter, r *http.Request, decision string) {
	var req reviewRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if req.ExpectedRevision == "" {
		writeError(w, http.StatusBadRequest, "expected_revision is required")
		return
	}
	if decision == store.ReviewAccepted && req.Reason != "" {
		writeError(w, http.StatusBadRequest, "reason applies only to rejection")
		return
	}
	rec, res, ok := s.loadRecommendation(w, r)
	if !ok {
		return
	}
	identity, _ := auth.FromContext(r.Context())
	input := store.ReviewInput{Decision: decision, Actor: identity.Subject, Reason: req.Reason, Note: req.Note, ExpectedRevision: req.ExpectedRevision, MaxAge: s.recommendationTTL}
	repeat := rec.Review != nil && rec.Review.Decision == decision
	// Current evidence is read only for a request that could otherwise succeed.
	if decision == store.ReviewAccepted && !repeat && recommendation.Assessable(rec.Status) && req.ExpectedRevision == store.RecommendationRevision(rec) {
		if !s.mayAccept(w, r, rec, res) {
			return
		}
	}
	updated, err := s.st.ReviewRecommendation(r.Context(), rec.ID, input)
	if err != nil {
		s.writeReviewError(w, r, rec.ID, err)
		return
	}
	writeJSON(w, http.StatusOK, s.detail(r.Context(), updated, res))
}

// mayAccept rechecks what can have changed since the proposal was made. Policy
// and preflight run again before anything is applied.
func (s *Server) mayAccept(w http.ResponseWriter, r *http.Request, rec store.Recommendation, res *resource.Resource) bool {
	refuse := func(status int, code, message string) bool {
		writeConflict(w, status, code, message)
		return false
	}
	if res == nil {
		return refuse(http.StatusConflict, "resource_missing", "the resource is no longer in the inventory")
	}
	if reason := store.StaleReason(rec, *res, s.recommendationTTL, s.inventoryNow().UTC()); reason != "" {
		return refuse(http.StatusConflict, reason, "the recommendation is out of date")
	}
	if !confident(rec) {
		return refuse(http.StatusConflict, "low_confidence", "acceptance needs medium or high confidence")
	}
	if candidate := s.candidate(r.Context(), rec, res); candidate.Policy != nil && candidate.Policy.Decision == "blocked" {
		return refuse(http.StatusConflict, "policy_denied", "policy blocks this change")
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if err := s.evaluator.Revalidate(ctx, rec, *res); err != nil {
		var failed *evaluation.Error
		if !errors.As(err, &failed) {
			return refuse(http.StatusServiceUnavailable, evaluation.CodeEvaluation, "current evidence could not be checked")
		}
		switch failed.Code {
		case evaluation.CodeEvidenceStale, evaluation.CodeEvidenceChanged, evaluation.CodeLowConfidence, evaluation.CodeNotSupportedByUs:
			return refuse(http.StatusConflict, failed.Code, failed.Error())
		}
		// Provider errors may contain secrets.
		return refuse(http.StatusServiceUnavailable, failed.Code, "current evidence could not be checked")
	}
	return true
}

func (s *Server) writeReviewError(w http.ResponseWriter, r *http.Request, id int64, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "recommendation or its resource not found")
	case errors.Is(err, store.ErrReviewInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, store.ErrReviewConflict):
		revision := ""
		if current, getErr := s.st.GetRecommendation(r.Context(), id); getErr == nil {
			revision = store.RecommendationRevision(current)
		}
		writeJSON(w, http.StatusConflict, Conflict{Error: err.Error(), Code: "revision_conflict", Revision: revision, NextSteps: []string{"Reload the recommendation and review it before retrying."}})
	case errors.Is(err, store.ErrNotReviewable):
		writeConflict(w, http.StatusConflict, "recommendation_not_actionable", err.Error())
	case errors.Is(err, store.ErrReviewStale):
		writeConflict(w, http.StatusConflict, "recommendation_expired", err.Error())
	default:
		writeError(w, http.StatusServiceUnavailable, "review could not be stored")
	}
}

// handleRegenerate evaluates the resource again. A run that reaches a different
// change supersedes this proposal; one that reaches the same change keeps it.
func (s *Server) handleRegenerate(w http.ResponseWriter, r *http.Request) {
	rec, _, ok := s.loadRecommendation(w, r)
	if ok {
		s.requestEvaluation(w, r, []string{rec.ResourceID})
	}
}
