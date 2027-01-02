// Package access proves the access journeys against the built command and a
// real PostgreSQL. Nothing inside Consize is replaced: every request goes over
// HTTP to a separate process. The identity provider and mail server are local
// test servers.
//
// Run it with scripts/test/access.sh. What is and is not covered is in
// docs/engineering/access-tests.md.
package access

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/consize-oss/consize/internal/mfa"
	"github.com/consize-oss/consize/internal/password"
	"github.com/consize-oss/consize/internal/pgtest"
	"github.com/consize-oss/consize/internal/setup"
	"github.com/consize-oss/consize/internal/store"
)

// binary is the command under test, built once for the package.
var binary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "consize-access-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	binary = filepath.Join(dir, "consize")
	if out, err := exec.Command("go", "build", "-o", binary, "../../cmd/consize").CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build the command under test: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func random(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

// phrase makes a new password that the password rules accept.
func phrase() string { return "violet kettle " + hex.EncodeToString(random(8)) }

// transcript is everything a process wrote.
type transcript struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *transcript) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *transcript) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// installation is one Consize with its own database and its own credentials.
type installation struct {
	t        *testing.T
	admin    *pgx.Conn // to the server, for creating databases
	db       *pgx.Conn
	database string
	dbURL    string
	origin   string
	address  string
	config   string
	bearer   string
	env      []string
	log      *transcript
	server   *exec.Cmd
	exited   chan struct{}
	// private holds every value that must not turn up anywhere else.
	private map[string]string
}

// install makes a database and a configuration. Call start to run it.
func install(t *testing.T) *installation {
	t.Helper()
	base := pgtest.URL(t)
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	i := &installation{t: t, admin: admin, log: &transcript{}, bearer: hex.EncodeToString(random(24)), private: map[string]string{}}
	t.Cleanup(func() { _ = admin.Close(ctx) })
	i.useDatabase(base, "consize_access_"+hex.EncodeToString(random(6)), "")
	if i.address, err = setup.FreePort(); err != nil {
		t.Fatal(err)
	}
	i.origin = "http://" + i.address
	i.config = filepath.Join(t.TempDir(), "config.json")
	sealing := base64.StdEncoding.EncodeToString(random(32))
	i.private["API token"], i.private["encryption key"] = i.bearer, sealing
	i.env = append(os.Environ(), "ACCESS_BEARER="+i.bearer, setup.IdentityKeyEnv+"="+sealing)
	i.configure(nil)
	t.Cleanup(i.stop)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("server log:\n%s", i.redacted(i.log.String()))
		}
	})
	return i
}

// redacted takes the test's own values out of text that may be uploaded.
func (i *installation) redacted(text string) string {
	for name, value := range i.private {
		text = strings.ReplaceAll(text, value, "["+name+"]")
	}
	return text
}

// useDatabase makes a new database, empty or copied from another, and points
// the installation at it.
func (i *installation) useDatabase(base, name, template string) {
	i.t.Helper()
	ctx := context.Background()
	statement := "CREATE DATABASE " + name
	if template != "" {
		statement += " TEMPLATE " + template
	}
	if _, err := i.admin.Exec(ctx, statement); err != nil {
		i.t.Fatal(err)
	}
	u, err := url.Parse(base)
	if err != nil {
		i.t.Fatal(err)
	}
	u.Path = "/" + name
	db, err := pgx.Connect(ctx, u.String())
	if err != nil {
		i.t.Fatal(err)
	}
	i.db, i.database, i.dbURL = db, name, u.String()
	i.t.Cleanup(func() {
		i.stop()
		_ = db.Close(ctx)
		if _, err := i.admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			i.t.Error("the test database was left behind:", err)
		}
	})
}

// configure writes the configuration with extra authentication settings.
func (i *installation) configure(extra map[string]any) {
	i.t.Helper()
	settings := map[string]any{
		"enabled": true, "public_url": i.origin, "trusted_proxies": []string{}, "allow_loopback_issuer": true,
		"encryption_keys": []map[string]string{{"id": "k1", "env": setup.IdentityKeyEnv}},
		"tokens":          []map[string]any{{"subject": "robot", "role": "operator", "token_env": "ACCESS_BEARER"}},
	}
	for name, value := range extra {
		settings[name] = value
	}
	raw, err := json.Marshal(map[string]any{"auth": settings})
	if err == nil {
		err = os.WriteFile(i.config, raw, 0o600)
	}
	if err != nil {
		i.t.Fatal(err)
	}
}

func (i *installation) command(args ...string) *exec.Cmd {
	cmd := exec.Command(binary, args...)
	cmd.Dir = filepath.Dir(i.config)
	// Many installations share one PostgreSQL, which allows 100 connections
	// unless it is told otherwise.
	separator := "?"
	if strings.Contains(i.dbURL, "?") {
		separator = "&"
	}
	cmd.Env = append(i.env, "CONSIZE_DATABASE_URL="+i.dbURL+separator+"pool_max_conns=4")
	return cmd
}

func (i *installation) start() {
	i.t.Helper()
	cmd := i.command("serve", "-config", i.config, "-addr", i.address)
	cmd.Stdout, cmd.Stderr = i.log, i.log
	if err := cmd.Start(); err != nil {
		i.t.Fatal(err)
	}
	i.server, i.exited = cmd, make(chan struct{})
	go func(exited chan struct{}) { _ = cmd.Wait(); close(exited) }(i.exited)
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if resp, err := http.Get(i.origin + "/api/health"); err == nil {
			_ = resp.Body.Close()
			return
		}
		select {
		case <-i.exited:
			i.t.Fatal("the server stopped while starting")
		default:
		}
	}
	i.t.Fatal("the server did not start")
}

func (i *installation) stop() {
	if i.server == nil {
		return
	}
	_ = i.server.Process.Signal(os.Interrupt)
	select {
	case <-i.exited:
	case <-time.After(15 * time.Second):
		_ = i.server.Process.Kill()
		<-i.exited
	}
	i.server = nil
}

func (i *installation) restart() { i.t.Helper(); i.stop(); i.start() }

// setupValue runs setup-token and returns what it printed.
func (i *installation) setupValue() (string, error) {
	out, err := i.command("setup-token", "-config", i.config).CombinedOutput()
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); len(line) == 43 && !strings.Contains(line, " ") {
			i.private["setup token"] = line
			return line, err
		}
	}
	if err == nil {
		err = fmt.Errorf("no setup token in the output")
	}
	return "", err
}

// pass moves time on for everything stored about sessions and codes. The
// server keeps the real clock, so its rows are made older instead.
func (i *installation) pass(d time.Duration) {
	i.t.Helper()
	ctx := context.Background()
	if _, err := i.db.Exec(ctx, `UPDATE auth_sessions SET created_at = created_at - $1::interval, last_seen_at = last_seen_at - $1::interval,
        idle_expires_at = idle_expires_at - $1::interval, absolute_expires_at = absolute_expires_at - $1::interval, last_strong_auth_at = last_strong_auth_at - $1::interval`, d); err != nil {
		i.t.Fatal(err)
	}
	if _, err := i.db.Exec(ctx, `UPDATE mfa_factors SET last_totp_step = last_totp_step - $1`, int64(d/mfa.Period)); err != nil {
		i.t.Fatal(err)
	}
}

// fields makes a request body from names and values in turn.
func fields(pairs ...string) map[string]string {
	body := map[string]string{}
	for n := 0; n < len(pairs); n += 2 {
		body[pairs[n]] = pairs[n+1]
	}
	return body
}

// answer is a response with its JSON body.
type answer struct {
	status int
	body   map[string]any
	text   string
	header http.Header
}

func (a answer) code() string { code, _ := a.body["code"].(string); return code }

// browser is one person's browser. It follows the rules a page follows: it
// keeps cookies, sends the page's origin and copies the CSRF cookie to a header.
type browser struct {
	i       *installation
	cookies map[string]string
}

func (i *installation) browser() *browser { return &browser{i: i, cookies: map[string]string{}} }

func (b *browser) copy() *browser {
	other := b.i.browser()
	for name, value := range b.cookies {
		other.cookies[name] = value
	}
	return other
}

func (b *browser) send(method, path string, body any, change ...func(*http.Request)) answer {
	b.i.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			b.i.t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	r, err := http.NewRequest(method, b.i.origin+path, reader)
	if err != nil {
		b.i.t.Fatal(err)
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	for name, value := range b.cookies {
		r.AddCookie(&http.Cookie{Name: name, Value: value})
	}
	if method != http.MethodGet {
		r.Header.Set("Origin", b.i.origin)
		if value := b.cookies["consize_csrf"]; value != "" {
			r.Header.Set("X-Consize-CSRF", value)
		}
	}
	for _, f := range change {
		f(r)
	}
	client := http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(r)
	if err != nil {
		b.i.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		b.i.t.Fatal(err)
	}
	for _, c := range resp.Cookies() {
		if c.MaxAge < 0 || c.Value == "" {
			delete(b.cookies, c.Name)
		} else {
			b.cookies[c.Name] = c.Value
		}
	}
	a := answer{status: resp.StatusCode, text: string(raw), header: resp.Header}
	_ = json.Unmarshal(raw, &a.body)
	return a
}

// want sends a request and ends the test if the status is not as expected.
func (b *browser) want(status int, method, path string, body any) answer {
	b.i.t.Helper()
	a := b.send(method, path, body)
	if a.status != status {
		b.i.t.Fatalf("%s %s: %d, want %d: %s", method, path, a.status, status, b.i.redacted(a.text))
	}
	return a
}

// refused checks the status and the code of a refusal.
func (b *browser) refused(what string, status int, code, method, path string, body any, change ...func(*http.Request)) {
	b.i.t.Helper()
	if a := b.send(method, path, body, change...); a.status != status || a.code() != code {
		b.i.t.Errorf("%s: %s %s gave %d %s, want %d %s", what, method, path, a.status, b.i.redacted(a.text), status, code)
	}
}

func (b *browser) session() string { return b.cookies["consize_session"] }

func (b *browser) state() string {
	b.i.t.Helper()
	a := b.send("GET", "/api/auth/session", nil)
	if a.status != 200 {
		return a.code()
	}
	state, _ := a.body["state"].(string)
	return state
}

// person is someone with an account, and what they know and hold.
type person struct {
	name, phrase string
	id           string
	seed         []byte
	codes        []string
}

func (p *person) code() string { return mfa.Code(p.seed, mfa.Step(time.Now())) }

// signIn enters the password, and the code if one is asked for.
func (b *browser) signIn(p *person) {
	b.i.t.Helper()
	a := b.want(200, "POST", "/api/auth/sign-in", fields("identifier", p.name, "password", p.phrase))
	if a.body["state"] == "mfa_required" {
		b.i.pass(5 * mfa.Period) // so that this is a code not used before
		b.want(200, "POST", "/api/auth/mfa/challenge", map[string]string{"method": "totp", "code": p.code()})
	}
	if got := b.state(); got != "active" {
		b.i.t.Fatalf("%s is %s after signing in", p.name, got)
	}
}

// enrol sets up an authenticator app and keeps the recovery codes, if any.
func (b *browser) enrol(p *person) answer {
	b.i.t.Helper()
	started := b.want(201, "POST", "/api/auth/mfa/totp", nil)
	shown, _ := started.body["secret"].(string)
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(shown)
	if err != nil {
		b.i.t.Fatal(err)
	}
	p.seed = secret
	b.i.private["TOTP key of "+p.name] = shown
	done := b.want(200, "POST", "/api/auth/mfa/totp/confirm", map[string]any{"enrolment_id": started.body["enrolment_id"], "code": p.code(), "label": "phone"})
	given, _ := done.body["recovery_codes"].([]any)
	for n, value := range given {
		p.codes = append(p.codes, value.(string))
		b.i.private[fmt.Sprintf("recovery code %d of %s", n, p.name)] = value.(string)
	}
	return done
}

// firstAdministrator completes setup and returns them, signed in.
func (i *installation) firstAdministrator() (*person, *browser) {
	i.t.Helper()
	value, err := i.setupValue()
	if err != nil {
		i.t.Fatal(err)
	}
	p := &person{name: "ada", phrase: phrase()}
	i.private["password of ada"] = p.phrase
	b := i.browser()
	b.want(201, "POST", "/api/auth/setup", fields("token", value, "username", p.name, "email", "ada@example.com", "password", p.phrase))
	a := b.want(200, "POST", "/api/auth/sign-in", fields("identifier", p.name, "password", p.phrase))
	if a.body["state"] != "mfa_enrolment_required" {
		i.t.Fatalf("the first administrator is %v after the password", a.body["state"])
	}
	b.enrol(p)
	p.id = b.userID()
	return p, b
}

func (b *browser) userID() string {
	b.i.t.Helper()
	user, _ := b.want(200, "GET", "/api/auth/session", nil).body["user"].(map[string]any)
	id, _ := user["id"].(string)
	if id == "" {
		b.i.t.Fatal("the session names nobody")
	}
	return id
}

// identities opens the store. Consize has no route yet that creates another
// person, so tests add them here. Everything after that goes over HTTP.
func (i *installation) identities() *store.Postgres {
	i.t.Helper()
	st, err := store.OpenPostgres(context.Background(), i.dbURL)
	if err != nil {
		i.t.Fatal(err)
	}
	i.t.Cleanup(func() { st.Close() })
	return st
}

func (i *installation) person(name, role string, approve bool) *person {
	i.t.Helper()
	ctx, st := context.Background(), i.identities()
	hasher, err := password.NewHasher(password.Default, 1, time.Minute)
	if err != nil {
		i.t.Fatal(err)
	}
	p := &person{name: name, phrase: phrase()}
	i.private["password of "+name] = p.phrase
	hash, err := hasher.Hash(ctx, p.phrase)
	if err != nil {
		i.t.Fatal(err)
	}
	user, err := st.CreateUser(ctx, store.NewUser{Username: name, Email: name + "@example.com", DisplayName: name, Role: role, CanApprove: approve})
	if err == nil {
		err = st.SetPasswordHash(ctx, user.ID, hash)
	}
	if err != nil {
		i.t.Fatal(err)
	}
	p.id = user.ID
	return p
}

// join signs a person in for the first time, with a second factor if their
// role needs one.
func (i *installation) join(p *person) *browser {
	i.t.Helper()
	b := i.browser()
	a := b.want(200, "POST", "/api/auth/sign-in", fields("identifier", p.name, "password", p.phrase))
	if a.body["state"] == "mfa_enrolment_required" {
		b.enrol(p)
	}
	if got := b.state(); got != "active" {
		i.t.Fatalf("%s is %s", p.name, got)
	}
	return b
}
