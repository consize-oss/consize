package api

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/safety"
	"github.com/consize-oss/consize/internal/store"
)

// writeCommandRefusal answers a recover or reconcile that was refused for a
// known reason. The codes match the command reasons on the job.
func writeCommandRefusal(w http.ResponseWriter, err error) bool {
	if errors.Is(err, safety.ErrStoreUnavailable) {
		writeError(w, http.StatusServiceUnavailable, "job store unavailable")
		return true
	}
	status, code, message := http.StatusConflict, "", ""
	switch {
	case err == nil:
		return false
	case errors.Is(err, store.ErrNotFound):
		status, code, message = http.StatusNotFound, "job_not_found", "job not found"
	case errors.Is(err, safety.ErrNotUnresolved):
		code = "not_unresolved"
	case errors.Is(err, store.ErrJobBusy):
		code, message = "worker_busy", "a worker owns the job; reload its current state before retrying"
	case errors.Is(err, store.ErrJobChanged), errors.Is(err, store.ErrLeaseLost):
		code = "job_changed"
	case errors.Is(err, safety.ErrInspectionFailed):
		code, message = "inspection_failed", "the resource's state could not be read; nothing was changed"
	case errors.Is(err, safety.ErrRecoveryUnavailable):
		code = "plugin_unavailable"
	case errors.Is(err, safety.ErrExternalDrift):
		code = "external_drift"
	case errors.Is(err, safety.ErrRecoveryBlocked):
		code = "policy_blocked"
	default:
		return false
	}
	if message == "" {
		message = err.Error()
	}
	writeConflict(w, status, code, message)
	return true
}

var jobStates = []string{"prepared", "applying", "waiting_rollout", "verifying", "rollback_pending", "rolling_back", "rollback_verifying", "verified", "rolled_back", "manual_intervention", "cancelled"}

type jobsPage struct {
	Jobs []store.Job `json:"jobs"`
	// Worker summarizes every job, not only this page.
	Worker     store.WorkerSummary `json:"worker"`
	HasMore    bool                `json:"has_more,omitempty"`
	NextCursor string              `json:"next_cursor,omitempty"`
}

// handleJobs lists every job, as it always has, unless asked for a page.
func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	query := r.URL.Query()
	paged := query.Has("limit") || query.Has("cursor") || query.Has("state")
	var (
		limit  int
		before *store.Job
		state  = query.Get("state")
	)
	if paged {
		n, cursor, err := pageQuery(r, "state")
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		from, ok := jobCursor(cursor)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
		if state != "" && !slices.Contains(jobStates, state) {
			writeError(w, http.StatusBadRequest, "unknown state")
			return
		}
		limit, before = n, from
	}
	_, jobs, ok := s.jobsForVerification(w, r)
	if !ok {
		return
	}
	out := jobsPage{Jobs: jobs, Worker: store.SummarizeJobs(jobs, s.verificationNow().UTC())}
	if paged {
		sorted := slices.Clone(jobs)
		slices.SortFunc(sorted, newestFirst)
		out.Jobs = []store.Job{}
		for _, job := range sorted {
			if before != nil && newestFirst(job, *before) <= 0 || state != "" && job.State != state {
				continue
			}
			if len(out.Jobs) == limit {
				last := out.Jobs[limit-1]
				out.HasMore, out.NextCursor = true, fmt.Sprintf("%d.%d", last.ActionID, last.ID)
				break
			}
			out.Jobs = append(out.Jobs, job)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// jobFromPath loads the job named in the path. A job's ID is the ID the
// recommendation command routes take.
func (s *Server) jobFromPath(w http.ResponseWriter, r *http.Request) (store.Job, bool) {
	w.Header().Set("Cache-Control", "no-store")
	st, ok := s.st.(store.JobStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "job store unavailable")
		return store.Job{}, false
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeConflict(w, http.StatusNotFound, "job_not_found", "job not found")
		return store.Job{}, false
	}
	job, err := st.GetJob(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeConflict(w, http.StatusNotFound, "job_not_found", "job not found")
		return store.Job{}, false
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "job store unavailable")
		return store.Job{}, false
	}
	return job, true
}

// jobDetail is one job with what the caller may do to it now. A client offers
// commands from this list and never works them out from the state.
type jobDetail struct {
	Job    store.Job `json:"job"`
	Phase  string    `json:"phase"`
	Active bool      `json:"active"`
	// CorrelationID finds the job's audit events.
	CorrelationID string                `json:"correlation_id"`
	Commands      []VerificationCommand `json:"commands"`
	// PollAfterSeconds is zero once nothing will change without an operator.
	PollAfterSeconds int `json:"poll_after_seconds"`
}

func (s *Server) handleJob(w http.ResponseWriter, r *http.Request) {
	job, ok := s.jobFromPath(w, r)
	if !ok {
		return
	}
	// The same fallback the store uses when an action has none of its own.
	correlation := fmt.Sprintf("action-%d", job.ActionID)
	action, err := s.st.GetAction(r.Context(), job.ActionID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusServiceUnavailable, "job store unavailable")
		return
	}
	if err == nil && action.CorrelationID != "" {
		correlation = action.CorrelationID
	}
	identity, _ := auth.FromContext(r.Context())
	now := s.verificationNow().UTC()
	unrecoverable := s.controller == nil || s.controller.RecoveryBlocker(job) != nil
	writeJSON(w, http.StatusOK, jobDetail{
		Job: job, Phase: verificationPhase(job, now), Active: jobActive(job), CorrelationID: correlation,
		Commands: verificationCommands(job, now, identity.Can, unrecoverable), PollAfterSeconds: pollAfter(job),
	})
}

// timelineEntry is one recorded event of a job. The plan, parameters
// and provider results stay on the job and are not repeated here.
type timelineEntry struct {
	ID      int64     `json:"id"`
	At      time.Time `json:"at"`
	State   string    `json:"state"`
	Actor   string    `json:"actor"`
	Message string    `json:"message"`
}

type jobTimeline struct {
	JobID      int64           `json:"job_id"`
	Entries    []timelineEntry `json:"entries"`
	HasMore    bool            `json:"has_more"`
	NextCursor string          `json:"next_cursor"`
}

// handleJobTimeline lists a job's history, oldest first, without the worker's
// claims and releases.
func (s *Server) handleJobTimeline(w http.ResponseWriter, r *http.Request) {
	limit, cursor, err := pageQuery(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var after int64
	if cursor != "" {
		if after, err = strconv.ParseInt(cursor, 10, 64); err != nil || after < 1 {
			writeError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
	}
	job, ok := s.jobFromPath(w, r)
	if !ok {
		return
	}
	// jobFromPath has checked that the store keeps jobs. One extra event shows
	// whether there is another page.
	events, err := s.st.(store.JobStore).ListJobTimeline(r.Context(), job.ActionID, after, limit+1)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "job store unavailable")
		return
	}
	out := jobTimeline{JobID: job.ID, Entries: []timelineEntry{}}
	for _, e := range events {
		if len(out.Entries) == limit {
			out.HasMore, out.NextCursor = true, strconv.FormatInt(out.Entries[limit-1].ID, 10)
			break
		}
		// A release is recorded under the job's actor, who need not be the
		// operator that held the job. The audit history names that operator.
		actor := e.Actor
		if strings.HasPrefix(e.Message, "Worker phase attempt finished: operator_") {
			actor = ""
		}
		out.Entries = append(out.Entries, timelineEntry{ID: e.ID, At: e.CreatedAt, State: e.Result, Actor: actor, Message: e.Message})
	}
	writeJSON(w, http.StatusOK, out)
}

// jobHealth reports durable queue state. It cannot prove a worker in another
// process is alive, only that due work is or is not being picked up.
type jobHealth struct {
	// Status is idle, healthy, degraded or unavailable.
	Status   string              `json:"status"`
	Problems []string            `json:"problems"`
	Worker   store.WorkerSummary `json:"worker"`
	// Retrying counts unfinished jobs with a failed attempt in their current
	// step.
	Retrying int `json:"retrying"`
	// Overdue counts unfinished jobs past their deadline, or due and untouched.
	Overdue        int        `json:"overdue"`
	RollbackFailed int        `json:"rollback_failed"`
	OldestPending  *time.Time `json:"oldest_pending_at,omitempty"`
}

func summarizeJobHealth(jobs []store.Job, executable bool, now time.Time) jobHealth {
	h := jobHealth{Problems: []string{}, Worker: store.SummarizeJobs(jobs, now)}
	pending := 0
	for _, job := range jobs {
		if job.State == "manual_intervention" && store.JobOutcome(job) == store.JobRollbackFailed {
			h.RollbackFailed++
		}
		if store.Terminal(job.State) {
			continue
		}
		pending++
		// A waiting job keeps a past NextRun while workers visit it, so due is
		// not the same as stalled.
		if jobOverdue(job, now) {
			h.Overdue++
		}
		if job.Attempts > 0 {
			h.Retrying++
		}
		if p := job.VerificationPlan; p != nil && (h.OldestPending == nil || p.CreatedAt.Before(*h.OldestPending)) {
			h.OldestPending = optionalTime(p.CreatedAt)
		}
	}
	if h.Overdue > 0 {
		h.Problems = append(h.Problems, "overdue_work")
	}
	if h.Worker.ExpiredLeases > 0 {
		h.Problems = append(h.Problems, "expired_leases")
	}
	if h.Worker.ManualAttention > 0 {
		h.Problems = append(h.Problems, "manual_attention")
	}
	if h.RollbackFailed > 0 {
		h.Problems = append(h.Problems, "rollback_failed")
	}
	switch {
	case !executable:
		h.Status = "unavailable"
	case len(h.Problems) > 0:
		h.Status = "degraded"
	case pending == 0:
		h.Status = "idle"
	default:
		h.Status = "healthy"
	}
	return h
}

func (s *Server) handleJobHealth(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" {
		writeError(w, http.StatusBadRequest, "unknown query parameter")
		return
	}
	st, jobs, ok := s.jobsForVerification(w, r)
	if !ok {
		return
	}
	// Execution is refused on a store that would lose jobs on restart.
	writeJSON(w, http.StatusOK, summarizeJobHealth(jobs, s.controller != nil && st.Durable(), s.verificationNow().UTC()))
}
