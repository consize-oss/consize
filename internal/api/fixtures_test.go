package api

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/preflight"
	"github.com/consize-oss/consize/internal/recommendation"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
)

const safetyFixtures = "../../ui/lib/fixtures/safety.ts"

// TestSafetyFixtures keeps the UI fixtures identical to what the Go types
// serialize; the UI type check then holds them to the OpenAPI contract.
// Regenerate with UPDATE_FIXTURES=1.
func TestSafetyFixtures(t *testing.T) {
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	report := func(status string, checks ...plugin.PreflightCheck) *preflight.Operation {
		r := preflight.Report{SchemaVersion: preflight.SchemaVersion, ID: "preflight-fixture", RecommendationID: 1, ResourceID: "example", Mode: policy.ModeApproved, Actor: "operator", Stage: preflight.StageOnDemand, Status: status, Checks: checks, CreatedAt: at, ExpiresAt: at.Add(preflight.DefaultTTL)}
		return &preflight.Operation{ID: r.ID, RecommendationID: 1, ResourceID: "example", Mode: r.Mode, Actor: r.Actor, Stage: r.Stage, Status: preflight.OperationCompleted, RequestedAt: at, Report: &r}
	}
	unfinished := func(status, reason string) *preflight.Operation {
		return &preflight.Operation{ID: "preflight-fixture", RecommendationID: 1, ResourceID: "example", Mode: policy.ModeApproved, Status: status, ReasonCode: reason, RequestedAt: at}
	}
	healthy := plugin.PreflightCheck{ID: "workload", Status: plugin.CheckPassed, Message: "Deployment is healthy"}
	advisory := plugin.PreflightCheck{ID: "traffic", Status: plugin.CheckUnknown, Severity: plugin.SeverityAdvisory, ReasonCode: "traffic_unknown", Message: "Traffic could not be read"}
	rollout := plugin.PreflightCheck{ID: "rollout", Status: plugin.CheckBlocked, ReasonCode: "rollout_in_progress", Message: "A rollout is in progress", Remediation: "Wait for the rollout to finish.", Retryable: true}

	view := func(state, outcome, decision, preflightState string, operation *preflight.Operation, reasons, stale []string) SafetyView {
		mode := SafetyMode{Mode: policy.ModeApproved, Available: len(reasons) == 0, ReasonCodes: append([]string{}, reasons...), NextSteps: []string{}, Policy: SafetyPolicy{State: state, Decision: policy.Decision{PolicyID: policy.FoundationPolicyID, Decision: decision, Outcome: outcome, Reasons: []string{}}}, Preflight: SafetyPreflight{State: preflightState, StaleReasons: append([]string{}, stale...), Operation: operation}}
		for _, reason := range reasons {
			mode.NextSteps = append(mode.NextSteps, nextSteps[reason])
		}
		return SafetyView{RecommendationID: 1, RecommendationStatus: "pending", ResourceID: "example", Revision: "fixture-revision", EvaluatedAt: at, Modes: []SafetyMode{mode}}
	}
	review := func(preflightState string, operation *preflight.Operation, stale ...string) SafetyView {
		return view(PolicyReviewRequired, policy.OutcomeReviewRequired, policy.DecisionApprovalRequired, preflightState, operation, nil, stale)
	}
	fixtures := map[string]SafetyView{
		"allowed":            view(PolicyAllowed, policy.OutcomeAllowed, policy.DecisionApprovalRequired, PreflightNotRun, nil, nil, nil),
		"constrained":        view(PolicyConstrained, policy.OutcomeAllowedWithConstraints, policy.DecisionApprovalRequired, PreflightNotRun, nil, nil, nil),
		"review_required":    review(PreflightNotRun, nil),
		"denied":             view(PolicyDenied, policy.OutcomeDenied, policy.DecisionBlocked, PreflightNotRun, nil, []string{"policy_denied"}, nil),
		"preflight_running":  review(PreflightRunning, unfinished(preflight.OperationRunning, "")),
		"preflight_passed":   review(PreflightPassed, report(preflight.StatusPassed, healthy)),
		"preflight_warning":  review(PreflightWarning, report(preflight.StatusPassed, healthy, advisory)),
		"preflight_blocked":  review(PreflightBlocked, report(preflight.StatusBlocked, healthy, rollout)),
		"preflight_expired":  review(PreflightExpired, report(preflight.StatusPassed, healthy)),
		"preflight_stale":    review(PreflightStale, report(preflight.StatusPassed, healthy), "policy_changed"),
		"preflight_failed":   review(PreflightFailed, unfinished(preflight.OperationFailed, "preflight_timeout")),
		"preflight_unusable": view(PolicyDenied, policy.OutcomeDenied, policy.DecisionBlocked, PreflightUnavailable, nil, []string{"action_plugin_unavailable", "policy_denied"}, nil),
	}
	checkFixtures(t, safetyFixtures, fixtureExport{"safetyFixtures", "Record<string, components[\"schemas\"][\"SafetyView\"]>", fixtures})
}

// TestRecommendationFixtures does the same for the review and evaluation
// responses.
func TestRecommendationFixtures(t *testing.T) {
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	rec := store.Recommendation{ID: 1, SchemaVersion: store.ContractVersion, ResourceID: "example", PluginID: "kubernetes-action", AlgorithmID: "rightsize", AlgorithmVersion: "1", ActionType: "kubernetes.rightsize", Title: "Lower the memory request", Summary: "Observed usage is below the request.",
		Current: map[string]any{"memory_request_mib": 512}, Proposed: map[string]any{"memory_request_mib": 320}, Parameters: map[string]any{}, EvidenceRefs: []string{"fixture-evidence"}, SavingsEstimate: store.SavingsEstimate{Classification: "estimated", Status: "unavailable"}, Confidence: "medium", Risk: "low", Evidence: []string{"memory_working_set_bytes_p95"}, PolicyID: policy.FoundationPolicyID,
		Status: store.RecommendationPending, CreatedAt: at, UpdatedAt: at, ExpiresAt: at.Add(24 * time.Hour)}
	detail := func(rec store.Recommendation, state string, operations ...RecommendationOperation) RecommendationDetail {
		return RecommendationDetail{Ranked: recommendation.Ranked{Recommendation: rec, Actionability: recommendation.Actionability{State: state, Reasons: []string{}}, Ranking: recommendation.Ranking{Position: 1}}, Revision: store.RecommendationRevision(rec), Operations: operations, RankingVersion: recommendation.RankVersion, EvaluatedAt: at}
	}
	operation := func(name string, reasons ...string) RecommendationOperation {
		return RecommendationOperation{Operation: name, Available: len(reasons) == 0, ReasonCodes: append([]string{}, reasons...)}
	}
	accepted, rejected := rec, rec
	accepted.Review = &store.RecommendationReview{Decision: store.ReviewAccepted, Actor: "operator", ReviewedAt: at}
	rejected.Status, rejected.StatusReason = store.RecommendationRejected, "review_too_risky"
	rejected.Review = &store.RecommendationReview{Decision: store.ReviewRejected, Actor: "operator", Reason: "too_risky", Note: "Peak traffic is next week.", ReviewedAt: at}
	details := map[string]RecommendationDetail{
		"awaiting_review": detail(rec, recommendation.Actionable, operation("accept"), operation("reject"), operation("regenerate"), operation("execute", "review_required")),
		"accepted":        detail(accepted, recommendation.Actionable, operation("accept", "already_accepted"), operation("reject"), operation("regenerate"), operation("execute")),
		"rejected":        detail(rejected, recommendation.Closed, operation("accept", "recommendation_not_actionable"), operation("reject", "recommendation_not_actionable"), operation("regenerate"), operation("execute", "recommendation_not_actionable")),
	}
	run := store.EvaluationRun{ID: "evaluation-fixture", Trigger: "manual", Actor: "operator", ScopeKey: "fixture", Targeted: true, ResourceIDs: []string{"example"}, Versions: map[string]string{"confidence_model": "fixture"}, State: store.EvaluationPending, Items: []store.EvaluationItem{}, Counts: map[string]int{}, RequestedAt: at, CreatedAt: at, UpdatedAt: at}
	finished := run
	finished.State, finished.Attempts, finished.Fence, finished.StartedAt, finished.FinishedAt = store.EvaluationPartial, 1, 1, at, at
	finished.ResourceIDs = []string{"example", "quiet"}
	finished.Items = []store.EvaluationItem{
		{ResourceID: "example", Outcome: store.OutcomeRecommended, Codes: []string{}, RecommendationIDs: []int64{1}, FinishedAt: at},
		{ResourceID: "quiet", Outcome: store.OutcomeFailed, Codes: []string{"metrics_unavailable"}, RecommendationIDs: []int64{}, FinishedAt: at},
	}
	finished.Counts = map[string]int{store.OutcomeRecommended: 1, store.OutcomeFailed: 1}
	checkFixtures(t, "../../ui/lib/fixtures/recommendations.ts",
		fixtureExport{"recommendationDetailFixtures", "Record<string, components[\"schemas\"][\"RecommendationDetail\"]>", details},
		fixtureExport{"evaluationRunFixtures", "Record<string, components[\"schemas\"][\"EvaluationRun\"]>", map[string]store.EvaluationRun{"pending": run, "partial": finished}})
}

type fixtureExport struct {
	name, kind string
	value      any
}

func checkFixtures(t *testing.T, path string, exports ...fixtureExport) {
	t.Helper()
	want := "// Generated by internal/api/fixtures_test.go. Do not edit.\nimport type { components } from \"../generated/api\";\n"
	for _, export := range exports {
		data, err := json.MarshalIndent(export.value, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		want += fmt.Sprintf("\nexport const %s: %s = %s;\n", export.name, export.kind, data)
	}
	if os.Getenv("UPDATE_FIXTURES") == "1" {
		if err := os.WriteFile(path, []byte(want), 0644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil || strings.ReplaceAll(string(got), "\r\n", "\n") != want {
		t.Fatalf("%s is out of date; run UPDATE_FIXTURES=1 go test ./internal/api -run Fixtures (%v)", path, err)
	}
}
