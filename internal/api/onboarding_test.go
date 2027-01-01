package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/discovery"
	"github.com/consize-oss/consize/pkg/plugin"
	k8splugin "github.com/consize-oss/consize/pkg/plugins/kubernetes"
)

func TestOnboardingFollowsProvidersAndDiscoveryRuns(t *testing.T) {
	s, st, client := apiFixture(t)
	const admin, viewer = "fixture-admin-token-at-least-24-characters", "fixture-viewer-token-at-least-24-characters"
	t.Setenv("CON91_ADMIN", admin)
	t.Setenv("CON91_VIEWER", viewer)
	var err error
	s.auth, err = auth.New(auth.Config{Enabled: true, Tokens: []auth.TokenConfig{{Subject: "fixture-admin", Role: auth.RoleAdmin, TokenEnv: "CON91_ADMIN"}, {Subject: "fixture-viewer", Role: auth.RoleViewer, TokenEnv: "CON91_VIEWER"}}})
	if err != nil {
		t.Fatal(err)
	}
	read := func(token string, status int) Onboarding {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/onboarding", nil)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != status {
			t.Fatal(w.Code, w.Body)
		}
		var out Onboarding
		if status == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	read("", http.StatusUnauthorized)
	read(viewer, http.StatusForbidden)

	s.plugins = plugin.NewManager()
	empty := read(admin, http.StatusOK)
	if empty.Metrics.Connected || empty.Infrastructure.Connected || empty.FirstDiscoveryCompleted || empty.Metrics.Sources == nil || empty.Infrastructure.Sources == nil {
		t.Fatal("nothing is connected", empty)
	}

	// A provider without a cluster client is listed, but is not connected.
	if err := s.plugins.RegisterDiscovery(k8splugin.NewWithPatcher(nil)); err != nil {
		t.Fatal(err)
	}
	broken := read(admin, http.StatusOK)
	if broken.Infrastructure.Connected || len(broken.Infrastructure.Sources) != 1 || broken.Infrastructure.Sources[0].Status != "unavailable" {
		t.Fatal("an unreachable provider counted as connected", broken)
	}

	connect := func() {
		t.Helper()
		s.plugins = plugin.NewManager()
		if err := s.plugins.RegisterDiscovery(k8splugin.NewWithPatcher(k8splugin.NewK8sPatcherFromClient(client))); err != nil {
			t.Fatal(err)
		}
		if err := s.plugins.RegisterMetrics(apiMetrics{}); err != nil {
			t.Fatal(err)
		}
	}
	connect()
	ready := read(admin, http.StatusOK)
	if !ready.Metrics.Connected || !ready.Infrastructure.Connected || ready.FirstDiscoveryCompleted {
		t.Fatal("connected before discovery", ready)
	}
	source := ready.Infrastructure.Sources[0]
	if source.Discovered || source.LastRun != nil || source.Scope["namespaces"] != "*" || source.ScopeDigest == "" {
		t.Fatal("unexpected scope preview", source)
	}

	scheduler, err := discovery.NewScheduler(st, s.plugins, s.cfg.Discovery)
	if err != nil {
		t.Fatal(err)
	}
	run, err := scheduler.Request(context.Background(), source.PluginID, "fixture-admin")
	if err != nil {
		t.Fatal(err)
	}
	if queued := read(admin, http.StatusOK); queued.FirstDiscoveryCompleted || queued.Infrastructure.Sources[0].LastRun == nil || queued.Infrastructure.Sources[0].LastRun.State != "pending" {
		t.Fatal("a queued run counted as discovery", queued)
	}
	if err := scheduler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	done := read(admin, http.StatusOK)
	last := done.Infrastructure.Sources[0].LastRun
	if !done.FirstDiscoveryCompleted || !done.Infrastructure.Sources[0].Discovered || last == nil || last.ID != run.ID || last.State != "succeeded" || last.FinishedAt == nil || last.Resources != 1 {
		t.Fatal("completed discovery not reported", done, last)
	}

	// The same history says nothing about a scope that was never observed.
	s.plugins = plugin.NewManager()
	narrowed, err := k8splugin.NewWithPatcherAndConfig(k8splugin.NewK8sPatcherFromClient(client), k8splugin.Config{ClusterID: "test-cluster", Location: "local", Discovery: k8splugin.DiscoveryConfig{Namespaces: []string{"test"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.plugins.RegisterDiscovery(narrowed); err != nil {
		t.Fatal(err)
	}
	changed := read(admin, http.StatusOK)
	if changed.FirstDiscoveryCompleted || changed.Infrastructure.Sources[0].Discovered || changed.Infrastructure.Sources[0].LastRun != nil {
		t.Fatal("a changed scope kept the old discovery", changed)
	}
}
