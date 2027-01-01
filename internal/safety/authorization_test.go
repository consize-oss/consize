package safety

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
)

// claim ticks once so that the job is in applying and nothing has been sent.
func claim(t *testing.T, h *harness) store.Job {
	t.Helper()
	h.tick(t)
	job := h.job(t)
	if job.State != "applying" || h.action.applies != 0 {
		t.Fatalf("expected an unsent applying job, got %s applies=%d", job.State, h.action.applies)
	}
	return job
}

func TestSubmissionIssuesAnAuthorizationThatDispatchConsumes(t *testing.T) {
	h := newHarness(t)
	if _, err := h.c.Submit(h.ctx, h.id, "requester"); err != nil {
		t.Fatal(err)
	}
	job := h.job(t)
	a := job.Authorization
	if a == nil || a.RequestedBy != "requester" || a.ReviewedBy != "operator" || a.PlanDigest != job.PlanDigest || a.PreflightReportID == "" || a.ConsumedAt != nil || !a.ExpiresAt.After(h.now) {
		t.Fatalf("authorization: %+v", a)
	}
	record, err := h.st.GetAction(h.ctx, job.ActionID)
	if err != nil || record.RequestedBy != "requester" || record.ApprovedBy != "operator" {
		t.Fatalf("identities: %+v %v", record, err)
	}
	h.toWindow(t)
	if used := h.job(t).Authorization; used.ConsumedAt == nil || h.action.applies != 1 {
		t.Fatalf("authorization not consumed: %+v applies=%d", used, h.action.applies)
	}
}

func TestExpiredAuthorizationDoesNotDispatch(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	claim(t, h)
	h.now = h.now.Add(3 * time.Minute)
	h.tick(t)
	if job := h.job(t); job.State != "cancelled" || h.action.applies != 0 {
		t.Fatalf("expired: %s %q applies=%d", job.State, job.LastError, h.action.applies)
	}
}

func TestAuthorizationCannotBeAlteredOrReused(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	job := claim(t, h)
	used := h.now.UTC()
	for name, alter := range map[string]func(*store.Authorization){
		"extended":         func(a *store.Authorization) { a.ExpiresAt = a.ExpiresAt.Add(time.Hour) },
		"another reviewer": func(a *store.Authorization) { a.ReviewedBy = "someone-else" },
		"another plan":     func(a *store.Authorization) { a.PlanDigest = "sha256:other" },
		"another release":  func(a *store.Authorization) { a.PluginVersion = "9.9.9" },
	} {
		candidate := h.job(t)
		copied := *candidate.Authorization
		alter(&copied)
		candidate.Authorization = &copied
		if err := h.st.SaveJob(h.ctx, candidate, name); err == nil {
			t.Errorf("%s: authorization was rewritten", name)
		}
	}
	removed := h.job(t)
	removed.Authorization = nil
	if err := h.st.SaveJob(h.ctx, removed, "removed"); err == nil {
		t.Error("authorization was removed")
	}
	consumed := h.job(t)
	copied := *consumed.Authorization
	copied.ConsumedAt = &used
	consumed.Authorization = &copied
	if err := h.st.SaveJob(h.ctx, consumed, "consume"); err != nil {
		t.Fatal(err)
	}
	again := h.job(t)
	reset := *again.Authorization
	reset.ConsumedAt = nil
	again.Authorization = &reset
	if err := h.st.SaveJob(h.ctx, again, "reset"); err == nil {
		t.Error("consumed authorization was reset")
	}
	if job.ID == 0 {
		t.Fatal("no job")
	}
}

func TestAuthorizationCheckRejectsMismatches(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	job := h.job(t)
	rec, err := h.st.GetRecommendation(h.ctx, h.id)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := job.Authorization.ResourceFingerprint
	if err = job.Authorization.Check(job, rec, fingerprint, h.now); err != nil {
		t.Fatalf("valid authorization refused: %v", err)
	}
	for name, change := range map[string]func(*store.Job, *store.Recommendation, *string){
		"no authorization": func(j *store.Job, _ *store.Recommendation, _ *string) { j.Authorization = nil },
		"other actor":      func(j *store.Job, _ *store.Recommendation, _ *string) { j.Actor = "intruder" },
		"other dispatch":   func(j *store.Job, _ *store.Recommendation, _ *string) { j.DispatchID = "action-999" },
		"other resource":   func(j *store.Job, _ *store.Recommendation, _ *string) { j.Resource.ID = "other" },
		"other release":    func(j *store.Job, _ *store.Recommendation, _ *string) { j.Plan = plugin.ActionPlan{PluginID: "other"} },
		"review withdrawn": func(_ *store.Job, r *store.Recommendation, _ *string) { r.Review = nil },
		"resource drift":   func(_ *store.Job, _ *store.Recommendation, f *string) { *f = "changed" },
	} {
		j, r, f := job, rec, fingerprint
		change(&j, &r, &f)
		if j.Authorization.Check(j, r, f, h.now) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDriftAfterAuthorizationCancelsBeforeMutation(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	claim(t, h)
	res, err := h.st.GetResource(h.ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	res.CurrentState = map[string]any{"size": 500}
	if _, err = h.st.UpsertResource(h.ctx, res); err != nil {
		t.Fatal(err)
	}
	h.tick(t)
	if job := h.job(t); job.State != "cancelled" || h.action.applies != 0 {
		t.Fatalf("drift: %s %q applies=%d", job.State, job.LastError, h.action.applies)
	}
}

// accountsStore is a runtime store that also holds accounts, as PostgreSQL does.
type accountsStore struct {
	*store.Memory
	disabled string
}

func (s accountsStore) GetUser(_ context.Context, id string) (store.User, error) {
	status := store.UserActive
	if id == s.disabled {
		status = store.UserDisabled
	}
	return store.User{ID: id, Status: status}, nil
}

// Disabling the requester or the reviewer stops a change not yet sent.
func TestDisabledAccountDoesNotDispatch(t *testing.T) {
	for _, disabled := range []string{"requester", "operator"} {
		h := newHarness(t)
		if _, err := h.c.Submit(h.ctx, h.id, "requester"); err != nil {
			t.Fatal(err)
		}
		claim(t, h)
		h.c.st = accountsStore{h.st, disabled}
		h.tick(t)
		if job := h.job(t); job.State != "cancelled" || h.action.applies != 0 || !strings.Contains(job.LastError, "disabled") {
			t.Fatalf("%s disabled: %s %q applies=%d", disabled, job.State, job.LastError, h.action.applies)
		}
	}
}
