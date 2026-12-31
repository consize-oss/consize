package preflight

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/pkg/plugin"
)

// Operation states. Only completed carries a report; every other state means
// nothing has been proven about the target.
const (
	OperationRunning     = "running"
	OperationCompleted   = "completed"
	OperationFailed      = "failed"
	OperationCancelled   = "cancelled"
	OperationInterrupted = "interrupted"
)

const (
	operationTimeout = time.Minute
	maxConcurrent    = 4
	recordTimeout    = 5 * time.Second
	// history bounds how far back an operation list reads.
	maxHistoryPages = 20
)

var (
	ErrOperationNotFound = errors.New("preflight operation not found")
	ErrBusy              = errors.New("too many preflight operations are running")
	ErrNotRunning        = errors.New("preflight operation is not running here")
)

// Operation is one asynchronous preflight. Its history lives in the audit
// store, so it survives a restart without a separate table.
type Operation struct {
	ID               string    `json:"id"`
	RecommendationID int64     `json:"recommendation_id,omitempty"`
	ResourceID       string    `json:"resource_id"`
	Mode             string    `json:"mode,omitempty"`
	Actor            string    `json:"actor,omitempty"`
	Stage            string    `json:"stage,omitempty"`
	Status           string    `json:"status"`
	ReasonCode       string    `json:"reason_code,omitempty"`
	RequestedAt      time.Time `json:"requested_at"`
	Report           *Report   `json:"report,omitempty"`
}

// Failure is why checks could not run. Its code is recorded; its cause is not,
// because it may carry provider detail.
type Failure struct {
	Code  string
	Cause error
}

func (f Failure) Error() string { return f.Code }
func (f Failure) Unwrap() error { return f.Cause }

// Prepare plans the change and returns the binding and the checks to run.
type Prepare func(context.Context) (Binding, func(context.Context) ([]plugin.PreflightCheck, error), error)

// Manager runs bounded asynchronous preflight operations.
type Manager struct {
	recorder Recorder
	store    audit.Store
	ttl      time.Duration
	now      func() time.Time
	timeout  time.Duration

	mu      sync.Mutex
	running map[string]*run
	byKey   map[string]string
	slots   chan struct{}
	group   sync.WaitGroup
}

type run struct {
	cancel    context.CancelFunc
	request   Binding
	operation Operation
	// recorded closes once the request is audited, or failed to be; err is
	// only read after that.
	recorded chan struct{}
	err      error
}

// NewManager returns nil when the store cannot keep audit history.
func NewManager(store any, ttl time.Duration) *Manager {
	history, ok := store.(audit.Store)
	if !ok {
		return nil
	}
	return &Manager{recorder: NewRecorder(store), store: history, ttl: ttl, now: time.Now, timeout: operationTimeout, running: map[string]*run{}, byKey: map[string]string{}, slots: make(chan struct{}, maxConcurrent)}
}

// Start records the request and runs it in the background. A request with the
// same key as a running operation returns that operation. The key must cover
// every input the result depends on.
func (m *Manager) Start(ctx context.Context, key string, request Binding, prepare Prepare) (Operation, error) {
	// The lock is never held across store I/O.
	m.mu.Lock()
	if id, ok := m.byKey[key]; ok {
		existing := m.running[id]
		m.mu.Unlock()
		select {
		case <-existing.recorded:
			return existing.operation, existing.err
		case <-ctx.Done():
			return Operation{}, ctx.Err()
		}
	}
	select {
	case m.slots <- struct{}{}:
	default:
		m.mu.Unlock()
		return Operation{}, ErrBusy
	}
	request.ID = newID()
	background, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.timeout)
	started := &run{cancel: cancel, request: request, recorded: make(chan struct{}), operation: Operation{ID: request.ID, RecommendationID: request.RecommendationID, ResourceID: request.ResourceID, Mode: request.Mode, Actor: request.Actor, Stage: request.Stage, Status: OperationRunning, RequestedAt: m.now().UTC()}}
	m.running[request.ID], m.byKey[key] = started, request.ID
	m.group.Add(1)
	m.mu.Unlock()

	finish := func() {
		cancel()
		m.mu.Lock()
		delete(m.running, request.ID)
		delete(m.byKey, key)
		m.mu.Unlock()
		<-m.slots
		m.group.Done()
	}
	record, done := context.WithTimeout(ctx, recordTimeout)
	defer done()
	started.err = m.recorder.append(record, request, request.ID, "requested", audit.ResultRequested, audit.SeverityInfo, "preflight_requested", "Preflight requested", map[string]any{"operation": request.Stage, "mode": request.Mode})
	close(started.recorded)
	if started.err != nil {
		finish()
		return Operation{}, started.err
	}
	go func() {
		defer finish()
		m.execute(background, request, prepare)
	}()
	return started.operation, nil
}

func (m *Manager) execute(ctx context.Context, request Binding, prepare Prepare) {
	binding, checks, err := prepare(ctx)
	if err == nil {
		binding.ID = request.ID
		_, err = m.recorder.Run(ctx, binding, m.ttl, m.now, checks)
		if err == nil {
			return
		}
	}
	reason := "preflight_failed"
	var failure Failure
	if errors.As(err, &failure) {
		reason = failure.Code
	}
	event := "failed"
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		event, reason = "cancelled", "preflight_cancelled"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		reason = "preflight_timeout"
	}
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	// Run may already have recorded "failed" under this key; the specific
	// reason is kept under its own.
	_ = m.recorder.append(recordCtx, request, request.ID, "operation."+event, audit.ResultFailed, audit.SeverityWarning, reason, "Preflight did not complete", map[string]any{"operation": request.Stage, "mode": request.Mode, "error_code": reason})
}

// Cancel stops a running operation and records who asked. The cluster was never
// changed, so cancelling is always safe.
func (m *Manager) Cancel(ctx context.Context, id, actor string) error {
	m.mu.Lock()
	running, ok := m.running[id]
	m.mu.Unlock()
	if !ok {
		return ErrNotRunning
	}
	request := running.request
	request.Actor = actor
	record, done := context.WithTimeout(ctx, recordTimeout)
	defer done()
	err := m.recorder.append(record, request, id, "cancel_requested", audit.ResultRequested, audit.SeverityInfo, "preflight_cancel_requested", "Preflight cancellation requested", map[string]any{"operation": request.Stage, "mode": request.Mode})
	// Cancel even if the audit store is unwell: stopping reads is the safe side.
	running.cancel()
	if err != nil && !strings.Contains(err.Error(), "idempotency key reused") {
		return err
	}
	return nil
}

// Wait blocks until the operations started here have finished.
func (m *Manager) Wait() { m.group.Wait() }

var errHistoryTooLong = errors.New("preflight history exceeds the readable limit")

func (m *Manager) events(ctx context.Context, workflowID string, from time.Time) ([]audit.Event, error) {
	query := audit.Query{Family: string(audit.FamilyPreflight), WorkflowID: workflowID, From: from, Limit: 500}
	var out []audit.Event
	for page := 0; page < maxHistoryPages; page++ {
		result, err := m.store.QueryAuditEvents(ctx, query)
		if err != nil {
			return nil, err
		}
		out = append(out, result.Events...)
		if result.NextCursor == "" {
			return out, nil
		}
		query.After = result.NextCursor
	}
	// Reading on would silently present an old result as the newest.
	return nil, errHistoryTooLong
}

// historyWindows are tried in turn. The store reads oldest first, so a long
// history is narrowed to recent events. The last window is longer than any
// report stays valid.
var historyWindows = []time.Duration{0, 24 * time.Hour, time.Hour, 15 * time.Minute}

// Get returns one operation.
func (m *Manager) Get(ctx context.Context, id string) (Operation, error) {
	// Workflow queries also match plugin and policy IDs.
	if !strings.HasPrefix(id, "preflight-") {
		return Operation{}, ErrOperationNotFound
	}
	// Liveness is read first: a run that ends in between has already written
	// its outcome.
	m.mu.Lock()
	_, live := m.running[id]
	m.mu.Unlock()
	events, err := m.events(ctx, id, time.Time{})
	if err != nil {
		return Operation{}, err
	}
	var own []audit.Event
	for _, e := range events {
		if e.Workflow.PreflightID == id {
			own = append(own, e)
		}
	}
	if len(own) == 0 {
		return Operation{}, ErrOperationNotFound
	}
	return m.fold(id, own, live), nil
}

// List returns a recommendation's operations and reports, newest first.
// truncated reports that only recent ones could be read.
func (m *Manager) List(ctx context.Context, recommendationID int64) (operations []Operation, truncated bool, err error) {
	want := fmt.Sprint(recommendationID)
	m.mu.Lock()
	live := map[string]bool{}
	for id := range m.running {
		live[id] = true
	}
	m.mu.Unlock()
	var events []audit.Event
	for _, window := range historyWindows {
		var from time.Time
		if window > 0 {
			from, truncated = m.now().Add(-window), true
		}
		events, err = m.events(ctx, want, from)
		if !errors.Is(err, errHistoryTooLong) {
			break
		}
	}
	if err != nil {
		return nil, false, err
	}
	grouped := map[string][]audit.Event{}
	for _, e := range events {
		// Action and recommendation IDs share a number space.
		if e.Workflow.RecommendationID == want && e.Workflow.PreflightID != "" {
			grouped[e.Workflow.PreflightID] = append(grouped[e.Workflow.PreflightID], e)
		}
	}
	operations = []Operation{}
	for id, own := range grouped {
		// A narrowed window can keep only a later note about an older run.
		if !slices.ContainsFunc(own, outcomeOrStart) {
			continue
		}
		operation := m.fold(id, own, live[id])
		// Older runs recorded their start under an ID of its own.
		if strings.HasPrefix(id, "preflight-run-") && operation.Status != OperationFailed {
			continue
		}
		operations = append(operations, operation)
	}
	sort.Slice(operations, func(i, j int) bool {
		if operations[i].RequestedAt.Equal(operations[j].RequestedAt) {
			return operations[i].ID > operations[j].ID
		}
		return operations[i].RequestedAt.After(operations[j].RequestedAt)
	})
	return operations, truncated, nil
}

func outcomeOrStart(e audit.Event) bool {
	switch e.Type {
	case "preflight.requested", "preflight.started", "preflight.passed", "preflight.blocked", "preflight.failed":
		return true
	}
	return false
}

func requested(events []audit.Event) bool {
	for _, e := range events {
		if e.Type == "preflight.requested" {
			return true
		}
	}
	return false
}

func (m *Manager) fold(id string, events []audit.Event, live bool) Operation {
	first := events[0]
	for _, e := range events {
		if e.Type == "preflight.requested" || first.Type != "preflight.requested" && e.RecordedAt.Before(first.RecordedAt) {
			first = e
		}
	}
	o := Operation{ID: id, RequestedAt: first.RecordedAt, Actor: first.Actor.ID}
	if first.Resource != nil {
		o.ResourceID = first.Resource.ID
	}
	_, _ = fmt.Sscan(first.Workflow.RecommendationID, &o.RecommendationID)
	checksFailed := ""
	for _, e := range events {
		if stage, ok := e.Details["operation"].(string); ok {
			o.Stage = stage
		}
		if mode, ok := e.Details["mode"].(string); ok {
			o.Mode = mode
		}
		switch e.Type {
		case "preflight.passed", "preflight.blocked":
			if report, ok := decodeReport(e.Details["decision"]); ok {
				o.Report = &report
			}
		case "preflight.failed":
			checksFailed = e.ReasonCode
		case "preflight.operation.failed":
			o.Status, o.ReasonCode = OperationFailed, e.ReasonCode
		case "preflight.operation.cancelled":
			o.Status, o.ReasonCode = OperationCancelled, e.ReasonCode
		}
	}
	switch {
	case o.Report != nil:
		o.Status, o.ReasonCode = OperationCompleted, ""
	case o.Status != "":
	// An operation records why right after its checks fail; until then its
	// outcome is not settled.
	case checksFailed != "" && !(requested(events) && (live || m.now().Sub(o.RequestedAt) < m.timeout)):
		o.Status, o.ReasonCode = OperationFailed, checksFailed
	case live || m.now().Sub(o.RequestedAt) < m.timeout:
		// Another replica may be running it.
		o.Status = OperationRunning
	default:
		o.Status, o.ReasonCode = OperationInterrupted, "preflight_interrupted"
	}
	return o
}

func decodeReport(value any) (Report, bool) {
	var r Report
	data, err := json.Marshal(value)
	if err != nil || json.Unmarshal(data, &r) != nil || r.ID == "" || r.Status == "" || r.ExpiresAt.IsZero() {
		return Report{}, false
	}
	return r, true
}
