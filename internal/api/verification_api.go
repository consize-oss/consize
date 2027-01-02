package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/safety"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/internal/verification"
)

// Verification phases. They are derived from stored state only, so they survive
// a restart. docs/reference/verification-api.md explains each one.
const (
	PhaseQueued                = "queued"
	PhaseApplying              = "applying"
	PhaseWaitingForRollout     = "waiting_for_rollout"
	PhaseWarmUp                = "warm_up"
	PhaseScheduled             = "scheduled"
	PhaseCollecting            = "collecting"
	PhasePassingSoFar          = "passing_so_far"
	PhaseWarningSoFar          = "warning_so_far"
	PhaseFailingSoFar          = "failing_so_far"
	PhaseInconclusive          = "inconclusive"
	PhaseOperationallyVerified = "operationally_verified"
	PhaseWarning               = "warning"
	PhaseFailed                = "failed"
	PhaseRollbackRequested     = "rollback_requested"
	PhaseRollingBack           = "rolling_back"
	PhaseVerifyingRestoration  = "verifying_restoration"
	PhaseRestored              = "restored"
	PhaseRestoredUnhealthy     = "restored_unhealthy"
	PhaseRollbackFailed        = "rollback_failed"
	PhaseManualAttention       = "manual_attention"
	PhaseCanceled              = "canceled"
)

const (
	verificationPageDefault = 50
	verificationPageMax     = 200
	// overdueGrace covers the worker's poll and step time, so a job is not
	// called overdue while its expiry is still being processed.
	overdueGrace = 2 * time.Minute
)

// VerificationResource names the workload without repeating its record.
type VerificationResource struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

// VerificationSummary is one row of the verification list.
type VerificationSummary struct {
	JobID            int64                `json:"job_id"`
	ActionID         int64                `json:"action_id"`
	RecommendationID int64                `json:"recommendation_id"`
	Resource         VerificationResource `json:"resource"`
	Phase            string               `json:"phase"`
	// Active is true while the worker still has something to do.
	Active    bool      `json:"active"`
	Outcome   string    `json:"outcome,omitempty"`
	Overdue   bool      `json:"overdue"`
	UpdatedAt time.Time `json:"updated_at"`
}

type VerificationList struct {
	Verifications []VerificationSummary `json:"verifications"`
	HasMore       bool                  `json:"has_more"`
	NextCursor    string                `json:"next_cursor"`
}

// VerificationSchedule is the timing of the current run.
type VerificationSchedule struct {
	WindowStart         *time.Time `json:"window_start,omitempty"`
	WarmUpEnds          *time.Time `json:"warm_up_ends,omitempty"`
	MinWindowEnds       *time.Time `json:"min_window_ends,omitempty"`
	Deadline            *time.Time `json:"deadline,omitempty"`
	NextCheck           *time.Time `json:"next_check,omitempty"`
	QueryStepSeconds    float64    `json:"query_step_seconds"`
	RequiredPasses      int        `json:"required_passes"`
	RequiredFailures    int        `json:"required_failures"`
	ConsecutivePasses   int        `json:"consecutive_passes"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
}

// VerificationCommand is an operation the server will currently accept for this
// job from this caller. The UI must not derive availability from the phase.
type VerificationCommand struct {
	Name   string `json:"name"`
	Method string `json:"method"`
	Path   string `json:"path"`
	// Body is the JSON the command must be sent with, if any.
	Body    map[string]string `json:"body,omitempty"`
	Allowed bool              `json:"allowed"`
	Reason  string            `json:"reason,omitempty"`
}

// RestorationCheck is the check of the workload after a rollback.
type RestorationCheck struct {
	Status    string    `json:"status"`
	Reasons   []string  `json:"reasons"`
	CheckedAt time.Time `json:"checked_at"`
}

// VerificationView is everything recorded about the verification of one job.
type VerificationView struct {
	VerificationSummary
	// HasPlan is false for jobs created before verification plans, which have a
	// single result and no rules, baseline or attempts.
	HasPlan         bool                   `json:"has_plan"`
	PlanIntact      bool                   `json:"plan_intact"`
	PlanDigest      string                 `json:"plan_digest,omitempty"`
	MetricsPluginID string                 `json:"metrics_plugin_id,omitempty"`
	QueryVersions   map[string]string      `json:"query_versions,omitempty"`
	Rules           *verification.RuleSet  `json:"rules,omitempty"`
	Baseline        *verification.Baseline `json:"baseline,omitempty"`
	Schedule        *VerificationSchedule  `json:"schedule,omitempty"`
	// ChecksFrom says which evaluation the checks come from: conclusion,
	// latest_attempt, last_failure, result or none.
	ChecksFrom       string                     `json:"checks_from"`
	Checks           []verification.CheckResult `json:"checks"`
	CheckedAt        *time.Time                 `json:"checked_at,omitempty"`
	Summary          string                     `json:"summary"`
	RollbackDecision *store.RollbackDecision    `json:"rollback_decision,omitempty"`
	Restoration      *RestorationCheck          `json:"restoration,omitempty"`
	Commands         []VerificationCommand      `json:"commands"`
	// PollAfterSeconds is zero once nothing will change without an operator.
	PollAfterSeconds int `json:"poll_after_seconds"`
}

// VerificationAttemptView is one observation, without the raw evidence.
type VerificationAttemptView struct {
	RunAttempt  int                        `json:"run_attempt"`
	Slot        int64                      `json:"slot"`
	CollectedAt time.Time                  `json:"collected_at"`
	Collection  string                     `json:"collection"`
	Outcome     verification.Outcome       `json:"outcome"`
	Counted     bool                       `json:"counted"`
	Note        string                     `json:"note,omitempty"`
	Checks      []verification.CheckResult `json:"checks"`
}

type VerificationAttemptList struct {
	Attempts   []VerificationAttemptView `json:"attempts"`
	HasMore    bool                      `json:"has_more"`
	NextCursor string                    `json:"next_cursor"`
}

// VerificationHealth describes the verifier from what is stored. A stalled
// worker shows as overdue jobs; an idle one has nothing pending.
type VerificationHealth struct {
	// Status is disabled, unavailable, degraded, idle or healthy.
	Status   string   `json:"status"`
	Problems []string `json:"problems"`
	Pending  int      `json:"pending"`
	// Verifying counts pending jobs inside a verification window.
	Verifying       int        `json:"verifying"`
	Overdue         int        `json:"overdue"`
	OldestPendingAt *time.Time `json:"oldest_pending_at,omitempty"`
	ManualAttention int        `json:"manual_attention"`
	RollbackFailed  int        `json:"rollback_failed"`
	// RunsEnded is the denominator of the two rates.
	RunsEnded        int     `json:"runs_ended"`
	RunsFailed       int     `json:"runs_failed"`
	RunsInconclusive int     `json:"runs_inconclusive"`
	FailureRate      float64 `json:"failure_rate"`
	InconclusiveRate float64 `json:"inconclusive_rate"`
}

func jobActive(job store.Job) bool {
	switch job.State {
	case "verified", "rolled_back", "cancelled", "manual_intervention":
		return false
	}
	return true
}

// jobDeadline is when the current wait must end: the run's deadline while a run
// is open, otherwise the job's.
func jobDeadline(job store.Job) time.Time {
	if job.State == "verifying" && job.VerificationRun != nil && !job.VerificationRun.State.Terminal() {
		return job.VerificationRun.Deadline
	}
	return job.Deadline
}

func jobOverdue(job store.Job, now time.Time) bool {
	if !jobActive(job) {
		return false
	}
	if deadline := jobDeadline(job); !deadline.IsZero() && now.After(deadline.Add(overdueGrace)) {
		return true
	}
	// Every visit claims the job, which updates it, so a due job untouched for
	// this long is not being worked.
	stale := now.Add(-overdueGrace)
	leased := job.Lease != nil && now.Before(job.Lease.Until)
	return !leased && !job.NextRun.IsZero() && job.NextRun.Before(stale) && job.UpdatedAt.Before(stale)
}

func verificationPhase(job store.Job, now time.Time) string {
	switch job.State {
	case "prepared":
		return PhaseQueued
	case "applying":
		return PhaseApplying
	case "waiting_rollout":
		return PhaseWaitingForRollout
	case "verified":
		return PhaseOperationallyVerified
	case "rollback_pending":
		return PhaseRollbackRequested
	case "rolling_back":
		return PhaseRollingBack
	case "rollback_verifying":
		return PhaseVerifyingRestoration
	case "rolled_back":
		return PhaseRestored
	case "cancelled":
		return PhaseCanceled
	case "manual_intervention":
		switch store.JobOutcome(job) {
		case store.JobRestoredUnhealthy:
			return PhaseRestoredUnhealthy
		case store.JobRollbackFailed:
			return PhaseRollbackFailed
		}
		// Once restored, the run's verdict describes a change no longer there.
		restored := job.RollbackResult != nil && job.RollbackResult.Status == verification.StatusPassed
		if run := job.VerificationRun; !restored && run != nil && run.Conclusion != nil {
			switch run.Outcome {
			case verification.OutcomeWarning:
				return PhaseWarning
			case verification.OutcomeFailed:
				return PhaseFailed
			}
		}
		return PhaseManualAttention
	}
	run := job.VerificationRun
	if run == nil {
		return PhaseCollecting
	}
	if now.Before(run.WarmUpEnds) {
		return PhaseWarmUp
	}
	if len(run.Observations) == 0 {
		return PhaseScheduled
	}
	last := run.Observations[len(run.Observations)-1]
	if !last.Counted {
		return PhaseCollecting
	}
	switch last.Outcome {
	case verification.OutcomePassed:
		return PhasePassingSoFar
	case verification.OutcomeWarning:
		return PhaseWarningSoFar
	case verification.OutcomeFailed:
		return PhaseFailingSoFar
	case verification.OutcomeInconclusive, verification.OutcomeUnavailable:
		return PhaseInconclusive
	}
	return PhaseCollecting
}

func summarizeVerification(job store.Job, now time.Time) VerificationSummary {
	return VerificationSummary{
		JobID: job.ID, ActionID: job.ActionID, RecommendationID: job.RecommendationID,
		Resource: VerificationResource{ID: job.Resource.ID, Name: job.Resource.Name, Type: job.Resource.Type},
		Phase:    verificationPhase(job, now), Active: jobActive(job), Outcome: store.JobOutcome(job),
		Overdue: jobOverdue(job, now), UpdatedAt: job.UpdatedAt,
	}
}

func optionalTime(at time.Time) *time.Time {
	if at.IsZero() {
		return nil
	}
	return &at
}

// verificationCommands mirrors what the recommendation routes accept. The
// identifier on those routes is the job ID.
func verificationCommands(job store.Job, now time.Time, may func(auth.Permission) bool, unrecoverable bool) []VerificationCommand {
	command := func(name, refusal string) VerificationCommand {
		c := VerificationCommand{Name: name, Method: http.MethodPost, Path: fmt.Sprintf("/api/recommendations/%d/%s", job.ID, name)}
		switch {
		case !may(auth.PermissionRecoverChanges):
			c.Reason = "permission_denied"
		case refusal != "":
			c.Reason = refusal
		case name != "cancel" && unrecoverable:
			c.Reason = "plugin_unavailable"
		case job.Lease != nil && now.Before(job.Lease.Until):
			c.Reason = "worker_busy"
		default:
			c.Allowed = true
		}
		return c
	}
	cancel, unresolved := "", ""
	// Repeating a cancel is accepted, but there is nothing left to offer.
	switch job.State {
	case "prepared":
	case "cancelled":
		cancel = "already_cancelled"
	default:
		cancel = "already_dispatched"
	}
	if job.State != "manual_intervention" {
		unresolved = "not_unresolved"
	}
	recover := command("recover", unresolved)
	recover.Body = map[string]string{"mode": "approved"}
	return []VerificationCommand{
		command("cancel", cancel),
		command("reconcile", unresolved),
		recover,
	}
}

// pollAfter suggests how long to wait before reading again.
func pollAfter(job store.Job) int {
	if !jobActive(job) {
		return 0
	}
	if job.State == "verifying" && job.VerificationRun != nil {
		if step := int(job.VerificationRun.QueryStep.Seconds()); step > 0 {
			return min(max(step, 5), 60)
		}
	}
	return 5
}

// nextObservation is when an observation can next count. The worker wakes more
// often than that to guard the change.
func nextObservation(job store.Job, run verification.Run) time.Time {
	next := job.NextRun
	// The first observation needs a full query step of evidence after warm-up.
	if first := run.WarmUpEnds.Add(run.QueryStep); len(run.Observations) == 0 && first.After(next) {
		next = first
	}
	if n := len(run.Observations); n > 0 && run.Observations[n-1].At.Add(run.QueryStep).After(next) {
		next = run.Observations[n-1].At.Add(run.QueryStep)
	}
	return next
}

// buildVerificationView describes a job. latest is its newest attempt, if any.
func buildVerificationView(job store.Job, latest *store.VerificationAttempt, now time.Time, may func(auth.Permission) bool, unrecoverable bool) VerificationView {
	view := VerificationView{
		VerificationSummary: summarizeVerification(job, now),
		ChecksFrom:          "none", Checks: []verification.CheckResult{},
		Summary: job.LastError, RollbackDecision: job.Rollback,
		Commands: verificationCommands(job, now, may, unrecoverable), PollAfterSeconds: pollAfter(job),
	}
	if plan := job.VerificationPlan; plan != nil {
		view.HasPlan, view.PlanIntact = true, plan.Verify() == nil
		view.PlanDigest, view.MetricsPluginID, view.QueryVersions = plan.Digest, plan.MetricsPluginID, plan.QueryVersions
		rules, baseline := plan.RuleSet, plan.Baseline
		view.Rules, view.Baseline = &rules, &baseline
		view.Schedule = &VerificationSchedule{
			QueryStepSeconds: rules.Schedule.QueryStep.Seconds(),
			RequiredPasses:   rules.Schedule.ConsecutivePass, RequiredFailures: rules.Schedule.ConsecutiveFail,
		}
	}
	use := func(from string, checks []verification.CheckResult, at time.Time) {
		view.ChecksFrom, view.CheckedAt = from, optionalTime(at)
		view.Checks = append(view.Checks, checks...)
	}
	run := job.VerificationRun
	if run != nil && view.Schedule != nil {
		view.Schedule.WindowStart, view.Schedule.WarmUpEnds = optionalTime(run.StartedAt), optionalTime(run.WarmUpEnds)
		view.Schedule.MinWindowEnds, view.Schedule.Deadline = optionalTime(run.MinWindowEnds), optionalTime(run.Deadline)
		view.Schedule.ConsecutivePasses, view.Schedule.ConsecutiveFailures = run.PassStreak, run.FailStreak
		if jobActive(job) && !run.State.Terminal() {
			view.Schedule.NextCheck = optionalTime(nextObservation(job, *run))
		}
	}
	// Restoration is checked once, over its own window; the run describes the
	// applied change.
	if job.State == "rollback_verifying" {
		schedule := &VerificationSchedule{
			WindowStart: optionalTime(job.WindowStart), Deadline: optionalTime(job.Deadline),
			RequiredPasses: 1, RequiredFailures: 1,
		}
		if wait, err := time.ParseDuration(job.Verification.Wait); err == nil && !job.WindowStart.IsZero() {
			schedule.MinWindowEnds = optionalTime(job.WindowStart.Add(wait))
			schedule.NextCheck = schedule.MinWindowEnds
		}
		view.Schedule = schedule
	}
	switch {
	case run != nil && run.Conclusion != nil:
		use("conclusion", run.Conclusion.Checks, run.Conclusion.EvaluatedAt)
		view.Summary = run.Conclusion.Statement
	case latest != nil && latest.Evaluation != nil:
		use("latest_attempt", latest.Evaluation.Checks, latest.Evaluation.EvaluatedAt)
	case run != nil && run.LastFailure != nil:
		use("last_failure", run.LastFailure.Checks, run.LastFailure.EvaluatedAt)
	case latest == nil && job.Result != nil:
		use("result", job.Result.Checks, job.Result.CheckedAt)
	}
	// An unresolved or failed job explains itself better than the last rule set.
	if job.State == "manual_intervention" || view.Summary == "" {
		view.Summary = job.LastError
	}
	if result := job.RollbackResult; result != nil {
		view.Restoration = &RestorationCheck{Status: result.Status, Reasons: append([]string{}, result.Reasons...), CheckedAt: result.CheckedAt}
	}
	return view
}

func (s *Server) jobsForVerification(w http.ResponseWriter, r *http.Request) (store.JobStore, []store.Job, bool) {
	w.Header().Set("Cache-Control", "no-store")
	st, ok := s.st.(store.JobStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "job store unavailable")
		return nil, nil, false
	}
	jobs, err := st.ListJobs(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "job store unavailable")
		return nil, nil, false
	}
	return st, jobs, true
}

// pageQuery reads limit and cursor and refuses anything else, so a misspelled
// filter cannot silently return everything.
func pageQuery(r *http.Request, filters ...string) (int, string, error) {
	limit, cursor := verificationPageDefault, ""
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return 0, "", errors.New("invalid query string")
	}
	for key, values := range query {
		if len(values) != 1 || values[0] == "" {
			return 0, "", fmt.Errorf("invalid query parameter: %q", key)
		}
		switch {
		case key == "limit":
			n, err := strconv.Atoi(values[0])
			if err != nil || n < 1 || n > verificationPageMax {
				return 0, "", fmt.Errorf("limit must be between 1 and %d", verificationPageMax)
			}
			limit = n
		case key == "cursor":
			cursor = values[0]
		case !slices.Contains(filters, key):
			return 0, "", fmt.Errorf("unknown query parameter: %q", key)
		}
	}
	return limit, cursor, nil
}

// newestFirst orders jobs for paging. Neither ID ever changes, so the order is
// stable across pages.
func newestFirst(a, b store.Job) int {
	return cmp.Or(cmp.Compare(b.ActionID, a.ActionID), cmp.Compare(b.ID, a.ID))
}

// jobCursor reads the "action.job" cursor of a job list. An empty cursor is the
// first page.
func jobCursor(cursor string) (*store.Job, bool) {
	if cursor == "" {
		return nil, true
	}
	action, id, ok := strings.Cut(cursor, ".")
	actionID, err1 := strconv.ParseInt(action, 10, 64)
	jobID, err2 := strconv.ParseInt(id, 10, 64)
	if !ok || err1 != nil || err2 != nil || actionID < 0 || jobID < 1 {
		return nil, false
	}
	return &store.Job{ID: jobID, ActionID: actionID}, true
}

func (s *Server) handleVerifications(w http.ResponseWriter, r *http.Request) {
	limit, cursor, err := pageQuery(r, "active", "resource_id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	before, ok := jobCursor(cursor)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid cursor")
		return
	}
	active, resourceID := r.URL.Query().Get("active"), r.URL.Query().Get("resource_id")
	if active != "" && active != "true" && active != "false" {
		writeError(w, http.StatusBadRequest, "active must be true or false")
		return
	}
	_, jobs, ok := s.jobsForVerification(w, r)
	if !ok {
		return
	}
	slices.SortFunc(jobs, newestFirst)
	now := s.verificationNow().UTC()
	out := VerificationList{Verifications: []VerificationSummary{}}
	for _, job := range jobs {
		if before != nil && newestFirst(job, *before) <= 0 || resourceID != "" && job.Resource.ID != resourceID || active != "" && jobActive(job) != (active == "true") {
			continue
		}
		if len(out.Verifications) == limit {
			out.HasMore = true
			last := out.Verifications[limit-1]
			out.NextCursor = fmt.Sprintf("%d.%d", last.ActionID, last.JobID)
			break
		}
		out.Verifications = append(out.Verifications, summarizeVerification(job, now))
	}
	writeJSON(w, http.StatusOK, out)
}

// verificationJob reads the job named in the path.
func (s *Server) verificationJob(w http.ResponseWriter, r *http.Request) (store.JobStore, store.Job, bool) {
	w.Header().Set("Cache-Control", "no-store")
	st, ok := s.st.(store.JobStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "job store unavailable")
		return nil, store.Job{}, false
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeError(w, http.StatusNotFound, "job not found")
		return nil, store.Job{}, false
	}
	job, err := st.GetJob(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "job not found")
		return nil, store.Job{}, false
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "job store unavailable")
		return nil, store.Job{}, false
	}
	return st, job, true
}

// latestAttempt walks the history, which the store returns oldest first.
func latestAttempt(ctx context.Context, st store.JobStore, job store.Job) (*store.VerificationAttempt, error) {
	run := job.VerificationRun
	if run == nil || len(run.Observations) == 0 {
		return nil, nil
	}
	// The run keeps the time of each observation, which places its newest slot.
	slot, _ := run.Slot(run.Observations[len(run.Observations)-1].At)
	list, err := st.ListVerificationAttempts(ctx, store.VerificationAttemptQuery{
		JobID: job.ID, RunAttempt: run.Attempt, Limit: 1,
		After: &store.AttemptKey{RunAttempt: run.Attempt, Slot: slot - 1},
	})
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return &list[0], nil
}

func (s *Server) handleVerification(w http.ResponseWriter, r *http.Request) {
	st, job, ok := s.verificationJob(w, r)
	if !ok {
		return
	}
	latest, err := latestAttempt(r.Context(), st, job)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "verification history is unavailable")
		return
	}
	identity, _ := auth.FromContext(r.Context())
	writeJSON(w, http.StatusOK, buildVerificationView(job, latest, s.verificationNow().UTC(), identity.Can, s.controller != nil && s.controller.RecoveryBlocker(job) != nil))
}

func attemptView(a store.VerificationAttempt) VerificationAttemptView {
	view := VerificationAttemptView{RunAttempt: a.RunAttempt, Slot: a.Slot, CollectedAt: a.CollectedAt, Collection: a.Collection, Outcome: a.Outcome, Counted: a.Counted, Note: a.Note, Checks: []verification.CheckResult{}}
	if a.Evaluation != nil {
		view.Checks = append(view.Checks, a.Evaluation.Checks...)
	}
	return view
}

func (s *Server) handleVerificationAttempts(w http.ResponseWriter, r *http.Request) {
	limit, cursor, err := pageQuery(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var after *store.AttemptKey
	if cursor != "" {
		run, slot, found := strings.Cut(cursor, ".")
		a, errRun := strconv.Atoi(run)
		b, errSlot := strconv.ParseInt(slot, 10, 64)
		if !found || errRun != nil || errSlot != nil || a < 0 {
			writeError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
		after = &store.AttemptKey{RunAttempt: a, Slot: b}
	}
	st, job, ok := s.verificationJob(w, r)
	if !ok {
		return
	}
	list, err := st.ListVerificationAttempts(r.Context(), store.VerificationAttemptQuery{JobID: job.ID, After: after, Limit: limit + 1})
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "verification history is unavailable")
		return
	}
	out := VerificationAttemptList{Attempts: []VerificationAttemptView{}}
	if len(list) > limit {
		list, out.HasMore = list[:limit], true
		out.NextCursor = fmt.Sprintf("%d.%d", list[limit-1].RunAttempt, list[limit-1].Slot)
	}
	for _, a := range list {
		out.Attempts = append(out.Attempts, attemptView(a))
	}
	writeJSON(w, http.StatusOK, out)
}

// VerificationOutcomes counts applied changes the worker has finished with or
// handed to an operator. Each job is counted once, in exactly one group.
type VerificationOutcomes struct {
	CompletedChanges      int `json:"completed_changes"`
	VerifiedChanges       int `json:"verified_changes"`
	WarningChanges        int `json:"warning_changes"`
	RolledBackChanges     int `json:"rolled_back_changes"`
	RollbackFailedChanges int `json:"rollback_failed_changes"`
	// UnresolvedChanges stopped for an operator with the change possibly in place.
	UnresolvedChanges int `json:"unresolved_changes"`
	// RollbackRate is the percentage of CompletedChanges that were restored.
	RollbackRate float64    `json:"rollback_rate"`
	Since        *time.Time `json:"since,omitempty"`
	Until        *time.Time `json:"until,omitempty"`
}

// changeApplied reports whether anything was changed on the resource. A job can
// be "restored" without ever having been applied.
func changeApplied(job store.Job) bool {
	// A consumed authorization means the write was sent, even if its
	// acknowledgement and every later read were lost.
	if job.Authorization != nil && job.Authorization.ConsumedAt != nil {
		return true
	}
	return job.PluginResult != nil || slices.ContainsFunc(job.History, func(a store.JobAttempt) bool {
		return a.Phase == "waiting_rollout" || a.Phase == "verifying"
	})
}

// endedAt is when the worker last moved the job. Operator reads of an
// unresolved job also touch it, so UpdatedAt alone would move old outcomes.
func endedAt(job store.Job) time.Time {
	for i := len(job.History) - 1; i >= 0; i-- {
		if a := job.History[i]; a.Phase != "manual_intervention" {
			if a.FinishedAt.IsZero() {
				return a.StartedAt
			}
			return a.FinishedAt
		}
	}
	return job.UpdatedAt
}

// countChanges leaves out jobs that are still running, and jobs that never
// changed anything.
func countChanges(jobs []store.Job) VerificationOutcomes {
	var out VerificationOutcomes
	for _, job := range jobs {
		switch store.JobOutcome(job) {
		case store.JobOperationallyVerified:
			if passedAllChecks(job) {
				out.VerifiedChanges++
			} else {
				out.WarningChanges++
			}
		case store.JobRolledBack, store.JobRestoredUnhealthy:
			if changeApplied(job) {
				out.RolledBackChanges++
			}
		case store.JobRollbackFailed:
			if changeApplied(job) {
				out.RollbackFailedChanges++
			}
		case store.JobManualAttention:
			restored := job.RollbackResult != nil && job.RollbackResult.Status == verification.StatusPassed
			switch {
			case !changeApplied(job):
			case restored:
				out.RolledBackChanges++
			default:
				out.UnresolvedChanges++
			}
		}
	}
	out.CompletedChanges = out.VerifiedChanges + out.WarningChanges + out.RolledBackChanges + out.RollbackFailedChanges + out.UnresolvedChanges
	if out.CompletedChanges > 0 {
		out.RollbackRate = float64(out.RolledBackChanges) / float64(out.CompletedChanges) * 100
	}
	return out
}

// handleVerificationOutcomes counts changes in a scope and a time window.
// since is inclusive and until exclusive, over the time the worker last moved each job.
func (s *Server) handleVerificationOutcomes(w http.ResponseWriter, r *http.Request) {
	scope := []string{"resource_id", "environment", "account"}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid query string")
		return
	}
	var since, until *time.Time
	for key, values := range query {
		if len(values) != 1 || values[0] == "" || !slices.Contains(scope, key) && key != "since" && key != "until" {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid query parameter: %q", key))
			return
		}
		if key != "since" && key != "until" {
			continue
		}
		at, err := time.Parse(time.RFC3339, values[0])
		if err != nil {
			writeError(w, http.StatusBadRequest, key+" must be an RFC 3339 time")
			return
		}
		if key == "since" {
			since = &at
		} else {
			until = &at
		}
	}
	if since != nil && until != nil && !since.Before(*until) {
		writeError(w, http.StatusBadRequest, "since must be before until")
		return
	}
	_, jobs, ok := s.jobsForVerification(w, r)
	if !ok {
		return
	}
	jobs = slices.DeleteFunc(jobs, func(j store.Job) bool {
		for key, have := range map[string]string{"resource_id": j.Resource.ID, "environment": j.Resource.Environment, "account": j.Resource.Account} {
			if want := query.Get(key); want != "" && want != have {
				return true
			}
		}
		return since != nil && endedAt(j).Before(*since) || until != nil && !endedAt(j).Before(*until)
	})
	out := countChanges(jobs)
	out.Since, out.Until = since, until
	writeJSON(w, http.StatusOK, out)
}

// verificationHealth summarizes stored jobs.
func verificationHealth(jobs []store.Job, now time.Time) VerificationHealth {
	h := VerificationHealth{Problems: []string{}}
	for _, job := range jobs {
		if jobActive(job) {
			h.Pending++
			if job.State == "verifying" || job.State == "rollback_verifying" {
				h.Verifying++
			}
			if jobOverdue(job, now) {
				h.Overdue++
			}
			if p := job.VerificationPlan; p != nil && (h.OldestPendingAt == nil || p.CreatedAt.Before(*h.OldestPendingAt)) {
				h.OldestPendingAt = optionalTime(p.CreatedAt)
			}
		}
		if job.State == "manual_intervention" {
			h.ManualAttention++
			if store.JobOutcome(job) == store.JobRollbackFailed {
				h.RollbackFailed++
			}
		}
		if run := job.VerificationRun; run != nil && run.State.Terminal() && run.State != verification.RunCanceled {
			h.RunsEnded++
			switch {
			case run.State == verification.RunExpired:
				h.RunsInconclusive++
			// A rolled-back run had failed or expired; expired is counted above.
			case run.Outcome == verification.OutcomeFailed || run.Outcome == verification.OutcomeRolledBack:
				h.RunsFailed++
			}
		}
	}
	if h.RunsEnded > 0 {
		h.FailureRate = float64(h.RunsFailed) / float64(h.RunsEnded) * 100
		h.InconclusiveRate = float64(h.RunsInconclusive) / float64(h.RunsEnded) * 100
	}
	if h.Overdue > 0 {
		h.Problems = append(h.Problems, "overdue_work")
	}
	if h.RollbackFailed > 0 {
		h.Problems = append(h.Problems, "rollback_failed")
	}
	// A change held only for review is counted but is not a fault: nothing
	// short of rolling it back would ever clear it.
	if slices.ContainsFunc(jobs, func(job store.Job) bool {
		phase := verificationPhase(job, now)
		return phase == PhaseFailed || phase == PhaseRestoredUnhealthy
	}) {
		h.Problems = append(h.Problems, "unhealthy_changes")
	}
	return h
}

func (s *Server) handleVerificationHealth(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" {
		writeError(w, http.StatusBadRequest, "unknown query parameter")
		return
	}
	_, jobs, ok := s.jobsForVerification(w, r)
	if !ok {
		return
	}
	h := verificationHealth(jobs, s.verificationNow().UTC())
	unavailable := false
	// The runtime still collects from a degraded plugin.
	switch health, err := s.plugins.Health(r.Context(), s.cfg.Verification.MetricsPluginID); {
	case err == nil && health.Status == "degraded":
		h.Problems = append(h.Problems, "metrics_degraded")
	case err != nil || health.Status != "healthy":
		h.Problems, unavailable = append(h.Problems, safety.BlockerMetrics), true
	}
	switch {
	case !s.cfg.Verification.Enabled:
		// Jobs sealed while it was enabled still run, so keep their problems.
		h.Status = "disabled"
	case unavailable:
		h.Status = "unavailable"
	case len(h.Problems) > 0:
		h.Status = "degraded"
	case h.Pending == 0:
		h.Status = "idle"
	default:
		h.Status = "healthy"
	}
	writeJSON(w, http.StatusOK, h)
}
