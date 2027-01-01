package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/session/sessiontest"
	"github.com/consize-oss/consize/internal/store"
	"github.com/jackc/pgx/v5"
)

const (
	verifyPath = "/api/auth/setup/verify"
	setupPath  = "/api/auth/setup"
)

func setupBody(value string) map[string]string {
	return map[string]string{"token": value, "username": "sam", "email": "sam@example.com", "password": phraseA}
}

// withSetupToken gives a server that is waiting for setup, and its token.
func withSetupToken(t *testing.T) (*Server, *sessiontest.Store, string) {
	t.Helper()
	s, st := withPasswords(t)
	s.now = st.Clock
	value, hash, err := store.NewOneTimeSecret()
	if err != nil {
		t.Fatal(err)
	}
	st.OneTime[string(hash)] = store.OneTimeToken{Purpose: store.PurposeSetup, ExpiresAt: st.Now.Add(store.SetupLifetime)}
	return s, st, value
}

func issueToken(t *testing.T, st *store.Postgres) string {
	t.Helper()
	value, hash, err := store.NewOneTimeSecret()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateOneTimeToken(context.Background(), store.NewOneTimeToken{Purpose: store.PurposeSetup, Hash: hash, ExpiresAt: time.Now().Add(store.SetupLifetime)}); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestSetupTokenStates(t *testing.T) {
	s, st, value := withSetupToken(t)
	other, _, _ := store.NewOneTimeSecret()
	key := string(store.HashOneTimeSecret(value))
	live := st.OneTime[key]
	both := func(what string, status int, code, token string) {
		t.Helper()
		for _, path := range []string{verifyPath, setupPath} {
			clear(st.Limits)
			w := do(s, sendJSON(path, "", bodyFor(path, token)))
			refused(t, what+" "+path, w, status, code)
			if w.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("%s %s can be cached", what, path)
			}
		}
	}

	st.Advance(store.SetupLifetime - time.Second)
	w := do(s, sendJSON(verifyPath, "", map[string]string{"token": value}))
	if got := decode[struct {
		ExpiresAt time.Time `json:"expires_at"`
	}](t, w, 200); !got.ExpiresAt.Equal(live.ExpiresAt) {
		t.Fatalf("expires %v, want %v", got.ExpiresAt, live.ExpiresAt)
	}
	st.Advance(time.Second)
	both("at the expiry time", 410, "token_expired", value)

	live.ExpiresAt = st.Now.Add(time.Hour)
	used, revoked := live, live
	used.UsedAt, revoked.RevokedAt = &st.Now, &st.Now
	st.OneTime[key] = used
	both("used by another request just now", 409, "setup_complete", value)
	st.OneTime[key] = revoked
	both("replaced", 400, "token_invalid", value)
	st.OneTime[key] = live
	both("unknown", 400, "token_invalid", other)
	altered := "A" + value[1:]
	if altered == value {
		altered = "B" + value[1:]
	}
	both("altered", 400, "token_invalid", altered)
	for _, malformed := range []string{"", "short", value + "x", value + "=", strings.Repeat("!", 43)} {
		both("malformed", 400, "token_invalid", malformed)
	}
	reset := live
	reset.Purpose = store.PurposeReset
	st.OneTime[key] = reset
	both("for another purpose", 400, "token_invalid", value)

	st.OneTime[key] = live
	st.Instance.SetupCompletedAt = &st.Now
	both("after setup, real token", 409, "setup_complete", value)
	both("after setup, no token", 409, "setup_complete", "")
}

func bodyFor(path, value string) map[string]string {
	if path == verifyPath {
		return map[string]string{"token": value}
	}
	return setupBody(value)
}

// Setup answers only Consize's own page over a connection nobody can read.
func TestSetupTransport(t *testing.T) {
	s, _, value := withSetupToken(t)
	type headers map[string]string
	for _, tc := range []struct {
		what, peer, host string
		headers          headers
		code             string
	}{
		{"trusted HTTPS", "10.0.0.5:4000", "api", headers{"X-Forwarded-Proto": "https", "X-Forwarded-Host": siteHost, "Origin": siteOrigin}, ""},
		{"port-forward", "127.0.0.1:4000", "127.0.0.1:3030", headers{"Origin": "http://127.0.0.1:3030"}, ""},
		{"port-forward by name", "127.0.0.1:4000", "localhost:3030", headers{"Origin": "http://localhost:3030"}, ""},
		{"public HTTP", "203.0.113.9:4000", siteHost, headers{"Origin": "http://" + siteHost}, "csrf_failed"},
		{"public HTTP through the proxy", "10.0.0.5:4000", "api", headers{"X-Forwarded-Proto": "http", "X-Forwarded-Host": siteHost, "Origin": "http://" + siteHost}, "csrf_failed"},
		{"HTTPS claimed by an untrusted peer", "203.0.113.9:4000", siteHost, headers{"X-Forwarded-Proto": "https", "Origin": siteOrigin}, "insecure_transport"},
		{"loopback claimed by an untrusted peer", "203.0.113.9:4000", "127.0.0.1:3030", headers{"Origin": "http://127.0.0.1:3030"}, "insecure_transport"},
		{"rebound name over a port-forward", "127.0.0.1:4000", "rebound.example.net:3030", headers{"Origin": "http://rebound.example.net:3030"}, "csrf_failed"},
		{"another site over a port-forward", "127.0.0.1:4000", "127.0.0.1:3030", headers{"Origin": "http://rebound.example.net:3030"}, "csrf_failed"},
		{"another port on this machine", "127.0.0.1:4000", "127.0.0.1:3030", headers{"Origin": "http://127.0.0.1:9999"}, "csrf_failed"},
		{"untrusted host over HTTPS", "10.0.0.5:4000", "api", headers{"X-Forwarded-Proto": "https", "X-Forwarded-Host": "rebound.example.net", "Origin": "https://rebound.example.net"}, "csrf_failed"},
		{"public HTTP without an origin", "203.0.113.9:4000", siteHost, headers{}, "insecure_transport"},
		{"rebound name without an origin", "127.0.0.1:4000", "rebound.example.net:3030", headers{}, "insecure_transport"},
		{"no origin", "127.0.0.1:4000", "127.0.0.1:3030", headers{}, "csrf_failed"},
	} {
		for _, path := range []string{verifyPath, setupPath} {
			if tc.code == "" && path == setupPath {
				continue // Creating the account is covered with PostgreSQL.
			}
			r := sendJSON(path, "", bodyFor(path, value))
			for _, name := range []string{"X-Forwarded-Proto", "X-Forwarded-Host", "Origin"} {
				r.Header.Del(name)
			}
			r.RemoteAddr, r.Host = tc.peer, tc.host
			for name, v := range tc.headers {
				r.Header.Set(name, v)
			}
			w := do(s, r)
			if tc.code == "" {
				if w.Code != 200 {
					t.Errorf("%s: %d %s", tc.what, w.Code, w.Body)
				}
				continue
			}
			refused(t, tc.what+" "+path, w, 403, tc.code)
		}
	}
}

func TestSetupRequestShape(t *testing.T) {
	s, _, value := withSetupToken(t)
	// A token in the address would stay in browser history and proxy logs.
	refused(t, "token in the address", do(s, sendJSON(verifyPath+"?"+url.Values{"token": {value}}.Encode(), "", map[string]string{})), 400, "token_invalid")
	refused(t, "unknown field", do(s, sendJSON(setupPath, "", map[string]string{"token": value, "role": "admin"})), 400, "invalid_request")
	if w := do(s, browser("GET", setupPath, "")); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", w.Code)
	}
	// Only someone with a live token may use the field checks.
	wrong := setupBody(strings.Repeat("A", 43))
	wrong["username"] = "!"
	refused(t, "bad fields without a token", do(s, sendJSON(setupPath, "", wrong)), 400, "token_invalid")

	w := do(s, sendJSON(setupPath, "", map[string]string{"token": value, "username": "!", "email": "nope", "password": "short"}))
	got := decode[validationError](t, w, 422)
	if got.Code != "validation_failed" || len(got.Violations) != 3 || got.Violations[0].Field != "username" || got.Violations[1].Field != "email" || got.Violations[2].Field != "password" {
		t.Fatalf("%+v", got)
	}
}

func TestSetupNeedsAccounts(t *testing.T) {
	s, _, _ := apiFixture(t)
	withPrincipals(t, s)
	refused(t, "no PostgreSQL", do(s, sendJSON(verifyPath, "", map[string]string{"token": ""}, "Origin", "http://127.0.0.1:3030")), 409, "feature_not_configured")
}

func TestPostgresSetupFromStartToFinish(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx, open := context.Background(), postgresServer(t)
	s, st := open()
	s.hasher = testHasher(t, 64)
	old := issueToken(t, st)
	value := issueToken(t, st)
	refused(t, "replaced token", do(s, sendJSON(setupPath, "", setupBody(old))), 400, "token_invalid")

	// A refused attempt leaves the token usable.
	weak := setupBody(value)
	weak["password"] = "short"
	refused(t, "weak password", do(s, sendJSON(setupPath, "", weak)), 422, "validation_failed")
	if w := do(s, sendJSON(verifyPath, "", map[string]string{"token": value})); w.Code != 200 {
		t.Fatalf("token after a refused attempt: %d %s", w.Code, w.Body)
	}

	// Eight people race with one token: one account is created.
	var group sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		group.Add(1)
		go func() {
			defer group.Done()
			body := setupBody(value)
			body["username"], body["email"] = fmt.Sprintf("sam%d", i), fmt.Sprintf("sam%d@example.com", i)
			w := do(s, sendJSON(setupPath, "", body, from(fmt.Sprintf("203.0.113.%d", i+1))...))
			codes[i] = w.Code
			if w.Code == 201 {
				if got := strings.TrimSpace(w.Body.String()); got != fmt.Sprintf(`{"username":"sam%d","verification_email_sent":false}`, i) {
					t.Errorf("created: %s", got)
				}
				if len(w.Result().Cookies()) != 0 {
					t.Error("setup gave out a session")
				}
			} else {
				refused(t, "lost the race", w, 409, "setup_complete")
			}
		}()
	}
	group.Wait()
	winner := -1
	for i, code := range codes {
		if code == 201 {
			if winner >= 0 {
				t.Fatal("two administrators were created")
			}
			winner = i
		}
	}
	if winner < 0 {
		t.Fatalf("no administrator was created: %v", codes)
	}
	name := fmt.Sprintf("sam%d", winner)
	user, err := st.FindUser(ctx, name)
	if err != nil || user.Role != store.RoleAdmin || user.EmailVerifiedAt != nil {
		t.Fatalf("%+v %v", user, err)
	}

	// The new administrator can do nothing until MFA is set up.
	held := heldCookie(t, do(s, signInRequest(name, phraseA)))
	for _, call := range [][2]string{{"GET", "/api/resources"}, {"GET", "/api/plugins"}, {"POST", "/api/discovery"}, {"POST", "/api/account/password"}} {
		refused(t, "before MFA "+call[1], do(s, browser(call[0], call[1], held)), 403, "mfa_enrolment_required")
	}

	// A lost response: both a retry and the public status say setup is done.
	closed := func(when string, s *Server) {
		t.Helper()
		for _, path := range []string{verifyPath, setupPath} {
			refused(t, when+" "+path, do(s, sendJSON(path, "", bodyFor(path, value))), 409, "setup_complete")
		}
		if w := do(s, browser("GET", "/api/auth/status", "")); !strings.Contains(w.Body.String(), `"setup_required":false`) {
			t.Errorf("%s: %s", when, w.Body)
		}
	}
	closed("after setup", s)

	events := securityEvents(t, s)
	count := map[string]int{}
	for _, event := range events {
		count[event.Type]++
		switch event.Type {
		case audit.EventFirstAdminCreated, audit.EventSetupCodeConsumed:
			if event.Actor.ID != user.ID || event.Result != audit.ResultSucceeded || event.Details["source_address"] == nil {
				t.Errorf("%+v", event)
			}
		case audit.EventSetupCodeRejected:
			if event.Actor.ID != "anonymous" || event.Result != audit.ResultDenied || event.Details["source_address"] == nil {
				t.Errorf("%+v", event)
			}
		}
	}
	if count[audit.EventSetupCodeIssued] != 2 || count[audit.EventSetupCodeConsumed] != 1 || count[audit.EventFirstAdminCreated] != 1 || count[audit.EventSetupCodeRejected] < 1 {
		t.Errorf("events %v", count)
	}
	for _, event := range audit.Restrict(events, false) {
		if event.Type == audit.EventSetupCodeRejected || event.Details["source_address"] != nil {
			t.Errorf("only administrators may see %+v", event)
		}
	}

	db, err := pgx.Connect(ctx, os.Getenv("CONSIZE_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)
	schema := newestAPISchema(t, db)
	dump := everyRow(t, db, schema)
	listed, _ := json.Marshal(events)
	if !strings.Contains(dump, name) || !strings.Contains(logs.String(), setupPath) {
		t.Fatal("the search looked in the wrong place")
	}
	for where, text := range map[string]string{"database": dump, "audit events": string(listed), "logs": logs.String()} {
		for what, secret := range map[string]string{"setup token": value, "replaced token": old, "password": phraseA} {
			if strings.Contains(text, secret) {
				t.Errorf("the %s is in the %s", what, where)
			}
		}
	}

	// Completion is its own state: no people left must not mean setup is open.
	st.Close()
	if _, err := db.Exec(ctx, `UPDATE `+schema+`.users SET status = 'disabled'`); err == nil {
		t.Error("the last administrator was disabled")
	}
	if _, err := db.Exec(ctx, `TRUNCATE `+schema+`.users CASCADE`); err != nil {
		t.Fatal(err)
	}
	s, st = open()
	t.Cleanup(func() { st.Close() })
	closed("after a restart with no people", s)
	if _, err := st.CreateOneTimeToken(ctx, store.NewOneTimeToken{Purpose: store.PurposeSetup, Hash: store.HashOneTimeSecret("another"), ExpiresAt: time.Now().Add(time.Hour)}); err == nil {
		t.Error("a token was issued after setup")
	}
}

func newestAPISchema(t *testing.T, db *pgx.Conn) string {
	t.Helper()
	var schema string
	if err := db.QueryRow(context.Background(), `SELECT nspname FROM pg_namespace WHERE nspname LIKE 'consize\_api\_%' ORDER BY oid DESC LIMIT 1`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	return schema
}

// everyRow returns every row of every table as text.
func everyRow(t *testing.T, db *pgx.Conn, schema string) string {
	t.Helper()
	ctx := context.Background()
	rows, err := db.Query(ctx, `SELECT tablename FROM pg_tables WHERE schemaname = $1`, schema)
	if err != nil {
		t.Fatal(err)
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(tables) < 10 {
		t.Fatalf("%d tables: %v", len(tables), err)
	}
	var out strings.Builder
	for _, table := range tables {
		var text string
		if err := db.QueryRow(ctx, `SELECT coalesce(string_agg(t::text, ' '), '') FROM `+pgx.Identifier{schema, table}.Sanitize()+` t`).Scan(&text); err != nil {
			t.Fatal(err)
		}
		out.WriteString(text + "\n")
	}
	return out.String()
}
