package safety

import (
	"testing"

	"github.com/consize-oss/consize/internal/store"
)

func TestRestoredButUnhealthyIsNotReportedAsRolledBack(t *testing.T) {
	h := newHarness(t)
	h.metrics.failed, h.metrics.persists = true, true
	h.submit(t)
	h.toWindow(t)
	h.observe(t)
	// The workload stays unhealthy after the original state is back.
	h.toWindow(t)
	h.observe(t)
	job := h.job(t)
	if job.State != "manual_intervention" || job.Outcome != store.JobRestoredUnhealthy || h.action.rollbacks != 1 {
		t.Fatalf("state=%s outcome=%s rollbacks=%d", job.State, job.Outcome, h.action.rollbacks)
	}
}

func TestRollbackDecisionCannotBeRewritten(t *testing.T) {
	h := newHarness(t)
	h.metrics.failed = true
	h.submit(t)
	h.toWindow(t)
	h.observe(t)
	for name, change := range map[string]func(*store.Job){
		"removed":         func(j *store.Job) { j.Rollback = nil },
		"retriggered":     func(j *store.Job) { d := *j.Rollback; d.Trigger = store.TriggerReadinessLost; j.Rollback = &d },
		"evidence erased": func(j *store.Job) { j.Result = nil },
	} {
		job := h.job(t)
		change(&job)
		if err := h.st.SaveJob(h.ctx, job, "rewrite"); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
}
