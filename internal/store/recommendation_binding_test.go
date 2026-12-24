package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/consize-oss/consize/pkg/resource"
)

func boundFixture(t *testing.T, st Store) (resource.Resource, Recommendation) {
	t.Helper()
	res, err := st.UpsertResource(context.Background(), completeResource("bound-recommendation"))
	if err != nil {
		t.Fatal(err)
	}
	fingerprint, err := RecommendationResourceFingerprint(res)
	if err != nil {
		t.Fatal(err)
	}
	rec := evidenceRecommendation(t, res.ID, 100)
	rec.Parameters = map[string]any{"headroom": map[string]any{"version": "2.0.0", "resource_fingerprint": fingerprint, "input_fingerprint": strings.Repeat("a", 64), "scope": "memory:app"}}
	return res, rec
}
func exerciseBoundRecommendations(t *testing.T, st Store) {
	t.Helper()
	ctx := context.Background()
	res, rec := boundFixture(t, st)
	const count = 16
	ids := make(chan int64, count)
	errs := make(chan error, count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := st.CreateRecommendation(ctx, rec)
			if err != nil {
				errs <- err
			} else {
				ids <- v.ID
			}
		}()
	}
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	var first int64
	for id := range ids {
		if first == 0 {
			first = id
		}
		if id != first {
			t.Fatal("duplicate active recommendation", id, first)
		}
	}
	next := clone(rec)
	next.Parameters["headroom"].(map[string]any)["input_fingerprint"] = strings.Repeat("b", 64)
	second, err := st.CreateRecommendation(ctx, next)
	if err != nil || second.ID == first {
		t.Fatal("new inputs did not supersede", err)
	}
	prior, err := st.GetRecommendation(ctx, first)
	if err != nil || prior.Status != RecommendationSuperseded || prior.SupersededBy != second.ID {
		t.Fatal(prior, err)
	}
	// A rediscovery with only different registry timestamps does not invalidate.
	res.ObservedAt = res.ObservedAt.Add(time.Second)
	refreshed, err := st.UpsertResource(ctx, res)
	if err != nil {
		t.Fatal(err)
	}
	if err = ValidateRecommendationResource(second, refreshed); err != nil {
		t.Fatal("registry clock invalidated identical input", err)
	}
	refreshed.CurrentState["new-value"] = 10
	refreshed.ObservedAt = refreshed.ObservedAt.Add(time.Second)
	updated, err := st.UpsertResource(ctx, refreshed)
	if err != nil {
		t.Fatal(err)
	}
	if err = ValidateRecommendationResource(second, updated); !errors.Is(err, resource.ErrStaleObservation) {
		t.Fatal("stale plan accepted", err)
	}
	if _, err = st.CreateRecommendation(ctx, next); !errors.Is(err, resource.ErrStaleObservation) {
		t.Fatal("stale generation accepted", err)
	}
}
func TestBoundRecommendationMemoryConcurrent(t *testing.T) {
	exerciseBoundRecommendations(t, NewMemory())
}
func TestBoundRecommendationDurableRecovery(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.json")
	st, err := OpenDurable(p)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, rec := boundFixture(t, st)
	first, err := st.CreateRecommendation(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	st, err = OpenDurable(p)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	again, err := st.CreateRecommendation(ctx, rec)
	if err != nil || again.ID != first.ID {
		t.Fatal("restart lost idempotence", again, err)
	}
}
func TestBoundRecommendationPostgresConcurrent(t *testing.T) {
	st, err := OpenPostgres(context.Background(), postgresTestURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	exerciseBoundRecommendations(t, st)
}
func TestBoundRecommendationTargetScopeIsIndependent(t *testing.T) {
	st := NewMemory()
	_, rec := boundFixture(t, st)
	a, err := st.CreateRecommendation(context.Background(), rec)
	if err != nil {
		t.Fatal(err)
	}
	rec = clone(rec)
	rec.Parameters["headroom"].(map[string]any)["scope"] = "cpu:sidecar"
	b, err := st.CreateRecommendation(context.Background(), rec)
	if err != nil || a.ID == b.ID {
		t.Fatal("scopes collapsed", err)
	}
	a, _ = st.GetRecommendation(context.Background(), a.ID)
	if a.Status != RecommendationPending {
		t.Fatal("unrelated scope superseded")
	}
}
