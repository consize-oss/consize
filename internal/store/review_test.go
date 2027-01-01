package store

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/pkg/resource"
)

type reviewStore interface {
	Store
	EvaluationRunStore
	audit.Store
}

func reviewProposal(t *testing.T, st reviewStore, resourceID string) Recommendation {
	t.Helper()
	ctx := context.Background()
	if _, err := st.UpsertResource(ctx, resource.Resource{ID: resourceID, Type: "test.resource", Provider: "test-provider", ProviderResourceID: "resources/" + resourceID, Name: resourceID, Account: "test-account", Region: "local", Environment: resource.EnvDevelopment, Owner: "team", Criticality: resource.CriticalityLow}); err != nil {
		t.Fatal(err)
	}
	rec, err := st.CreateRecommendation(ctx, Recommendation{ResourceID: resourceID, PluginID: "actions", ActionType: "resize", AlgorithmID: "test", Confidence: "high", EvidenceRefs: []string{"metrics:test:baseline"},
		Review: &RecommendationReview{Decision: ReviewAccepted, Actor: "producer"}})
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func countEvents(t *testing.T, st reviewStore, eventType string) int {
	t.Helper()
	page, err := st.QueryAuditEvents(context.Background(), audit.Query{Family: string(audit.FamilyRecommendation), Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, event := range page.Events {
		if event.Type == eventType {
			n++
		}
	}
	return n
}

// checkReviewContract runs against every store.
func checkReviewContract(t *testing.T, st reviewStore) {
	ctx := context.Background()
	rec := reviewProposal(t, st, "reviewed")
	if rec.Review != nil {
		t.Fatal("a producer created an already reviewed proposal")
	}
	input := ReviewInput{Actor: "operator", Reason: "too_risky", ExpectedRevision: RecommendationRevision(rec)}

	// Concurrent opposite decisions on one revision: exactly one wins.
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			in := input
			in.Decision = []string{ReviewAccepted, ReviewRejected}[i%2]
			_, err := st.ReviewRecommendation(ctx, rec.ID, in)
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil && !errors.Is(err, ErrReviewConflict) && !errors.Is(err, ErrNotReviewable) {
			t.Fatal(err)
		}
	}
	stored, err := st.GetRecommendation(ctx, rec.ID)
	if err != nil || stored.Review == nil || stored.Review.Actor != "operator" {
		t.Fatalf("no decision was recorded: %+v %v", stored, err)
	}
	if got := countEvents(t, st, "recommendation.review_accepted") + countEvents(t, st, "recommendation.rejected"); got != 1 {
		t.Fatalf("review audit events = %d, want 1", got)
	}
	if (stored.Review.Decision == ReviewRejected) != (stored.Status == RecommendationRejected) {
		t.Fatalf("status %s does not match decision %s", stored.Status, stored.Review.Decision)
	}

	other := reviewProposal(t, st, "other")
	for _, bad := range []ReviewInput{{Decision: ReviewRejected, Actor: "operator"}, {Decision: ReviewAccepted}, {Decision: "maybe", Actor: "operator"}} {
		if _, err := st.ReviewRecommendation(ctx, other.ID, bad); !errors.Is(err, ErrReviewInvalid) {
			t.Fatalf("%+v: %v", bad, err)
		}
	}

	// Equivalent runs cannot overlap.
	request := EvaluationRun{Trigger: "manual", Actor: "operator", Targeted: true, ResourceIDs: []string{"reviewed", "other"}}
	wins, busy := make(chan EvaluationRun, 8), make(chan EvaluationRun, 8)
	// A run's ID is a hash of its scope and RequestedAt, and an identical request
	// is a replay that returns the stored run without an error. Each contender
	// therefore needs a distinct RequestedAt, taken before the goroutines start.
	// Reading the clock inside each goroutine lets two of them land on the same
	// instant, and the replay of one would be counted as a second winner.
	base := time.Now().UTC()
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			run := request
			run.RequestedAt = base.Add(time.Duration(i) * time.Microsecond)
			out, err := st.EnqueueEvaluation(ctx, run)
			switch {
			case err == nil:
				wins <- out
			case errors.Is(err, ErrEvaluationBusy) && out.ID != "":
				busy <- out
			default:
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	close(wins)
	close(busy)
	if len(wins) != 1 || len(busy) != 7 {
		t.Fatalf("%d equivalent runs were accepted and %d reported busy, want 1 and 7", len(wins), len(busy))
	}
	run := <-wins
	for loser := range busy {
		if loser.ID != run.ID {
			t.Fatalf("a refused run reported %s as the active run, want %s", loser.ID, run.ID)
		}
	}
	// Repeating the winning request is a replay: it returns the same run and
	// creates no second one.
	replay := request
	replay.RequestedAt = run.RequestedAt
	if again, err := st.EnqueueEvaluation(ctx, replay); err != nil || again.ID != run.ID {
		t.Fatalf("replaying the accepted request gave %q, %v; want run %s", again.ID, err, run.ID)
	}
	if all, err := st.ListEvaluationRuns(ctx, false, 10); err != nil || len(all) != 1 {
		t.Fatalf("after the replay %d runs exist, %v; want 1", len(all), err)
	}
	claimed, err := st.ClaimEvaluation(ctx, run.ID, "first", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClaimEvaluation(ctx, run.ID, "second", time.Second); !errors.Is(err, ErrJobBusy) {
		t.Fatalf("a leased run was claimed again: %v", err)
	}
	claimed.Items = []EvaluationItem{{ResourceID: "other", Outcome: OutcomeNoChange, Codes: []string{}, RecommendationIDs: []int64{}}}
	if _, err := st.SaveEvaluation(ctx, claimed, time.Second); err != nil {
		t.Fatal(err)
	}
	// The first worker stops. Another resumes with the recorded progress.
	time.Sleep(1200 * time.Millisecond)
	due, err := st.ListEvaluationRuns(ctx, true, 10)
	if err != nil || len(due) != 1 {
		t.Fatalf("interrupted run is not due: %v %v", due, err)
	}
	resumed, err := st.ClaimEvaluation(ctx, run.ID, "second", time.Minute)
	if err != nil || len(resumed.Items) != 1 || resumed.Attempts != 2 {
		t.Fatalf("progress was lost: %+v %v", resumed, err)
	}
	if _, err := st.SaveEvaluation(ctx, claimed, time.Second); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("a stale worker wrote: %v", err)
	}
	resumed.State = EvaluationSucceeded
	if _, err := st.SaveEvaluation(ctx, resumed, time.Minute); err != nil {
		t.Fatal(err)
	}
	// Two claims and one completion; progress saves are quiet.
	if countEvents(t, st, "recommendation.evaluation.running") != 2 || countEvents(t, st, "recommendation.evaluation.succeeded") != 1 {
		t.Fatal("run state changes were not audited once each")
	}
	request.RequestedAt = time.Now().UTC()
	if _, err := st.EnqueueEvaluation(ctx, request); err != nil {
		t.Fatalf("a finished run still blocks its scope: %v", err)
	}
}

func TestReviewAndEvaluationContractFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, err := OpenDurable(path)
	if err != nil {
		t.Fatal(err)
	}
	checkReviewContract(t, st)
	before, err := st.ListEvaluationRuns(context.Background(), false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenDurable(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	after, err := reopened.ListEvaluationRuns(context.Background(), false, 10)
	if err != nil || len(after) != len(before) || len(after) != 2 {
		t.Fatalf("runs did not survive restart: %d %d %v", len(before), len(after), err)
	}
	rec, err := reopened.GetRecommendation(context.Background(), 1)
	if err != nil || rec.Review == nil {
		t.Fatalf("review did not survive restart: %+v %v", rec, err)
	}
}

func TestReviewAndEvaluationContractPostgres(t *testing.T) {
	st, err := OpenPostgres(context.Background(), postgresTestURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	checkReviewContract(t, st)
}

func TestEvaluationAttemptsAreBounded(t *testing.T) {
	st := NewMemory()
	now := time.Now().UTC()
	st.now = func() time.Time { return now }
	ctx := context.Background()
	run, err := st.EnqueueEvaluation(ctx, EvaluationRun{Trigger: "scheduled", Actor: "scheduler", RequestedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	for range maxEvaluationAttempts {
		if _, err := st.ClaimEvaluation(ctx, run.ID, "worker", time.Second); err != nil {
			t.Fatal(err)
		}
		now = now.Add(2 * time.Second)
	}
	final, err := st.ClaimEvaluation(ctx, run.ID, "worker", time.Second)
	if err != nil || final.State != EvaluationFailed || final.ErrorCode != "attempts_exhausted" {
		t.Fatalf("%+v %v", final, err)
	}
}
