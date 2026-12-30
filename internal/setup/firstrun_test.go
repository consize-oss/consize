package setup

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeAPI struct {
	mu          sync.Mutex
	discovered  int
	eligible    bool
	collectCode int
	collectFail bool
	authToken   string
	sawAuth     string
}

func (f *fakeAPI) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"status":"healthy"}`)) })
	guard := func(w http.ResponseWriter, r *http.Request) bool {
		f.mu.Lock()
		f.sawAuth = r.Header.Get("Authorization")
		f.mu.Unlock()
		if f.authToken != "" && r.Header.Get("Authorization") != "Bearer "+f.authToken {
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":"unauthorized"}`))
			return false
		}
		return true
	}
	mux.HandleFunc("/api/discovery", func(w http.ResponseWriter, r *http.Request) {
		if !guard(w, r) {
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"providers": []map[string]any{{"plugin_id": "kubernetes-action", "count": f.discovered, "scan": map[string]any{"complete": true}}}})
	})
	mux.HandleFunc("/api/resources/inventory", func(w http.ResponseWriter, r *http.Request) {
		rows := []map[string]any{}
		for i := 0; i < f.discovered; i++ {
			rows = append(rows, map[string]any{"resource": map[string]any{"id": "res-" + string(rune('a'+i)), "name": "deploy-" + string(rune('a'+i))}})
		}
		json.NewEncoder(w).Encode(map[string]any{"resources": rows})
	})
	mux.HandleFunc("/api/evidence/collections", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if f.collectCode != 0 {
				w.WriteHeader(f.collectCode)
				w.Write([]byte(`{"error":"nope"}`))
				return
			}
			w.WriteHeader(http.StatusAccepted)
			w.Write([]byte(`{"id":"col-1"}`))
			return
		}
		state := "succeeded"
		if f.collectFail {
			state = "failed"
		}
		json.NewEncoder(w).Encode(map[string]any{"state": state, "error_code": "unavailable", "assessment": map[string]any{"state": "insufficient_history", "eligible": f.eligible}})
	})
	return mux
}

func runFirstRun(t *testing.T, f *fakeAPI, token string) (FirstRunReport, error) {
	t.Helper()
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	return FirstRun(context.Background(), FirstRunOptions{BaseURL: srv.URL, Token: token, Wait: 5 * time.Second})
}

func TestFirstRunWaitsHonestlyWhenHistoryIsShort(t *testing.T) {
	r, err := runFirstRun(t, &fakeAPI{discovered: 2}, "")
	if err != nil {
		t.Fatal(err)
	}
	if r.State != "waiting_for_history" || r.Discovered != 2 || len(r.Resources) != 2 {
		t.Fatalf("%+v", r)
	}
	if strings.Contains(strings.ToLower(r.Summary), "recommendation is ready") {
		t.Fatalf("must not claim a recommendation: %s", r.Summary)
	}
}

func TestFirstRunReady(t *testing.T) {
	r, err := runFirstRun(t, &fakeAPI{discovered: 1, eligible: true}, "")
	if err != nil || r.State != "ready" || !r.Resources[0].Eligible {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestFirstRunNothingDiscovered(t *testing.T) {
	r, err := runFirstRun(t, &fakeAPI{}, "")
	if err != nil || r.State != "nothing_discovered" || len(r.Resources) != 0 || len(r.Next) == 0 {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestFirstRunBlockedWhenCollectionFails(t *testing.T) {
	r, err := runFirstRun(t, &fakeAPI{discovered: 1, collectFail: true}, "")
	if err != nil || r.State != "blocked" || r.Resources[0].Collection != "failed" {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestFirstRunRejectedCollectionIsReportedNotFatal(t *testing.T) {
	r, err := runFirstRun(t, &fakeAPI{discovered: 1, collectCode: http.StatusConflict}, "")
	if err != nil || r.Resources[0].Collection != "rejected" || !strings.Contains(r.Resources[0].Detail, "pending") {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestFirstRunSendsTokenAndExplainsAuthFailure(t *testing.T) {
	f := &fakeAPI{discovered: 1, authToken: "right"}
	if _, err := runFirstRun(t, f, "wrong"); err == nil || !strings.Contains(err.Error(), "-token-env") {
		t.Fatalf("auth failure must point at -token-env: %v", err)
	}
	if _, err := runFirstRun(t, f, "right"); err != nil {
		t.Fatal(err)
	}
	if f.sawAuth != "Bearer right" {
		t.Fatalf("token not sent: %q", f.sawAuth)
	}
}

func TestFirstRunAPIUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	_, err := FirstRun(context.Background(), FirstRunOptions{BaseURL: url})
	if err == nil || !strings.Contains(err.Error(), "consize up") {
		t.Fatalf("%v", err)
	}
}
