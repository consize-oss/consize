package preflight

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/pkg/plugin"
)

// history is the part of an audit store the manager uses. The real stores are
// exercised through the API tests; importing them here would be a cycle.
type history struct {
	audit.Store
	mu     sync.Mutex
	events []audit.Event
}

func (h *history) AppendAuditEvent(_ context.Context, e audit.Event) (audit.Event, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e.RecordedAt = time.Now()
	h.events = append(h.events, e)
	return e, nil
}

func (h *history) QueryAuditEvents(_ context.Context, q audit.Query) (audit.Page, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	events := slices.DeleteFunc(slices.Clone(h.events), func(e audit.Event) bool {
		return e.Workflow.PreflightID != q.WorkflowID && e.Workflow.RecommendationID != q.WorkflowID
	})
	return audit.Page{Events: events}, nil
}

func manager(t *testing.T) (*Manager, Binding) {
	t.Helper()
	return NewManager(&history{}, time.Minute), Binding{RecommendationID: 7, ResourceID: "r", Mode: "dry_run", Actor: "op", Stage: StageDryRun}
}

// blocked waits for cancellation or release.
func blocked(release <-chan struct{}) Prepare {
	return func(context.Context) (Binding, func(context.Context) ([]plugin.PreflightCheck, error), error) {
		return Binding{RecommendationID: 7, ResourceID: "r", Mode: "dry_run", Actor: "op", Stage: StageDryRun}, func(ctx context.Context) ([]plugin.PreflightCheck, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
				return []plugin.PreflightCheck{{ID: "workload", Status: plugin.CheckPassed}}, nil
			}
		}, nil
	}
}

func finished(t *testing.T, m *Manager, id string) Operation {
	t.Helper()
	m.Wait()
	o, err := m.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestOperationsAreBoundedDeduplicatedAndCancellable(t *testing.T) {
	m, request := manager(t)
	ctx := context.Background()
	release := make(chan struct{})
	var first Operation
	for i := range maxConcurrent {
		o, err := m.Start(ctx, fmt.Sprint(i), request, blocked(release))
		if err != nil || o.Status != OperationRunning {
			t.Fatal(o, err)
		}
		if i == 0 {
			first = o
		}
	}
	if again, err := m.Start(ctx, "0", request, blocked(release)); err != nil || again.ID != first.ID {
		t.Fatal("duplicate started another run", again, err)
	}
	if _, err := m.Start(ctx, "extra", request, blocked(release)); !errors.Is(err, ErrBusy) {
		t.Fatal("unbounded", err)
	}
	// The caller going away does not stop the run; an explicit cancel does.
	if err := m.Cancel(ctx, first.ID, "other"); err != nil {
		t.Fatal(err)
	}
	// Release the others only once the cancelled run has ended, so its checks
	// cannot pick the release instead.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		m.mu.Lock()
		_, running := m.running[first.ID]
		m.mu.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("cancelled run did not stop")
		}
	}
	close(release)
	o := finished(t, m, first.ID)
	if o.Status != OperationCancelled || o.Report != nil || o.Actor != "op" {
		t.Fatalf("cancelled: %+v", o)
	}
	if err := m.Cancel(ctx, first.ID, "other"); !errors.Is(err, ErrNotRunning) {
		t.Fatal(err)
	}
	list, _, err := m.List(ctx, 7)
	if err != nil || len(list) != maxConcurrent {
		t.Fatal(list, err)
	}
}

func TestOperationFailuresNeverLookSuccessful(t *testing.T) {
	ctx := context.Background()
	t.Run("plan", func(t *testing.T) {
		m, request := manager(t)
		o, err := m.Start(ctx, "k", request, func(context.Context) (Binding, func(context.Context) ([]plugin.PreflightCheck, error), error) {
			return Binding{}, nil, Failure{Code: "plan_rejected", Cause: errors.New("provider detail")}
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := finished(t, m, o.ID); got.Status != OperationFailed || got.ReasonCode != "plan_rejected" || got.Report != nil {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		m, request := manager(t)
		m.timeout = 10 * time.Millisecond
		o, err := m.Start(ctx, "k", request, blocked(nil))
		if err != nil {
			t.Fatal(err)
		}
		if got := finished(t, m, o.ID); got.Status != OperationFailed || got.ReasonCode != "preflight_timeout" {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("interrupted", func(t *testing.T) {
		m, request := manager(t)
		request.ID = newID()
		if err := m.recorder.append(ctx, request, request.ID, "requested", audit.ResultRequested, audit.SeverityInfo, "preflight_requested", "Preflight requested", map[string]any{"operation": request.Stage, "mode": request.Mode}); err != nil {
			t.Fatal(err)
		}
		if got, err := m.Get(ctx, request.ID); err != nil || got.Status != OperationRunning {
			t.Fatal("another replica may still be running it", got, err)
		}
		m.now = func() time.Time { return time.Now().Add(time.Hour) }
		if got, err := m.Get(ctx, request.ID); err != nil || got.Status != OperationInterrupted || got.Report != nil {
			t.Fatal(got, err)
		}
	})
}

// A run outside the API, such as a submission, must not vanish when it fails.
func TestFailedRunStaysNewestInHistory(t *testing.T) {
	m, request := manager(t)
	ctx := context.Background()
	release := make(chan struct{})
	close(release)
	passed, err := m.Start(ctx, "k", request, blocked(release))
	if err != nil {
		t.Fatal(err)
	}
	m.Wait()
	time.Sleep(time.Millisecond)
	request.Stage = StageSubmission
	_, err = m.recorder.Run(ctx, request, time.Minute, time.Now, func(context.Context) ([]plugin.PreflightCheck, error) {
		return nil, errors.New("cluster unreachable")
	})
	if err == nil {
		t.Fatal("expected failure")
	}
	list, truncated, err := m.List(ctx, 7)
	if err != nil || truncated || len(list) != 2 || list[0].Status != OperationFailed || list[0].Report != nil || list[1].ID != passed.ID {
		t.Fatalf("%+v %v", list, err)
	}
}

func TestOperationIDsAreNotOtherWorkflowReferences(t *testing.T) {
	m, _ := manager(t)
	if _, err := m.Get(context.Background(), "oss-foundation-v1"); !errors.Is(err, ErrOperationNotFound) {
		t.Fatal(err)
	}
}

func TestOversizedReportStillFits(t *testing.T) {
	long := strings.Repeat("x", maxText)
	checks := make([]plugin.PreflightCheck, maxChecks)
	for i := range checks {
		checks[i] = plugin.PreflightCheck{ID: fmt.Sprint(i) + long, Status: long, ReasonCode: fmt.Sprint(i) + long, Message: long}
	}
	data, err := json.Marshal(compact(Build(Binding{ResourceID: "r"}, checks, time.Now(), time.Minute)))
	if err != nil || len(data) > maxAuditBytes {
		t.Fatal(len(data), err)
	}
}
