package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/kubetest"
	"github.com/consize-oss/consize/internal/store"
)

func TestWorkerCancellationAPIIsAtomicAndHonest(t *testing.T) {
	for _, claimed := range []bool{false, true} {
		t.Run(map[bool]string{false: "queued", true: "claimed"}[claimed], func(t *testing.T) {
			server, st, client := apiFixture(t)
			request := func(method, path, body string) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				server.Handler().ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
				return w
			}
			if w := request(http.MethodPost, "/api/recommendations/1/execute", `{"mode":"approved"}`); w.Code != 202 {
				t.Fatalf("submit: %d %s", w.Code, w.Body)
			}
			if claimed {
				jobs, _ := st.ListJobs(context.Background())
				if _, err := st.ClaimJob(context.Background(), jobs[0], "worker-test", time.Minute); err != nil {
					t.Fatal(err)
				}
			}
			w := request(http.MethodPost, "/api/recommendations/1/cancel", "")
			want := 200
			if claimed {
				want = 409
			}
			if w.Code != want {
				t.Fatalf("cancel: got %d want %d: %s", w.Code, want, w.Body)
			}
			if !claimed && request(http.MethodPost, "/api/recommendations/1/cancel", "").Code != 200 {
				t.Fatal("repeated cancel not idempotent")
			}
			if w.Header().Get("X-Request-ID") == "" {
				t.Fatal("missing cancellation correlation")
			}
			for _, a := range client.Actions() {
				if kubetest.Stored(a) {
					t.Fatal("cancel mutated provider")
				}
			}
			w = request(http.MethodGet, "/api/jobs", "")
			var response struct {
				Jobs   []store.Job         `json:"jobs"`
				Worker store.WorkerSummary `json:"worker"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if claimed && response.Worker.ActiveLeases != 1 {
				t.Fatalf("worker summary: %+v", response.Worker)
			}
			if !claimed && (response.Jobs[0].State != "cancelled" || response.Worker.Completed != 1) {
				t.Fatalf("cancel status: %+v", response)
			}
		})
	}
}

func TestTargetedReconciliationAPIIsReadOnlyAndReportsRestoration(t *testing.T) {
	server, st, client := apiFixture(t)
	request := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
		return w
	}
	submit := httptest.NewRecorder()
	server.Handler().ServeHTTP(submit, httptest.NewRequest(http.MethodPost, "/api/recommendations/1/execute", strings.NewReader(`{"mode":"approved"}`)))
	if w := submit; w.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", w.Code, w.Body)
	}
	jobs, err := st.ListJobs(context.Background())
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs: %v %v", jobs, err)
	}
	job := jobs[0]
	job.State = "manual_intervention"
	if err := st.SaveJob(context.Background(), job, "test unresolved action"); err != nil {
		t.Fatal(err)
	}
	w := request("/api/recommendations/1/reconcile")
	if w.Code != http.StatusOK {
		t.Fatalf("reconcile: %d %s", w.Code, w.Body)
	}
	var response struct {
		Job               store.Job `json:"job"`
		ObservedState     string    `json:"observed_state"`
		RestorationHealth string    `json:"restoration_health"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.ObservedState != "original" || response.RestorationHealth != "passed" || response.Job.State != "manual_intervention" {
		t.Fatalf("unexpected reconciliation: %+v", response)
	}
	if w.Header().Get("X-Request-ID") == "" {
		t.Fatal("missing request correlation")
	}
	for _, action := range client.Actions() {
		if kubetest.Stored(action) {
			t.Fatal("read-only reconciliation mutated infrastructure")
		}
	}
	if _, err := st.ClaimJob(context.Background(), response.Job, "other-worker", time.Minute); err != nil {
		t.Fatal(err)
	}
	if w := request("/api/recommendations/1/reconcile"); w.Code != http.StatusConflict {
		t.Fatalf("reconciliation bypassed concurrent lease: %d %s", w.Code, w.Body)
	}
}
