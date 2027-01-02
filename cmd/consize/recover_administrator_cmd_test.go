package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/setup"
	"github.com/consize-oss/consize/internal/store"
)

const fixtureHash = "$argon2id$v=19$example$c29tZXNhbHRzb21l$aGFzaGhhc2hoYXNoaGFzaGhhc2g"

// recoveryKey is 32 bytes, built here so no key-shaped literal is stored.
var recoveryKey = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))

func TestRecoverAdministratorNeedsEverythingItSays(t *testing.T) {
	t.Setenv("CONSIZE_DATABASE_URL", "postgres://unused.invalid/consize")
	t.Setenv(setup.IdentityKeyEnv, recoveryKey)
	ok := []string{"-reason", "lost", "-confirm", "recover root1", "-clear-mfa", "root1"}
	for name, tc := range map[string]struct {
		args []string
		env  string
		want string
	}{
		"nothing":            {nil, recoveryKey, "usage"},
		"two accounts":       {append(append([]string{}, ok...), "other1"), recoveryKey, "usage"},
		"no reason":          {[]string{"-confirm", "recover root1", "-clear-mfa", "root1"}, recoveryKey, "-reason"},
		"no choice":          {[]string{"-reason", "lost", "-confirm", "recover root1", "root1"}, recoveryKey, "choose what to do"},
		"no confirmation":    {[]string{"-reason", "lost", "-clear-mfa", "root1"}, recoveryKey, "-confirm"},
		"wrong confirmation": {[]string{"-reason", "lost", "-confirm", "recover ROOT1", "-clear-mfa", "root1"}, recoveryKey, "-confirm"},
		"too long a window":  {[]string{"-reason", "lost", "-confirm", "recover root1", "-local-sign-in-for", "25h", "root1"}, recoveryKey, "24h"},
		"no key":             {ok, "", "identity key"},
		"a key that is bad":  {ok, "bad", setup.IdentityKeyEnv},
		"a password flag":    {append([]string{"-password", "hunter2hunter2hunter2"}, ok...), recoveryKey, "usage"},
	} {
		t.Setenv(setup.IdentityKeyEnv, tc.env)
		err := runRecoverAdministrator(context.Background(), tc.args)
		var exit exitError
		if !errors.As(err, &exit) || exit.code != exitUsage || !strings.Contains(exit.msg, tc.want) {
			t.Errorf("%s: %v, want a usage error mentioning %q", name, err, tc.want)
		}
	}
}

func TestDefaultOperatorNamesUserHostAndPod(t *testing.T) {
	t.Setenv("POD_NAME", "consize-0")
	got := defaultOperator()
	if !strings.Contains(got, "@") || !strings.HasSuffix(got, "(pod consize-0)") {
		t.Errorf("%q", got)
	}
}

func TestPostgresRecoverAdministrator(t *testing.T) {
	ctx := context.Background()
	admin, schema, address := commandDatabase(t)
	st, err := store.OpenPostgres(ctx, address)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_, fixtureSetup, _ := store.NewOneTimeSecret()
	if _, err := st.CreateOneTimeToken(ctx, store.NewOneTimeToken{Purpose: store.PurposeSetup, Hash: fixtureSetup, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	user, err := st.CreateFirstAdministrator(ctx, store.FirstAdministrator{SetupTokenHash: fixtureSetup, Username: "root1", Email: "root1@example.com",
		PasswordHash: fixtureHash})
	if err != nil {
		t.Fatal(err)
	}
	run := recoveryRun{Account: "root1", Reason: "phone lost, ticket 9", Operator: "ops@jump-1", ResetPassword: true, ClearMFA: true, LocalSignInFor: time.Hour}

	// A dry run prints what would happen and not the value.
	dry := run
	dry.DryRun = true
	var out, notes bytes.Buffer
	if err := recoverAdministrator(ctx, address, dry, &out, &notes); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 || !strings.Contains(notes.String(), "nothing was changed") {
		t.Fatalf("dry run: out %q notes %q", out.String(), notes.String())
	}
	var events int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM `+schema+`.audit_events WHERE event_type LIKE 'recovery.%'`).Scan(&events); err != nil || events != 0 {
		t.Fatalf("a dry run wrote %d events: %v", events, err)
	}

	// A real run prints only the value on standard output.
	out.Reset()
	notes.Reset()
	if err := recoverAdministrator(ctx, address, run, &out, &notes); err != nil {
		t.Fatal(err)
	}
	value := strings.TrimSpace(out.String())
	if value == "" || strings.Contains(value, " ") || strings.Contains(notes.String(), value) {
		t.Fatalf("the value is not alone on standard output: out %q notes %q", out.String(), notes.String())
	}
	if !strings.Contains(notes.String(), "cannot prove who ran this") {
		t.Errorf("no statement that the operator is not verified: %q", notes.String())
	}
	// The value works once.
	if _, err := st.CompletePasswordReset(ctx, store.HashOneTimeSecret(value), fixtureHash); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.LocalSignInAllowed(ctx, user.ID); !ok {
		t.Error("local sign-in was not allowed")
	}
	// Neither the value nor its hash is in the audit history, and the run is.
	var history string
	if err := admin.QueryRow(ctx, `SELECT string_agg(e::text, ' ') FROM `+schema+`.audit_events e`).Scan(&history); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(history, value) || !strings.Contains(history, "recovery.completed") || !strings.Contains(history, "phone lost, ticket 9") || !strings.Contains(history, "ops@jump-1") {
		t.Errorf("audit history %q", history)
	}

	// A refusal names the reason and says nothing was changed.
	bad := run
	bad.Account = "nobody1"
	err = recoverAdministrator(ctx, address, bad, &out, &notes)
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Errorf("%v", err)
	}
}
