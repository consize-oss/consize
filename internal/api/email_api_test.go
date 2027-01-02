package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/email"
	"github.com/consize-oss/consize/internal/email/emailtest"
	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
)

const smtpFixture = "smtp-phrase-9914"

func emailSession(t *testing.T, s *Server, st *store.Postgres, name, role string) string {
	t.Helper()
	ctx := context.Background()
	user, err := st.CreateUser(ctx, store.NewUser{Username: name, Email: name + "@example.com", DisplayName: name, Role: role})
	if err != nil {
		t.Fatal(err)
	}
	// A person who must use MFA needs a factor for the session to be active.
	factor, err := st.AddPasskeyFactor(ctx, user.ID, "laptop", []byte("fixture-"+name), []byte("fixture-public-key"), 0)
	if err == nil {
		_, err = st.ConfirmMFAFactor(ctx, factor.ID)
	}
	if err != nil {
		t.Fatal(err)
	}
	held, _, err := s.sessions.Start(ctx, user.ID, store.AuthLocal)
	if err != nil {
		t.Fatal(err)
	}
	if held, err = s.sessions.CompleteMFA(ctx, held); err != nil {
		t.Fatal(err)
	}
	return held
}

func putEmail(s *Server, held string, body map[string]any) *httptest.ResponseRecorder {
	r := sendJSON("/api/settings/email", held, body)
	r.Method = http.MethodPut
	return do(s, r)
}

// sendTestEmail sends no body, which is the usual way to ask.
func sendTestEmail(s *Server, held string, headers ...string) *httptest.ResponseRecorder {
	r := browser(http.MethodPost, "/api/settings/email/test", held, headers...)
	r.Body, r.ContentLength = http.NoBody, 0
	return do(s, r)
}

func testKeyring(t *testing.T) *store.Keyring {
	t.Helper()
	ring, err := store.NewKeyring(store.SecretKey{ID: "k1", Key: bytes.Repeat([]byte{7}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	return ring
}

func TestPostgresEmailSettingsAPI(t *testing.T) {
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	s, st := postgresServer(t)()
	t.Cleanup(func() { st.Close() })
	admin := emailSession(t, s, st, "ada", store.RoleAdmin)
	server := emailtest.Start(t, emailtest.Options{Username: "mailer", Password: smtpFixture})
	var responses strings.Builder
	get := func(held string) *httptest.ResponseRecorder {
		w := do(s, browser("GET", "/api/settings/email", held))
		responses.WriteString(w.Body.String())
		return w
	}
	test := func(held string, headers ...string) *httptest.ResponseRecorder {
		w := sendTestEmail(s, held, headers...)
		responses.WriteString(w.Body.String())
		return w
	}
	signInStatus := func() string { return do(s, httptest.NewRequest("GET", "/api/auth/status", nil)).Body.String() }

	// Only an administrator who is signed in as a person.
	for _, role := range []string{store.RoleViewer, store.RoleOperator} {
		held := emailSession(t, s, st, role+"1", role)
		refused(t, role+" reads", get(held), 403, "permission_denied")
		refused(t, role+" saves", putEmail(s, held, map[string]any{}), 403, "permission_denied")
		refused(t, role+" tests", test(held), 403, "permission_denied")
	}
	for _, method := range []string{"GET", "PUT"} {
		r := httptest.NewRequest(method, "/api/settings/email", strings.NewReader("{}"))
		r.Header.Set("Authorization", "Bearer "+bearer("admin"))
		refused(t, method+" with a token", do(s, r), 401, "not_signed_in")
	}

	// Without settings, and then without a key.
	view := decode[emailSettingsView](t, get(admin), 200)
	if view.Configured || view.ManagedBy != "settings" || len(view.UnavailableFeatures) != 4 {
		t.Fatalf("%+v", view)
	}
	refused(t, "test without settings", test(admin), 409, "feature_not_configured")
	body := map[string]any{"host": "127.0.0.1", "port": server.Port, "encryption": "starttls", "username": "mailer", "password": smtpFixture,
		"sender_name": "Consize", "sender_address": "consize@example.com", "ca_certificate": server.CA, "timeout_seconds": 5}
	refused(t, "no key", putEmail(s, admin, body), 409, "feature_not_configured")
	st.SetIdentityKeyring(testKeyring(t))
	if !strings.Contains(signInStatus(), `"email_configured":false`) {
		t.Fatal("email is reported before it is configured")
	}

	// Mistakes name the field.
	for field, value := range map[string]any{"host": "smtp.example.com:25", "port": 0, "encryption": "none", "sender_address": "nobody",
		"ca_certificate": "text", "timeout_seconds": 60, "password": "", "username": ""} {
		bad := map[string]any{}
		for k, v := range body {
			bad[k] = v
		}
		bad[field] = value
		w := putEmail(s, admin, bad)
		if w.Code != 422 || !strings.Contains(w.Body.String(), `"`+field+`"`) {
			t.Errorf("%s: %d %s", field, w.Code, w.Body)
		}
	}
	w := putEmail(s, admin, body)
	responses.WriteString(w.Body.String())
	view = decode[emailSettingsView](t, w, 200)
	if !view.Configured || !view.CredentialStored || view.Username != "mailer" || len(view.Problems)+len(view.UnavailableFeatures) != 0 || view.TimeoutSeconds != 5 {
		t.Fatalf("%+v", view)
	}
	if !strings.Contains(signInStatus(), `"email_configured":true`) {
		t.Fatal("email is not reported")
	}

	// The test goes to the administrator and names only the configured address.
	if w := test(admin, "Host", "evil.example"); w.Code != 204 {
		t.Fatalf("test: %d %s", w.Code, w.Body)
	}
	got := server.Received()
	if len(got) != 1 || !strings.Contains(got[0].To, "<ada@example.com>") || !strings.Contains(got[0].Data, siteOrigin) || strings.Contains(got[0].Data, "evil.example") {
		t.Fatalf("%+v", got)
	}
	toSomeone := do(s, sendJSON("/api/settings/email/test", admin, map[string]string{"recipient": "sam@example.org"}))
	if toSomeone.Code != 422 || !strings.Contains(toSomeone.Body.String(), `"recipient"`) || len(server.Received()) != 1 {
		t.Fatalf("a test to someone else: %d %s", toSomeone.Code, toSomeone.Body)
	}
	if w := do(s, sendJSON("/api/settings/email/test", admin, map[string]string{"recipient": "Ada@example.com"})); w.Code != 204 {
		t.Fatalf("a test to yourself: %d %s", w.Code, w.Body)
	}
	if view = decode[emailSettingsView](t, get(admin), 200); view.LastAcceptedAt == nil || view.LastFailure != nil {
		t.Fatalf("%+v", view)
	}

	// Another server does not get the saved password.
	delete(body, "password")
	other := emailtest.Start(t, emailtest.Options{Username: "mailer", Password: "x"})
	body["port"], body["ca_certificate"] = other.Port, other.CA
	if w := putEmail(s, admin, body); w.Code != 422 || !strings.Contains(w.Body.String(), `"password"`) {
		t.Fatalf("another server: %d %s", w.Code, w.Body)
	}
	body["port"], body["ca_certificate"], body["sender_name"] = server.Port, server.CA, "Ops"
	if w := putEmail(s, admin, body); w.Code != 200 {
		t.Fatalf("a new sender name: %d %s", w.Code, w.Body)
	}

	// A failure says what to fix, without the server's own words.
	server.Set(func(o *emailtest.Options) { o.Password = "changed" })
	w = test(admin)
	refused(t, "wrong password", w, 502, "delivery_failed")
	if !strings.Contains(w.Body.String(), deliveryProblems[email.ReasonAuthentication]) {
		t.Fatalf("%s", w.Body)
	}
	if view = decode[emailSettingsView](t, get(admin), 200); view.LastFailure == nil || view.LastFailure.Reason != email.ReasonAuthentication {
		t.Fatalf("%+v", view)
	}
	limited := false
	for i := 0; i < 15 && !limited; i++ {
		w := test(admin)
		limited = w.Code == 429 && w.Header().Get("Retry-After") != ""
	}
	if !limited {
		t.Fatal("tests are not limited")
	}

	// The password is nowhere but in the sealed column.
	var events bytes.Buffer
	_ = json.NewEncoder(&events).Encode(do(s, browser("GET", "/api/audit?limit=200", admin)).Body.String())
	if !strings.Contains(events.String(), "email.settings_changed") {
		t.Fatal("the change is not in the audit history")
	}
	for where, text := range map[string]string{"responses": responses.String(), "logs": logged.String(), "audit": events.String()} {
		if strings.Contains(text, smtpFixture) {
			t.Errorf("the password is in the %s", where)
		}
	}
}

func TestPostgresDeploymentManagesEmail(t *testing.T) {
	s, st := postgresServer(t)()
	t.Cleanup(func() { st.Close() })
	st.SetIdentityKeyring(testKeyring(t))
	admin := emailSession(t, s, st, "ada", store.RoleAdmin)
	saved := map[string]any{"host": "saved.example.com", "port": 587, "encryption": "starttls", "sender_address": "saved@example.com"}
	if w := putEmail(s, admin, saved); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	server := emailtest.Start(t, emailtest.Options{Plain: true, Username: "mailer", Password: smtpFixture})
	t.Setenv("CON88_SMTP", smtpFixture)
	t.Setenv("CON88_ADMIN", bearer("admin"))
	cfg := bootstrap.Config{Auth: auth.Config{Enabled: true, Tokens: []auth.TokenConfig{{Subject: "admin", Role: auth.RoleAdmin, TokenEnv: "CON88_ADMIN"}}, TrustedProxies: []string{"10.0.0.5"}},
		Email: email.Config{Host: "127.0.0.1", Port: server.Port, Encryption: email.None, AllowUnencrypted: true, Username: "mailer", PasswordEnv: "CON88_SMTP", SenderAddress: "deployed@example.com"}}
	if _, err := NewServer(store.NewMemory(), plugin.NewManager(), policy.NewEngine(), cfg); err == nil {
		t.Fatal("email was accepted without PostgreSQL")
	}
	// The key comes from the configuration, as in a real installation.
	st.SetIdentityKeyring(nil)
	t.Setenv("CON88_SEAL", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	cfg.Auth.EncryptionKeys = []auth.EncryptionKey{{ID: "k1", Env: "CON88_SEAL"}}
	deployed, err := NewServer(st, plugin.NewManager(), policy.NewEngine(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	// The same session, asked through a server that has no public address.
	s.mailer = deployed.mailer
	w := do(s, browser("GET", "/api/settings/email", admin))
	view := decode[emailSettingsView](t, w, 200)
	if view.ManagedBy != "deployment" || view.SenderAddress != "deployed@example.com" || !view.CredentialStored || view.Encryption != "none" || strings.Contains(w.Body.String(), smtpFixture) ||
		strings.Join(view.Problems, ",") != "public_address_missing" || strings.Join(view.UnavailableFeatures, ",") != "email_verification,invitation,password_reset" {
		t.Fatalf("%s", w.Body)
	}
	refused(t, "a change", putEmail(s, admin, saved), 409, "managed_by_deployment")
	if w := sendTestEmail(s, admin); w.Code != 204 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if got := server.Received(); len(got) != 1 || !strings.Contains(got[0].From, "deployed@example.com") {
		t.Fatalf("%+v", got)
	}
}

// The server's own worker sends what a feature queues.
func TestPostgresServerSendsQueuedEmail(t *testing.T) {
	s, st := postgresServer(t)()
	t.Cleanup(func() { st.Close() })
	st.SetIdentityKeyring(testKeyring(t))
	server := emailtest.Start(t, emailtest.Options{})
	if err := st.SaveEmailSettings(context.Background(), email.Settings{Host: "127.0.0.1", Port: server.Port, Encryption: email.StartTLS, SenderAddress: "consize@example.com", CACertificate: server.CA, Timeout: email.DefaultTimeout}, nil); err != nil {
		t.Fatal(err)
	}
	link, err := s.mailer.Link("/reset", "t=abc")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.mailer.Queue(context.Background(), "reset-1", email.PurposeReset, "sam@example.org", email.Content{Subject: "Reset", Lines: []string{"You asked."},
		ButtonLabel: "Choose", Link: link, Expires: time.Now().Add(time.Hour), Unexpected: "Ignore it."}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = s.RunWorker(ctx); close(done) }()
	for limit := time.Now().Add(10 * time.Second); len(server.Received()) == 0 && time.Now().Before(limit); {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if got := server.Received(); len(got) != 1 || !strings.Contains(got[0].To, "sam@example.org") {
		t.Fatalf("received %+v", got)
	}
}

// Reading stays open for the whole session. A change does not.
func TestSignedInRoutesNeedRecentAuthenticationToChange(t *testing.T) {
	s, st := withSessions(t)
	held := signIn(t, s, "admin", true)
	st.Advance(session.RecentAuth)
	checked := 0
	for _, rt := range s.routes() {
		if !rt.signedIn {
			continue
		}
		for method := range rt.needs {
			checked++
			reached := false
			w := httptest.NewRecorder()
			guarded(s, rt, &reached)(w, browser(method, rt.pattern, held))
			if method == http.MethodGet {
				if !reached {
					t.Errorf("GET %s: %d %s", rt.pattern, w.Code, w.Body)
				}
				continue
			}
			refused(t, method+" "+rt.pattern, w, 403, "recent_authentication_required")
			if reached {
				t.Errorf("%s %s reached the handler", method, rt.pattern)
			}
		}
	}
	if checked < 3 {
		t.Fatalf("only %d routes were checked", checked)
	}
}
