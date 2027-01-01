package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/consize-oss/consize/internal/limit"
	"github.com/consize-oss/consize/internal/store"
)

func TestClearLimitNeedsATarget(t *testing.T) {
	t.Setenv("CONSIZE_DATABASE_URL", "")
	for _, args := range [][]string{nil, {"sam", "kim"}, {"sam"}, {"-timeout", "0s", "sam"}} {
		var exit exitError
		if err := runClearLimit(context.Background(), args); !errors.As(err, &exit) || exit.code != exitUsage {
			t.Errorf("%v: %v", args, err)
		}
	}
}

func TestPostgresClearLimit(t *testing.T) {
	ctx := context.Background()
	admin, schema, address := commandDatabase(t)
	st, err := store.OpenPostgres(ctx, address)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	limits, err := limit.New(limit.Config{})
	if err != nil {
		t.Fatal(err)
	}
	rules := limits.SignIn("sam", "203.0.113.9")
	for allowed := true; allowed; {
		d, err := st.ReserveAttempt(ctx, rules)
		if err != nil {
			t.Fatal(err)
		}
		allowed = d.Allowed
	}
	for _, want := range []string{"Cleared.", "No attempts are counted"} {
		var out bytes.Buffer
		if err := clearLimit(ctx, address, "Sam", &out); err != nil || !strings.HasPrefix(out.String(), want) {
			t.Fatalf("%q %v, want %q", out.String(), err, want)
		}
	}
	if d, err := st.ReserveAttempt(ctx, rules); err != nil || !d.Allowed {
		t.Fatalf("%+v %v", d, err)
	}
	var events string
	if err := admin.QueryRow(ctx, `SELECT string_agg(e::text, ' ') FROM `+schema+`.audit_events e WHERE event_type = 'sign_in.limit_cleared'`).Scan(&events); err != nil ||
		!strings.Contains(events, "consize-clear-sign-in-limit") || strings.Contains(strings.ToLower(events), "sam") {
		t.Fatalf("audit %q %v", events, err)
	}
}
