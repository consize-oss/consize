package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/consize-oss/consize/internal/verification"
	"github.com/consize-oss/consize/pkg/plugin"
)

const (
	// MaxVerificationAttempts bounds the attempts kept for one job. History is
	// never trimmed: reaching the bound is an error the worker escalates.
	MaxVerificationAttempts = 5000
	maxAttemptBytes         = 1 << 20
	maxAttemptPage          = 1000
)

var (
	// ErrAttemptExists reports that the slot already has an attempt. The first
	// write wins; a later write for the same slot changes nothing.
	ErrAttemptExists = errors.New("a verification attempt is already recorded for this slot")
	ErrAttemptLimit  = errors.New("the verification attempt limit for this job was reached")
)

// VerificationAttempt is one observation of a verification run: what was
// collected, how it was judged and whether it counted. Attempts are append-only.
type VerificationAttempt struct {
	JobID         int64                    `json:"job_id"`
	ActionID      int64                    `json:"action_id"`
	RunID         string                   `json:"run_id"`
	RunAttempt    int                      `json:"run_attempt"`
	Slot          int64                    `json:"slot"`
	PlanDigest    string                   `json:"plan_digest"`
	WorkerEpoch   uint64                   `json:"worker_epoch"`
	CollectedAt   time.Time                `json:"collected_at"`
	RecordedAt    time.Time                `json:"recorded_at"`
	Collection    string                   `json:"collection"`
	Outcome       verification.Outcome     `json:"outcome"`
	Counted       bool                     `json:"counted"`
	Note          string                   `json:"note,omitempty"`
	QueryVersions map[string]string        `json:"query_versions,omitempty"`
	Evaluation    *verification.Evaluation `json:"evaluation,omitempty"`
	Evidence      *plugin.MetricsSnapshot  `json:"evidence,omitempty"`
}

// AttemptKey identifies an attempt within a job.
type AttemptKey struct {
	RunAttempt int
	Slot       int64
}

// VerificationAttemptQuery pages through a job's attempts in run and slot order.
type VerificationAttemptQuery struct {
	JobID int64
	// RunAttempt restricts the list to one run when it is above zero.
	RunAttempt int
	// After resumes after a key returned earlier.
	After *AttemptKey
	Limit int
}

// VerificationAttemptStore records attempts atomically with the job update that
// accounts for them.
type VerificationAttemptStore interface {
	// RecordVerificationAttempt saves the job (which must be owned, at the
	// current version and in its current state) together with the attempt in one
	// transaction. It writes no action event or audit record: an observation is
	// not a workflow transition. It returns ErrAttemptExists and changes
	// nothing when the slot already holds an attempt.
	RecordVerificationAttempt(context.Context, Job, VerificationAttempt) (Job, error)
	ListVerificationAttempts(context.Context, VerificationAttemptQuery) ([]VerificationAttempt, error)
}

func validateAttemptFor(job Job, a VerificationAttempt) error {
	plan, run := job.VerificationPlan, job.VerificationRun
	switch {
	case plan == nil || run == nil:
		return errors.New("verification attempt requires a plan and a run")
	case a.JobID != job.ID || a.ActionID != job.ActionID:
		return errors.New("verification attempt belongs to a different job")
	case a.RunID != run.ID || a.RunAttempt != run.Attempt || a.PlanDigest != plan.Digest || run.PlanDigest != plan.Digest:
		return errors.New("verification attempt is not bound to the job's plan and run")
	case job.Lease == nil || a.WorkerEpoch != job.Lease.Epoch:
		return errors.New("verification attempt must carry the recording worker's fencing token")
	case a.CollectedAt.IsZero():
		return errors.New("verification attempt requires its collection time")
	case !verification.ValidCollectionStatus(a.Collection) || !a.Outcome.Valid():
		return errors.New("verification attempt has an unknown collection status or outcome")
	}
	slot, ok := run.Slot(a.CollectedAt)
	if !ok || slot != a.Slot {
		return errors.New("verification attempt slot does not match its collection time")
	}
	if a.Collection == verification.CollectionValid {
		if a.Evaluation == nil || a.Evaluation.PlanDigest != plan.Digest || a.Evaluation.Outcome != a.Outcome {
			return errors.New("a valid collection must carry the evaluation that produced its outcome")
		}
	} else {
		if a.Evaluation != nil {
			return errors.New("a failed collection cannot carry an evaluation")
		}
		if a.Outcome != verification.OutcomeUnavailable && a.Outcome != verification.OutcomeInconclusive {
			return errors.New("a failed collection is unavailable or inconclusive, never a pass or failure")
		}
	}
	raw, err := json.Marshal(a)
	if err != nil {
		return fmt.Errorf("verification attempt is not serializable: %w", err)
	}
	if len(raw) > maxAttemptBytes {
		return errors.New("verification attempt is too large")
	}
	return nil
}

func attemptPageLimit(n int) int {
	if n <= 0 || n > maxAttemptPage {
		return 100
	}
	return n
}

func attemptAfter(a VerificationAttempt, k *AttemptKey) bool {
	return k == nil || a.RunAttempt > k.RunAttempt || a.RunAttempt == k.RunAttempt && a.Slot > k.Slot
}

func (m *Memory) RecordVerificationAttempt(ctx context.Context, candidate Job, a VerificationAttempt) (Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Job{}, err
	}
	if m.poison != nil {
		return Job{}, m.poison
	}
	existing, ok := m.jobs[candidate.ID]
	if !ok {
		return Job{}, ErrNotFound
	}
	if candidate.State != existing.State {
		return Job{}, errors.New("recording an attempt cannot change the job state")
	}
	if candidate.ID != existing.ID || candidate.ActionID != existing.ActionID || candidate.RecommendationID != existing.RecommendationID || candidate.Resource.ID != existing.Resource.ID {
		return Job{}, errors.New("immutable job identity cannot be changed")
	}
	now := m.now().UTC()
	if err := validateJobWrite(existing, candidate, now); err != nil {
		return Job{}, err
	}
	if err := validateAttemptFor(candidate, a); err != nil {
		return Job{}, err
	}
	stored := m.attempts[candidate.ID]
	for _, prior := range stored {
		if prior.RunAttempt == a.RunAttempt && prior.Slot == a.Slot {
			return Job{}, ErrAttemptExists
		}
	}
	if len(stored) >= MaxVerificationAttempts {
		return Job{}, ErrAttemptLimit
	}
	preserveWorkerFields(&candidate, existing)
	candidate.Version = existing.Version + 1
	candidate.UpdatedAt = now
	a.RecordedAt = now
	m.jobs[candidate.ID] = clone(candidate)
	m.attempts[candidate.ID] = append(stored, clone(a))
	return clone(candidate), m.persistLocked()
}

func (m *Memory) ListVerificationAttempts(ctx context.Context, q VerificationAttemptQuery) ([]VerificationAttempt, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.poison != nil {
		return nil, m.poison
	}
	if _, ok := m.jobs[q.JobID]; !ok {
		return nil, ErrNotFound
	}
	limit := attemptPageLimit(q.Limit)
	out := []VerificationAttempt{}
	for _, a := range m.attempts[q.JobID] {
		if q.RunAttempt > 0 && a.RunAttempt != q.RunAttempt || !attemptAfter(a, q.After) {
			continue
		}
		out = append(out, clone(a))
	}
	sortAttempts(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func sortAttempts(list []VerificationAttempt) {
	sort.Slice(list, func(i, j int) bool {
		if list[i].RunAttempt != list[j].RunAttempt {
			return list[i].RunAttempt < list[j].RunAttempt
		}
		return list[i].Slot < list[j].Slot
	})
}
