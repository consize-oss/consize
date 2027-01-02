package api

import (
	"context"
	"log/slog"
	"time"
)

const recommendationMaintenanceInterval = time.Minute

// runRecommendationMaintenance expires stale proposals until ctx ends. A failed
// pass is retried: every path that acts on a proposal rechecks it anyway.
func (s *Server) runRecommendationMaintenance(ctx context.Context) error {
	ticker := time.NewTicker(recommendationMaintenanceInterval)
	defer ticker.Stop()
	for {
		if s.credentials != nil {
			if err := s.credentials.RecordExpiredServiceCredentials(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("service credential expiry pass failed", "error", err.Error())
			}
		}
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
