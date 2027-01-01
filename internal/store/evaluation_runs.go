package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/jackc/pgx/v5"
)

// Evaluation run states. A partial run finished with at least one failed resource.
const (
	EvaluationPending   = "pending"
	EvaluationRunning   = "running"
	EvaluationSucceeded = "succeeded"
	EvaluationPartial   = "partial"
	EvaluationFailed    = "failed"

	// MaxEvaluationResources bounds one run.
	MaxEvaluationResources = 500
	maxEvaluationAttempts  = 5
)

// Per-resource outcomes.
const (
	OutcomeRecommended  = "recommended"
	OutcomeUnchanged    = "unchanged"
	OutcomeNoChange     = "no_change"
	OutcomeBlocked      = "blocked"
	OutcomeInsufficient = "insufficient_evidence"
	OutcomeFailed       = "failed"
)

var (
	ErrEvaluationBusy    = errors.New("an equivalent evaluation run is already active")
	ErrEvaluationInvalid = errors.New("invalid evaluation run")
)

// EvaluationItem is what one run concluded about one resource.
type EvaluationItem struct {
	ResourceID        string    `json:"resource_id"`
	Outcome           string    `json:"outcome"`
	Codes             []string  `json:"codes"`
	RecommendationIDs []int64   `json:"recommendation_ids"`
	FinishedAt        time.Time `json:"finished_at"`
}

// EvaluationRun is a durable recommendation operation. It never changes
// infrastructure.
type EvaluationRun struct {
	ID       string `json:"id"`
	Trigger  string `json:"trigger"`
	Actor    string `json:"actor"`
	ScopeKey string `json:"scope_key"`
	// Targeted is false when the run selected every eligible resource.
	Targeted    bool              `json:"targeted"`
	ResourceIDs []string          `json:"resource_ids"`
	Truncated   bool              `json:"truncated"`
	Versions    map[string]string `json:"versions"`
	State       string            `json:"state"`
	Attempts    int               `json:"attempts"`
	Items       []EvaluationItem  `json:"items"`
	Counts      map[string]int    `json:"counts"`
	Lease       *JobLease         `json:"lease,omitempty"`
	Fence       uint64            `json:"fence"`
	ErrorCode   string            `json:"error_code,omitempty"`
	RequestedAt time.Time         `json:"requested_at"`
	CreatedAt   time.Time         `json:"created_at"`
	UpdatedAt   time.Time         `json:"updated_at"`
	StartedAt   time.Time         `json:"started_at,omitzero"`
	FinishedAt  time.Time         `json:"finished_at,omitzero"`
}

type EvaluationRunStore interface {
	// EnqueueEvaluation returns the active equivalent run with ErrEvaluationBusy.
	EnqueueEvaluation(context.Context, EvaluationRun) (EvaluationRun, error)
	GetEvaluationRun(context.Context, string) (EvaluationRun, error)
	// ListEvaluationRuns lists newest first, or oldest due work when due is set.
	ListEvaluationRuns(ctx context.Context, due bool, limit int) ([]EvaluationRun, error)
	ClaimEvaluation(ctx context.Context, id, owner string, ttl time.Duration) (EvaluationRun, error)
	// SaveEvaluation stores progress or completion for the lease holder and
	// extends the lease while the run is still running.
	SaveEvaluation(ctx context.Context, run EvaluationRun, ttl time.Duration) (EvaluationRun, error)
}

func EvaluationTerminal(state string) bool {
	return state == EvaluationSucceeded || state == EvaluationPartial || state == EvaluationFailed
}

// EvaluationScopeKey makes runs over the same selection equivalent.
func EvaluationScopeKey(targeted bool, resourceIDs []string) string {
	if !targeted {
		return "all"
	}
	ids := slices.Clone(resourceIDs)
	slices.Sort(ids)
	sum := sha256.Sum256([]byte(strings.Join(ids, "\x00")))
	return hex.EncodeToString(sum[:])
}

func prepareEvaluation(r EvaluationRun, now time.Time) (EvaluationRun, error) {
	if r.Actor == "" || len(r.Actor) > 256 || (r.Trigger != "manual" && r.Trigger != "scheduled") ||
		r.RequestedAt.IsZero() || len(r.ResourceIDs) > MaxEvaluationResources || (r.Targeted && len(r.ResourceIDs) == 0) {
		return EvaluationRun{}, ErrEvaluationInvalid
	}
	r.ResourceIDs = append([]string{}, r.ResourceIDs...)
	slices.Sort(r.ResourceIDs)
	r.ResourceIDs = slices.Compact(r.ResourceIDs)
	for _, id := range r.ResourceIDs {
		if id == "" || len(id) > 1024 {
			return EvaluationRun{}, ErrEvaluationInvalid
		}
	}
	r.ScopeKey = EvaluationScopeKey(r.Targeted, r.ResourceIDs)
	sum := sha256.Sum256([]byte(r.ScopeKey + "\x00" + r.RequestedAt.UTC().Format(time.RFC3339Nano)))
	r.ID = hex.EncodeToString(sum[:])
	r.State, r.Attempts, r.Fence, r.Lease, r.ErrorCode = EvaluationPending, 0, 0, nil, ""
	r.Items, r.Counts = []EvaluationItem{}, map[string]int{}
	r.CreatedAt, r.UpdatedAt = now, now
	r.StartedAt, r.FinishedAt = time.Time{}, time.Time{}
	return r, nil
}

// claimEvaluation takes a pending run or one whose worker stopped. Items already
// recorded are kept, so a resumed run only evaluates what is left.
func claimEvaluation(r EvaluationRun, owner string, ttl time.Duration, now time.Time) (EvaluationRun, error) {
	if err := validateLeaseOptions(owner, ttl); err != nil {
		return EvaluationRun{}, err
	}
	if EvaluationTerminal(r.State) {
		return EvaluationRun{}, ErrJobChanged
	}
	if r.Lease != nil && now.Before(r.Lease.Until) {
		return EvaluationRun{}, ErrJobBusy
	}
	r.UpdatedAt = now
	if r.Attempts >= maxEvaluationAttempts {
		r.State, r.ErrorCode, r.Lease, r.FinishedAt = EvaluationFailed, "attempts_exhausted", nil, now
		return r, nil
	}
	r.Attempts++
	r.Fence++
	r.State = EvaluationRunning
	r.Lease = &JobLease{Owner: owner, Epoch: r.Fence, Until: now.Add(ttl)}
	if r.StartedAt.IsZero() {
		r.StartedAt = now
	}
	return r, nil
}

// saveEvaluation applies the worker's progress to the stored run. Identity and
// selection never change after enqueue.
func saveEvaluation(stored, next EvaluationRun, ttl time.Duration, now time.Time) (EvaluationRun, error) {
	if stored.State != EvaluationRunning || stored.Lease == nil || next.Lease == nil ||
		stored.Lease.Owner != next.Lease.Owner || stored.Lease.Epoch != next.Lease.Epoch || !now.Before(stored.Lease.Until) {
		return EvaluationRun{}, ErrLeaseLost
	}
	if len(next.Items) > len(stored.ResourceIDs) || (next.State != EvaluationRunning && !EvaluationTerminal(next.State)) {
		return EvaluationRun{}, ErrEvaluationInvalid
	}
	out := stored
	out.Items, out.Counts, out.State, out.ErrorCode, out.UpdatedAt = next.Items, next.Counts, next.State, next.ErrorCode, now
	if EvaluationTerminal(out.State) {
		out.Lease, out.FinishedAt = nil, now
	} else {
		lease := *stored.Lease
		lease.Until = now.Add(ttl)
		out.Lease = &lease
	}
	return out, nil
}

// evaluationEvent records state changes only; progress saves are not audited.
func evaluationEvent(r EvaluationRun) audit.Event {
	id := fmt.Sprintf("evaluation-%s-%d-%s", r.ID, r.Fence, r.State)
	result, severity := audit.ResultPending, audit.SeverityInfo
	switch r.State {
	case EvaluationSucceeded:
		result = audit.ResultSucceeded
	case EvaluationPartial, EvaluationFailed:
		result, severity = audit.ResultFailed, audit.SeverityError
	}
	actorType := "user"
	if r.Trigger == "scheduled" {
		actorType = "service"
	}
	return audit.Event{ID: id, IdempotencyKey: id, Type: "recommendation.evaluation." + r.State, Family: audit.FamilyRecommendation, Kind: audit.KindObservation,
		SchemaVersion: audit.SchemaVersion, Timestamp: r.UpdatedAt, RecordedAt: r.UpdatedAt, Actor: audit.Actor{Type: actorType, ID: r.Actor},
		Source: "recommendation-evaluation", CorrelationID: r.ID, Result: result, Severity: severity, Visibility: audit.VisibilitySummary,
		ReasonCode: "evaluation_" + r.State, Summary: "Recommendation evaluation " + r.State,
		Details: map[string]any{"operation_id": r.ID, "status": r.State, "attempt": r.Attempts}}
}

func validateStoredEvaluation(r EvaluationRun) error {
	if r.ID == "" || r.ScopeKey != EvaluationScopeKey(r.Targeted, r.ResourceIDs) || len(r.ResourceIDs) > MaxEvaluationResources ||
		len(r.Items) > len(r.ResourceIDs) || r.CreatedAt.IsZero() || r.Actor == "" ||
		(r.State != EvaluationPending && r.State != EvaluationRunning && !EvaluationTerminal(r.State)) {
		return ErrEvaluationInvalid
	}
	return nil
}

// writeEvaluationLocked stores a run, with an audit event when its state or
// owner changed.
func (m *Memory) writeEvaluationLocked(r EvaluationRun) (EvaluationRun, error) {
	prior, existed := m.evaluationRuns[r.ID]
	events := []audit.Event{}
	if !existed || prior.State != r.State || prior.Fence != r.Fence {
		event := evaluationEvent(r)
		if err := event.Validate(); err != nil {
			return EvaluationRun{}, err
		}
		events = append(events, event)
		m.recordRecommendationLocked(event)
	}
	m.evaluationRuns[r.ID] = clone(r)
	if err := m.persistLocked(); err != nil {
		if existed {
			m.evaluationRuns[r.ID] = prior
		} else {
			delete(m.evaluationRuns, r.ID)
		}
		m.forgetAuditLocked(events)
		return EvaluationRun{}, err
	}
	return clone(r), nil
}

func (m *Memory) lockEvaluations(ctx context.Context) error {
	m.mu.Lock()
	if err := errors.Join(ctx.Err(), m.poison); err != nil {
		m.mu.Unlock()
		return err
	}
	return nil
}

func (m *Memory) EnqueueEvaluation(ctx context.Context, r EvaluationRun) (EvaluationRun, error) {
	if err := m.lockEvaluations(ctx); err != nil {
		return EvaluationRun{}, err
	}
	defer m.mu.Unlock()
	r, err := prepareEvaluation(r, m.now().UTC())
	if err != nil {
		return EvaluationRun{}, err
	}
	if prior, ok := m.evaluationRuns[r.ID]; ok {
		return clone(prior), nil
	}
	for _, prior := range m.evaluationRuns {
		if prior.ScopeKey == r.ScopeKey && !EvaluationTerminal(prior.State) {
			return clone(prior), ErrEvaluationBusy
		}
	}
	return m.writeEvaluationLocked(r)
}

func (m *Memory) GetEvaluationRun(ctx context.Context, id string) (EvaluationRun, error) {
	if err := m.lockEvaluations(ctx); err != nil {
		return EvaluationRun{}, err
	}
	defer m.mu.Unlock()
	r, ok := m.evaluationRuns[id]
	if !ok {
		return EvaluationRun{}, ErrNotFound
	}
	return clone(r), nil
}

func (m *Memory) ListEvaluationRuns(ctx context.Context, due bool, limit int) ([]EvaluationRun, error) {
	if err := m.lockEvaluations(ctx); err != nil {
		return nil, err
	}
	defer m.mu.Unlock()
	now := m.now().UTC()
	out := []EvaluationRun{}
	for _, r := range m.evaluationRuns {
		if !due || !EvaluationTerminal(r.State) && (r.Lease == nil || !now.Before(r.Lease.Until)) {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt) == due
		}
		return out[i].ID < out[j].ID
	})
	return clone(out[:min(len(out), collectionLimit(limit))]), nil
}

func (m *Memory) ClaimEvaluation(ctx context.Context, id, owner string, ttl time.Duration) (EvaluationRun, error) {
	if err := m.lockEvaluations(ctx); err != nil {
		return EvaluationRun{}, err
	}
	defer m.mu.Unlock()
	r, ok := m.evaluationRuns[id]
	if !ok {
		return EvaluationRun{}, ErrNotFound
	}
	r, err := claimEvaluation(clone(r), owner, ttl, m.now().UTC())
	if err != nil {
		return EvaluationRun{}, err
	}
	return m.writeEvaluationLocked(r)
}

func (m *Memory) SaveEvaluation(ctx context.Context, next EvaluationRun, ttl time.Duration) (EvaluationRun, error) {
	if err := m.lockEvaluations(ctx); err != nil {
		return EvaluationRun{}, err
	}
	defer m.mu.Unlock()
	stored, ok := m.evaluationRuns[next.ID]
	if !ok {
		return EvaluationRun{}, ErrNotFound
	}
	out, err := saveEvaluation(clone(stored), next, ttl, m.now().UTC())
	if err != nil {
		return EvaluationRun{}, err
	}
	return m.writeEvaluationLocked(out)
}

func (p *Postgres) EnqueueEvaluation(ctx context.Context, r EvaluationRun) (EvaluationRun, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return EvaluationRun{}, err
	}
	defer tx.Rollback(ctx)
	if r, err = prepareEvaluation(r, p.now().UTC()); err != nil {
		return EvaluationRun{}, err
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,24))`, r.ScopeKey); err != nil {
		return EvaluationRun{}, err
	}
	prior, err := getJSONTx[EvaluationRun](ctx, tx, nil, `SELECT payload FROM evaluation_runs WHERE id=$1 OR (scope_key=$2 AND state IN ('pending','running')) ORDER BY (id=$1) DESC LIMIT 1`, r.ID, r.ScopeKey)
	if err == nil {
		if prior.ID == r.ID {
			return prior, nil
		}
		return prior, ErrEvaluationBusy
	}
	if !errors.Is(err, ErrNotFound) {
		return EvaluationRun{}, err
	}
	raw, err := marshal(r)
	if err != nil {
		return EvaluationRun{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO evaluation_runs(id,scope_key,state,next_run,created_at,payload) VALUES($1,$2,$3,$4,$5,$6)`, r.ID, r.ScopeKey, r.State, r.CreatedAt, r.CreatedAt, raw); err != nil {
		return EvaluationRun{}, err
	}
	if err = insertAuditEvent(ctx, tx, evaluationEvent(r)); err != nil {
		return EvaluationRun{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return EvaluationRun{}, err
	}
	return r, nil
}

func (p *Postgres) GetEvaluationRun(ctx context.Context, id string) (EvaluationRun, error) {
	return getJSON[EvaluationRun](ctx, p.pool, `SELECT payload FROM evaluation_runs WHERE id=$1`, id)
}

func (p *Postgres) ListEvaluationRuns(ctx context.Context, due bool, limit int) ([]EvaluationRun, error) {
	// next_run holds the lease expiry while a run is owned.
	rows, err := p.pool.Query(ctx, `SELECT payload FROM evaluation_runs WHERE NOT $1 OR (state IN ('pending','running') AND next_run<=$2)
		ORDER BY CASE WHEN $1 THEN created_at END ASC, CASE WHEN NOT $1 THEN created_at END DESC, id LIMIT $3`, due, p.now().UTC(), collectionLimit(limit))
	if err != nil {
		return nil, err
	}
	raws, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
	if err != nil {
		return nil, err
	}
	out := []EvaluationRun{}
	for _, raw := range raws {
		r, err := decode[EvaluationRun](raw)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// changeEvaluation applies mutate under the row lock.
func (p *Postgres) changeEvaluation(ctx context.Context, id string, mutate func(EvaluationRun) (EvaluationRun, error)) (EvaluationRun, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return EvaluationRun{}, err
	}
	defer tx.Rollback(ctx)
	stored, err := getJSONTx[EvaluationRun](ctx, tx, nil, `SELECT payload FROM evaluation_runs WHERE id=$1 FOR UPDATE`, id)
	if err != nil {
		return EvaluationRun{}, err
	}
	state, fence := stored.State, stored.Fence
	r, err := mutate(stored)
	if err != nil {
		return EvaluationRun{}, err
	}
	raw, err := marshal(r)
	if err != nil {
		return EvaluationRun{}, err
	}
	next := r.UpdatedAt
	if r.Lease != nil {
		next = r.Lease.Until
	}
	if _, err = tx.Exec(ctx, `UPDATE evaluation_runs SET state=$2,next_run=$3,payload=$4 WHERE id=$1`, id, r.State, next, raw); err != nil {
		return EvaluationRun{}, err
	}
	if r.State != state || r.Fence != fence {
		if err = insertAuditEvent(ctx, tx, evaluationEvent(r)); err != nil {
			return EvaluationRun{}, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return EvaluationRun{}, err
	}
	return r, nil
}

func (p *Postgres) ClaimEvaluation(ctx context.Context, id, owner string, ttl time.Duration) (EvaluationRun, error) {
	return p.changeEvaluation(ctx, id, func(r EvaluationRun) (EvaluationRun, error) {
		return claimEvaluation(r, owner, ttl, p.now().UTC())
	})
}

func (p *Postgres) SaveEvaluation(ctx context.Context, next EvaluationRun, ttl time.Duration) (EvaluationRun, error) {
	return p.changeEvaluation(ctx, next.ID, func(stored EvaluationRun) (EvaluationRun, error) {
		return saveEvaluation(stored, next, ttl, p.now().UTC())
	})
}
