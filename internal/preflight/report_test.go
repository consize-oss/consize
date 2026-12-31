package preflight_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/preflight"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
)

func pass(id string) plugin.PreflightCheck {
	return plugin.PreflightCheck{ID: id, Status: plugin.CheckPassed, Message: "ok"}
}

func TestBuildStatus(t *testing.T) {
	advisory := plugin.PreflightCheck{ID: "note", Status: plugin.CheckFailed, Severity: plugin.SeverityAdvisory, ReasonCode: "warn", Message: "warning"}
	for name, tc := range map[string]struct {
		checks []plugin.PreflightCheck
		want   string
	}{
		"passed":           {[]plugin.PreflightCheck{pass("a")}, preflight.StatusPassed},
		"advisory failure": {[]plugin.PreflightCheck{pass("a"), advisory}, preflight.StatusPassed},
		"advisory only":    {[]plugin.PreflightCheck{advisory}, preflight.StatusBlocked},
		"none":             {nil, preflight.StatusBlocked},
		"unknown":          {[]plugin.PreflightCheck{pass("a"), {ID: "b", Status: plugin.CheckUnknown, ReasonCode: "timeout"}}, preflight.StatusBlocked},
		"unrecognised":     {[]plugin.PreflightCheck{{ID: "a", Status: "ok"}}, preflight.StatusBlocked},
		"too many":         {make([]plugin.PreflightCheck, 32+1), preflight.StatusBlocked},
	} {
		t.Run(name, func(t *testing.T) {
			r := preflight.Build(preflight.Binding{ResourceID: "r"}, tc.checks, time.Now(), 0)
			if r.Status != tc.want || len(r.Checks) > 32 {
				t.Fatalf("status=%s checks=%d", r.Status, len(r.Checks))
			}
		})
	}
	many := make([]plugin.PreflightCheck, 32+1)
	for i := range many {
		many[i] = pass("a")
	}
	if r := preflight.Build(preflight.Binding{}, many, time.Now(), 0); r.Status != preflight.StatusBlocked || r.Checks[0].ReasonCode != "too_many_checks" {
		t.Fatalf("truncated checks must block: %+v", r)
	}
}

func TestReportExpiryAndTarget(t *testing.T) {
	now := time.Now()
	target := pass(preflight.TargetCheckID)
	target.Observed = map[string]any{"uid": "u", "resource_version": "7"}
	r := preflight.Build(preflight.Binding{}, []plugin.PreflightCheck{target}, now, time.Minute)
	if r.Expired(now.Add(59*time.Second)) || !r.Expired(now.Add(time.Minute)) {
		t.Fatal("wrong expiry boundary")
	}
	if r.Target["resource_version"] != "7" {
		t.Fatalf("target: %+v", r.Target)
	}
}

func auditEvents(t *testing.T, st *store.Memory) []audit.Event {
	t.Helper()
	page, err := st.QueryAuditEvents(context.Background(), audit.Query{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	return page.Events
}

func TestLargeReportsAreCompactedNotDropped(t *testing.T) {
	st := store.NewMemory()
	checks := make([]plugin.PreflightCheck, 32)
	for i := range checks {
		checks[i] = plugin.PreflightCheck{ID: "c", Status: plugin.CheckBlocked, ReasonCode: "why", Message: strings.Repeat("é", 4000), Details: map[string]any{"blob": strings.Repeat("x", 4000)}}
	}
	b := preflight.Binding{ResourceID: "r"}
	if err := preflight.NewRecorder(st).Record(context.Background(), b, preflight.Build(b, checks, time.Now(), 0)); err != nil {
		t.Fatal(err)
	}
	event := auditEvents(t, st)[0]
	report, ok := event.Details["decision"].(map[string]any)
	if !ok || event.Redaction.Truncated {
		t.Fatalf("report dropped: %+v", event.Details)
	}
	data, _ := json.Marshal(report["checks"])
	if !strings.Contains(string(data), `"reason_code":"why"`) {
		t.Fatalf("reason codes lost: %s", data)
	}
}

func TestSecretsInPluginOutputAreRedactedFromAudit(t *testing.T) {
	st := store.NewMemory()
	c := pass("a")
	c.Details = map[string]any{"api_token": "abc123", "header": "Bearer abc.def.ghi"}
	b := preflight.Binding{ResourceID: "r"}
	if err := preflight.NewRecorder(st).Record(context.Background(), b, preflight.Build(b, []plugin.PreflightCheck{c}, time.Now(), 0)); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(auditEvents(t, st))
	if strings.Contains(string(data), "abc123") || strings.Contains(string(data), "abc.def") {
		t.Fatalf("secret in audit: %s", data)
	}
}

func TestRunRecordsFailureWithoutTheErrorText(t *testing.T) {
	st := store.NewMemory()
	_, err := preflight.NewRecorder(st).Run(context.Background(), preflight.Binding{ResourceID: "r", Actor: "op"}, 0, time.Now, func(context.Context) ([]plugin.PreflightCheck, error) {
		return nil, errors.New("host secret-host unreachable")
	})
	if err == nil {
		t.Fatal("error lost")
	}
	events := auditEvents(t, st)
	types := map[string]bool{}
	for _, e := range events {
		types[e.Type] = true
	}
	data, _ := json.Marshal(events)
	if !types["preflight.started"] || !types["preflight.failed"] || strings.Contains(string(data), "secret-host") {
		t.Fatalf("events: %s", data)
	}
}

func TestRunRefusesWithoutAudit(t *testing.T) {
	called := false
	_, err := preflight.NewRecorder(struct{}{}).Run(context.Background(), preflight.Binding{}, 0, time.Now, func(context.Context) ([]plugin.PreflightCheck, error) {
		called = true
		return []plugin.PreflightCheck{pass("a")}, nil
	})
	if err == nil || called {
		t.Fatal("unaudited preflight ran")
	}
}

func TestExpireIsRecordedOnce(t *testing.T) {
	st := store.NewMemory()
	rec := preflight.NewRecorder(st)
	b := preflight.Binding{ResourceID: "r"}
	r := preflight.Build(b, []plugin.PreflightCheck{pass("a")}, time.Now(), 0)
	for i := 0; i < 2; i++ {
		if err := rec.Expire(context.Background(), b, r); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(auditEvents(t, st)); n != 1 {
		t.Fatalf("events = %d", n)
	}
}

func TestPlanDigestIgnoresLiveChecks(t *testing.T) {
	plan := plugin.ActionPlan{PluginID: "p", Diff: map[string]any{"a": 1}}
	before := preflight.PlanDigest(plan)
	plan.Preflight = []plugin.PreflightCheck{pass("a")}
	if preflight.PlanDigest(plan) != before {
		t.Fatal("digest depends on live checks")
	}
}

func TestPluginTextIsRedactedInTheReportItself(t *testing.T) {
	c := pass("a")
	c.Message = "failed with Bearer abc.def.ghi"
	c.Observed = map[string]any{"password": "hunter2"}
	r := preflight.Build(preflight.Binding{}, []plugin.PreflightCheck{c}, time.Now(), 0)
	data, _ := json.Marshal(r)
	if strings.Contains(string(data), "abc.def") || strings.Contains(string(data), "hunter2") {
		t.Fatalf("secret in report: %s", data)
	}
}
