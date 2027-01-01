package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
)

func auditAccessServer(t *testing.T) (*Server, *store.Memory) {
	t.Helper()
	var callers []auth.TokenConfig
	for _, role := range []string{auth.RoleViewer, auth.RoleOperator, auth.RoleAdmin} {
		name := "AUDIT_ACCESS_" + strings.ToUpper(role)
		t.Setenv(name, role+strings.Repeat("-", 32))
		callers = append(callers, auth.TokenConfig{Subject: role, Role: role, TokenEnv: name})
	}
	memory := store.NewMemory()
	server, err := NewServer(memory, plugin.NewManager(), policy.NewEngine(), bootstrap.Config{Auth: auth.Config{Enabled: true, Tokens: callers}})
	if err != nil {
		t.Fatal(err)
	}
	return server, memory
}

func auditAccessRequest(server *Server, role, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.RemoteAddr = "192.0.2.10:4321"
	r.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Gecko/20100101 Firefox/125.0")
	r.Header.Set("Authorization", "Bearer "+role+strings.Repeat("-", 32))
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, r)
	return w
}

func seedIdentityEvents(t *testing.T, memory *store.Memory) {
	t.Helper()
	origin := audit.Origin{SourceAddress: "203.0.113.7", Browser: "Firefox on macOS"}
	for _, eventType := range []string{audit.EventSignInFailed, audit.EventUserRoleChanged, audit.EventSignInSucceeded} {
		spec, _ := audit.Lookup(eventType)
		event, err := spec.Event(audit.Occurrence{
			Actor: audit.Actor{Type: audit.ActorPerson, ID: "user-1"}, CorrelationID: "seed-" + eventType, Origin: origin,
			Details: map[string]any{"method": "local"},
		}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := memory.AppendAuditEvent(context.Background(), event); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAuditHidesAddressesAndFailedSignInsFromEveryoneButAdministrators(t *testing.T) {
	server, memory := auditAccessServer(t)
	seedIdentityEvents(t, memory)

	read := func(role, path string) []audit.Event {
		w := auditAccessRequest(server, role, path)
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", role, path, w.Code, w.Body.String())
		}
		var events []audit.Event
		if !strings.HasPrefix(path, "/api/audit/export") {
			var page audit.Page
			if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
			return page.Events
		}
		for _, line := range strings.Split(strings.TrimSpace(w.Body.String()), "\n") {
			var event audit.Event
			if err := json.Unmarshal([]byte(line), &event); err != nil {
				t.Fatal(err)
			}
			events = append(events, event)
		}
		return events
	}
	for _, path := range []string{"/api/audit", "/api/audit/export"} {
		for _, role := range []string{auth.RoleViewer, auth.RoleOperator} {
			events := read(role, path)
			types := map[string]bool{}
			for _, event := range events {
				types[event.Type] = true
				for _, key := range []string{"source_address", "browser"} {
					if _, ok := event.Details[key]; ok {
						t.Errorf("%s reading %s sees %s on %s", role, path, key, event.Type)
					}
				}
			}
			if types[audit.EventSignInFailed] || !types[audit.EventUserRoleChanged] || !types[audit.EventSignInSucceeded] {
				t.Errorf("%s reading %s sees %v", role, path, types)
			}
		}
		seen := map[string]audit.Event{}
		for _, event := range read(auth.RoleAdmin, path) {
			seen[event.Type] = event
		}
		if len(seen) != 3 || seen[audit.EventSignInFailed].Details["source_address"] != "203.0.113.7" || seen[audit.EventUserRoleChanged].Details["browser"] != "Firefox on macOS" {
			t.Errorf("administrator reading %s sees %+v", path, seen)
		}
	}
	// Filtering cannot be used to learn about what is hidden.
	if events := read(auth.RoleViewer, "/api/audit?result=failed"); len(events) != 0 {
		t.Errorf("a filter exposed failed sign-ins: %+v", events)
	}
	// The stored history is not changed by who reads it.
	page, err := memory.QueryAuditEvents(context.Background(), audit.Query{Limit: 10})
	if err != nil || len(page.Events) != 3 || page.Events[0].Details["source_address"] == nil {
		t.Fatalf("stored events changed: %+v %v", page, err)
	}
}

func TestRefusedRequestIsRecordedWithItsOriginAndActorKind(t *testing.T) {
	server, memory := auditAccessServer(t)
	r := httptest.NewRequest(http.MethodPost, "/api/discovery", strings.NewReader("{}"))
	r.RemoteAddr = "192.0.2.10:4321"
	r.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Gecko/20100101 Firefox/125.0")
	r.Header.Set("Authorization", "Bearer "+auth.RoleViewer+strings.Repeat("-", 32))
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	page, err := memory.QueryAuditEvents(context.Background(), audit.Query{Family: string(audit.FamilyAuthorization), Limit: 10})
	if err != nil || len(page.Events) != 1 {
		t.Fatalf("events: %+v %v", page.Events, err)
	}
	event := page.Events[0]
	if event.Type != audit.EventAccessDenied || event.Actor.Type != audit.ActorServiceCredential || event.Actor.ID != auth.RoleViewer {
		t.Fatalf("denial: %+v", event)
	}
	if event.Details["source_address"] != "192.0.2.10" || event.Details["browser"] != "Firefox on macOS" {
		t.Fatalf("origin: %+v", event.Details)
	}
	if strings.Contains(w.Body.String(), "192.0.2.10") {
		t.Fatal("the response repeats the source address")
	}
}
