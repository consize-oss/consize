package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/internal/testevidence"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/resource"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// loopMetrics reports doubled memory while the change is applied and unhealthy.
type loopMetrics struct {
	apiMetrics
	unhealthy *bool
}

func (m loopMetrics) ReadMetricsBetween(ctx context.Context, res resource.Resource, start, end time.Time) (plugin.MetricsSnapshot, error) {
	s, err := m.apiMetrics.ReadMetricsBetween(ctx, res, start, end)
	if err != nil {
		return s, err
	}
	// Coverage follows the window, so a short window is not read as sparse.
	for key, coverage := range s.Coverage {
		coverage.FirstSample, coverage.LastSample = start, end
		coverage.Step = end.Sub(start) / 20
		coverage.MaxGap = coverage.Step
		coverage.ExpectedPoints = int(end.Sub(start)/coverage.Step) + 1
		coverage.ActualPoints = coverage.ExpectedPoints
		s.Coverage[key] = coverage
	}
	s.Window, s.Records = end.Sub(start).String(), nil
	if *m.unhealthy {
		s.Signals["memory_working_set_bytes_p95"] = 200.0
		s.Signals["memory_working_set_bytes_max"] = 200.0
	}
	return testevidence.Attach(s), nil
}

type safetyLoop struct {
	t         *testing.T
	server    *Server
	st        *store.Memory
	client    *fake.Clientset
	now       time.Time
	unhealthy bool
}

func newSafetyLoop(t *testing.T) *safetyLoop {
	t.Helper()
	l := &safetyLoop{t: t, now: time.Now().UTC().Add(time.Second)}
	l.server, l.st, l.client = apiFixtureWith(t, loopMetrics{unhealthy: &l.unhealthy}, bootstrap.RecommenderConfig{})
	l.server.controller.SetClock(func() time.Time { return l.now })
	l.server.verificationNow = func() time.Time { return l.now }
	w := httptest.NewRecorder()
	l.server.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/recommendations/1/execute", strings.NewReader(`{"mode":"approved"}`)))
	if w.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", w.Code, w.Body)
	}
	return l
}

func (l *safetyLoop) get(path string, out any) int {
	l.t.Helper()
	w := httptest.NewRecorder()
	l.server.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			l.t.Fatal(err)
		}
	}
	return w.Code
}

func (l *safetyLoop) view() VerificationView {
	l.t.Helper()
	var view VerificationView
	if code := l.get("/api/verifications/1", &view); code != http.StatusOK {
		l.t.Fatalf("view: %d", code)
	}
	return view
}

// advance ticks the worker until the job stops changing or reaches phase,
// recording each phase seen on the way.
func (l *safetyLoop) advance(until string) []string {
	l.t.Helper()
	seen := []string{l.view().Phase}
	for i := 0; i < 300 && seen[len(seen)-1] != until; i++ {
		l.now = l.now.Add(31 * time.Second)
		if err := l.server.controller.Tick(context.Background()); err != nil {
			l.t.Fatal(err)
		}
		if phase := l.view().Phase; phase != seen[len(seen)-1] {
			seen = append(seen, phase)
		}
	}
	if seen[len(seen)-1] != until {
		jobs, _ := l.st.ListJobs(context.Background())
		l.t.Fatalf("never reached %s: %v (state %s: %s)", until, seen, jobs[0].State, jobs[0].LastError)
	}
	return seen
}

func commandReasons(view VerificationView) map[string]string {
	out := map[string]string{}
	for _, c := range view.Commands {
		out[c.Name] = c.Reason
		if c.Allowed {
			out[c.Name] = "allowed"
		}
	}
	return out
}

func TestSafetyLoopPassIsVisibleOverHTTP(t *testing.T) {
	l := newSafetyLoop(t)
	queued := l.view()
	if queued.Phase != PhaseQueued || !queued.Active || !queued.HasPlan || !queued.PlanIntact || queued.ChecksFrom != "none" || commandReasons(queued)["cancel"] != "allowed" || commandReasons(queued)["recover"] != "not_unresolved" {
		t.Fatalf("queued: %+v", queued)
	}
	seen := l.advance(PhaseOperationallyVerified)
	for _, phase := range []string{PhaseWaitingForRollout, PhasePassingSoFar} {
		if !strings.Contains(strings.Join(seen, " "), phase) {
			t.Errorf("phase %s was never visible: %v", phase, seen)
		}
	}
	view := l.view()
	if view.Active || view.PollAfterSeconds != 0 || view.Outcome != store.JobOperationallyVerified || view.ChecksFrom != "conclusion" || view.Baseline == nil || view.Rules == nil || view.Schedule.NextCheck != nil || commandReasons(view)["cancel"] != "already_dispatched" {
		t.Fatalf("verified: %+v", view)
	}
	var memory bool
	for _, check := range view.Checks {
		if check.Kind == "memory_p95" {
			memory = check.Baseline != nil && check.Observed != nil && len(check.Limits) > 0 && check.Unit != "" && check.ReasonCode != ""
		}
	}
	if !memory {
		t.Fatalf("check detail is incomplete: %+v", view.Checks)
	}

	// The history pages in order, without gaps or repeats.
	var all, paged []VerificationAttemptView
	var page VerificationAttemptList
	l.get("/api/verifications/1/attempts?limit=200", &page)
	all = page.Attempts
	for cursor := ""; ; {
		page = VerificationAttemptList{}
		if code := l.get("/api/verifications/1/attempts?limit=2"+cursor, &page); code != http.StatusOK {
			t.Fatalf("page: %d", code)
		}
		paged = append(paged, page.Attempts...)
		if !page.HasMore {
			break
		}
		cursor = "&cursor=" + page.NextCursor
	}
	if len(all) < 3 || len(paged) != len(all) {
		t.Fatalf("paged %d of %d", len(paged), len(all))
	}
	for i := range all {
		if all[i].Slot != paged[i].Slot || len(all[i].Checks) == 0 || i > 0 && all[i].Slot <= all[i-1].Slot {
			t.Fatalf("attempt %d: %+v", i, all[i])
		}
	}

	var dashboard Dashboard
	l.get("/api/dashboard", &dashboard)
	if s := dashboard.Stats; s.CompletedChanges != 1 || s.VerifiedChanges != 1 || s.RolledBackChanges != 0 || s.RollbackRate != 0 {
		t.Fatalf("stats: %+v", s)
	}
}

func TestSafetyLoopFailureRollsBackAndIsNotCountedAsVerified(t *testing.T) {
	l := newSafetyLoop(t)
	l.advance(PhaseWaitingForRollout)
	l.unhealthy = true
	seen := l.advance(PhaseRollbackRequested)
	l.unhealthy = false
	seen = append(seen, l.advance(PhaseRestored)...)
	view := l.view()
	if view.Outcome != store.JobRolledBack || view.RollbackDecision == nil || view.RollbackDecision.Trigger != store.TriggerVerificationFailed || view.Restoration == nil || view.Restoration.Status != "passed" || view.Active {
		t.Fatalf("restored (%v): %+v", seen, view)
	}
	failed := false
	for _, check := range view.Checks {
		failed = failed || check.Kind == "memory_p95" && check.Status == "fail"
	}
	if !failed {
		t.Fatalf("the failing check of the applied change must survive the rollback: %+v", view.Checks)
	}
	deployments, err := l.client.AppsV1().Deployments("test").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := memoryRequest(deployments.Items[0]); got != "512Mi" {
		t.Fatalf("original memory request was not restored: %s", got)
	}
	var dashboard Dashboard
	l.get("/api/dashboard", &dashboard)
	if s := dashboard.Stats; s.CompletedChanges != 1 || s.VerifiedChanges != 0 || s.RolledBackChanges != 1 || s.RollbackRate != 100 {
		t.Fatalf("stats: %+v", s)
	}
	var health VerificationHealth
	l.get("/api/verifications/health", &health)
	if health.Status != "idle" || health.RunsEnded != 1 || health.RunsFailed != 1 || health.FailureRate != 100 {
		t.Fatalf("health: %+v", health)
	}
}

func memoryRequest(d appsv1.Deployment) string {
	q := d.Spec.Template.Spec.Containers[0].Resources.Requests["memory"]
	return q.String()
}

func TestVerificationListFiltersAndRefusesBadQueries(t *testing.T) {
	l := newSafetyLoop(t)
	var list VerificationList
	if l.get("/api/verifications", &list); len(list.Verifications) != 1 || list.HasMore || list.Verifications[0].Resource.ID != "test" {
		t.Fatalf("list: %+v", list)
	}
	for _, query := range []string{"?active=false", "?resource_id=other", "?cursor=0.1"} {
		list = VerificationList{}
		if l.get("/api/verifications"+query, &list); len(list.Verifications) != 0 {
			t.Errorf("%s: %+v", query, list)
		}
	}
	for path, want := range map[string]int{
		"/api/verifications?limit=0":                  400,
		"/api/verifications?limit=201":                400,
		"/api/verifications?cursor=x":                 400,
		"/api/verifications?cursor=1":                 400,
		"/api/verifications?resource_id=other;":       400,
		"/api/verifications/outcomes?environment=%zz": 400,
		"/api/verifications?active=yes":               400,
		"/api/verifications?state=verified":           400,
		"/api/verifications/1/attempts?cursor=1":      400,
		"/api/verifications/health?x=1":               400,
		"/api/verifications/2":                        404,
		"/api/verifications/0/attempts":               404,
		"/api/verifications/nope":                     404,
		"/api/verifications/1/attempts?resource_id=a": 400,
	} {
		if code := l.get(path, &list); code != want {
			t.Errorf("%s: %d, want %d", path, code, want)
		}
	}
	w := httptest.NewRecorder()
	l.server.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/verifications/1", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("post: %d", w.Code)
	}
}
