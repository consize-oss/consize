package api

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/internal/testevidence"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

// switchableMetrics lets a test change what the provider reports after a
// proposal has been made.
type switchableMetrics struct {
	apiMetrics
	age  time.Duration
	down bool
	// memory overrides the observed working set, in bytes.
	memory float64
}

func (m *switchableMetrics) ReadMetrics(ctx context.Context, res resource.Resource) (plugin.MetricsSnapshot, error) {
	if m.down {
		return plugin.MetricsSnapshot{}, errors.New("dial http://user:secret@metrics")
	}
	end := time.Now().UTC().Add(-m.age)
	snapshot, err := m.ReadMetricsBetween(ctx, res, end.Add(-30*time.Minute), end)
	if err != nil || m.memory == 0 {
		return snapshot, err
	}
	snapshot.Signals["memory_working_set_bytes_p95"], snapshot.Signals["memory_working_set_bytes_max"] = m.memory, m.memory
	return testevidence.Attach(snapshot), nil
}

// reviewFixture generates proposal 2 from evidence through an evaluation run.
func reviewFixture(t *testing.T) (*Server, *store.Memory, *switchableMetrics, RecommendationDetail) {
	t.Helper()
	metrics := &switchableMetrics{}
	s, st, _ := apiFixtureWith(t, metrics, bootstrap.RecommenderConfig{Enabled: true, MetricsPluginID: "metrics", ActionPluginID: "kubernetes-action", ConfidenceProfile: "lab"})
	run := evaluate(t, s, `{"resource_ids":["test"]}`)
	if run.State != store.EvaluationSucceeded || run.Counts[store.OutcomeRecommended] != 1 || len(run.Items[0].RecommendationIDs) != 1 {
		t.Fatalf("run: %+v", run)
	}
	return s, st, metrics, getDetail(t, s, run.Items[0].RecommendationIDs[0])
}

func evaluate(t *testing.T, s *Server, body string) store.EvaluationRun {
	t.Helper()
	queued := decode[store.EvaluationRun](t, serve(t, s, "POST", "/api/evaluation-runs", body), 202)
	if queued.State != store.EvaluationPending {
		t.Fatalf("the request evaluated synchronously: %+v", queued)
	}
	if err := s.evaluations.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	return decode[store.EvaluationRun](t, serve(t, s, "GET", "/api/evaluation-runs/"+queued.ID, ""), 200)
}

func getDetail(t *testing.T, s *Server, id int64) RecommendationDetail {
	t.Helper()
	return decode[RecommendationDetail](t, serve(t, s, "GET", "/api/recommendations/"+jsonNumber(store.Recommendation{ID: id}), ""), 200)
}

func operationReasons(t *testing.T, d RecommendationDetail, name string) []string {
	t.Helper()
	i := slices.IndexFunc(d.Operations, func(o RecommendationOperation) bool { return o.Operation == name })
	if i < 0 {
		t.Fatalf("operation %s missing", name)
	}
	return d.Operations[i].ReasonCodes
}

func reviewPath(d RecommendationDetail, op string) string {
	return "/api/recommendations/" + jsonNumber(d.Recommendation) + "/" + op
}

func acceptBody(d RecommendationDetail) string {
	return `{"expected_revision":"` + d.Revision + `"}`
}

func TestAcceptIsRequiredBeforeExecution(t *testing.T) {
	s, st, _, d := reviewFixture(t)
	if len(d.Recommendation.EvidenceSnapshot) == 0 || d.Resource == nil || d.Actionability.State != "actionable" {
		t.Fatalf("detail does not explain the proposal: %+v", d)
	}
	if !slices.Contains(operationReasons(t, d, "execute"), "review_required") || len(operationReasons(t, d, "accept")) != 0 {
		t.Fatalf("operations: %+v", d.Operations)
	}
	refused := decode[Conflict](t, serve(t, s, "POST", reviewPath(d, "execute"), `{"mode":"approved"}`), 409)
	if refused.Code != "review_required" {
		t.Fatalf("%+v", refused)
	}

	stale := decode[Conflict](t, serve(t, s, "POST", reviewPath(d, "accept"), `{"expected_revision":"old"}`), 409)
	if stale.Code != "revision_conflict" || stale.Revision != d.Revision {
		t.Fatalf("%+v", stale)
	}
	accepted := decode[RecommendationDetail](t, serve(t, s, "POST", reviewPath(d, "accept"), acceptBody(d)), 200)
	review := accepted.Recommendation.Review
	if review == nil || review.Decision != store.ReviewAccepted || review.Actor != "local-operator" || accepted.Recommendation.Status != store.RecommendationPending || accepted.Revision == d.Revision {
		t.Fatalf("accepted: %+v", accepted.Recommendation)
	}
	// A retry with the revision it first read succeeds and records nothing new.
	decode[RecommendationDetail](t, serve(t, s, "POST", reviewPath(d, "accept"), acceptBody(d)), 200)
	page, err := st.QueryAuditEvents(context.Background(), audit.Query{Family: string(audit.FamilyRecommendation), Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	reviews := 0
	for _, event := range page.Events {
		// Event 1 is the fixture's own review.
		if event.Type == "recommendation.review_accepted" && event.Workflow.RecommendationID == jsonNumber(d.Recommendation) {
			reviews++
			if event.Actor.ID != "local-operator" {
				t.Fatalf("%+v", event)
			}
		}
	}
	if reviews != 1 {
		t.Fatalf("review events = %d", reviews)
	}
	if w := serve(t, s, "POST", reviewPath(d, "execute"), `{"mode":"approved"}`); w.Code != 202 {
		t.Fatalf("execute after accept: %d %s", w.Code, w.Body)
	}
}

func TestRejectClosesTheProposal(t *testing.T) {
	s, _, _, d := reviewFixture(t)
	decode[map[string]string](t, serve(t, s, "POST", reviewPath(d, "reject"), acceptBody(d)), 400)
	rejected := decode[RecommendationDetail](t, serve(t, s, "POST", reviewPath(d, "reject"), `{"expected_revision":"`+d.Revision+`","reason":"too_risky","note":"peak season"}`), 200)
	rec := rejected.Recommendation
	if rec.Status != store.RecommendationRejected || rec.StatusReason != "review_too_risky" || rec.Review.Note != "peak season" || rejected.Actionability.State != "closed" {
		t.Fatalf("rejected: %+v", rec)
	}
	after := decode[Conflict](t, serve(t, s, "POST", reviewPath(rejected, "accept"), acceptBody(rejected)), 409)
	if after.Code != "recommendation_not_actionable" {
		t.Fatalf("%+v", after)
	}
	if w := serve(t, s, "POST", reviewPath(d, "execute"), `{"mode":"approved"}`); w.Code < 400 {
		t.Fatalf("a rejected proposal executed: %d %s", w.Code, w.Body)
	}
}

func TestAcceptRechecksCurrentFacts(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*testing.T, *store.Memory, *switchableMetrics)
		status int
		code   string
	}{
		"usage grew":     {func(_ *testing.T, _ *store.Memory, m *switchableMetrics) { m.memory = 420 << 20 }, 409, "proposal_no_longer_supported"},
		"usage rose":     {func(_ *testing.T, _ *store.Memory, m *switchableMetrics) { m.memory = 300 << 20 }, 409, "evidence_changed"},
		"stale evidence": {func(_ *testing.T, _ *store.Memory, m *switchableMetrics) { m.age = time.Hour }, 409, "evidence_not_qualified"},
		"metrics down":   {func(_ *testing.T, _ *store.Memory, m *switchableMetrics) { m.down = true }, 503, "metrics_unavailable"},
		"resource changed": {func(t *testing.T, st *store.Memory, _ *switchableMetrics) {
			res, err := st.GetResource(context.Background(), "test")
			if err != nil {
				t.Fatal(err)
			}
			res.CurrentState["memory_request_bytes"] = int64(1 << 30)
			res.ObservedAt = res.ObservedAt.Add(time.Second)
			if _, err := st.UpsertResource(context.Background(), res); err != nil {
				t.Fatal(err)
			}
		}, 409, "resource_changed"},
	} {
		t.Run(name, func(t *testing.T) {
			s, st, metrics, d := reviewFixture(t)
			test.change(t, st, metrics)
			w := serve(t, s, "POST", reviewPath(d, "accept"), acceptBody(d))
			got := decode[Conflict](t, w, test.status)
			if got.Code != test.code {
				t.Fatalf("%+v", got)
			}
			if slices.Contains([]byte(got.Error), '@') {
				t.Fatalf("provider detail leaked: %s", got.Error)
			}
			if rec, err := st.GetRecommendation(context.Background(), d.Recommendation.ID); err != nil || rec.Review != nil {
				t.Fatalf("a refused accept was recorded: %+v %v", rec.Review, err)
			}
		})
	}
}

func TestEvaluationRunRequestsAndRepeats(t *testing.T) {
	s, _, _, d := reviewFixture(t)
	again := evaluate(t, s, "")
	if again.Targeted || again.Counts[store.OutcomeUnchanged] != 1 || again.Items[0].RecommendationIDs[0] != d.Recommendation.ID || again.Versions["recommender_config"] == "" {
		t.Fatalf("repeat: %+v", again)
	}
	queued := decode[store.EvaluationRun](t, serve(t, s, "POST", reviewPath(d, "regenerate"), ""), 202)
	busy := decode[EvaluationBusy](t, serve(t, s, "POST", "/api/evaluation-runs", `{"resource_ids":["test"]}`), 409)
	if busy.Code != "evaluation_active" || busy.RunID != queued.ID {
		t.Fatalf("%+v", busy)
	}
	decode[map[string]string](t, serve(t, s, "POST", "/api/evaluation-runs", `{"resource_ids":["absent"]}`), 404)
	decode[map[string]string](t, serve(t, s, "POST", "/api/evaluation-runs", `{"resource_ids":[]}`), 400)
	decode[map[string]string](t, serve(t, s, "POST", "/api/evaluation-runs", `{"resources":["test"]}`), 400)
	list := decode[EvaluationRunList](t, serve(t, s, "GET", "/api/evaluation-runs?limit=2", ""), 200)
	if len(list.Runs) != 2 || list.Runs[0].ID != queued.ID {
		t.Fatalf("newest first: %+v", list.Runs)
	}
	s.cfg.Recommender.Enabled = false
	decode[map[string]string](t, serve(t, s, "POST", "/api/evaluation-runs", ""), 503)
}

func TestReviewRoutesEnforceRoles(t *testing.T) {
	s, _, _ := apiFixture(t)
	t.Setenv("CONSIZE_VIEWER_TOKEN", "viewer-token-at-least-24-characters")
	authorizer, err := auth.New(auth.Config{Enabled: true, Tokens: []auth.TokenConfig{{Subject: "reader", Role: auth.RoleViewer, TokenEnv: "CONSIZE_VIEWER_TOKEN"}}})
	if err != nil {
		t.Fatal(err)
	}
	s.auth = authorizer
	send := func(method, path string) int {
		return serve(t, s, method, path, `{}`, "Authorization", "Bearer viewer-token-at-least-24-characters").Code
	}
	for _, path := range []string{"/api/recommendations/1", "/api/evaluation-runs"} {
		if got := send("GET", path); got != 200 {
			t.Fatalf("viewer GET %s = %d", path, got)
		}
	}
	for _, path := range []string{"/api/recommendations/1/accept", "/api/recommendations/1/reject", "/api/recommendations/1/regenerate", "/api/evaluation-runs"} {
		if got := send("POST", path); got != 403 {
			t.Fatalf("viewer POST %s = %d", path, got)
		}
		if got := serve(t, s, "POST", path, `{}`).Code; got != 401 {
			t.Fatalf("anonymous POST %s = %d", path, got)
		}
	}
}

func TestScheduledEvaluationRunsOncePerInterval(t *testing.T) {
	config := bootstrap.RecommenderConfig{Enabled: true, MetricsPluginID: "metrics", ActionPluginID: "kubernetes-action", ConfidenceProfile: "lab",
		Evaluation: bootstrap.EvaluationConfig{Enabled: true, Interval: "24h"}}
	s, _, _ := apiFixtureWith(t, apiMetrics{}, config)
	for range 3 {
		if err := s.evaluations.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	runs := decode[EvaluationRunList](t, serve(t, s, "GET", "/api/evaluation-runs", ""), 200).Runs
	if len(runs) != 1 || runs[0].Trigger != "scheduled" || runs[0].State != store.EvaluationSucceeded || runs[0].Counts[store.OutcomeRecommended] != 1 {
		t.Fatalf("%+v", runs)
	}
}
