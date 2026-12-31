package store

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/pkg/resource"
)

func lifecycleResource(t *testing.T, st Store, id string) resource.Resource {
	t.Helper()
	res := completeResource(id)
	res.ProviderResourceID = "default/" + id
	res, err := st.UpsertResource(context.Background(), res)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func boundTo(t *testing.T, res resource.Resource) Recommendation {
	t.Helper()
	fingerprint, err := RecommendationResourceFingerprint(res)
	if err != nil {
		t.Fatal(err)
	}
	rec := evidenceRecommendation(t, res.ID, 100)
	rec.Parameters = map[string]any{"headroom": map[string]any{"version": "2.0.0", "resource_fingerprint": fingerprint, "input_fingerprint": strings.Repeat("a", 64), "scope": "memory:app"}}
	return rec
}

func create(t *testing.T, st Store, rec Recommendation) Recommendation {
	t.Helper()
	out, err := st.CreateRecommendation(context.Background(), rec)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func lifecycleEvents(t *testing.T, st Store) map[string][]audit.Event {
	t.Helper()
	page, err := st.(audit.Store).QueryAuditEvents(context.Background(), audit.Query{Family: string(audit.FamilyRecommendation), Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]audit.Event{}
	for _, event := range page.Events {
		out[event.Type] = append(out[event.Type], event)
	}
	return out
}

// lapse waits until a proposal created with a short expiry is past it; stores
// refuse to create one that has already expired.
const short = 300 * time.Millisecond

func lapse() { time.Sleep(short + 50*time.Millisecond) }

func requireState(t *testing.T, st Store, id int64, status RecommendationStatus, reason string) {
	t.Helper()
	got, err := st.GetRecommendation(context.Background(), id)
	if err != nil || got.Status != status || reason != "" && got.StatusReason != reason {
		t.Fatalf("recommendation %d = %q (%q) err=%v, want %q (%q)", id, got.Status, got.StatusReason, err, status, reason)
	}
}

func exerciseExpiry(t *testing.T, st Store) map[int64]string {
	t.Helper()
	ctx := context.Background()
	plain := func(res resource.Resource, expires time.Time) Recommendation {
		return Recommendation{ResourceID: res.ID, PluginID: "action", AlgorithmID: "a", ActionType: "resize", EvidenceRefs: []string{"e"}, ExpiresAt: expires}
	}
	aged := create(t, st, plain(lifecycleResource(t, st, "aged"), time.Now().Add(short)))
	fresh := create(t, st, plain(lifecycleResource(t, st, "fresh"), time.Now().Add(time.Hour)))
	approved := create(t, st, plain(lifecycleResource(t, st, "approved"), time.Now().Add(short)))
	if err := st.TransitionRecommendation(ctx, approved.ID, RecommendationApproved, ""); err != nil {
		t.Fatal(err)
	}
	changedRes := lifecycleResource(t, st, "changed")
	changed := create(t, st, boundTo(t, changedRes))
	changedRes.CurrentState["size"] = 11
	changedRes.ObservedAt = changedRes.ObservedAt.Add(time.Second)
	if _, err := st.UpsertResource(ctx, changedRes); err != nil {
		t.Fatal(err)
	}
	deletedRes := lifecycleResource(t, st, "deleted")
	deleted := create(t, st, plain(deletedRes, time.Now().Add(time.Hour)))
	deletedRes.LifecycleState = resource.LifecycleDeleted
	deletedRes.ObservedAt = deletedRes.ObservedAt.Add(time.Second)
	if _, err := st.UpsertResource(ctx, deletedRes); err != nil {
		t.Fatal(err)
	}

	lapse()
	count, err := st.ExpireStaleRecommendations(ctx, time.Hour)
	if err != nil || count != 3 {
		t.Fatalf("expired %d err=%v, want 3", count, err)
	}
	want := map[int64]string{aged.ID: ReasonExpiredAge, changed.ID: ReasonResourceChanged, deleted.ID: ReasonResourceDeleted}
	for id, reason := range want {
		requireState(t, st, id, RecommendationExpired, reason)
	}
	requireState(t, st, fresh.ID, RecommendationPending, "")
	// An approval belongs to its job, which revalidates before dispatch.
	requireState(t, st, approved.ID, RecommendationApproved, "")
	if count, err := st.ExpireStaleRecommendations(ctx, time.Hour); err != nil || count != 0 {
		t.Fatalf("second sweep expired %d err=%v", count, err)
	}
	events := lifecycleEvents(t, st)
	if len(events["recommendation.generated"]) != 5 || len(events["recommendation.accepted"]) != 1 || len(events["recommendation.expired"]) != 3 {
		t.Fatalf("lifecycle audit = %#v", events)
	}
	for _, event := range events["recommendation.expired"] {
		if event.Actor.Type != "service" || event.Details["previous_status"] != "pending" || !strings.Contains("expired_age resource_changed resource_deleted", event.ReasonCode) {
			t.Fatalf("expiry event = %#v", event)
		}
	}
	return want
}

// Concurrent sweeps and rejections must leave one terminal state and one record of it.
func exerciseConcurrentTerminal(t *testing.T, st Store) {
	t.Helper()
	ctx := context.Background()
	res := lifecycleResource(t, st, "contended")
	rec := create(t, st, Recommendation{ResourceID: res.ID, PluginID: "action", AlgorithmID: "a", ActionType: "resize", EvidenceRefs: []string{"e"}, ExpiresAt: time.Now().Add(short)})
	lapse()
	before := lifecycleEvents(t, st)
	var wg sync.WaitGroup
	var expired, rejected atomic.Int64
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				n, err := st.ExpireStaleRecommendations(ctx, time.Hour)
				if err != nil {
					t.Error(err)
				}
				expired.Add(int64(n))
			} else if st.TransitionRecommendation(ctx, rec.ID, RecommendationRejected, "operator said no") == nil {
				rejected.Add(1)
			}
		}()
	}
	wg.Wait()
	if expired.Load()+rejected.Load() != 1 {
		t.Fatalf("expired=%d rejected=%d, want exactly one winner", expired.Load(), rejected.Load())
	}
	after := lifecycleEvents(t, st)
	terminal := len(after["recommendation.expired"]) + len(after["recommendation.rejected"]) - len(before["recommendation.expired"]) - len(before["recommendation.rejected"])
	if terminal != 1 {
		t.Fatalf("terminal audit events = %d", terminal)
	}
}

func exerciseUnboundIdentity(t *testing.T, st Store) {
	t.Helper()
	res := lifecycleResource(t, st, "unbound")
	rec := Recommendation{ResourceID: res.ID, PluginID: "action", AlgorithmID: "a", ActionType: "resize", EvidenceRefs: []string{"e"}, Confidence: "medium", Proposed: map[string]any{"resource": "memory", "request": 100}}
	var wg sync.WaitGroup
	ids := make([]int64, 12)
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := st.CreateRecommendation(context.Background(), rec)
			if err != nil {
				t.Error(err)
			}
			ids[i] = out.ID
		}()
	}
	wg.Wait()
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("identical proposals were duplicated: %v", ids)
		}
	}
	other := rec
	other.Proposed = map[string]any{"resource": "cpu", "request": 100}
	if got := create(t, st, other); got.ID == ids[0] {
		t.Fatal("a different target was merged")
	}
	next := rec
	next.Proposed = map[string]any{"resource": "memory", "request": 90}
	replacement := create(t, st, next)
	requireState(t, st, ids[0], RecommendationSuperseded, "")
	// An approved proposal is never revoked by a later unbound one.
	if err := st.TransitionRecommendation(context.Background(), replacement.ID, RecommendationApproved, ""); err != nil {
		t.Fatal(err)
	}
	later := rec
	later.Proposed = map[string]any{"resource": "memory", "request": 80}
	create(t, st, later)
	requireState(t, st, replacement.ID, RecommendationApproved, "")
}

func TestRecommendationLifecycleMemory(t *testing.T) {
	t.Run("expiry", func(t *testing.T) { exerciseExpiry(t, NewMemory()) })
	t.Run("concurrent", func(t *testing.T) { exerciseConcurrentTerminal(t, NewMemory()) })
	t.Run("unbound", func(t *testing.T) { exerciseUnboundIdentity(t, NewMemory()) })
}

func TestRecommendationLifecycleSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, err := OpenDurable(path)
	if err != nil {
		t.Fatal(err)
	}
	want := exerciseExpiry(t, st)
	st.Close()
	st, err = OpenDurable(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for id, reason := range want {
		requireState(t, st, id, RecommendationExpired, reason)
	}
	if got := len(lifecycleEvents(t, st)["recommendation.expired"]); got != 3 {
		t.Fatalf("restart kept %d expiry events", got)
	}
}

func TestExpiryPersistenceFailureChangesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, err := OpenDurable(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	res := lifecycleResource(t, st, "failing")
	rec := create(t, st, Recommendation{ResourceID: res.ID, PluginID: "action", AlgorithmID: "a", ActionType: "resize", EvidenceRefs: []string{"e"}, ExpiresAt: time.Now().Add(short)})
	lapse()
	real := st.path
	st.path = filepath.Join(t.TempDir(), "missing", "state.json")
	count, err := st.ExpireStaleRecommendations(context.Background(), time.Hour)
	st.path = real
	if err == nil || count != 0 {
		t.Fatalf("persistence failure reported %d, %v", count, err)
	}
	requireState(t, st, rec.ID, RecommendationPending, "")
	if events := lifecycleEvents(t, st); len(events["recommendation.expired"]) != 0 {
		t.Fatalf("audit claims an expiry that was not saved: %#v", events)
	}
}

func TestRecommendationLifecyclePostgres(t *testing.T) {
	open := func(t *testing.T, url string) *Postgres {
		t.Helper()
		st, err := OpenPostgres(context.Background(), url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st
	}
	t.Run("expiry and restart", func(t *testing.T) {
		url := postgresTestURL(t)
		st := open(t, url)
		want := exerciseExpiry(t, st)
		again := open(t, url)
		for id, reason := range want {
			requireState(t, again, id, RecommendationExpired, reason)
		}
	})
	t.Run("concurrent", func(t *testing.T) { exerciseConcurrentTerminal(t, open(t, postgresTestURL(t))) })
	t.Run("unbound", func(t *testing.T) { exerciseUnboundIdentity(t, open(t, postgresTestURL(t))) })
}

// Status changes driven by the action workflow are recorded with their action
// and leave the action's own causation chain intact.
func exerciseJobAudit(t *testing.T, st interface {
	Store
	CancelJob(context.Context, int64, string) (Job, error)
}, job Job) {
	t.Helper()
	ctx := context.Background()
	if _, err := st.CancelJob(ctx, job.ID, "operator"); err != nil {
		t.Fatal(err)
	}
	rec, err := st.GetRecommendation(ctx, job.RecommendationID)
	if err != nil {
		t.Fatal(err)
	}
	page, err := st.(audit.Store).QueryAuditEvents(ctx, audit.Query{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]audit.Event{}
	for _, event := range page.Events {
		byID[event.ID] = event
	}
	var latest *audit.Event
	for _, event := range page.Events {
		cause, caused := byID[event.CausationID]
		if event.Family != audit.FamilyRecommendation && caused && cause.Family == audit.FamilyRecommendation {
			t.Fatalf("action chain runs through a recommendation record: %#v", event)
		}
		if event.Type == "recommendation."+recommendationEvents[rec.Status].name {
			latest = &event
		}
	}
	if latest == nil || latest.Actor.ID != job.Actor || latest.Workflow.ActionID == "" || byID[latest.CausationID].Type == "" || byID[latest.CausationID].Family == audit.FamilyRecommendation {
		t.Fatalf("status %q has no workflow record: %#v", rec.Status, latest)
	}
}

func TestJobDrivenLifecycleAuditMemory(t *testing.T) {
	st, _, _, job := persistedWorkflow(t, filepath.Join(t.TempDir(), "state.json"))
	defer st.Close()
	exerciseJobAudit(t, st, job)
}

func TestJobDrivenLifecycleAuditPostgres(t *testing.T) {
	st, _, job := postgresWorkerFixture(t)
	exerciseJobAudit(t, st, job)
}

// Every pair of states is checked against the documented table, so a new or
// removed transition has to be a deliberate change here too.
func TestRecommendationTransitionTableIsComplete(t *testing.T) {
	legal := map[string]string{
		"pending":             "planned approved rejected expired superseded",
		"planned":             "approved rejected expired superseded",
		"approved":            "executing rejected expired superseded manual_intervention",
		"executing":           "verified failed rolled_back manual_intervention",
		"manual_intervention": "executing",
		"verified":            "", "rejected": "", "expired": "", "superseded": "", "failed": "", "rolled_back": "",
	}
	for from, targets := range legal {
		allowed := strings.Fields(targets)
		for to := range legal {
			want := slices.Contains(allowed, to)
			if got := ValidRecommendationTransition(RecommendationStatus(from), RecommendationStatus(to)); got != want {
				t.Errorf("%s -> %s = %v, want %v", from, to, got, want)
			}
		}
	}
}
