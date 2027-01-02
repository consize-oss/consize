package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/safety"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/internal/verification"
	"github.com/consize-oss/consize/pkg/plugin"
)

func jobsCall(server *Server, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	return w
}

func decodeInto[T any](t *testing.T, w *httptest.ResponseRecorder, status int) T {
	t.Helper()
	var out T
	if w.Code != status {
		t.Fatalf("got %d want %d: %s", w.Code, status, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func allowed(commands []VerificationCommand) []string {
	out := []string{}
	for _, c := range commands {
		if c.Allowed {
			out = append(out, c.Name)
		}
	}
	return out
}

func refusedWith(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if c := decodeInto[Conflict](t, w, status); c.Code != code || c.Error == "" || len(c.NextSteps) == 0 {
		t.Fatalf("want %s: %s", code, w.Body)
	}
}

func TestJobCommandsFollowStateAndRefusalsAreTyped(t *testing.T) {
	server, st, _ := apiFixture(t)
	ctx := context.Background()
	decodeInto[map[string]any](t, jobsCall(server, http.MethodPost, "/api/recommendations/1/execute", `{"mode":"approved"}`), http.StatusAccepted)
	detail := func() jobDetail {
		return decodeInto[jobDetail](t, jobsCall(server, http.MethodGet, "/api/jobs/1", ""), http.StatusOK)
	}
	queued := detail()
	if !queued.Active || queued.Phase != PhaseQueued || queued.PollAfterSeconds == 0 || queued.CorrelationID == "" || !slices.Equal(allowed(queued.Commands), []string{"cancel"}) {
		t.Fatalf("queued job: %+v", queued)
	}
	refusedWith(t, jobsCall(server, http.MethodPost, "/api/recommendations/1/recover", `{"mode":"approved"}`), http.StatusConflict, "not_unresolved")
	refusedWith(t, jobsCall(server, http.MethodPost, "/api/recommendations/1/reconcile", ""), http.StatusConflict, "not_unresolved")

	// A claimed job offers nothing and says a worker has it.
	claimed, err := st.ClaimJob(ctx, queued.Job, "worker-test", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if busy := detail(); len(allowed(busy.Commands)) != 0 || busy.Commands[0].Reason != "worker_busy" {
		t.Fatalf("claimed job: %+v", busy.Commands)
	}
	refusedWith(t, jobsCall(server, http.MethodPost, "/api/recommendations/1/cancel", ""), http.StatusConflict, "worker_busy")
	if err := st.ReleaseJobLease(ctx, claimed, "test"); err != nil {
		t.Fatal(err)
	}

	job, err := st.GetJob(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	job.State = "manual_intervention"
	if err := st.SaveJob(ctx, job, "outcome unknown"); err != nil {
		t.Fatal(err)
	}
	stuck := detail()
	if stuck.Active || stuck.Phase != PhaseManualAttention || stuck.PollAfterSeconds != 0 || !slices.Equal(allowed(stuck.Commands), []string{"reconcile", "recover"}) {
		t.Fatalf("manual intervention: %+v", stuck)
	}
	refusedWith(t, jobsCall(server, http.MethodPost, "/api/recommendations/1/cancel", ""), http.StatusConflict, "already_dispatched")

	health := decodeInto[jobHealth](t, jobsCall(server, http.MethodGet, "/api/jobs/health", ""), http.StatusOK)
	if health.Status != "degraded" || !slices.Equal(health.Problems, []string{"manual_attention"}) || health.Worker.ManualAttention != 1 {
		t.Fatalf("health: %+v", health)
	}

	// The history survives and pages in order.
	var states []string
	for cursor := ""; ; {
		page := decodeInto[jobTimeline](t, jobsCall(server, http.MethodGet, "/api/jobs/1/timeline?limit=1"+cursor, ""), http.StatusOK)
		if len(page.Entries) != 1 {
			t.Fatalf("page: %+v", page)
		}
		states = append(states, page.Entries[0].State)
		if !page.HasMore {
			break
		}
		cursor = "&cursor=" + page.NextCursor
	}
	// Submission, then the change of state. The claim and release are left out.
	if !slices.Equal(states, []string{"prepared", "manual_intervention"}) {
		t.Fatalf("timeline states: %v", states)
	}
}

func TestDuplicateCommandsAndReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	server, st, _ := apiFixtureAt(t, path)
	execute := func() int64 {
		return decodeInto[struct{ Job store.Job }](t, jobsCall(server, http.MethodPost, "/api/recommendations/1/execute", `{"mode":"approved"}`), http.StatusAccepted).Job.ID
	}
	if first, again := execute(), execute(); first != again {
		t.Fatalf("duplicate execute made a second job: %d %d", first, again)
	}
	for range 2 {
		decodeInto[map[string]any](t, jobsCall(server, http.MethodPost, "/api/recommendations/1/cancel", ""), http.StatusOK)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.OpenDurable(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reopened.Close() })
	server, err = NewServer(reopened, plugin.NewManager(), policy.NewEngine(), bootstrap.Config{})
	if err != nil {
		t.Fatal(err)
	}
	detail := decodeInto[jobDetail](t, jobsCall(server, http.MethodGet, "/api/jobs/1", ""), http.StatusOK)
	if detail.Job.State != "cancelled" || len(allowed(detail.Commands)) != 0 || detail.Commands[0].Reason != "already_cancelled" {
		t.Fatalf("after reload: %+v", detail)
	}
	timeline := decodeInto[jobTimeline](t, jobsCall(server, http.MethodGet, "/api/jobs/1/timeline", ""), http.StatusOK)
	if len(timeline.Entries) != 2 || timeline.Entries[1].State != "cancelled" {
		t.Fatalf("timeline after reload: %+v", timeline)
	}
}

func TestTimelineKeepsOperatorReconciliation(t *testing.T) {
	server, st, _ := apiFixture(t)
	decodeInto[map[string]any](t, jobsCall(server, http.MethodPost, "/api/recommendations/1/execute", `{"mode":"approved"}`), http.StatusAccepted)
	job, err := st.GetJob(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	job.State = "manual_intervention"
	if err := st.SaveJob(context.Background(), job, "outcome unknown"); err != nil {
		t.Fatal(err)
	}
	decodeInto[map[string]any](t, jobsCall(server, http.MethodPost, "/api/recommendations/1/reconcile", ""), http.StatusOK)
	entries := decodeInto[jobTimeline](t, jobsCall(server, http.MethodGet, "/api/jobs/1/timeline", ""), http.StatusOK).Entries
	if len(entries) != 3 || entries[2].Message != "Worker phase attempt finished: operator_reconcile" || entries[2].Actor != "" || entries[1].Actor == "" {
		t.Fatalf("timeline: %+v", entries)
	}
}

func TestJobReadsRefuseBadRequests(t *testing.T) {
	server, _, _ := apiFixture(t)
	for _, path := range []string{"/api/jobs/9", "/api/jobs/0", "/api/jobs/x", "/api/jobs/9/timeline"} {
		refusedWith(t, jobsCall(server, http.MethodGet, path, ""), http.StatusNotFound, "job_not_found")
	}
	refusedWith(t, jobsCall(server, http.MethodPost, "/api/recommendations/9/cancel", ""), http.StatusNotFound, "job_not_found")
	refusedWith(t, jobsCall(server, http.MethodPost, "/api/recommendations/9/reconcile", ""), http.StatusNotFound, "job_not_found")
	for _, path := range []string{"/api/jobs?limit=0", "/api/jobs?limit=201", "/api/jobs?cursor=x", "/api/jobs?state=verfied", "/api/jobs?limit=1&stat=x", "/api/jobs/1/timeline?cursor=-1", "/api/jobs/1/timeline?state=x", "/api/jobs/health?x=1"} {
		if w := jobsCall(server, http.MethodGet, path, ""); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	for _, path := range []string{"/api/jobs/1", "/api/jobs/1/timeline", "/api/jobs/health"} {
		if w := jobsCall(server, http.MethodPost, path, ""); w.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s: %d", path, w.Code)
		}
	}
	// An empty queue is idle, unless nothing here can work it.
	if h := decodeInto[jobHealth](t, jobsCall(server, http.MethodGet, "/api/jobs/health", ""), http.StatusOK); h.Status != "idle" {
		t.Fatalf("health: %+v", h)
	}
}

func TestJobPagesAreBoundedAndOrdered(t *testing.T) {
	server, st, _ := apiFixture(t)
	jobs := []store.Job{{ID: 1, ActionID: 1, State: "verified"}, {ID: 2, ActionID: 3, State: "cancelled"}, {ID: 3, ActionID: 2, State: "verified"}}
	server.st = jobList{Memory: st, jobs: jobs}
	ids := func(query string) ([]int64, jobsPage) {
		page := decodeInto[jobsPage](t, jobsCall(server, http.MethodGet, "/api/jobs"+query, ""), http.StatusOK)
		out := []int64{}
		for _, j := range page.Jobs {
			out = append(out, j.ID)
		}
		return out, page
	}
	if got, page := ids(""); !slices.Equal(got, []int64{1, 2, 3}) || page.HasMore {
		t.Fatalf("unpaged list changed: %v %+v", got, page)
	}
	first, page := ids("?limit=2")
	if !slices.Equal(first, []int64{2, 3}) || !page.HasMore || page.Worker.Completed != 3 {
		t.Fatalf("first page: %v %+v", first, page)
	}
	if rest, page := ids("?limit=2&cursor=" + page.NextCursor); !slices.Equal(rest, []int64{1}) || page.HasMore {
		t.Fatalf("second page: %v %+v", rest, page)
	}
	if got, _ := ids("?state=verified"); !slices.Equal(got, []int64{3, 1}) {
		t.Fatalf("by state: %v", got)
	}
}

func TestJobHealthProblems(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	due := now.Add(-time.Hour)
	queued := store.Job{State: "prepared", NextRun: due, Attempts: 2, VerificationPlan: &verification.Plan{CreatedAt: due}}
	h := summarizeJobHealth([]store.Job{queued}, true, now)
	if h.Status != "degraded" || !slices.Equal(h.Problems, []string{"overdue_work"}) || h.Retrying != 1 || h.Overdue != 1 || h.OldestPending == nil {
		t.Fatalf("stalled: %+v", h)
	}
	// A run waiting to be observed keeps a past NextRun, but workers visit it.
	waiting := store.Job{State: "verifying", NextRun: due, UpdatedAt: now, Deadline: now.Add(time.Hour)}
	if h := summarizeJobHealth([]store.Job{waiting}, true, now); h.Status != "healthy" {
		t.Fatalf("waiting: %+v", h)
	}
	lost := store.Job{State: "applying", NextRun: now, Lease: &store.JobLease{Owner: "w", Until: due}}
	if h := summarizeJobHealth([]store.Job{lost}, true, now); !slices.Equal(h.Problems, []string{"expired_leases"}) {
		t.Fatalf("expired lease: %+v", h)
	}
	fresh := store.Job{State: "prepared", NextRun: now}
	if h := summarizeJobHealth([]store.Job{fresh}, true, now); h.Status != "healthy" {
		t.Fatalf("fresh: %+v", h)
	}
	if h := summarizeJobHealth([]store.Job{fresh}, false, now); h.Status != "unavailable" {
		t.Fatalf("no worker: %+v", h)
	}
}

func TestRecoveryRefusalCodes(t *testing.T) {
	for err, code := range map[error]string{
		safety.ErrExternalDrift: "external_drift", safety.ErrRecoveryBlocked: "policy_blocked",
		safety.ErrRecoveryUnavailable: "plugin_unavailable", safety.ErrInspectionFailed: "inspection_failed", store.ErrLeaseLost: "job_changed", store.ErrJobChanged: "job_changed", store.ErrJobBusy: "worker_busy",
	} {
		w := httptest.NewRecorder()
		if !writeCommandRefusal(w, err) {
			t.Fatalf("%v was not typed", err)
		}
		refusedWith(t, w, http.StatusConflict, code)
	}
}
