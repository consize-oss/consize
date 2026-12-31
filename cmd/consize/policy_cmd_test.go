package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
)

func TestPolicyDecisionsAreAuditedOnce(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	engine, err := openPolicies(ctx, st, bootstrap.PolicyConfig{})
	if err != nil {
		t.Fatal(err)
	}
	res := resource.Resource{ID: "r", Type: "t", Owner: "team", Environment: resource.EnvDevelopment}
	manifest := plugin.Manifest{ID: "p", SupportedResourceTypes: []string{"t"}}
	for range 2 {
		engine.Evaluate(ctx, res, manifest, policy.ModeApproved, "operator")
	}
	page, err := st.QueryAuditEvents(ctx, audit.Query{Family: "policy"})
	if err != nil || len(page.Events) != 1 || page.Events[0].Details["decision"] == nil {
		t.Fatal(err, page.Events)
	}
	path := filepath.Join(t.TempDir(), "policy.json")
	write := func(body string) {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"schema_version":1,"policies":[{"id":"allow","version":"1.0.0","enabled":true,"effect":"allow"}]}`)
	fileCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	configured, err := openPolicies(fileCtx, st, bootstrap.PolicyConfig{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	if err := configured.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	write("{")
	if configured.Reload(ctx) == nil {
		t.Fatal("invalid reload accepted")
	}
	page, err = st.QueryAuditEvents(ctx, audit.Query{Family: "policy"})
	if err != nil {
		t.Fatal(err)
	}
	recorded := map[string]bool{}
	for _, event := range page.Events {
		recorded[event.Type] = true
		if event.Type != policy.EventReloadFailed && event.Details["digest"] != nil && event.Details["digest"] != "" && event.Details["policy_rule"] == nil {
			t.Fatalf("%s does not preserve the rules: %v", event.Type, event.Details)
		}
	}
	for _, want := range []string{policy.EventLoaded, policy.EventReloaded, policy.EventReloadFailed} {
		if !recorded[want] {
			t.Fatalf("missing %s audit event: %v", want, recorded)
		}
	}
	if _, err := openPolicies(ctx, st, bootstrap.PolicyConfig{Path: "missing.json"}); err == nil {
		t.Fatal("missing policy file fell back to the built-in policy")
	}
}

func TestOversizedDecisionKeepsItsIdentityInAudit(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	d := policy.Decision{PolicyID: policy.FilePolicyID, Decision: policy.DecisionBlocked, ConfigDigest: "sha256:config", InputDigest: "sha256:input"}
	for range 500 {
		d.MatchedPolicies = append(d.MatchedPolicies, policy.RuleResult{ID: strings.Repeat("a", 64), Version: "1.0.0", Effect: "deny", Reason: "selectors_matched"})
	}
	// The one deny sorts after hundreds of review rules.
	for i := range d.MatchedPolicies {
		d.MatchedPolicies[i].Effect = "require_review"
		d.Reasons = append(d.Reasons, "review required by policy "+d.MatchedPolicies[i].ID)
	}
	d.MatchedPolicies = append(d.MatchedPolicies, policy.RuleResult{ID: "zz-freeze", Version: "1.0.0", Effect: "deny"})
	d.Reasons, d.ReasonCodes = append(d.Reasons, "denied by policy zz-freeze"), []string{"denied_by_policy"}
	d.Input = &policy.InputSummary{Labels: map[string]string{"freeze": "true"}}
	auditPolicy(audit.NewWriter(st))(ctx, policy.Event{Type: policy.EventEvaluated, ResourceID: "r", Decision: &d, At: time.Now()})
	page, err := st.QueryAuditEvents(ctx, audit.Query{Family: "policy"})
	if err != nil || len(page.Events) != 1 {
		t.Fatal(err, page.Events)
	}
	recorded, _ := page.Events[0].Details["decision"].(map[string]any)
	if recorded["config_digest"] != "sha256:config" || recorded["input_digest"] != "sha256:input" {
		t.Fatal(page.Events[0].Details)
	}
	raw, err := json.Marshal(recorded)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"zz-freeze", "denied_by_policy", `"freeze":"true"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("refusal lost %s: %s", want, raw)
		}
	}
}

func TestLargeRuleSetIsPreservedAcrossAuditEvents(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	var rules []string
	for i := range 200 {
		rules = append(rules, fmt.Sprintf(`{"id":"r%03d","version":"1.0.0","enabled":true,"effect":"allow","description":"%s"}`, i, strings.Repeat("d", 400)))
	}
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, []byte(`{"schema_version":1,"policies":[`+strings.Join(rules, ",")+`]}`), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	engine, err := openPolicies(ctx, st, bootstrap.PolicyConfig{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	page, err := st.QueryAuditEvents(ctx, audit.Query{Family: "policy", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	preserved := 0
	for _, event := range page.Events {
		part, ok := event.Details["policy_rule"].([]any)
		if !ok || event.Details["digest"] != engine.Digest() {
			t.Fatal(event.Details)
		}
		preserved += len(part)
	}
	if len(page.Events) < 2 || preserved != 200 {
		t.Fatalf("events=%d rules=%d", len(page.Events), preserved)
	}
}
