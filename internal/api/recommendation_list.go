package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/consize-oss/consize/internal/recommendation"
	"github.com/consize-oss/consize/internal/safety"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/resource"
)

const (
	recommendationPageDefault = 50
	recommendationPageMax     = 200
)

type recommendationQuery struct {
	Status      string `json:"status"`
	ResourceID  string `json:"resource_id"`
	Environment string `json:"environment"`
	Confidence  string `json:"confidence"`
	Risk        string `json:"risk"`
	Type        string `json:"type"`
	Limit       int    `json:"-"`
	Cursor      string `json:"-"`
}

type recommendationPage struct {
	Recommendations []recommendation.Ranked `json:"recommendations"`
	FilteredTotal   int                     `json:"filtered_total"`
	RankingVersion  string                  `json:"ranking_version"`
	Currency        string                  `json:"currency,omitempty"`
	RankedAt        time.Time               `json:"ranked_at"`
	NextCursor      string                  `json:"next_cursor"`
	HasMore         bool                    `json:"has_more"`
}

func parseRecommendationQuery(values url.Values) (recommendationQuery, error) {
	q := recommendationQuery{Limit: recommendationPageDefault}
	for key, all := range values {
		if len(all) != 1 || all[0] == "" || len(all[0]) > 2048 {
			return q, errors.New("invalid recommendation query parameter: " + strconv.Quote(key))
		}
		value := all[0]
		var allowed []string
		switch key {
		case "status":
			q.Status = value
			for _, status := range []store.RecommendationStatus{store.RecommendationPending, store.RecommendationPlanned, store.RecommendationApproved, store.RecommendationExecuting, store.RecommendationVerified, store.RecommendationRejected, store.RecommendationExpired, store.RecommendationSuperseded, store.RecommendationFailed, store.RecommendationRolledBack, store.RecommendationManualIntervention} {
				allowed = append(allowed, string(status))
			}
		case "resource_id":
			q.ResourceID = value
		case "environment":
			q.Environment, allowed = value, []string{resource.EnvProduction, resource.EnvStaging, resource.EnvDevelopment, "unknown"}
		case "confidence":
			q.Confidence, allowed = value, []string{"high", "medium", "low"}
		case "risk":
			q.Risk, allowed = value, []string{store.RiskLow, store.RiskMedium, store.RiskHigh}
		case "type":
			q.Type = value
		case "cursor":
			q.Cursor = value
		case "limit":
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 || n > recommendationPageMax {
				return q, errors.New("limit must be between 1 and 200")
			}
			q.Limit = n
		default:
			return q, errors.New("unknown recommendation query parameter: " + strconv.Quote(key))
		}
		if allowed != nil && !slices.Contains(allowed, value) {
			return q, errors.New("unsupported value for " + key)
		}
	}
	return q, nil
}

func (q recommendationQuery) matches(rec store.Recommendation, res *resource.Resource) bool {
	if q.Status != "" && string(rec.Status) != q.Status || q.ResourceID != "" && rec.ResourceID != q.ResourceID ||
		q.Confidence != "" && rec.Confidence != q.Confidence || q.Risk != "" && rec.Risk != q.Risk ||
		q.Type != "" && rec.RecommendationType != q.Type {
		return false
	}
	if q.Environment == "" {
		return true
	}
	environment := "unknown"
	if res != nil {
		switch res.Environment {
		case resource.EnvProduction, resource.EnvStaging, resource.EnvDevelopment:
			environment = res.Environment
		}
	}
	return environment == q.Environment
}

func (s *Server) rankedRecommendations(ctx context.Context, q recommendationQuery, now time.Time) ([]recommendation.Ranked, error) {
	recs, err := s.st.ListRecommendations(ctx)
	if err != nil {
		return nil, err
	}
	resources, err := s.st.ListResources(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*resource.Resource, len(resources))
	for i := range resources {
		byID[resources[i].ID] = &resources[i]
	}
	candidates := []recommendation.Candidate{}
	for _, rec := range recs {
		res := byID[rec.ResourceID]
		if !q.matches(rec, res) {
			continue
		}
		candidates = append(candidates, s.candidate(ctx, rec, res))
	}
	return recommendation.Rank(candidates, s.rankOptions(now)), nil
}

func (s *Server) rankOptions(now time.Time) recommendation.Options {
	currency := ""
	if s.cfg.Pricing.Enabled {
		currency = s.cfg.Pricing.Currency
	}
	return recommendation.Options{Now: now, MaxAge: s.recommendationTTL, Currency: currency}
}

// candidate gathers the facts actionability depends on.
func (s *Server) candidate(ctx context.Context, rec store.Recommendation, res *resource.Resource) recommendation.Candidate {
	c := recommendation.Candidate{Recommendation: rec, Resource: res}
	if res != nil && recommendation.Assessable(rec.Status) {
		if action, err := s.plugins.ActionPlugin(rec.PluginID, res.Type, rec.ActionType); err == nil {
			// The decision an approval by this caller would be given.
			decision := s.policies.Preview(safety.PolicyRequest(rec, *res, action.Manifest(), requestActor(ctx).ID))
			c.PluginAvailable, c.Policy = true, &decision
		}
	}
	return c
}

func (s *Server) handleRecommendationList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if len(r.URL.RawQuery) > 16384 {
		writeError(w, http.StatusBadRequest, "recommendation query too large")
		return
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid recommendation query encoding")
		return
	}
	q, err := parseRecommendationQuery(values)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	now := s.inventoryNow().UTC()
	// The route name keeps an inventory cursor from being accepted here.
	filter := digestInventory(struct {
		Route string
		Query recommendationQuery
	}{"recommendations", q})
	cursor := inventoryCursor{At: now, Filter: filter}
	if q.Cursor != "" {
		cursor, err = s.readInventoryCursor(q.Cursor)
		if err != nil || cursor.Filter != filter || cursor.At.After(now) {
			writeError(w, http.StatusBadRequest, "invalid recommendation cursor for these filters")
			return
		}
		if now.Sub(cursor.At) > inventoryCursorTTL {
			writeError(w, http.StatusConflict, "recommendation snapshot expired; restart from the first page")
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	ranked, err := s.rankedRecommendations(ctx, q, cursor.At)
	if err != nil {
		// Driver details may contain secrets.
		writeError(w, http.StatusServiceUnavailable, "recommendations are unavailable")
		return
	}
	order := strings.Builder{}
	for _, item := range ranked {
		order.WriteString(strconv.FormatInt(item.Recommendation.ID, 10) + ":" + string(item.Recommendation.Status) + ":" + item.Actionability.State + ":" + strconv.Itoa(item.Ranking.Score) + ";")
	}
	digest := digestInventory(order.String())
	start := 0
	if q.Cursor != "" {
		if digest != cursor.Digest {
			writeError(w, http.StatusConflict, "recommendations changed; restart from the first page")
			return
		}
		start = slices.IndexFunc(ranked, func(item recommendation.Ranked) bool {
			return strconv.FormatInt(item.Recommendation.ID, 10) == cursor.After
		}) + 1
		if start == 0 {
			writeError(w, http.StatusBadRequest, "invalid recommendation cursor position")
			return
		}
	}
	end := min(start+q.Limit, len(ranked))
	page := recommendationPage{Recommendations: ranked[start:end], FilteredTotal: len(ranked), RankingVersion: recommendation.RankVersion, RankedAt: cursor.At, HasMore: end < len(ranked)}
	if s.cfg.Pricing.Enabled {
		page.Currency = s.cfg.Pricing.Currency
	}
	if page.HasMore {
		cursor.Digest, cursor.After = digest, strconv.FormatInt(ranked[end-1].Recommendation.ID, 10)
		page.NextCursor = s.signInventoryCursor(cursor)
	}
	writeJSON(w, http.StatusOK, page)
}
