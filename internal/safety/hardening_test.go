package safety

import (
	"math"
	"testing"

	"github.com/consize-oss/consize/internal/bootstrap"
)

func TestReplicaCountIsStrict(t *testing.T) {
	for _, ok := range []any{nil, 3, int32(3), int64(3), float64(3)} {
		if _, err := replicaCount(ok); err != nil {
			t.Errorf("%v: %v", ok, err)
		}
	}
	for _, bad := range []any{math.NaN(), math.Inf(1), -5, 1e12, 2.5, "3", int64(1 << 40)} {
		if _, err := replicaCount(bad); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

func TestSubmissionRefusesSettingsTheWorkerDoesNotApply(t *testing.T) {
	for _, cfg := range []bootstrap.VerificationConfig{{WarmUp: "1m"}, {QueryStep: "1m"}, {ConsecutivePass: 2}, {ConsecutiveFail: 3}} {
		if validateSubmission(cfg) == nil {
			t.Errorf("%+v accepted", cfg)
		}
	}
	if err := validateSubmission(bootstrap.VerificationConfig{ConsecutivePass: 1, ConsecutiveFail: 1}); err != nil {
		t.Fatal(err)
	}
}

func TestAdvisoryWarningWaitsForReviewInsteadOfVerifying(t *testing.T) {
	h := newHarness(t)
	h.metrics.failed = true
	h.c.cfg.AdvisoryChecks = []string{"memory_p95", "cpu_p95"}
	h.submit(t)
	h.toWindow(t)
	h.observe(t)
	job := h.job(t)
	if job.State != "manual_intervention" || job.Result == nil || !job.Result.RequiresReview || h.action.rollbacks != 0 {
		t.Fatalf("a warning under the default review policy must not be marked verified: state=%s result=%+v", job.State, job.Result)
	}
}

func TestAdvisoryWarningCompletesWhenPolicyAllows(t *testing.T) {
	h := newHarness(t)
	h.metrics.failed = true
	h.c.cfg.AdvisoryChecks = []string{"memory_p95", "cpu_p95"}
	h.c.cfg.WarningPolicy = "complete"
	h.submit(t)
	h.toWindow(t)
	h.observe(t)
	if job := h.job(t); job.State != "verified" {
		t.Fatalf("state=%s", job.State)
	}
}

func TestSubmitRecordsAVerifiablePlan(t *testing.T) {
	h := newHarness(t)
	h.submit(t)
	job := h.job(t)
	if job.VerificationPlan == nil || job.VerificationPlan.Verify() != nil || job.VerificationPlan.ActionID != job.ActionID {
		t.Fatalf("%+v", job.VerificationPlan)
	}
}
