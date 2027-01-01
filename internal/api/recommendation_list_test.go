package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/evaluation"
	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/recommendation"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

func getList(t *testing.T, s *Server, query string) (int, recommendationPage) {
	t.Helper()
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/recommendations"+query, nil))
	var page recommendationPage
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("list is cacheable")
		}
	}
	return w.Code, page
}

func addProposal(t *testing.T, st *store.Memory, confidence, pluginID string) store.Recommendation {
	t.Helper()
	out, err := st.CreateRecommendation(context.Background(), store.Recommendation{ResourceID: "test", PluginID: pluginID, AlgorithmID: "a", ActionType: "k8s.patch_resources", Confidence: confidence, Risk: "low", EvidenceRefs: []string{"e"}})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRecommendationListRanksFiltersAndPages(t *testing.T) {
	s, st, _ := apiFixture(t)
	high := addProposal(t, st, "high", "kubernetes-action")
	low := addProposal(t, st, "low", "kubernetes-action")
	orphan := addProposal(t, st, "high", "missing-plugin")

	code, page := getList(t, s, "")
	if code != http.StatusOK || page.FilteredTotal != 4 || page.RankingVersion != recommendation.RankVersion || page.HasMore {
		t.Fatalf("%d %+v", code, page)
	}
	first, last := page.Recommendations[0], page.Recommendations[3]
	if first.Recommendation.ID != high.ID || first.Actionability.State != recommendation.Actionable || first.Policy == nil || first.Ranking.Position != 1 {
		t.Fatalf("first = %+v", first)
	}
	if last.Recommendation.ID != orphan.ID || last.Actionability.State != recommendation.Blocked || last.Actionability.Reasons[0] != recommendation.BlockedPlugin {
		t.Fatalf("a proposal with no action plugin ranked above usable ones: %+v", last)
	}

	for query, total := range map[string]int{
		"?confidence=low": 1, "?risk=low": 3, "?resource_id=test": 4, "?resource_id=other": 0,
		"?environment=development": 4, "?environment=production": 0, "?status=pending": 4,
		"?status=rejected": 0, "?type=k8s.patch_resources": 4, "?type=other": 0,
	} {
		if code, got := getList(t, s, query); code != http.StatusOK || got.FilteredTotal != total {
			t.Errorf("%s: %d total=%d, want %d", query, code, got.FilteredTotal, total)
		}
	}
	for _, query := range []string{"?limit=0", "?limit=201", "?limit=x", "?status=done", "?risk=severe", "?confidence=", "?sort=price", "?status=pending&status=planned", "?cursor=forged.value"} {
		if code, _ := getList(t, s, query); code != http.StatusBadRequest {
			t.Errorf("%s accepted: %d", query, code)
		}
	}

	seen := []int64{}
	query := "?limit=3"
	_, head := getList(t, s, query)
	if !head.HasMore || head.NextCursor == "" {
		t.Fatalf("%+v", head)
	}
	next := "&cursor=" + url.QueryEscape(head.NextCursor)
	code, tail := getList(t, s, query+next)
	if code != http.StatusOK || tail.HasMore {
		t.Fatal(code, tail)
	}
	for _, item := range append(head.Recommendations, tail.Recommendations...) {
		seen = append(seen, item.Recommendation.ID)
	}
	if len(seen) != 4 || seen[0] != high.ID || seen[3] != orphan.ID {
		t.Fatalf("pages = %v", seen)
	}
	// A cursor belongs to its filters.
	if code, _ := getList(t, s, "?limit=3&risk=low"+next); code != http.StatusBadRequest {
		t.Fatal("cursor reused across filters", code)
	}
	// An approval between pages changes the order, so the walk restarts.
	if err := st.TransitionRecommendation(context.Background(), low.ID, store.RecommendationRejected, ""); err != nil {
		t.Fatal(err)
	}
	if code, _ := getList(t, s, query+next); code != http.StatusConflict {
		t.Fatal("mixed two orderings", code)
	}
	now := time.Now()
	s.inventoryNow = func() time.Time { return now.Add(inventoryCursorTTL + time.Minute) }
	if code, _ := getList(t, s, query+next); code != http.StatusConflict {
		t.Fatal("expired cursor accepted", code)
	}
}

func TestRecommendationListRequiresViewer(t *testing.T) {
	s, _, _ := apiFixture(t)
	t.Setenv("CONSIZE_VIEWER_TOKEN", "viewer-token-at-least-24-characters")
	authorizer, err := auth.New(auth.Config{Enabled: true, Tokens: []auth.TokenConfig{{Subject: "reader", Role: auth.RoleViewer, TokenEnv: "CONSIZE_VIEWER_TOKEN"}}})
	if err != nil {
		t.Fatal(err)
	}
	s.auth = authorizer
	send := func(method, header string) int {
		r := httptest.NewRequest(method, "/api/recommendations", nil)
		if header != "" {
			r.Header.Set("Authorization", header)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w.Code
	}
	viewer := "Bearer viewer-token-at-least-24-characters"
	if got := send(http.MethodGet, ""); got != http.StatusUnauthorized {
		t.Fatal("anonymous list", got)
	}
	if got := send(http.MethodGet, viewer); got != http.StatusOK {
		t.Fatal("viewer list", got)
	}
	if got := send(http.MethodPost, viewer); got != http.StatusMethodNotAllowed {
		t.Fatal("viewer post", got)
	}
}

func TestBlockedEvaluationsAreAudited(t *testing.T) {
	s, st, _ := apiFixture(t)
	ctx := context.Background()
	evaluations := []plugin.RecommendationEvaluation{
		{Status: "blocked", Code: "policy_floor", ResourceKind: "memory", Container: "app"},
		{Status: "insufficient_evidence", ResourceKind: "cpu", Container: "app"},
		{Status: "no_change", ResourceKind: "memory", Container: "side"},
	}
	for i := range 2 {
		if _, err := s.evaluator.Save(ctx, resource.Resource{ID: "test"}, evaluation.Result{Evaluations: evaluations}, "req-"+strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	page, err := st.QueryAuditEvents(ctx, audit.Query{Family: string(audit.FamilyRecommendation), Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	blocked := map[string]int{}
	for _, event := range page.Events {
		if event.Type == "recommendation.blocked" {
			blocked[event.ReasonCode]++
			if event.Result != audit.ResultDenied || event.Resource.ID != "test" || event.Details["target"] == nil {
				t.Fatalf("%+v", event)
			}
		}
	}
	if blocked["policy_floor"] == 0 || blocked["recommendation_blocked"] == 0 || len(blocked) != 2 {
		t.Fatalf("blocked events = %v", blocked)
	}
}

// Listing shows the configured policy's answer without recording an evaluation
// that authorized nothing.
func TestRecommendationListPreviewsPolicyWithoutAuditingIt(t *testing.T) {
	s, _, _ := apiFixture(t)
	evaluations := 0
	s.policies.Observe(func(context.Context, policy.Event) { evaluations++ })
	code, page := getList(t, s, "")
	if code != http.StatusOK || len(page.Recommendations) != 1 || page.Recommendations[0].Policy == nil || page.Recommendations[0].Policy.InputDigest == "" {
		t.Fatalf("%d %+v", code, page)
	}
	if evaluations != 0 {
		t.Fatalf("a read recorded %d policy evaluations", evaluations)
	}
}
