package verification

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
)

func TestPlanBindsEveryWorkflowInput(t *testing.T) {
	_, p := newPlan(t, testRules())
	if p.ModelVersion != ModelVersion || p.State != PlanReady || p.ActionID != 11 || p.RecommendationID != 5 || p.ResourceID != testResource || p.MetricsPluginID != testPlugin {
		t.Fatalf("%+v", p)
	}
	if p.PolicyID != "oss-foundation-v1" || p.PolicyDecision != "approved" || p.RuleSetDigest != p.RuleSet.Digest() || p.Baseline.Digest == "" || p.BeforeState == "" || p.AfterState == "" || p.BeforeState == p.AfterState {
		t.Fatalf("%+v", p)
	}
	if len(p.QueryVersions) == 0 {
		t.Fatal("query versions are bound so a later query change is detectable")
	}
	for signal, version := range p.QueryVersions {
		if len(version) != 16 || strings.Contains(version, " ") {
			t.Fatalf("%s: query text must not be stored, got %q", signal, version)
		}
	}
	if err := p.Verify(); err != nil {
		t.Fatal(err)
	}
}

func TestPlanSurvivesARestart(t *testing.T) {
	_, p := newPlan(t, testRules())
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var back Plan
	if err = json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if err = back.Verify(); err != nil {
		t.Fatalf("a plan must verify after a JSON round trip: %v", err)
	}
	if back.Digest != p.Digest {
		t.Fatal("digest changed")
	}
}

func TestPlanIsImmutable(t *testing.T) {
	for name, tamper := range map[string]func(*Plan){
		"rule threshold":      func(p *Plan) { p.RuleSet.Memory.MaxRatio = 9 },
		"baseline value":      func(p *Plan) { p.Baseline.Values["memory_working_set_bytes_p95"] = 1e9 },
		"action":              func(p *Plan) { p.ActionID = 99 },
		"resource":            func(p *Plan) { p.ResourceID = "k8s:prod:other" },
		"policy decision":     func(p *Plan) { p.PolicyDecision = "auto_apply" },
		"after state":         func(p *Plan) { p.AfterState = "x" },
		"query version":       func(p *Plan) { p.QueryVersions["cpu_cores_p95"] = "0000000000000000" },
		"rule set digest":     func(p *Plan) { p.RuleSetDigest = "x" },
		"created at":          func(p *Plan) { p.CreatedAt = p.CreatedAt.Add(time.Hour) },
		"model version":       func(p *Plan) { p.ModelVersion = "consize.verification/v0" },
		"digest erased":       func(p *Plan) { p.Digest = "" },
		"baseline identity":   func(p *Plan) { p.Baseline.ResourceID = "x" },
		"metrics plugin":      func(p *Plan) { p.MetricsPluginID = "x" },
		"recommendation link": func(p *Plan) { p.RecommendationID = 1 },
	} {
		_, p := newPlan(t, testRules())
		tamper(&p)
		if p.Verify() == nil {
			t.Errorf("%s: tampering was not detected", name)
		}
	}
}

func TestPlanStateDoesNotChangeTheDigest(t *testing.T) {
	_, p := newPlan(t, testRules())
	active, err := p.Transition(PlanActive)
	if err != nil || active.Digest != p.Digest || active.Verify() != nil {
		t.Fatalf("%v", err)
	}
	if _, err = active.Transition(PlanReady); err == nil {
		t.Fatal("a plan cannot go back to ready")
	}
	done, _ := active.Transition(PlanCompleted)
	if _, err = done.Transition(PlanActive); err == nil {
		t.Fatal("a completed plan is final")
	}
}

func TestBuildPlanRejectsIncompleteInputs(t *testing.T) {
	svc, good := newPlan(t, testRules())
	_ = svc
	base := PlanInput{
		ActionID: 1, RecommendationID: 1, ResourceID: testResource, MetricsPluginID: testPlugin,
		BeforeState: map[string]any{"a": 1}, AfterState: map[string]any{"a": 2},
		PolicyID: "p", PolicyDecision: "approved", Rules: testRules(), Baseline: good.Baseline, Now: t0,
	}
	if _, err := BuildPlan(base); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*PlanInput){
		"no action":         func(in *PlanInput) { in.ActionID = 0 },
		"no recommendation": func(in *PlanInput) { in.RecommendationID = 0 },
		"no resource":       func(in *PlanInput) { in.ResourceID = "" },
		"no plugin":         func(in *PlanInput) { in.MetricsPluginID = "" },
		"no policy":         func(in *PlanInput) { in.PolicyID = "" },
		"no decision":       func(in *PlanInput) { in.PolicyDecision = "" },
		"other baseline":    func(in *PlanInput) { in.ResourceID = "k8s:prod:other" },
		"no before state":   func(in *PlanInput) { in.BeforeState = nil },
		"no after state":    func(in *PlanInput) { in.AfterState = nil },
		"no time":           func(in *PlanInput) { in.Now = time.Time{} },
		"bad rules":         func(in *PlanInput) { in.Rules.Memory.MaxRatio = 0.5 },
		"edited baseline":   func(in *PlanInput) { in.Baseline.Values = map[string]float64{"memory_working_set_bytes_p95": 1} },
	} {
		in := base
		mutate(&in)
		if _, err := BuildPlan(in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestQueryVersionsChangeWhenTheQueryChanges(t *testing.T) {
	a := snapAt(t0, 100, 1, 0)
	b := snapAt(t0, 100, 1, 0)
	for i := range b.Records {
		if b.Records[i].Signal == "cpu_cores_p95" {
			b.Records[i].Query += " # v2"
		}
	}
	va, vb := QueryVersions(a), QueryVersions(b)
	if va["cpu_cores_p95"] == vb["cpu_cores_p95"] || va["memory_working_set_bytes_p95"] != vb["memory_working_set_bytes_p95"] {
		t.Fatalf("%v %v", va, vb)
	}
	if got := QueryVersions(plugin.MetricsSnapshot{}); len(got) != 0 {
		t.Fatal(got)
	}
}
