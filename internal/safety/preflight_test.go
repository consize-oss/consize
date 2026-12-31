package safety

import (
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/preflight"
)

func preflightEvents(t *testing.T, h *harness) []audit.Event {
	t.Helper()
	page, err := h.st.QueryAuditEvents(h.ctx, audit.Query{Family: string(audit.FamilyPreflight), Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	return page.Events
}

func countEvents(events []audit.Event, kind string) (n int) {
	for _, e := range events {
		if e.Type == kind {
			n++
		}
	}
	return n
}

func TestSubmissionStoresABoundExpiringReport(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	job := h.job(t)
	r := job.PreflightReport
	if r == nil || r.Status != preflight.StatusPassed || r.SchemaVersion != preflight.SchemaVersion {
		t.Fatalf("report: %+v", r)
	}
	if r.RecommendationID != h.id || r.ResourceID != "test" || r.Mode != "approved" || r.Actor != "operator" || r.PluginID != h.action.ID() || r.PlanDigest != job.PlanDigest || r.Policy.ConfigDigest == "" || r.Policy.ConfigDigest != job.Policy.ConfigDigest {
		t.Fatalf("report is not bound to its inputs: %+v", r)
	}
	if got := r.ExpiresAt.Sub(r.CreatedAt); got != preflight.DefaultTTL {
		t.Fatalf("ttl = %s", got)
	}
	events := preflightEvents(t, h)
	if countEvents(events, "preflight.started") != 1 || countEvents(events, "preflight.passed") != 1 {
		t.Fatalf("events: %+v", events)
	}
}

func TestBlockedSubmissionKeepsItsReportInAudit(t *testing.T) {
	h := newHarness(t)
	h.action.preflightBlocked = true
	_, err := h.c.Submit(h.ctx, h.id, "operator")
	if err == nil || !strings.Contains(err.Error(), "report preflight-") {
		t.Fatalf("error = %v", err)
	}
	for _, e := range preflightEvents(t, h) {
		if e.Type != "preflight.blocked" {
			continue
		}
		report, ok := e.Details["decision"].(map[string]any)
		if !ok || report["status"] != preflight.StatusBlocked || e.Workflow.PreflightID != report["id"] || e.Result != audit.ResultDenied {
			t.Fatalf("blocked report not reconstructable: %+v", e)
		}
		return
	}
	t.Fatal("no preflight.blocked event")
}

func TestDispatchRecordsFreshReportAndExpiryOfApproval(t *testing.T) {
	h := newHarness(t)
	if err := h.c.ConfigurePreflight(bootstrap.PreflightConfig{TTL: "30s"}); err != nil {
		t.Fatal(err)
	}
	h.submit(t)
	approved := h.job(t).PreflightReport.ID
	h.now = h.now.Add(time.Minute)
	h.tick(t)
	h.tick(t)
	job := h.job(t)
	if job.PreflightReport.ID == approved || job.PreflightReport.Stage != preflight.StageDispatch || h.action.applies != 1 {
		t.Fatalf("dispatch did not re-check: state=%s applies=%d report=%+v", job.State, h.action.applies, job.PreflightReport)
	}
	if countEvents(preflightEvents(t, h), "preflight.expired") != 1 {
		t.Fatalf("expiry not audited: %+v", preflightEvents(t, h))
	}
}

func TestBlockedDispatchCancelsWithItsReport(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	h.action.preflightBlocked = true
	h.tick(t)
	h.tick(t)
	job := h.job(t)
	if job.State != "cancelled" || job.PreflightReport.Status != preflight.StatusBlocked || h.action.applies != 0 {
		t.Fatalf("job: %+v", job)
	}
}

func TestSlowDispatchPreflightIsRetriedNotFatal(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	h.tick(t)
	h.c.stepTimeout = 50 * time.Millisecond
	h.action.preflightHangs = true
	h.now = h.now.Add(time.Second * 10)
	if err := h.c.Tick(h.ctx); err != nil {
		t.Fatalf("an overrun stopped the worker: %v", err)
	}
	if job := h.job(t); job.State != "applying" || job.Attempts != 1 || h.action.applies != 0 {
		t.Fatalf("job: state=%s attempts=%d applies=%d", job.State, job.Attempts, h.action.applies)
	}
}

func TestBlockDuringApplyIsRecorded(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	h.action.blockInExecute = true
	h.tick(t)
	h.tick(t)
	job := h.job(t)
	if job.State != "cancelled" || job.PreflightReport.Status != preflight.StatusBlocked || countEvents(preflightEvents(t, h), "preflight.blocked") != 1 {
		t.Fatalf("job: state=%s report=%+v", job.State, job.PreflightReport)
	}
}

func TestPreflightTTLIsBounded(t *testing.T) {
	h := newHarness(t)
	for _, ttl := range []string{"1s", "11m", "soon", "-5m"} {
		if err := h.c.ConfigurePreflight(bootstrap.PreflightConfig{TTL: ttl}); err == nil {
			t.Errorf("accepted ttl %q", ttl)
		}
	}
}
