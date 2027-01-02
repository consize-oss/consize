package email

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/email/emailtest"
)

const site = "https://consize.example.com"

func settingsFor(s *emailtest.Server, encryption string) Settings {
	return Settings{Host: "127.0.0.1", Port: s.Port, Encryption: encryption, SenderName: "Consize", SenderAddress: "consize@example.com", CACertificate: s.CA, Timeout: 5 * time.Second}
}

func message(t *testing.T, c Content) Message {
	t.Helper()
	if c.Subject == "" {
		c.Subject = "Hello"
	}
	if c.Lines == nil {
		c.Lines = []string{"A line."}
	}
	c.Unexpected = "Ignore it."
	m, err := render("m1", "sam@example.org", site, c)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func wantReason(t *testing.T, err error, reason string, permanent bool) {
	t.Helper()
	var failed *SendError
	if !errors.As(err, &failed) || failed.Reason != reason || failed.Permanent != permanent {
		t.Fatalf("got %v (%+v), want %s, permanent %v", err, failed, reason, permanent)
	}
}

func TestSendWithEachEncryptionAndSignIn(t *testing.T) {
	for name, tc := range map[string]struct {
		encryption string
		opts       emailtest.Options
	}{
		"starttls, no account": {StartTLS, emailtest.Options{}},
		"starttls, plain":      {StartTLS, emailtest.Options{Username: "mailer", Password: "p4ss phrase"}},
		"tls, login":           {TLS, emailtest.Options{TLS: true, Username: "mailer", Password: "p4ss phrase", Login: true}},
		"none on this machine": {None, emailtest.Options{Plain: true}},
	} {
		t.Run(name, func(t *testing.T) {
			server := emailtest.Start(t, tc.opts)
			s := settingsFor(server, tc.encryption)
			user, pass := tc.opts.Username, tc.opts.Password
			s.Username, s.Password = user, pass
			if err := Send(context.Background(), s, message(t, Content{})); err != nil {
				t.Fatal(err)
			}
			got := server.Received()
			if len(got) != 1 || !strings.Contains(got[0].From, "<consize@example.com>") || !strings.Contains(got[0].To, "<sam@example.org>") {
				t.Fatalf("received %+v", got)
			}
		})
	}
}

func TestSendFailures(t *testing.T) {
	account := emailtest.Options{Username: "mailer", Password: "right"}
	for name, tc := range map[string]struct {
		opts      emailtest.Options
		change    func(*Settings)
		reason    string
		permanent bool
	}{
		"sign-in refused":         {account, func(s *Settings) { s.Username, s.Password = "mailer", "wrong" }, ReasonAuthentication, false},
		"no sign-in offered":      {emailtest.Options{}, func(s *Settings) { s.Username, s.Password = "mailer", "right" }, ReasonAuthentication, false},
		"untrusted certificate":   {emailtest.Options{}, func(s *Settings) { s.CACertificate = "" }, ReasonCertificate, false},
		"untrusted, tls":          {emailtest.Options{TLS: true}, func(s *Settings) { s.Encryption, s.CACertificate = TLS, "" }, ReasonCertificate, false},
		"certificate, other name": {emailtest.Options{}, func(s *Settings) { s.Host = "localhost" }, ReasonCertificate, false},
		"starttls not offered":    {emailtest.Options{Plain: true, Username: "mailer", Password: "right"}, func(s *Settings) { s.Username, s.Password = "mailer", "right" }, ReasonEncryption, false},
		"tls to a plain port":     {emailtest.Options{}, func(s *Settings) { s.Encryption = TLS }, ReasonEncryption, false},
		"recipient refused":       {emailtest.Options{Replies: map[string]string{"RCPT": "550 no such user"}}, nil, ReasonRejected, true},
		"sender refused":          {emailtest.Options{Replies: map[string]string{"MAIL": "553 not allowed"}}, nil, ReasonRejected, true},
		"message refused":         {emailtest.Options{Replies: map[string]string{".": "554 spam"}}, nil, ReasonRejected, true},
		"busy":                    {emailtest.Options{Replies: map[string]string{"RCPT": "451 later"}}, nil, ReasonTemporary, false},
		"nothing listening":       {emailtest.Options{}, func(s *Settings) { s.Port = 1 }, ReasonConnection, false},
		"no answer":               {emailtest.Options{Silent: true}, func(s *Settings) { s.Timeout = 200 * time.Millisecond }, ReasonTimeout, false},
		"no answer, tls":          {emailtest.Options{Silent: true}, func(s *Settings) { s.Encryption, s.Timeout = TLS, 200*time.Millisecond }, ReasonTimeout, false},
		"none to another machine": {emailtest.Options{}, func(s *Settings) { s.Encryption, s.Host = None, "0.0.0.0" }, ReasonEncryption, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := emailtest.Start(t, tc.opts)
			s := settingsFor(server, StartTLS)
			if tc.change != nil {
				tc.change(&s)
			}
			err := Send(context.Background(), s, message(t, Content{}))
			wantReason(t, err, tc.reason, tc.permanent)
			if text := err.Error(); strings.Contains(text, "wrong") || strings.Contains(text, "right") || strings.Contains(text, "such user") {
				t.Fatalf("the error repeats the server or a password: %s", text)
			}
			if len(server.Received()) != 0 {
				t.Fatal("a failed message was accepted")
			}
			if tc.reason == ReasonEncryption || tc.reason == ReasonCertificate {
				if len(server.SignIns()) != 0 {
					t.Fatal("the password was sent without trusted encryption")
				}
			}
		})
	}
}

func TestAMessageKeepsValuesApart(t *testing.T) {
	m := message(t, Content{Subject: "Zoë joined", Lines: []string{`<script>alert("x")</script> & co`}, ButtonLabel: "Open", Link: site + "/invite#t=abc", Expires: time.Date(2027, 1, 2, 15, 4, 0, 0, time.UTC)})
	s := Settings{SenderName: `Ops "Team", Zoë`, SenderAddress: "consize@example.com"}
	raw, err := m.encode(s, "consize@example.com", "sam@example.org", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := mail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	from, err := parsed.Header.AddressList("From")
	if err != nil || len(from) != 1 || from[0].Name != s.SenderName || from[0].Address != s.SenderAddress {
		t.Fatalf("from: %v %v", from, err)
	}
	subject, _ := new(mime.WordDecoder).DecodeHeader(parsed.Header.Get("Subject"))
	if subject != "Zoë joined" || parsed.Header.Get("Message-Id") != "<m1@example.com>" || parsed.Header.Get("Auto-Submitted") != "auto-generated" {
		t.Fatalf("headers: %v", parsed.Header)
	}
	_, params, _ := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
	parts := multipart.NewReader(parsed.Body, params["boundary"])
	var bodies []string
	for {
		part, err := parts.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(part)
		bodies = append(bodies, string(body))
	}
	if len(bodies) != 2 || !strings.Contains(bodies[0], `<script>alert("x")</script> & co`) || strings.Contains(bodies[1], "<script") || !strings.Contains(bodies[1], "&lt;script&gt;") {
		t.Fatalf("bodies: %q", bodies)
	}
	for _, body := range bodies {
		for _, want := range []string{site + "/invite#t=abc", "15:04 UTC on 2 January 2027", "Ignore it."} {
			if !strings.Contains(body, want) {
				t.Errorf("%q is missing from %s", want, body)
			}
		}
	}
}

func TestNothingCanAddAHeader(t *testing.T) {
	bad := "Hello\r\nBcc: eve@example.net"
	good := Content{Subject: "Hello", Lines: []string{"A line."}, Unexpected: "Ignore it."}
	for name, change := range map[string]func(*Content){
		"subject": func(c *Content) { c.Subject = bad }, "line": func(c *Content) { c.Lines = []string{bad} }, "unexpected": func(c *Content) { c.Unexpected = bad },
	} {
		c := good
		change(&c)
		if _, err := render("m1", "sam@example.org", site, c); err == nil {
			t.Errorf("%s with a line break was accepted", name)
		}
	}
	server := emailtest.Start(t, emailtest.Options{})
	for name, change := range map[string]func(*Settings, *Message){
		"recipient":    func(_ *Settings, m *Message) { m.To = "sam@example.org\r\nRCPT TO:<eve@example.net>" },
		"two people":   func(_ *Settings, m *Message) { m.To = "sam@example.org, eve@example.net" },
		"subject":      func(_ *Settings, m *Message) { m.Subject = bad },
		"id":           func(_ *Settings, m *Message) { m.ID = bad },
		"sender name":  func(s *Settings, _ *Message) { s.SenderName = bad },
		"from address": func(s *Settings, _ *Message) { s.SenderAddress = "consize@example.com\r\nX: y" },
	} {
		s, m := settingsFor(server, StartTLS), message(t, Content{})
		change(&s, &m)
		if err := Send(context.Background(), s, m); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if server.Connections() != 0 {
		t.Fatal("an unsafe message reached the server")
	}
}

func TestDeploymentConfiguration(t *testing.T) {
	server := emailtest.Start(t, emailtest.Options{})
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, []byte(server.CA), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CON88_SMTP", "deployed")
	full := Config{Host: "smtp.example.com", Port: 587, Username: "mailer", PasswordEnv: "CON88_SMTP", SenderAddress: "consize@example.com", CAFile: ca, Timeout: "10s"}
	got, err := full.Load()
	if err != nil || got.Encryption != StartTLS || got.Password != "deployed" || got.Timeout != 10*time.Second || got.CACertificate != server.CA {
		t.Fatalf("%+v %v", got, err)
	}
	if raw, _ := json.Marshal(got); strings.Contains(string(raw), "deployed") {
		t.Fatal("the password is in the JSON form")
	}
	if got, err := (Config{}).Load(); got != nil || err != nil {
		t.Fatalf("empty: %v %v", got, err)
	}
	local := Config{Host: "127.0.0.1", Port: 1025, Encryption: None, SenderAddress: "consize@example.com", AllowUnencrypted: true}
	if _, err := local.Load(); err != nil {
		t.Fatalf("a local test server: %v", err)
	}
	for name, tc := range map[string]struct {
		from   Config
		change func(*Config)
		want   string
	}{
		"only a sender":        {Config{}, func(c *Config) { c.SenderAddress = "consize@example.com" }, "email.host"},
		"username alone":       {full, func(c *Config) { c.PasswordEnv = "" }, "password_env"},
		"variable not set":     {full, func(c *Config) { c.PasswordEnv = "CON88_MISSING" }, "CON88_MISSING"},
		"unknown encryption":   {full, func(c *Config) { c.Encryption = "ssl" }, "email.encryption"},
		"bad port":             {full, func(c *Config) { c.Port = 70000 }, "email.port"},
		"host with port":       {full, func(c *Config) { c.Host = "smtp.example.com:587" }, "email.host"},
		"bad address":          {full, func(c *Config) { c.SenderAddress = "Consize <consize@example.com>" }, "email.sender_address"},
		"missing CA":           {full, func(c *Config) { c.CAFile = ca + ".missing" }, "email.ca_file"},
		"long timeout":         {full, func(c *Config) { c.Timeout = "1m" }, "email.timeout"},
		"none, not allowed":    {local, func(c *Config) { c.AllowUnencrypted = false }, "allow_unencrypted"},
		"none, another server": {local, func(c *Config) { c.Host = "smtp.example.com" }, "allow_unencrypted"},
	} {
		c := tc.from
		tc.change(&c)
		if _, err := c.Load(); err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "deployed") {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

// Links come from the configured address, so a request's Host header has no
// part in them, and a message cannot carry any other link.
func TestLinksUseOnlyTheConfiguredAddress(t *testing.T) {
	m := New(nil, nil, site)
	if link, err := m.Link("/reset", "t=abc"); err != nil || link != site+"/reset#t=abc" {
		t.Fatalf("%s %v", link, err)
	}
	for _, path := range []string{"//evil.example/x", "reset", "/a b", `/\evil.example`, "/a#b", "https://evil.example"} {
		if link, err := m.Link(path, ""); err == nil {
			t.Errorf("%q gave %s", path, link)
		}
	}
	for _, origin := range []string{"", "http://consize.example.com"} {
		if _, err := New(nil, nil, origin).Link("/reset", ""); !errors.Is(err, ErrNoPublicAddress) {
			t.Errorf("%q: %v", origin, err)
		}
	}
}
