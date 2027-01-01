package store

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/policy"
)

func approvalRequest(recommendation int64, now time.Time) Approval {
	return Approval{RecommendationID: recommendation, ResourceID: "resource:checkout", Environment: "production",
		ResourceFingerprint: "fingerprint", PlanDigest: "plan-1", Policy: policy.Decision{PolicyID: "default"},
		Requester: "user:kim", ExpiresAt: now.Add(12 * time.Hour)}
}

// checkApprovalContract is shared by the memory, file and PostgreSQL stores.
// advance moves the store's clock forward.
func checkApprovalContract(t *testing.T, st ApprovalStore, advance func(time.Duration), now func() time.Time) {
	t.Helper()
	ctx := context.Background()
	create := func(recommendation int64) Approval {
		t.Helper()
		a, err := st.CreateApproval(ctx, approvalRequest(recommendation, now()))
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	verdict := func(a Approval, by string) ApprovalVerdict {
		return ApprovalVerdict{By: by, ChangeDigest: a.ChangeDigest, Approve: true}
	}

	a := create(1)
	if a.Status != ApprovalPending || a.ChangeDigest == "" || a.Permits(a.ChangeDigest, now()) == nil {
		t.Fatal("a new request must wait for a decision", a)
	}
	if again := create(1); again.ID != a.ID {
		t.Fatal("repeating a request created a second one")
	}
	changed := approvalRequest(1, now())
	changed.PlanDigest = "plan-2"
	if _, err := st.CreateApproval(ctx, changed); !errors.Is(err, ErrApprovalOpen) {
		t.Fatal("a different change joined a pending request", err)
	}
	for _, self := range []string{"user:kim", " USER:Kim "} {
		for _, approve := range []bool{true, false} {
			v := verdict(a, self)
			v.Approve, v.Reason = approve, "no"
			if _, err := st.DecideApproval(ctx, a.ID, v); !errors.Is(err, ErrSelfApproval) {
				t.Fatalf("requester %q decided their own request: %v", self, err)
			}
		}
	}
	stale := verdict(a, "user:ada")
	stale.ChangeDigest = "something-else"
	if _, err := st.DecideApproval(ctx, a.ID, stale); !errors.Is(err, ErrApprovalStale) {
		t.Fatal("decision on a change the approver was not shown", err)
	}
	if _, err := st.DecideApproval(ctx, a.ID, ApprovalVerdict{By: "user:ada", ChangeDigest: a.ChangeDigest}); !errors.Is(err, ErrApprovalInvalid) {
		t.Fatal("rejection without a reason", err)
	}

	// Concurrent decisions produce one winner.
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := st.DecideApproval(ctx, a.ID, verdict(a, "user:ada"))
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	winners := 0
	for err := range results {
		if err == nil {
			winners++
		} else if !errors.Is(err, ErrApprovalDecided) {
			t.Fatal(err)
		}
	}
	decided, err := st.GetApproval(ctx, a.ID)
	if err != nil || winners != 1 || decided.Status != ApprovalApproved || decided.Decision.By != "user:ada" {
		t.Fatal("expected one decision", winners, decided, err)
	}
	if err := decided.Permits(a.ChangeDigest, now()); err != nil {
		t.Fatal(err)
	}
	if err := decided.Permits("changed", now()); !errors.Is(err, ErrApprovalStale) {
		t.Fatal("approval covered a different change", err)
	}
	if invalidated, err := st.InvalidateApproval(ctx, a.ID, "consize"); err != nil || invalidated.Permits(a.ChangeDigest, now()) == nil {
		t.Fatal("a stale approval still permits dispatch", err)
	}

	b := create(2)
	if _, err := st.CancelApproval(ctx, b.ID, "user:ada"); !errors.Is(err, ErrApprovalInvalid) {
		t.Fatal("someone else cancelled the request", err)
	}
	if cancelled, err := st.CancelApproval(ctx, b.ID, "user:kim"); err != nil || cancelled.Status != ApprovalCancelled {
		t.Fatal(err)
	}
	if _, err := st.DecideApproval(ctx, b.ID, verdict(b, "user:ada")); !errors.Is(err, ErrApprovalCancelled) {
		t.Fatal("decided a cancelled request", err)
	}

	c := create(3)
	approved := create(4)
	approved, err = st.DecideApproval(ctx, approved.ID, verdict(approved, "user:ada"))
	if err != nil {
		t.Fatal(err)
	}
	advance(13 * time.Hour)
	if got, err := st.GetApproval(ctx, c.ID); err != nil || got.Status != ApprovalExpired {
		t.Fatal("request did not expire", got.Status, err)
	}
	if _, err := st.DecideApproval(ctx, c.ID, verdict(c, "user:ada")); !errors.Is(err, ErrApprovalExpired) {
		t.Fatal("decided an expired request", err)
	}
	if err := approved.Permits(approved.ChangeDigest, now()); !errors.Is(err, ErrApprovalExpired) {
		t.Fatal("an expired approval still permits dispatch", err)
	}
	if renewed := create(3); renewed.ID == c.ID || renewed.Status != ApprovalPending {
		t.Fatal("an expired request blocked a new one")
	}
	all, err := st.ListApprovals(ctx, 100)
	if err != nil || len(all) != 5 {
		t.Fatal("unexpected history", len(all), err)
	}
}

func approvalClock(at time.Time) (func(time.Duration), func() time.Time) {
	var mu sync.Mutex
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return at }
	return func(d time.Duration) { mu.Lock(); defer mu.Unlock(); at = at.Add(d) }, now
}

func TestApprovalContractFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, err := OpenDurable(path)
	if err != nil {
		t.Fatal(err)
	}
	advance, now := approvalClock(time.Now().UTC())
	st.now = now
	checkApprovalContract(t, st, advance, now)
	before, err := st.ListApprovals(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	events := map[string]string{}
	for _, event := range st.auditEvents {
		if event.Family == "authorization" {
			events[event.Type] = event.Actor.ID
			if event.Details["requested_by"] != "user:kim" {
				t.Fatal("requester missing from audit", event.Type)
			}
		}
	}
	for kind, actor := range map[string]string{"requested": "user:kim", "approved": "user:ada", "self_decision_refused": " USER:Kim ", "cancelled": "user:kim", "stale": "consize"} {
		got, ok := events["authorization.approval."+kind]
		if !ok || kind != "self_decision_refused" && got != actor {
			t.Fatal("missing audit event", kind, got)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = OpenDurable(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.now = now
	after, err := st.ListApprovals(context.Background(), 100)
	if err != nil || len(after) != len(before) {
		t.Fatal("approvals lost across a restart", len(after), err)
	}
	for i := range after {
		if after[i].ID != before[i].ID || after[i].Status != before[i].Status || after[i].ChangeDigest != before[i].ChangeDigest {
			t.Fatal("approval changed across a restart", after[i], before[i])
		}
	}
}

func TestApprovalContractPostgres(t *testing.T) {
	st, err := OpenPostgres(context.Background(), postgresTestURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// The audit history refers to stored resources.
	res := completeResource("approval-resource")
	res.ID = approvalRequest(1, time.Now()).ResourceID
	if _, err := st.UpsertResource(context.Background(), res); err != nil {
		t.Fatal(err)
	}
	advance, now := approvalClock(time.Now().UTC().Truncate(time.Microsecond))
	st.now = now
	checkApprovalContract(t, st, advance, now)
}
