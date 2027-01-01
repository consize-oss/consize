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

// Hiding failed attempts happens while selecting, so a reader's page is full
// and paging never stalls on hidden events.
func TestHiddenEventsDoNotShortenPages(t *testing.T) {
	server, memory := auditAccessServer(t)
	for i := 0; i < 5; i++ {
		for _, eventType := range []string{audit.EventSignInFailed, audit.EventSignInMFAFailed, audit.EventUserRoleChanged} {
			spec, _ := audit.Lookup(eventType)
			event, err := spec.Event(audit.Occurrence{Actor: audit.Actor{Type: audit.ActorPerson, ID: "user-1"}, CorrelationID: "c"}, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := memory.AppendAuditEvent(context.Background(), event); err != nil {
				t.Fatal(err)
			}
		}
	}
	for role, want := range map[string]int{auth.RoleViewer: 5, auth.RoleAdmin: 15} {
		var sizes []int
		total, cursor := 0, ""
		for pages := 0; pages < 20; pages++ {
			w := auditAccessRequest(server, role, "/api/audit?limit=2&cursor="+cursor)
			if w.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", role, w.Code, w.Body.String())
			}
			var page audit.Page
			if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
			sizes, total, cursor = append(sizes, len(page.Events)), total+len(page.Events), page.NextCursor
			if cursor == "" {
				break
			}
			if len(page.Events) != 2 {
				t.Errorf("%s got a short page of %d before the last one", role, len(page.Events))
			}
		}
		if total != want {
			t.Errorf("%s saw %d events across pages %v, want %d", role, total, sizes, want)
		}
	}
}

// People are recorded by ID. The label beside it is only for reading.
func TestSessionActorsCarryALabelBesideTheirID(t *testing.T) {
	s, users := withSessions(t)
	users.SetUser("viewer", func(u *store.User) { u.DisplayName = "Vera Viewer" })
	users.SetUser("operator", func(u *store.User) { u.DisplayName = "" })

	signOut := do(s, browser("POST", "/api/auth/sign-out", signIn(t, s, "viewer", false)))
	denied := do(s, browser("POST", "/api/discovery", signIn(t, s, "viewer", false)))
	unlabelled := do(s, browser("POST", "/api/auth/sign-out", signIn(t, s, "operator", false)))
	if signOut.Code != http.StatusNoContent || denied.Code != http.StatusForbidden || unlabelled.Code != http.StatusNoContent {
		t.Fatalf("statuses %d %d %d", signOut.Code, denied.Code, unlabelled.Code)
	}
	page, err := s.st.(audit.Store).QueryAuditEvents(context.Background(), audit.Query{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{}
	for _, event := range page.Events {
		if event.Actor.Type == audit.ActorPerson {
			labels[event.Type+"/"+event.Actor.ID] = event.Actor.Display
		}
	}
	want := map[string]string{
		"session.signed_out/viewer":   "Vera Viewer",
		"access.denied/viewer":        "Vera Viewer",
		"session.signed_out/operator": "operator",
	}
	for key, label := range want {
		if labels[key] != label {
			t.Errorf("%s labelled %q, want %q (all: %v)", key, labels[key], label, labels)
		}
	}
}
