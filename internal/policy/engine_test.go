package policy

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

const (
	allow = `{"id":"allow","version":"1.0.0","enabled":true,"effect":"allow"}`
	deny  = `{"id":"deny-prod","version":"1.0.0","enabled":true,"effect":"deny","selectors":{"environments":["production"]}}`
)

func document(rules ...string) string {
	return `{"schema_version":1,"policies":[` + strings.Join(rules, ",") + `]}`
}

func constrain(id, constraints string) string {
	return `{"id":"` + id + `","version":"1.0.0","enabled":true,"effect":"constrain","constraints":` + constraints + `}`
}

func engine(t testing.TB, body string) (*Engine, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	e, err := Open(context.Background(), path, nil)
	if err != nil {
		t.Fatal(err)
	}
	return e, path
}

func request() Request {
	return Request{
		Resource: resource.Resource{ID: "r", Type: resource.TypeKubernetesDeployment, Environment: resource.EnvProduction, Owner: "team", Criticality: resource.CriticalityLow},
		Manifest: plugin.Manifest{ID: "p", SupportedResourceTypes: []string{resource.TypeKubernetesDeployment}, Capabilities: []string{plugin.CapabilityActionPatch}},
		Mode:     ModeApproved, Actor: "operator", Confidence: "high", Risk: "low",
		Parameters: map[string]any{"patch": map[string]any{"current_request": 1000, "proposed_request": 800, "current_limit": 2000, "proposed_limit": 2000}},
	}
}

func TestOutcomes(t *testing.T) {
	review := `{"id":"review","version":"1.0.0","enabled":true,"effect":"require_review"}`
	verify := `{"id":"verify","version":"1.0.0","enabled":true,"effect":"require_verification"}`
	disabled := `{"id":"off","version":"1.0.0","enabled":false,"effect":"deny"}`
	for _, tc := range []struct {
		name, body, outcome, decision, code string
		change                              func(*Request)
	}{
		{name: "allow", body: document(allow), outcome: OutcomeAllowed, decision: DecisionApproved},
		{name: "disabled rule", body: document(allow, disabled), outcome: OutcomeAllowed, decision: DecisionApproved},
		{name: "deny beats allow and approval", body: document(allow, deny), outcome: OutcomeDenied, decision: DecisionBlocked, code: "denied_by_policy"},
		{name: "deny blocks dry run", body: document(allow, deny), outcome: OutcomeDenied, decision: DecisionBlocked, change: func(r *Request) { r.Mode = ModeDryRun }},
		{name: "no allow", body: document(verify), outcome: OutcomeDenied, decision: DecisionBlocked, code: "no_matching_allow"},
		{name: "review", body: document(allow, review), outcome: OutcomeReviewRequired, decision: DecisionApproved},
		{name: "within limit", body: document(allow, constrain("c", `{"max_reduction_ratio":0.2}`)), outcome: OutcomeAllowedWithConstraints, decision: DecisionApproved},
		{name: "strictest limit wins", body: document(allow, constrain("a", `{"max_reduction_ratio":0.5}`), constrain("b", `{"max_reduction_ratio":0.1}`)), outcome: OutcomeDenied, decision: DecisionBlocked, code: "reduction_exceeds_maximum"},
		{name: "limit reduction counts", body: document(allow, constrain("c", `{"max_reduction_ratio":0.3}`)), outcome: OutcomeDenied, decision: DecisionBlocked, code: "reduction_exceeds_maximum", change: func(r *Request) {
			r.Parameters["patch"].(map[string]any)["proposed_limit"] = 900
		}},
		{name: "unreadable change", body: document(allow, constrain("c", `{"max_reduction_ratio":0.9}`)), outcome: OutcomeDenied, decision: DecisionBlocked, code: "change_unavailable", change: func(r *Request) { r.Parameters = map[string]any{"patch": "80%"} }},
		{name: "plugin without patch contract", body: document(allow, constrain("c", `{"max_reduction_ratio":0.9}`)), outcome: OutcomeDenied, decision: DecisionBlocked, code: "change_contract_unsupported", change: func(r *Request) { r.Manifest.Capabilities = nil }},
		{name: "low confidence", body: document(allow, constrain("c", `{"min_confidence":"high"}`)), outcome: OutcomeDenied, decision: DecisionBlocked, code: "confidence_below_minimum", change: func(r *Request) { r.Confidence = "medium" }},
		{name: "unknown confidence", body: document(allow, constrain("c", `{"min_confidence":"low"}`)), outcome: OutcomeDenied, decision: DecisionBlocked, change: func(r *Request) { r.Confidence = "" }},
		{name: "disjoint modes", body: document(allow, constrain("a", `{"allowed_action_modes":["dry_run"]}`), constrain("b", `{"allowed_action_modes":["approved"]}`)), outcome: OutcomeDenied, decision: DecisionBlocked, code: "mode_not_allowed"},
		{name: "unknown owner", body: document(allow), outcome: OutcomeDenied, decision: DecisionBlocked, code: "owner_unknown", change: func(r *Request) { r.Resource.Owner = resource.OwnerUnassigned }},
		{name: "unknown environment", body: document(allow), outcome: OutcomeDenied, decision: DecisionBlocked, code: "environment_unknown", change: func(r *Request) { r.Resource.Environment = resource.EnvUnknown }},
		{name: "recovery ignores constraints", body: document(allow, constrain("c", `{"max_reduction_ratio":0}`)), outcome: OutcomeAllowed, decision: DecisionApproved, change: func(r *Request) { r.Recovery, r.Parameters = true, nil }},
		{name: "recovery honors deny", body: document(allow, deny), outcome: OutcomeDenied, decision: DecisionBlocked, change: func(r *Request) { r.Recovery = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := engine(t, tc.body)
			req := request()
			if tc.change != nil {
				tc.change(&req)
			}
			got := e.EvaluateRequest(context.Background(), req)
			if got.Outcome != tc.outcome || got.Decision != tc.decision || tc.code != "" && !contains(got.ReasonCodes, tc.code) {
				t.Fatalf("%+v", got)
			}
			if got.ConfigDigest != e.Digest() || got.EvaluatorVersion != EvaluatorVersion || got.InputDigest == "" {
				t.Fatalf("decision is not reproducible: %+v", got)
			}
		})
	}
}

func TestBuiltInPolicyApprovalCannotOverrideUnknownMetadata(t *testing.T) {
	req := request()
	req.Resource.Owner = ""
	got := NewEngine().EvaluateRequest(context.Background(), req)
	if got.Decision != DecisionBlocked {
		t.Fatal(got)
	}
	req.Mode = ModeDryRun
	if got = NewEngine().EvaluateRequest(context.Background(), req); got.Decision != DecisionRecommendOnly {
		t.Fatal(got)
	}
}

func TestSelectorsAndUnknownValues(t *testing.T) {
	for _, tc := range []struct {
		selectors           string
		permissive, matches bool
		change              func(*Request)
	}{
		{`{"criticalities":["high"]}`, true, false, nil},
		{`{"criticalities":["high"]}`, false, false, nil},
		{`{"criticalities":["high"]}`, false, true, func(r *Request) { r.Resource.Criticality = "unknown" }},
		{`{"criticalities":["low"]}`, true, false, func(r *Request) { r.Resource.Criticality = "" }},
		{`{"risk":["high"]}`, false, true, func(r *Request) { r.Risk = "" }},
		{`{"owners":["team"],"resource_types":["kubernetes.deployment"]}`, true, true, nil},
		{`{"labels":{"tier":"db"}}`, false, false, nil},
		{`{"labels":{"tier":"db"}}`, false, true, func(r *Request) { r.Resource.Labels = map[string]string{"tier": "db"} }},
	} {
		var s Selectors
		if err := json.Unmarshal([]byte(tc.selectors), &s); err != nil {
			t.Fatal(err)
		}
		req := request()
		if tc.change != nil {
			tc.change(&req)
		}
		if got := s.mismatch(req, tc.permissive) == ""; got != tc.matches {
			t.Errorf("%s permissive=%v matched=%v", tc.selectors, tc.permissive, got)
		}
	}
}

func TestInvalidPolicyFiles(t *testing.T) {
	for name, body := range map[string]string{
		"empty":          ``,
		"schema":         `{"schema_version":2,"policies":[` + allow + `]}`,
		"no policies":    document(),
		"unknown field":  document(`{"id":"a","version":"1.0.0","enabled":true,"effect":"allow","selector":{}}`),
		"trailing":       document(allow) + `{}`,
		"duplicate":      document(allow, allow),
		"reserved":       document(`{"id":"oss-foundation-v1","version":"1.0.0","enabled":true,"effect":"allow"}`),
		"version":        document(`{"id":"a","version":"1","enabled":true,"effect":"allow"}`),
		"enabled":        document(`{"id":"a","version":"1.0.0","effect":"allow"}`),
		"effect":         document(`{"id":"a","version":"1.0.0","enabled":true,"effect":"permit"}`),
		"empty selector": document(`{"id":"a","version":"1.0.0","enabled":true,"effect":"allow","selectors":{"environments":[]}}`),
		"environment":    document(`{"id":"a","version":"1.0.0","enabled":true,"effect":"allow","selectors":{"environments":["prod"]}}`),
		"ratio":          document(constrain("c", `{"max_reduction_ratio":1.5}`)),
		"no constraint":  document(constrain("c", `{}`)),
		"contradiction":  document(allow, `{"id":"no","version":"1.0.0","enabled":true,"effect":"deny"}`),
	} {
		if _, err := parse([]byte(body)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestOrderDoesNotChangeDigestOrDecision(t *testing.T) {
	c := constrain("c", `{"max_reduction_ratio":0.5,"allowed_action_modes":["approved","dry_run"]}`)
	a, _ := engine(t, document(allow, deny, c))
	b, _ := engine(t, document(c, deny, allow))
	x, y := a.EvaluateRequest(context.Background(), request()), b.EvaluateRequest(context.Background(), request())
	x.EvaluatedAt, y.EvaluatedAt = nil, nil
	if !reflect.DeepEqual(x, y) {
		t.Fatalf("%+v\n%+v", x, y)
	}
}

func TestReloadKeepsLastGoodPolicyAndInvalidatesDecisions(t *testing.T) {
	var events []string
	e, path := engine(t, document(allow))
	e.Observe(func(_ context.Context, ev Event) { events = append(events, ev.Type) })
	ctx := context.Background()
	before := e.EvaluateRequest(ctx, request())
	if Stale(before, e.EvaluateRequest(ctx, request())) {
		t.Fatal("unchanged inputs reported stale")
	}
	changed := request()
	changed.Parameters["patch"].(map[string]any)["proposed_request"] = 700
	if !Stale(before, e.EvaluateRequest(ctx, changed)) {
		t.Fatal("changed recommendation not detected")
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if e.Reload(ctx) == nil || e.Digest() != before.ConfigDigest {
		t.Fatal("invalid reload replaced the active policy")
	}
	if err := os.WriteFile(path, []byte(document(allow, deny)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := e.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	after := e.EvaluateRequest(ctx, request())
	if after.Decision != DecisionBlocked || !Stale(before, after) {
		t.Fatal(after)
	}
	if !contains(events, EventReloadFailed) || !contains(events, EventReloaded) {
		t.Fatal(events)
	}
	if NewEngine().Reload(ctx) == nil {
		t.Fatal("reload without a file succeeded")
	}
}

func TestDecisionSurvivesSerialization(t *testing.T) {
	e, _ := engine(t, document(allow, constrain("c", `{"max_reduction_ratio":0.5}`)))
	d := e.EvaluateRequest(context.Background(), request())
	data, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var back Decision
	if err := json.Unmarshal(data, &back); err != nil || !reflect.DeepEqual(d, back) {
		t.Fatalf("%v\n%+v\n%+v", err, d, back)
	}
}

func TestConcurrentEvaluationAndReload(t *testing.T) {
	e, _ := engine(t, document(allow))
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			e.EvaluateRequest(context.Background(), request())
		}()
		go func() {
			defer wg.Done()
			if err := e.Reload(context.Background()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
}

func TestExamplePolicy(t *testing.T) {
	e, err := Open(context.Background(), filepath.Join("..", "..", "examples", "policy", "policy.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	req := request()
	got := e.EvaluateRequest(context.Background(), req)
	if got.Decision != DecisionApproved || !got.VerificationRequired {
		t.Fatal(got)
	}
	req.Resource.Labels = map[string]string{"change-freeze": "true"}
	if got = e.EvaluateRequest(context.Background(), req); got.Decision != DecisionBlocked {
		t.Fatal(got)
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(document(allow, deny)))
	f.Add([]byte(document(constrain("c", `{"max_reduction_ratio":0.5}`))))
	f.Add([]byte(`{"schema_version":1,"policies":[null]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		s, err := parse(data)
		if err == nil {
			(&Engine{}).decide(s, FilePolicyID, request())
		}
	})
}

func TestLookalikePatchValuesCannotPassAReductionLimit(t *testing.T) {
	e, _ := engine(t, document(allow, constrain("c", `{"max_reduction_ratio":0.01}`)))
	for name, patch := range map[string]map[string]any{
		"folded key":      {"current_request": 1000, "proposed_request": 750, "propo\u017fed_request": 1000},
		"capitalised key": {"current_request": 1000, "proposed_request": 750, "Proposed_Request": 1000},
		"fraction":        {"current_request": 4, "proposed_request": 3.999},
		"added limit":     {"current_request": 1000, "proposed_request": 1000, "proposed_limit": 1},
		"string":          {"current_request": "1000", "proposed_request": "1000"},
	} {
		req := request()
		req.Parameters = map[string]any{"patch": patch}
		if got := e.EvaluateRequest(context.Background(), req); got.Decision != DecisionBlocked {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestAmbiguousKeysAreRejected(t *testing.T) {
	selected := func(selectors string) string {
		return document(`{"id":"a","version":"1.0.0","enabled":true,"effect":"deny","selectors":` + selectors + `}`)
	}
	for name, body := range map[string]string{
		"repeated":      document(`{"id":"a","version":"1.0.0","enabled":true,"enabled":false,"effect":"deny"}`),
		"cased":         document(`{"id":"a","version":"1.0.0","enabled":true,"effect":"deny","Effect":"allow"}`),
		"second list":   `{"schema_version":1,"policies":[` + deny + `],"Policies":[` + allow + `]}`,
		"cased select":  selected(`{"Environments":["staging"]}`),
		"null selector": selected(`{"environments":null}`),
		"label twice":   selected(`{"labels":{"a":"1","a":"2"}}`),
	} {
		if _, err := parse([]byte(body)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := parse([]byte(selected(`{"labels":{"Team/Name":"x"}}`))); err != nil {
		t.Fatal(err)
	}
}

func TestCapitalisationAndRecovery(t *testing.T) {
	rule := `{"id":"d","version":"1.0.0","enabled":true,"effect":"deny","selectors":`
	req := request()
	req.Resource.Owner = "Payments"
	e, _ := engine(t, document(allow, rule+`{"owners":["payments"]}}`))
	if got := e.EvaluateRequest(context.Background(), req); got.Decision != DecisionBlocked {
		t.Fatal(got)
	}
	e, _ = engine(t, document(allow, rule+`{"risk":["high"]}}`))
	req = request()
	req.Risk, req.Recovery = "", true
	if got := e.EvaluateRequest(context.Background(), req); got.Decision != DecisionApproved {
		t.Fatal(got)
	}
	req.Risk = "high"
	if got := e.EvaluateRequest(context.Background(), req); got.Decision != DecisionBlocked {
		t.Fatal(got)
	}
}

func TestUnmatchedSelectorValuesAreReported(t *testing.T) {
	rule := `{"id":"d","version":"1.0.0","enabled":true,"effect":"deny","selectors":{"providers":["kubernets"],"resource_types":["kubernetes.deploymnet"],"owners":["payments","paymnets"]}}`
	s, err := parse([]byte(document(rule)))
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(Unmatched(s.rules, []resource.Resource{{Provider: "kubernetes", Type: resource.TypeKubernetesDeployment, Owner: "Payments"}}), "\n")
	for _, want := range []string{"kubernets", "kubernetes.deploymnet", "paymnets"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %q", want, got)
		}
	}
	if strings.Contains(got, `"payments"`) {
		t.Error(got)
	}
}
