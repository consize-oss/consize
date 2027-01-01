package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/email"
	"github.com/consize-oss/consize/internal/email/emailtest"
)

const (
	emailSite     = "https://consize.example.com"
	phraseFixture = "smtp-phrase-7731"
)

type emailClock struct{ time.Time }

func emailFixture(t *testing.T, opts emailtest.Options) (*Postgres, *email.Mailer, *emailtest.Server, *emailClock) {
	t.Helper()
	st := identityTestStore(t)
	clock := &emailClock{time.Now().UTC().Truncate(time.Millisecond)}
	st.now = func() time.Time { return clock.Time }
	server := emailtest.Start(t, opts)
	if err := st.SaveEmailSettings(identityAuditContext("admin-1"), emailSettingsFor(server), nil); err != nil {
		t.Fatal(err)
	}
	return st, email.New(st, nil, emailSite).WithClock(st.now), server, clock
}

func emailSettingsFor(s *emailtest.Server) email.Settings {
	return email.Settings{Host: "127.0.0.1", Port: s.Port, Encryption: email.StartTLS, SenderAddress: "consize@example.com", CACertificate: s.CA, Timeout: 5 * time.Second}
}

func queueEmail(t *testing.T, m *email.Mailer, id string, expires time.Time) {
	t.Helper()
	c := email.Content{Subject: "Reset", Lines: []string{"You asked for it."}, Unexpected: "Ignore it."}
	if !expires.IsZero() {
		c.Expires, c.ButtonLabel = expires, "Choose"
		c.Link, _ = m.Link("/reset", "t=link-secret-551")
	}
	if err := m.Queue(context.Background(), id, email.PurposeReset, "sam@example.org", c); err != nil {
		t.Fatal(err)
	}
}

// drain runs the worker until nothing more is due.
func drain(t *testing.T, m *email.Mailer, until func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()
	for limit := time.Now().Add(10 * time.Second); !until(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(limit) {
			cancel()
			t.Fatal("the worker did not get there")
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type emailRow struct {
	state, reason string
	attempts      int
	sealed        bool
	next          time.Time
}

func readEmail(t *testing.T, st *Postgres, id string) (r emailRow) {
	t.Helper()
	if err := st.pool.QueryRow(context.Background(), `SELECT state, failure_reason, attempts, sealed_message IS NOT NULL, next_attempt_at FROM email_messages WHERE id = $1`, id).
		Scan(&r.state, &r.reason, &r.attempts, &r.sealed, &r.next); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestPostgresEmailSettingsKeepThePasswordSealed(t *testing.T) {
	st := identityTestStore(t)
	ctx := identityAuditContext("admin-1")
	if _, _, err := st.GetEmailSettings(ctx); !errors.Is(err, email.ErrNotConfigured) {
		t.Fatalf("before any: %v", err)
	}
	s := email.Settings{Host: "smtp.example.com", Port: 587, Encryption: email.StartTLS, Username: "mailer", SenderAddress: "consize@example.com", Timeout: 15 * time.Second}
	if err := st.SaveEmailSettings(ctx, s, nil); !errors.Is(err, email.ErrCredentialNeeded) {
		t.Fatalf("a username without a password: %v", err)
	}
	phrase := phraseFixture
	if err := st.SaveEmailSettings(ctx, s, &phrase); err != nil {
		t.Fatal(err)
	}
	if got, stored, err := st.GetEmailSettings(ctx); err != nil || !stored || got != s {
		t.Fatalf("%+v %v %v", got, stored, err)
	}
	if got, err := st.OpenEmailSettings(ctx); err != nil || got.Password != phrase {
		t.Fatalf("opened %v", err)
	}
	var sealed []byte
	if err := st.pool.QueryRow(ctx, `SELECT sealed_credential FROM email_settings`).Scan(&sealed); err != nil || bytes.Contains(sealed, []byte(phrase)) {
		t.Fatalf("the password is readable in the database: %v", err)
	}

	// The same server keeps the password; any other needs it again.
	s.SenderName = "Consize"
	if err := st.SaveEmailSettings(ctx, s, nil); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*email.Settings){
		"host": func(s *email.Settings) { s.Host = "evil.example" }, "port": func(s *email.Settings) { s.Port = 2525 },
		"username": func(s *email.Settings) { s.Username = "other" }, "authority": func(s *email.Settings) { s.CACertificate = "pem" },
	} {
		next := s
		change(&next)
		if err := st.SaveEmailSettings(ctx, next, nil); !errors.Is(err, email.ErrCredentialNeeded) {
			t.Errorf("a new %s kept the password: %v", name, err)
		}
	}
	// A changed row does not open either.
	if _, err := st.pool.Exec(ctx, `UPDATE email_settings SET host = 'evil.example'`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.OpenEmailSettings(ctx); !errors.Is(err, ErrKeyWrong) {
		t.Fatalf("a password moved to another server: %v", err)
	}
	// Without a username there is nothing to keep.
	s.Username = ""
	if err := st.SaveEmailSettings(ctx, s, nil); err != nil {
		t.Fatal(err)
	}
	if _, stored, _ := st.GetEmailSettings(ctx); stored {
		t.Fatal("the password outlived its username")
	}
	// Saving the same again is not an event.
	before := len(identityEvents(t, st, audit.EventEmailSettingsChanged))
	if err := st.SaveEmailSettings(ctx, s, nil); err != nil {
		t.Fatal(err)
	}
	events := identityEvents(t, st, audit.EventEmailSettingsChanged)
	if before != 3 || len(events) != 3 {
		t.Fatalf("%d then %d events, want 3", before, len(events))
	}
	if text := fmt.Sprint(events); strings.Contains(text, phrase) || !strings.Contains(text, "smtp_credential") || events[0].Actor.ID != "admin-1" {
		t.Fatalf("events: %s", text)
	}
	st.SetIdentityKeyring(nil)
	s.Username = "mailer"
	if err := st.SaveEmailSettings(ctx, s, &phrase); !errors.Is(err, ErrKeyMissing) {
		t.Fatalf("without a key: %v", err)
	}
}

func TestPostgresEmailIsSentOnceAndForgotten(t *testing.T) {
	st, m, server, clock := emailFixture(t, emailtest.Options{})
	queueEmail(t, m, "reset-1", clock.Add(time.Hour))
	queueEmail(t, m, "reset-1", clock.Add(time.Hour))
	var sealed []byte
	if err := st.pool.QueryRow(context.Background(), `SELECT sealed_message FROM email_messages`).Scan(&sealed); err != nil || bytes.Contains(sealed, []byte("link-secret")) || bytes.Contains(sealed, []byte("sam@")) {
		t.Fatalf("a waiting message is readable: %v", err)
	}
	// Two servers run the worker at once.
	other := email.New(st, nil, emailSite).WithClock(st.now)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { _ = other.Run(ctx); close(stopped) }()
	drain(t, m, func() bool { return readEmail(t, st, "reset-1").state == "accepted" })
	cancel()
	<-stopped
	got := server.Received()
	if len(got) != 1 || !strings.Contains(got[0].Data, "reset-1@example.com") {
		t.Fatalf("received %d", len(got))
	}
	if row := readEmail(t, st, "reset-1"); row.sealed {
		t.Fatal("the content was kept")
	}
	if status, err := m.Status(context.Background()); err != nil || status.Queued != 0 || status.LastAccepted == nil || status.LastFailure != nil {
		t.Fatalf("%+v %v", status, err)
	}
	if len(identityEvents(t, st, audit.EventEmailDeliveryFailed)) != 0 {
		t.Fatal("a success was recorded as a failure")
	}
	clock.Time = clock.Add(emailRecordRetention + time.Hour)
	if err := st.CleanEmails(context.Background()); err != nil {
		t.Fatal(err)
	}
	var left int
	if _ = st.pool.QueryRow(context.Background(), `SELECT count(*) FROM email_messages`).Scan(&left); left != 0 {
		t.Fatal("an old record was kept")
	}
}

func TestPostgresEmailRetriesThenGivesUp(t *testing.T) {
	st, m, server, clock := emailFixture(t, emailtest.Options{Replies: map[string]string{"RCPT": "451 later"}})
	queueEmail(t, m, "reset-1", clock.Add(24*time.Hour))
	for attempt, wait := range []time.Duration{30 * time.Second, 2 * time.Minute, 8 * time.Minute, 32 * time.Minute, 0} {
		drain(t, m, func() bool {
			r := readEmail(t, st, "reset-1")
			return r.attempts == attempt+1 && r.reason == email.ReasonTemporary
		})
		row := readEmail(t, st, "reset-1")
		if wait == 0 {
			if row.state != "failed" || row.sealed {
				t.Fatalf("after the last attempt: %+v", row)
			}
			break
		}
		if row.state != "queued" || row.next.Sub(clock.Time) != wait {
			t.Fatalf("attempt %d: %+v, next in %s, want %s", attempt+1, row, row.next.Sub(clock.Time), wait)
		}
		clock.Time = row.next
	}
	if server.Connections() != 5 {
		t.Fatalf("%d connections", server.Connections())
	}
	failed := onlyEvent(t, st, audit.EventEmailDeliveryFailed)
	if failed.Details["operation"] != email.PurposeReset || failed.Details["error_code"] != email.ReasonTemporary || strings.Contains(fmt.Sprint(failed), "sam@example.org") {
		t.Fatalf("%+v", failed)
	}
	if status, _ := m.Status(context.Background()); status.LastFailure == nil || status.FailureReason != email.ReasonTemporary {
		t.Fatalf("%+v", status)
	}
}

func TestPostgresEmailRejectionIsFinal(t *testing.T) {
	st, m, server, clock := emailFixture(t, emailtest.Options{Replies: map[string]string{"RCPT": "550 no"}})
	queueEmail(t, m, "reset-1", clock.Add(time.Hour))
	drain(t, m, func() bool { return readEmail(t, st, "reset-1").state == "failed" })
	if server.Connections() != 1 || onlyEvent(t, st, audit.EventEmailDeliveryFailed).Details["error_code"] != email.ReasonRejected {
		t.Fatal("a rejection was tried again")
	}
}

// A process that dies while sending leaves the message claimed. Another one
// takes it after the lease, under the same message ID.
func TestPostgresEmailSurvivesARestart(t *testing.T) {
	st, m, server, clock := emailFixture(t, emailtest.Options{})
	ctx := context.Background()
	queueEmail(t, m, "reset-1", clock.Add(time.Hour))
	dead, err := st.ClaimEmail(ctx)
	if err != nil || dead == nil {
		t.Fatalf("%v %v", dead, err)
	}
	if again, err := st.ClaimEmail(ctx); again != nil || err != nil {
		t.Fatalf("claimed twice: %v %v", again, err)
	}
	clock.Time = clock.Add(email.Lease + time.Second)
	next, err := st.ClaimEmail(ctx)
	if err != nil || next == nil || next.Attempt != 2 || next.Message != dead.Message {
		t.Fatalf("after the lease: %+v %v", next, err)
	}
	// The first one was only slow. Its late answer changes nothing.
	if err := st.FinishEmail(ctx, *dead, &email.SendError{Reason: email.ReasonRejected, Permanent: true}, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if row := readEmail(t, st, "reset-1"); row.state != "queued" {
		t.Fatalf("an old attempt finished the message: %+v", row)
	}
	clock.Time = clock.Add(email.Lease + time.Second)
	drain(t, m, func() bool { return readEmail(t, st, "reset-1").state == "accepted" })
	if len(server.Received()) != 1 {
		t.Fatal("not sent after the restart")
	}
}

func TestPostgresExpiredEmailIsNotSent(t *testing.T) {
	st, m, server, clock := emailFixture(t, emailtest.Options{})
	ctx := context.Background()
	queueEmail(t, m, "reset-1", clock.Add(time.Minute))
	queueEmail(t, m, "under-way", clock.Add(time.Minute))
	if _, err := st.pool.Exec(ctx, `UPDATE email_messages SET next_attempt_at = $1, attempts = 1 WHERE id = 'under-way'`, clock.Add(email.Lease)); err != nil {
		t.Fatal(err)
	}
	clock.Time = clock.Add(time.Minute)
	if got, err := st.ClaimEmail(ctx); got != nil || err != nil {
		t.Fatalf("an expired link was claimed: %v %v", got, err)
	}
	drain(t, m, func() bool { return readEmail(t, st, "reset-1").state == "failed" })
	if row := readEmail(t, st, "reset-1"); row.reason != email.ReasonExpired || row.sealed {
		t.Fatalf("%+v", row)
	}
	if row := readEmail(t, st, "under-way"); row.state != "queued" {
		t.Fatalf("a message being sent was ended: %+v", row)
	}
	if server.Connections() != 0 || onlyEvent(t, st, audit.EventEmailDeliveryFailed).Details["error_code"] != email.ReasonExpired {
		t.Fatal("expiry was not recorded correctly")
	}
}

func TestPostgresEmailNeedsSettingsAndAKey(t *testing.T) {
	st := identityTestStore(t)
	m := email.New(st, nil, emailSite)
	c := email.Content{Subject: "Hi", Lines: []string{"x"}, Unexpected: "y"}
	if err := m.Queue(context.Background(), "a", email.PurposeNotice, "sam@example.org", c); !errors.Is(err, email.ErrNotConfigured) {
		t.Fatalf("no settings: %v", err)
	}
	server := emailtest.Start(t, emailtest.Options{})
	if err := st.SaveEmailSettings(context.Background(), emailSettingsFor(server), nil); err != nil {
		t.Fatal(err)
	}
	c.Link, c.ButtonLabel, c.Expires = "https://evil.example/x", "Open", time.Now().Add(time.Hour)
	if err := m.Queue(context.Background(), "a", email.PurposeNotice, "sam@example.org", c); !errors.Is(err, email.ErrNoPublicAddress) {
		t.Fatalf("a link elsewhere: %v", err)
	}
	st.SetIdentityKeyring(nil)
	c.Link, c.ButtonLabel, c.Expires = "", "", time.Time{}
	if err := m.Queue(context.Background(), "a", email.PurposeNotice, "sam@example.org", c); !errors.Is(err, email.ErrNotConfigured) {
		t.Fatalf("no key: %v", err)
	}
}

func TestPostgresEmailKeyRotation(t *testing.T) {
	st, m, server, clock := emailFixture(t, emailtest.Options{Username: "mailer", Password: phraseFixture})
	ctx, phrase := context.Background(), phraseFixture
	s := emailSettingsFor(server)
	s.Username = "mailer"
	if err := st.SaveEmailSettings(ctx, s, &phrase); err != nil {
		t.Fatal(err)
	}
	queueEmail(t, m, "reset-1", clock.Add(time.Hour))
	both, _ := NewKeyring(identityTestKey("k2", 2), identityTestKey("k1", 1))
	st.SetIdentityKeyring(both)
	if n, err := st.RotateSecretKey(ctx); n != 2 || err != nil {
		t.Fatalf("%d %v", n, err)
	}
	if n, err := st.RotateSecretKey(ctx); n != 0 || err != nil {
		t.Fatalf("again: %d %v", n, err)
	}
	only, _ := NewKeyring(identityTestKey("k2", 2))
	st.SetIdentityKeyring(only)
	drain(t, m, func() bool { return readEmail(t, st, "reset-1").state == "accepted" })
	if got := server.SignIns(); len(got) != 1 || got[0] != "mailer:"+phrase {
		t.Fatal("the password did not survive the rotation")
	}
}
