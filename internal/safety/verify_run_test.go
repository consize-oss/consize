package safety

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/internal/verification"
	"github.com/consize-oss/consize/pkg/plugin"
)

// runHarness submits an action, drives it to the verification window and
// returns the time the run started.
func runHarness(t *testing.T, configure func(*harness)) (*harness, time.Time) {
	t.Helper()
	h := newHarness(t)
	if configure != nil {
		configure(h)
	}
	h.submit(t)
	h.toWindow(t)
	job := h.job(t)
	if job.VerificationRun == nil || job.VerificationRun.State != verification.RunPending {
		t.Fatalf("a new job must start a pending run: %+v", job.VerificationRun)
	}
	return h, job.WindowStart
}

// at ticks once, m minutes (and a second) after the run started.
func (h *harness) at(t *testing.T, start time.Time, m int) {
	t.Helper()
	h.now = start.Add(time.Duration(m)*time.Minute + time.Second)
	if err := h.c.Tick(h.ctx); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) attempts(t *testing.T) []store.VerificationAttempt {
	t.Helper()
	list, err := h.st.ListVerificationAttempts(h.ctx, store.VerificationAttemptQuery{JobID: h.job(t).ID, Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func TestRunNeedsConsecutivePassesAfterTheMinimumWindow(t *testing.T) {
	h, start := runHarness(t, func(h *harness) { h.c.cfg.ConsecutivePass = 3 })
	for m := 1; m <= 4; m++ {
		h.at(t, start, m)
		if job := h.job(t); job.State != "verifying" {
			t.Fatalf("minute %d: state %s concluded before the minimum window", m, job.State)
		}
	}
	if run := h.job(t).VerificationRun; run.PassStreak != 4 || run.State != verification.RunCollecting {
		t.Fatalf("%+v", run)
	}
	h.at(t, start, 5)
	job := h.job(t)
	if job.State != "verified" || job.VerificationRun.Outcome != verification.OutcomePassed || job.Result == nil || job.Result.Status != verification.StatusPassed {
		t.Fatalf("state=%s run=%+v", job.State, job.VerificationRun)
	}
	list := h.attempts(t)
	if len(list) != 5 {
		t.Fatalf("every observation must be kept: %d", len(list))
	}
	for i, a := range list {
		if a.Slot != int64(i+1) || a.Collection != verification.CollectionValid || a.Evaluation == nil || a.Evidence == nil || !a.Counted {
			t.Fatalf("attempt %d: %+v", i, a)
		}
	}
}

func TestOnlyOneObservationPerQueryStep(t *testing.T) {
	h, start := runHarness(t, nil)
	h.metrics.failed = false
	h.now = start.Add(time.Minute + time.Second)
	for i := 0; i < 5; i++ { // several polls inside one slot
		if err := h.c.Tick(h.ctx); err != nil {
			t.Fatal(err)
		}
		h.now = h.now.Add(6 * time.Second)
	}
	if n := len(h.attempts(t)); n != 1 {
		t.Fatalf("polling inside one slot recorded %d observations", n)
	}
}

func TestConsecutiveFailuresAreRequiredBeforeRollback(t *testing.T) {
	h, start := runHarness(t, func(h *harness) { h.c.cfg.ConsecutiveFail = 2; h.metrics.failed = true })
	h.at(t, start, 1)
	if job := h.job(t); job.State != "verifying" || job.VerificationRun.FailStreak != 1 {
		t.Fatalf("one failure must not conclude: %s %+v", job.State, job.VerificationRun)
	}
	h.at(t, start, 2)
	job := h.job(t)
	if job.State != "rollback_pending" || job.VerificationRun.Outcome != verification.OutcomeFailed || !job.VerificationRun.Rollback.Eligible {
		t.Fatalf("state=%s run=%+v", job.State, job.VerificationRun)
	}
	if got := h.attempts(t); len(got) != 2 || got[1].Outcome != verification.OutcomeFailed {
		t.Fatalf("%+v", got)
	}
}

func TestMetricsOutageIsRecordedAsUnavailableAndRecovers(t *testing.T) {
	outage := true
	h, start := runHarness(t, func(h *harness) {
		h.metrics.read = func(_, _ time.Time, s plugin.MetricsSnapshot) (plugin.MetricsSnapshot, error) {
			if outage {
				return plugin.MetricsSnapshot{}, errors.New("dial tcp 10.1.2.3:9090: connection refused password=hunter2")
			}
			return s, nil
		}
	})
	for m := 1; m <= 3; m++ {
		h.at(t, start, m)
	}
	job := h.job(t)
	if job.State != "verifying" || job.Attempts != 0 || job.FailureCode != verification.CollectionQueryFailed {
		t.Fatalf("an outage must not spend the retry budget or end the job: %+v", job)
	}
	if strings.Contains(job.LastError, "hunter2") || strings.Contains(job.LastError, "10.1.2.3") {
		t.Fatalf("provider text leaked: %q", job.LastError)
	}
	for _, a := range h.attempts(t) {
		if a.Collection != verification.CollectionQueryFailed || a.Outcome != verification.OutcomeUnavailable || a.Evaluation != nil || a.Evidence != nil {
			t.Fatalf("an outage observation must be unavailable with no evidence: %+v", a)
		}
	}
	outage = false
	h.at(t, start, 5)
	if job = h.job(t); job.State != "verified" || job.FailureCode != "" || job.LastError != "" {
		t.Fatalf("recovery: state=%s code=%q err=%q", job.State, job.FailureCode, job.LastError)
	}
}

func TestUnavailableEvidenceNeverPassesAndExpiresIntoRollback(t *testing.T) {
	h, start := runHarness(t, func(h *harness) { h.metrics.missing = true })
	for m := 1; m <= 5; m++ {
		h.at(t, start, m)
	}
	job := h.job(t)
	if job.State != "verifying" || job.VerificationRun.PassStreak != 0 {
		t.Fatalf("missing series counted as a pass: %+v", job.VerificationRun)
	}
	deadline := job.VerificationRun.Deadline
	if !job.Deadline.Equal(deadline) {
		t.Fatalf("the job and run deadlines must be the same: %s %s", job.Deadline, deadline)
	}
	h.now = deadline.Add(time.Second)
	if err := h.c.Tick(h.ctx); err != nil {
		t.Fatal(err)
	}
	job = h.job(t)
	if job.State != "rollback_pending" || job.VerificationRun.Outcome != verification.OutcomeExpired || !job.VerificationRun.Rollback.Eligible {
		t.Fatalf("state=%s run=%+v", job.State, job.VerificationRun)
	}
	for _, a := range h.attempts(t) {
		if a.Collection != verification.CollectionMissingSeries || a.Outcome != verification.OutcomeUnavailable {
			t.Fatalf("%+v", a)
		}
	}
}

func TestExpiryWithoutRollbackPolicyNeedsAnOperator(t *testing.T) {
	h, start := runHarness(t, func(h *harness) { h.c.cfg.RollbackOnTimeout = false; h.metrics.missing = true })
	h.at(t, start, 1)
	h.now = h.job(t).VerificationRun.Deadline.Add(time.Second)
	if err := h.c.Tick(h.ctx); err != nil {
		t.Fatal(err)
	}
	if job := h.job(t); job.State != "manual_intervention" || h.action.rollbacks != 0 {
		t.Fatalf("state=%s", job.State)
	}
}

func TestPartialAndStaleEvidenceAreInconclusiveNotPassing(t *testing.T) {
	for name, tc := range map[string]struct {
		shape func(start, end time.Time, s plugin.MetricsSnapshot) plugin.MetricsSnapshot
		want  string
	}{
		"partial": {func(start, end time.Time, s plugin.MetricsSnapshot) plugin.MetricsSnapshot {
			c := s.Coverage["cpu_cores"]
			c.FirstSample = start.Add(-time.Hour) // reaches before the isolated window
			s.Coverage["cpu_cores"] = c
			return s
		}, verification.CollectionPartial},
		"stale": {func(start, end time.Time, s plugin.MetricsSnapshot) plugin.MetricsSnapshot {
			s.CollectedAt = end.Add(-time.Hour)
			return s
		}, verification.CollectionStale},
	} {
		t.Run(name, func(t *testing.T) {
			h, start := runHarness(t, func(h *harness) {
				h.metrics.read = func(a, b time.Time, s plugin.MetricsSnapshot) (plugin.MetricsSnapshot, error) {
					return tc.shape(a, b, s), nil
				}
			})
			h.at(t, start, 2)
			job := h.job(t)
			got := h.attempts(t)
			if job.State != "verifying" || len(got) != 1 || got[0].Collection != tc.want || got[0].Outcome != verification.OutcomeInconclusive || job.VerificationRun.PassStreak != 0 {
				t.Fatalf("state=%s %+v", job.State, got)
			}
		})
	}
}

func TestWarmUpDelaysTheFirstObservation(t *testing.T) {
	h, start := runHarness(t, func(h *harness) { h.c.cfg.WarmUp = "3m" })
	h.at(t, start, 2)
	if n := len(h.attempts(t)); n != 0 {
		t.Fatalf("collected %d observations during warm-up", n)
	}
	h.at(t, start, 4) // first full step after warm-up ends at minute 4
	got := h.attempts(t)
	if len(got) != 1 || !got[0].Counted {
		t.Fatalf("%+v", got)
	}
	run := h.job(t).VerificationRun
	if !run.WarmUpEnds.Equal(start.Add(3 * time.Minute)) {
		t.Fatalf("%s", run.WarmUpEnds)
	}
	if ev := got[0].Evaluation; ev == nil || ev.WindowStart.Before(run.WarmUpEnds) {
		t.Fatalf("evidence must start after warm-up: %+v", got[0].Evaluation)
	}
}

func TestRetriesNeverMoveTheDeadline(t *testing.T) {
	h, start := runHarness(t, func(h *harness) { h.metrics.missing = true })
	first := h.job(t).Deadline
	checked := 0
	for m := 1; m <= 9; m++ {
		h.at(t, start, m)
		job := h.job(t)
		if job.State != "verifying" {
			break
		}
		checked++
		if !job.Deadline.Equal(first) || !job.VerificationRun.Deadline.Equal(first) {
			t.Fatalf("minute %d: the deadline moved: %s -> %s / %s", m, first, job.Deadline, job.VerificationRun.Deadline)
		}
	}
	if checked == 0 {
		t.Fatal("no retry was observed while verifying")
	}
}

func TestRunSurvivesRestartWithoutRestartingTheClock(t *testing.T) {
	h, start := runHarness(t, func(h *harness) { h.c.cfg.ConsecutivePass = 3 })
	h.at(t, start, 1)
	h.at(t, start, 2)
	before := h.job(t)
	if err := h.st.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	if h.st, err = store.OpenDurable(h.path); err != nil {
		t.Fatal(err)
	}
	h.rebuild()
	h.c.cfg.ConsecutivePass = 3
	after := h.job(t)
	if !after.Deadline.Equal(before.Deadline) || after.VerificationRun.PassStreak != 2 || len(h.attempts(t)) != 2 {
		t.Fatalf("the run was not restored: %+v", after.VerificationRun)
	}
	h.at(t, start, 3)
	h.at(t, start, 5)
	if job := h.job(t); job.State != "verified" || len(h.attempts(t)) != 4 || h.action.applies != 1 {
		t.Fatalf("state=%s attempts=%d applies=%d", job.State, len(h.attempts(t)), h.action.applies)
	}
}

// failingSaves lets a test break the job write that follows a recorded conclusion.
type failingSaves struct {
	store.JobStore
	fail bool
}

func (f *failingSaves) SaveJob(ctx context.Context, job store.Job, message string) error {
	if f.fail && job.State != "verifying" {
		return errors.New("storage unavailable")
	}
	return f.JobStore.SaveJob(ctx, job, message)
}

func TestCrashBetweenConclusionAndTransitionIsRepaired(t *testing.T) {
	h, start := runHarness(t, nil)
	flaky := &failingSaves{JobStore: h.st, fail: true}
	broken := New(flaky, h.plugins, h.c.policies, h.c.cfg)
	broken.now = func() time.Time { return h.now }
	h.now = start.Add(5*time.Minute + time.Second)
	if err := broken.Tick(h.ctx); err == nil {
		t.Fatal("the failed transition was not reported")
	}
	job := h.job(t)
	if job.State != "verifying" || job.VerificationRun.State != verification.RunConcluded || len(h.attempts(t)) != 1 {
		t.Fatalf("the conclusion must be recorded before the transition: state=%s run=%+v", job.State, job.VerificationRun)
	}
	flaky.fail = false
	h.now = h.now.Add(6 * time.Second)
	if err := h.c.Tick(h.ctx); err != nil {
		t.Fatal(err)
	}
	job = h.job(t)
	if job.State != "verified" || len(h.attempts(t)) != 1 || h.action.applies != 1 || h.action.rollbacks != 0 {
		t.Fatalf("repair must finish the transition without observing again: state=%s attempts=%d", job.State, len(h.attempts(t)))
	}
}

func TestFailedRunRequestsRollbackExactlyOnce(t *testing.T) {
	h, start := runHarness(t, func(h *harness) { h.metrics.failed = true })
	h.at(t, start, 1)
	if h.job(t).State != "rollback_pending" {
		t.Fatalf("state=%s", h.job(t).State)
	}
	for i := 0; i < 4; i++ { // more polls cannot request it again or record more observations
		h.at(t, start, 1)
	}
	if h.action.rollbacks > 1 || len(h.attempts(t)) != 1 {
		t.Fatalf("rollbacks=%d attempts=%d", h.action.rollbacks, len(h.attempts(t)))
	}
}

func TestLeavingVerificationCancelsTheRun(t *testing.T) {
	h, start := runHarness(t, nil)
	h.at(t, start, 1)
	h.action.unready = true
	h.now = h.now.Add(10 * time.Second)
	if err := h.c.Tick(h.ctx); err != nil {
		t.Fatal(err)
	}
	job := h.job(t)
	if job.State != "rollback_pending" || job.VerificationRun.State != verification.RunCanceled || job.VerificationRun.Outcome != verification.OutcomeCanceled {
		t.Fatalf("state=%s run=%+v", job.State, job.VerificationRun)
	}
}
