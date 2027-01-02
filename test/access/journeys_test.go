package access

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/mfa"
	"github.com/consize-oss/consize/internal/password"
)

// Journey 1: a clean installation to the application.
func TestCleanInstallationToApplication(t *testing.T) {
	t.Parallel()
	i := install(t)
	i.start()
	b := i.browser()
	if a := b.want(200, "GET", "/api/auth/status", nil); a.body["setup_required"] != true || a.body["authentication_enabled"] != true {
		t.Fatalf("a new installation: %s", a.text)
	}
	b.refused("before setup", 401, "not_signed_in", "GET", "/api/resources", nil)
	b.refused("a made-up setup token", 400, "token_invalid", "POST", "/api/auth/setup", map[string]string{"token": strings.Repeat("A", 43), "username": "eve", "email": "eve@example.com", "password": phrase()})

	value, err := i.setupValue()
	if err != nil {
		t.Fatal(err)
	}
	p := &person{name: "ada", phrase: phrase()}
	i.private["password"] = p.phrase
	b.want(201, "POST", "/api/auth/setup", map[string]string{"token": value, "username": p.name, "email": "ada@example.com", "password": p.phrase})
	if b.session() != "" {
		t.Error("setup signed someone in")
	}
	b.want(200, "POST", "/api/auth/sign-in", map[string]string{"identifier": "ada@example.com", "password": p.phrase})
	// The password alone opens nothing.
	b.refused("before the second factor", 403, "mfa_enrolment_required", "GET", "/api/resources", nil)
	limited := b.copy()
	done := b.enrol(p)
	if len(p.codes) != mfa.RecoveryCodeCount {
		t.Errorf("%d recovery codes", len(p.codes))
	}
	if session, _ := done.body["session"].(map[string]any); session["state"] != "active" {
		t.Errorf("after enrolment: %v", session["state"])
	}
	b.want(200, "GET", "/api/resources", nil)
	b.want(200, "GET", "/api/audit", nil)
	limited.refused("the session from before the factor", 401, "not_signed_in", "GET", "/api/resources", nil)
}

// Journey 2: setup never opens again.
func TestSetupStaysClosed(t *testing.T) {
	t.Parallel()
	i := install(t)
	i.start()
	admin, _ := i.firstAdministrator()
	used := i.private["setup token"]
	closed := func(when string) {
		t.Helper()
		b := i.browser()
		if a := b.want(200, "GET", "/api/auth/status", nil); a.body["setup_required"] != false {
			t.Errorf("%s: setup is offered again", when)
		}
		for _, value := range []string{used, strings.Repeat("A", 43)} {
			b.refused(when, 409, "setup_complete", "POST", "/api/auth/setup", map[string]string{"token": value, "username": "eve", "email": "eve@example.com", "password": phrase()})
		}
		if value, err := i.setupValue(); err == nil {
			t.Errorf("%s: a new setup token was issued (%d characters)", when, len(value))
		}
		i.browser().signIn(admin)
	}
	closed("after setup")
	i.restart()
	closed("after a restart")

	// A copy of the database, as after restoring a backup into a new one.
	i.stop()
	original := i.database
	if err := i.db.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	i.useDatabase(i.dbURL, original+"_restored", original)
	i.start()
	closed("after a restore")

	// The database keeps the last administrator, so setup cannot be needed again.
	if _, err := i.db.Exec(context.Background(), `UPDATE users SET status = 'disabled', disabled_at = now()`); err == nil {
		t.Error("the last administrator was disabled directly in the database")
	}
}

// firstIdentityVersion is the first schema that had accounts.
const firstIdentityVersion = "011"

// Journey 2: upgrading from the first schema with accounts keeps the account
// and leaves setup closed.
func TestSetupStaysClosedAfterAnUpgrade(t *testing.T) {
	t.Parallel()
	i := install(t)
	ctx := context.Background()
	run := func(statement string, args ...any) {
		t.Helper()
		if _, err := i.db.Exec(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	run(`CREATE TABLE schema_migrations (version integer PRIMARY KEY, name text NOT NULL, checksum text NOT NULL, applied_at timestamptz NOT NULL)`)
	files, err := filepath.Glob("../../internal/store/migrations/*.sql")
	if err != nil || len(files) < 12 {
		t.Fatal("migrations not found", err)
	}
	slices.Sort(files)
	for n, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(raw)
		if _, err := i.db.PgConn().Exec(ctx, string(raw)).ReadAll(); err != nil {
			t.Fatal(file, err)
		}
		run(`INSERT INTO schema_migrations VALUES ($1, $2, $3, now())`, n+1, filepath.Base(file), hex.EncodeToString(digest[:]))
		if strings.HasPrefix(filepath.Base(file), firstIdentityVersion) {
			break
		}
	}
	hasher, err := password.NewHasher(password.Default, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	admin := &person{name: "ada", phrase: phrase()}
	hash, err := hasher.Hash(ctx, admin.phrase)
	if err != nil {
		t.Fatal(err)
	}
	var id string
	if err := i.db.QueryRow(ctx, `INSERT INTO users (username, username_normalized, email, email_normalized, role, created_at, updated_at)
        VALUES ('ada', 'ada', 'ada@example.com', 'ada@example.com', 'admin', now(), now()) RETURNING id::text`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	var known int
	if err := i.db.QueryRow(ctx, `SELECT count(*) FROM user_identifiers WHERE user_id = $1`, id).Scan(&known); err != nil || known != 2 {
		t.Fatalf("the old schema recorded %d identifiers: %v", known, err)
	}
	run(`INSERT INTO password_credentials VALUES ($1, $2, now())`, id, hash)
	run(`UPDATE identity_instance SET setup_completed_at = now()`)

	i.start()
	b := i.browser()
	if a := b.want(200, "GET", "/api/auth/status", nil); a.body["setup_required"] != false {
		t.Error("the upgrade opened setup")
	}
	if _, err := i.setupValue(); err == nil {
		t.Error("a setup token was issued after the upgrade")
	}
	a := b.want(200, "POST", "/api/auth/sign-in", map[string]string{"identifier": "ada", "password": admin.phrase})
	if a.body["state"] != "mfa_enrolment_required" {
		t.Errorf("the administrator is %v", a.body["state"])
	}
	b.enrol(admin)
	b.want(200, "GET", "/api/resources", nil)
}

// Journey 3: every way a session ends.
func TestSessionsEnd(t *testing.T) {
	t.Parallel()
	i := install(t)
	i.start()
	ada, b := i.firstAdministrator()

	// Sign out ends the session itself, not only the cookie.
	stolen := b.copy()
	b.want(204, "POST", "/api/auth/sign-out", nil)
	if b.session() != "" {
		t.Error("the browser kept its cookie")
	}
	stolen.refused("a copied cookie after sign out", 401, "session_expired", "GET", "/api/resources", nil)

	// No activity for an hour.
	idle := i.browser()
	idle.signIn(ada)
	i.pass(59 * time.Minute)
	idle.want(200, "GET", "/api/resources", nil) // counts as activity
	i.pass(59 * time.Minute)
	idle.want(200, "GET", "/api/resources", nil)
	i.pass(61 * time.Minute)
	idle.refused("after an idle hour", 401, "session_expired", "GET", "/api/resources", nil)

	// Twelve hours, however busy.
	busy := i.browser()
	busy.signIn(ada)
	for spent := time.Duration(0); spent < 11*time.Hour+30*time.Minute; spent += 50 * time.Minute {
		i.pass(50 * time.Minute)
		if a := busy.send("GET", "/api/resources", nil); a.status != 200 {
			t.Fatalf("a busy session ended after %s: %s", spent, a.text)
		}
	}
	i.pass(50 * time.Minute)
	busy.refused("after twelve hours", 401, "session_expired", "GET", "/api/resources", nil)

	// A sensitive change needs a recent confirmation, even in a live session.
	here, there := i.browser(), i.browser()
	here.signIn(ada)
	there.signIn(ada)
	i.pass(11 * time.Minute)
	change := map[string]string{"current_password": ada.phrase, "new_password": phrase()}
	i.private["new password"] = change["new_password"]
	here.refused("without a recent confirmation", 403, "recent_authentication_required", "POST", "/api/account/password", change)
	here.want(200, "POST", "/api/auth/reauthenticate", map[string]string{"method": "totp", "password": ada.phrase, "code": ada.code()})

	// Changing the password ends the session in the other browser.
	if a := here.send("POST", "/api/account/password", change); a.status >= 300 {
		t.Fatalf("change password: %d %s", a.status, i.redacted(a.text))
	}
	there.refused("another browser after a password change", 401, "session_expired", "GET", "/api/resources", nil)
	here.want(200, "GET", "/api/resources", nil)
	i.browser().refused("the earlier password", 401, "invalid_credentials", "POST", "/api/auth/sign-in", map[string]string{"identifier": "ada", "password": ada.phrase})

	// Disabling an account, or changing its role, applies to the next request.
	oli := i.person("oliver", "operator", false)
	o := i.join(oli)
	st := i.identities()
	o.want(200, "GET", "/api/discovery/runs", nil)
	if _, err := st.UpdateUserAccess(context.Background(), oli.id, "viewer", false); err != nil {
		t.Fatal(err)
	}
	o.refused("after losing the role", 403, "permission_denied", "GET", "/api/discovery/runs", nil)
	if _, err := st.DisableUser(context.Background(), oli.id); err != nil {
		t.Fatal(err)
	}
	o.refused("after being disabled", 401, "session_expired", "GET", "/api/resources", nil)
	i.browser().refused("a disabled account", 401, "invalid_credentials", "POST", "/api/auth/sign-in", map[string]string{"identifier": "oliver", "password": oli.phrase})
	if _, err := st.DisableUser(context.Background(), ada.id); err == nil {
		t.Error("the last administrator was disabled")
	}
}

// Journey 7, as far as it is served: a recovery code works once.
func TestRecoveryCodeWorksOnce(t *testing.T) {
	t.Parallel()
	i := install(t)
	i.start()
	ada, _ := i.firstAdministrator()
	lost := i.browser()
	credentials := map[string]string{"identifier": ada.name, "password": ada.phrase}
	lost.want(200, "POST", "/api/auth/sign-in", credentials)
	lost.want(200, "POST", "/api/auth/mfa/recovery", map[string]string{"code": ada.codes[0]})
	// It replaces the lost factor and reaches nothing else.
	lost.refused("the product", 403, "mfa_enrolment_required", "GET", "/api/resources", nil)
	lost.refused("new recovery codes", 403, "mfa_enrolment_required", "POST", "/api/auth/mfa/recovery-codes", nil)

	again := i.browser()
	again.want(200, "POST", "/api/auth/sign-in", credentials)
	again.refused("the same recovery code", 401, "mfa_code_invalid", "POST", "/api/auth/mfa/recovery", map[string]string{"code": ada.codes[0]})
	again.want(200, "POST", "/api/auth/mfa/recovery", map[string]string{"code": ada.codes[1]})

	lost.enrol(ada)
	lost.want(200, "GET", "/api/resources", nil)
}

// Journey 13: a service credential from creation to revocation.
func TestServiceCredentialLife(t *testing.T) {
	t.Parallel()
	i := install(t)
	i.start()
	_, admin := i.firstAdministrator()
	created := admin.want(201, "POST", "/api/service-credentials", map[string]any{"name": "pipeline", "permissions": []string{"read"}, "expires_at": time.Now().Add(48 * time.Hour)})
	value, _ := created.body["value"].(string)
	id, _ := created.body["credential"].(map[string]any)["id"].(string)
	if value == "" || id == "" {
		t.Fatal("no credential was returned")
	}
	i.private["service credential"] = value
	as := func(value string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+value) }
	}
	program := i.browser()
	check := func(when, value string, status int) {
		t.Helper()
		if a := program.send("GET", "/api/resources", nil, as(value)); a.status != status {
			t.Errorf("%s: %d, want %d: %s", when, a.status, status, i.redacted(a.text))
		}
	}
	check("created", value, 200)
	program.refused("more than it was given", 403, "permission_denied", "GET", "/api/discovery/runs", nil, as(value))
	program.refused("managing credentials", 403, "permission_denied", "GET", "/api/service-credentials", nil, as(value))

	rotated := admin.want(201, "POST", "/api/service-credentials/"+id+"/rotate", map[string]any{"overlap_seconds": 3600})
	next, _ := rotated.body["value"].(string)
	i.private["rotated credential"] = next
	check("the new value", next, 200)
	check("the old value during the overlap", value, 200)
	again := admin.want(201, "POST", "/api/service-credentials/"+id+"/rotate", map[string]any{"overlap_seconds": 0})
	last, _ := again.body["value"].(string)
	i.private["last credential"] = last
	check("a value replaced without an overlap", next, 401)
	check("the latest value", last, 200)
	if a := admin.send("POST", "/api/service-credentials/"+id+"/revoke", nil); a.status >= 300 {
		t.Fatalf("revoke: %d %s", a.status, a.text)
	}
	check("revoked", last, 401)
	i.restart()
	check("revoked, after a restart", last, 401)
}
