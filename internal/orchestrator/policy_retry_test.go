package orchestrator_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/consize-oss/consize/internal/orchestrator"
	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/plugins/kubernetes"
)

func TestBlockedDryRunCanBeRetriedAfterPolicyIsFixed(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	res, rec := testResourceAndRecommendation()
	if _, err := st.UpsertResource(ctx, res); err != nil {
		t.Fatal(err)
	}
	created, err := st.CreateRecommendation(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	plugins := plugin.NewManager()
	if err := plugins.RegisterAction(kubernetes.NewWithPatcher(&fakePatcher{req: 1024, lim: 2048})); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "policy.json")
	write := func(effect string) {
		body := `{"schema_version":1,"policies":[{"id":"r","version":"1.0.0","enabled":true,"effect":"` + effect + `"}]}`
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("deny")
	policies, err := policy.Open(ctx, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	service := orchestrator.New(st, plugins, policies)
	if _, err := service.ExecuteRecommendation(ctx, created.ID, "dry_run", "operator"); err == nil {
		t.Fatal("denied dry run succeeded")
	}
	write("allow")
	if err := policies.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ExecuteRecommendation(ctx, created.ID, "dry_run", "operator"); err != nil {
		t.Fatal("retry after policy fix failed:", err)
	}
	first, err := st.ListActionEvents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	again, err := service.ExecuteRecommendation(ctx, created.ID, "dry_run", "operator")
	if err != nil || again.Planned.ID == 0 {
		t.Fatal("repeated dry run failed:", err)
	}
	second, err := st.ListActionEvents(ctx)
	if err != nil || len(second) != len(first) {
		t.Fatal("repeated dry run recorded new events", len(first), len(second), err)
	}
}
