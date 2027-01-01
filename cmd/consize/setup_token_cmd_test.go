package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/store"
	"github.com/jackc/pgx/v5"
)

func TestSetupTokenNeedsADatabase(t *testing.T) {
	t.Setenv("CONSIZE_DATABASE_URL", "")
	for _, args := range [][]string{nil, {"extra"}, {"-timeout", "0s"}, {"-unknown"}} {
		var exit exitError
		if err := runSetupToken(context.Background(), args); !errors.As(err, &exit) || exit.code != exitUsage {
			t.Errorf("%v: %v", args, err)
		}
	}
}

func TestPostgresSetupTokenIsShownOnce(t *testing.T) {
	ctx := context.Background()
	admin, schema, address := commandDatabase(t)
	issue := func() (string, string) {
		t.Helper()
		var out, notes bytes.Buffer
		if err := issueSetupToken(ctx, address, &out, &notes); err != nil {
			t.Fatal(err)
		}
		return strings.TrimSuffix(out.String(), "\n"), notes.String()
	}
	first, _ := issue()
	second, notes := issue()
	if len(second) != 43 || first == second || strings.Contains(notes, second) {
		t.Fatalf("token of %d characters, notes %q", len(second), notes)
	}
	st, err := store.OpenPostgres(ctx, address)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	old, err := st.GetOneTimeToken(ctx, store.PurposeSetup, store.HashOneTimeSecret(first))
	if err != nil || old.RevokedAt == nil {
		t.Fatalf("replaced token: %+v %v", old, err)
	}
	current, err := st.GetOneTimeToken(ctx, store.PurposeSetup, store.HashOneTimeSecret(second))
	if left := time.Until(current.ExpiresAt); err != nil || current.RevokedAt != nil || left < 59*time.Minute || left > time.Hour {
		t.Fatalf("current token: %+v %v", current, err)
	}
	var actor string
	if err := admin.QueryRow(ctx, `SELECT string_agg(DISTINCT e::text, ' ') FROM `+schema+`.audit_events e`).Scan(&actor); err != nil || !strings.Contains(actor, "consize-setup-token") || strings.Contains(actor, second) {
		t.Fatalf("audit: %v", err)
	}
	const stored = "$argon2id$v=19$example$c29tZXNhbHRzb21l$aGFzaGhhc2hoYXNoaGFzaGhhc2g"
	digest := store.HashOneTimeSecret(second)
	if _, err := st.CreateFirstAdministrator(ctx, store.FirstAdministrator{SetupTokenHash: digest, Username: "root", Email: "root@example.com", PasswordHash: stored}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := issueSetupToken(ctx, address, &out, &out); err == nil || out.Len() != 0 {
		t.Fatalf("after setup: %v %q", err, out.String())
	}
}

// commandDatabase returns an empty database for a command to work on.
func commandDatabase(t *testing.T) (admin *pgx.Conn, schema, address string) {
	t.Helper()
	base := os.Getenv("CONSIZE_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("CONSIZE_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	schema = fmt.Sprintf("consize_cli_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		_ = admin.Close(ctx)
	})
	separator := "?"
	if strings.Contains(base, "?") {
		separator = "&"
	}
	return admin, schema, base + separator + "search_path=" + schema
}
