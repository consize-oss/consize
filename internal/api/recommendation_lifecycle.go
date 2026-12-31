package api

import (
	"context"
	"log/slog"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/pkg/plugin"
)

const recommendationMaintenanceInterval = time.Minute

// runRecommendationMaintenance expires stale proposals until ctx ends. A failed
// pass is retried: every path that acts on a proposal rechecks it anyway.
func (s *Server) runRecommendationMaintenance(ctx context.Context) error {
	ticker := time.NewTicker(recommendationMaintenanceInterval)
	defer ticker.Stop()
	for {
		if _, err := s.st.ExpireStaleRecommendations(ctx, s.recommendationTTL); err != nil && ctx.Err() == nil {
			slog.Warn("recommendation expiry pass failed", "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// auditBlocked records evaluations that produced no proposal for safety reasons.
// No-op results are not blocks.
func (s *Server) auditBlocked(ctx context.Context, resourceID string, evaluations []plugin.RecommendationEvaluation) error {
	if s.audit == nil {
		return nil
	}
	actor := requestActor(ctx)
	for _, evaluation := range evaluations {
		if evaluation.Status != "blocked" && evaluation.Status != "insufficient_evidence" {
			continue
		}
		code := evaluation.Code
		if code == "" {
			code = "recommendation_blocked"
		}
		if _, err := s.audit.Append(ctx, audit.Input{
			Type: "recommendation.blocked", Family: audit.FamilyRecommendation, Kind: audit.KindDecision,
			Actor: actor, Source: "api", CorrelationID: correlationFromContext(ctx),
			Resource: &audit.ResourceRef{ID: resourceID},
			Result:   audit.ResultDenied, Visibility: audit.VisibilityDetail,
			ReasonCode: code, Summary: "Recommendation blocked",
			Details: map[string]any{"status": evaluation.Status, "target": evaluation.ResourceKind + ":" + evaluation.Container},
		}); err != nil {
			return err
		}
	}
	return nil
}
