package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/recommendation"
	"github.com/consize-oss/consize/internal/recommender"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/evidence"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

type fixedHeadroomMetrics struct{ snapshot plugin.MetricsSnapshot }

func (p *fixedHeadroomMetrics) ID() string { return "headroom-fixture" }
func (p *fixedHeadroomMetrics) Manifest() plugin.Manifest {
	return plugin.Manifest{ID: p.ID(), Category: plugin.CategoryMetrics, SupportedResourceTypes: []string{resource.TypeKubernetesDeployment}, Capabilities: []string{plugin.CapabilityMetricsRead}}
}
func (p *fixedHeadroomMetrics) Health(context.Context) plugin.Health {
	return plugin.Health{Status: "healthy"}
}
func (p *fixedHeadroomMetrics) ReadMetrics(context.Context, resource.Resource) (plugin.MetricsSnapshot, error) {
	return p.snapshot, nil
}
func TestHeadroomAPIDecisionsIdempotenceAndSupersession(t *testing.T) {
	s, st, _ := apiFixture(t)
	ctx := context.Background()
	res, err := st.GetResource(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := (apiMetrics{}).ReadMetrics(ctx, res)
	if err != nil {
		t.Fatal(err)
	}
	provider := &fixedHeadroomMetrics{snapshot: snapshot}
	provider.snapshot.PluginID = provider.ID()
	for i, r := range provider.snapshot.Records {
		r.PluginID = provider.ID()
		sealed, err := evidence.Seal(r)
		if err != nil {
			t.Fatal(err)
		}
		provider.snapshot.Records[i] = sealed
	}
	if err = s.plugins.RegisterMetrics(provider); err != nil {
		t.Fatal(err)
	}
	s.cfg.Recommender.Enabled = true
	s.cfg.Recommender.MetricsPluginID = provider.ID()
	s.cfg.Recommender.ActionPluginID = "kubernetes-action"
	s.cfg.Recommender.ConfidenceProfile = "lab"
	if err = recommender.Register(s.plugins, s.cfg.Recommender); err != nil {
		t.Fatal(err)
	}
	request := func() ([]store.Recommendation, []plugin.RecommendationEvaluation) {
		t.Helper()
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/recommendations/generate?resource_id=test", nil))
		if w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		var body struct {
			Recommendations []store.Recommendation            `json:"recommendations"`
			Evaluations     []plugin.RecommendationEvaluation `json:"evaluations"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body.Recommendations, body.Evaluations
	}
	first, decisions := request()
	if len(first) != 1 || len(decisions) != 1 || decisions[0].Status != "actionable" || first[0].Parameters["headroom"] == nil {
		t.Fatal(first, decisions)
	}
	// A generated proposal is stored with its lifetime, impact, risk and an
	// explicit unknown price, and its creation is audited.
	stored := first[0]
	if stored.ExpiresAt.IsZero() || stored.ExpiresAt.After(time.Now().Add(s.recommendationTTL)) || stored.Impact == nil || stored.Impact.Unit != "bytes" ||
		stored.RiskAssessment == nil || stored.RiskAssessment.Level != stored.Risk || stored.SavingsEstimate.Status != store.EstimateUnavailable || stored.SavingsEstimate.AmountMonthlyMicros != nil {
		t.Fatalf("proposal was not prepared: %+v", stored)
	}
	generated, err := st.QueryAuditEvents(ctx, audit.Query{Family: string(audit.FamilyRecommendation), Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range generated.Events {
		if event.Type == "recommendation.generated" && event.Workflow.RecommendationID == strconv.FormatInt(stored.ID, 10) {
			found = event.Actor.Type == "user" && event.Details["version"] == recommendation.RiskVersion
		}
	}
	if !found {
		t.Fatalf("generation was not attributed: %#v", generated.Events)
	}
	second, _ := request()
	if len(second) != 1 || second[0].ID != first[0].ID {
		t.Fatal("identical API evaluation created duplicate", second)
	}
	res.CurrentState["memory_request_bytes"] = int64(1 << 30)
	res.ObservedAt = res.ObservedAt.Add(time.Second)
	if _, err = st.UpsertResource(ctx, res); err != nil {
		t.Fatal(err)
	}
	replacement, _ := request()
	if len(replacement) != 1 || replacement[0].ID == first[0].ID {
		t.Fatal("resource change did not regenerate")
	}
	previous, _ := st.GetRecommendation(ctx, first[0].ID)
	if previous.Status != store.RecommendationSuperseded || previous.SupersededBy != replacement[0].ID {
		t.Fatal(previous)
	}
	// A request below the conservative floor is an honest no-op, never a fake row.
	res.CurrentState["memory_request_bytes"] = int64(8 << 20)
	res.ObservedAt = res.ObservedAt.Add(time.Second)
	if _, err = st.UpsertResource(ctx, res); err != nil {
		t.Fatal(err)
	}
	empty, decisions := request()
	if len(empty) != 0 || len(decisions) != 1 || decisions[0].Status != "no_op" {
		t.Fatal("no-op was not exposed", empty, decisions)
	}
}
