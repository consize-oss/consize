package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/limit"
)

func limitFixture(t *testing.T) (*Postgres, *limit.Limits, func(time.Duration)) {
	t.Helper()
	st := identityTestStore(t)
	rules, err := limit.New(limit.Config{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)
	st.now = func() time.Time { return now }
	return st, rules, func(d time.Duration) { now = now.Add(d) }
}

func reserve(t *testing.T, st *Postgres, rules []limit.Rule) limit.Decision {
	t.Helper()
	d, err := st.ReserveAttempt(context.Background(), rules)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func limitEvents(t *testing.T, st *Postgres, kind string) int {
	t.Helper()
	var n int
	if err := st.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_events WHERE event_type = $1`, kind).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Each operation is limited by what is stored, for every subject it counts.
func TestPostgresLimitsEveryOperation(t *testing.T) {
	st, l, _ := limitFixture(t)
	for _, tc := range []struct {
		name  string
		free  int
		rules func(n int) []limit.Rule
	}{
		{"sign-in place", 5, func(int) []limit.Rule { return l.SignIn("sam", "a") }},
		{"sign-in account", 20, func(n int) []limit.Rule { return l.SignIn("kim", fmt.Sprint(n)) }},
		{"sign-in source", 50, func(n int) []limit.Rule { return l.SignIn(fmt.Sprint(n), "b") }},
		{"setup source", 5, func(int) []limit.Rule { return l.Setup("a") }},
		{"confirm session", 5, func(int) []limit.Rule { return l.Confirm("u1", "s1") }},
		{"confirm user", 20, func(n int) []limit.Rule { return l.Confirm("u2", fmt.Sprint(n)) }},
		{"MFA session", 5, func(int) []limit.Rule { return l.MFA("u1", "s1") }},
		{"MFA user", 10, func(n int) []limit.Rule { return l.MFA("u2", fmt.Sprint(n)) }},
		{"link token", 20, func(n int) []limit.Rule { return l.Link("t1", fmt.Sprint(n)) }},
		{"link source", 50, func(n int) []limit.Rule { return l.Link(fmt.Sprint(n), "b") }},
		{"email account", 3, func(n int) []limit.Rule { return l.Email("sam@example.com", fmt.Sprint(n)) }},
		{"email source", 50, func(n int) []limit.Rule { return l.Email(fmt.Sprint(n), "b") }},
		{"SSO source", 50, func(int) []limit.Rule { return l.SSO("a") }},
		{"connection test", 10, func(int) []limit.Rule { return l.ConnectionTest("u1") }},
	} {
		allowed := 0
		for n := range tc.free + 3 {
			d := reserve(t, st, tc.rules(n))
			if !d.Allowed {
				if d.Wait <= 0 {
					t.Errorf("%s: refused without a wait", tc.name)
				}
				break
			}
			if allowed++; d.Last != (allowed == tc.free) {
				t.Errorf("%s: attempt %d says last=%v", tc.name, allowed, d.Last)
			}
		}
		if allowed != tc.free {
			t.Errorf("%s: %d attempts allowed, want %d", tc.name, allowed, tc.free)
		}
	}
}

func TestPostgresLimitsParallelAttemptsAndSettling(t *testing.T) {
	ctx := context.Background()
	st, l, _ := limitFixture(t)
	var allowed atomic.Int32
	// Opposite rule orders would deadlock without a fixed lock order.
	errs := runTogether(32, func(i int) error {
		rules := l.SignIn("sam", "a")
		if i%2 == 0 {
			slices.Reverse(rules)
		}
		d, err := st.ReserveAttempt(ctx, rules)
		if d.Allowed {
			allowed.Add(1)
		}
		return err
	})
	if ok, failures := countErrors(errs); ok != 32 || allowed.Load() != 5 {
		t.Fatalf("%d allowed, want 5; %v", allowed.Load(), failures)
	}
	// Attempts that are all taken back leave nothing counted.
	errs = runTogether(5, func(int) error {
		d, err := st.ReserveAttempt(ctx, l.Setup("b"))
		if err == nil {
			err = st.SettleAttempt(ctx, d.Counted, false)
		}
		return err
	})
	if ok, failures := countErrors(errs); ok != 5 {
		t.Fatalf("%v", failures)
	}
	if d := reserve(t, st, l.Setup("b")); !d.Allowed || d.Last {
		t.Fatalf("%+v", d)
	}
}

func TestPostgresLimitReportsEachPeriodOnce(t *testing.T) {
	st, l, advance := limitFixture(t)
	rules := l.SignIn("sam", "a")
	for range 5 {
		reserve(t, st, rules)
	}
	if limitEvents(t, st, "sign_in.rate_limited") != 0 {
		t.Fatal("reported before anything was refused")
	}
	for range 3 {
		for range 10 {
			if reserve(t, st, rules).Allowed {
				t.Fatal("not limited")
			}
		}
		advance(15 * time.Minute)
		if !reserve(t, st, rules).Allowed {
			t.Fatal("still limited after the longest wait")
		}
	}
	if n := limitEvents(t, st, "sign_in.rate_limited"); n != 1 {
		t.Fatalf("%d events in one period", n)
	}
	advance(time.Hour)
	for range 7 {
		reserve(t, st, rules)
	}
	if n := limitEvents(t, st, "sign_in.rate_limited"); n != 2 {
		t.Fatalf("%d events after a second period", n)
	}
	// Requests refused at the same moment may all have seen it unreported.
	ctx := context.Background()
	hash, err := st.limitHash(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.reportLimit(ctx, rules[0], hash); err != nil {
		t.Fatal(err)
	}
	if n := limitEvents(t, st, "sign_in.rate_limited"); n != 2 {
		t.Fatalf("%d events after a late report", n)
	}
}

func TestPostgresLimitsKeepNoNamesAndExpire(t *testing.T) {
	ctx := context.Background()
	st, l, advance := limitFixture(t)
	typed := "kestrel orbit lantern"
	for range 7 {
		reserve(t, st, l.SignIn(AttemptIdentifier(typed), "203.0.113.9"))
	}
	var text string
	if err := st.pool.QueryRow(ctx, `SELECT (SELECT string_agg(a::text, ' ') FROM attempt_limits a) || (SELECT string_agg(e::text, ' ') FROM audit_events e)`).Scan(&text); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, typed) || strings.Contains(text, "203.0.113.9") || !strings.Contains(text, "sign_in.place") {
		t.Fatalf("stored: %s", text)
	}
	// Another installation hashes the same name differently.
	hash, err := st.limitHash(ctx)
	if err != nil {
		t.Fatal(err)
	}
	otherHash, err := identityTestStore(t).limitHash(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if string(hash("a", "b")) == string(otherHash("a", "b")) || string(hash("a", "b")) == string(hash("b", "b")) {
		t.Fatal("hashes are not keyed by installation and scope")
	}
	d := reserve(t, st, l.SignIn("sam", "home"))
	if err := st.SettleAttempt(ctx, d.Counted, true); err != nil {
		t.Fatal(err)
	}
	rows := func() (n int) {
		t.Helper()
		if _, err := st.PurgeExpiredIdentity(ctx, st.now().Add(-IdentityPurgeRetention)); err != nil {
			t.Fatal(err)
		}
		if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM attempt_limits`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := rows(); n != 6 {
		t.Fatalf("%d live counters, want 6", n)
	}
	advance(time.Hour + time.Second)
	if n := rows(); n != 1 {
		t.Fatalf("%d counters after an hour, want only the known place", n)
	}
	advance(limit.RememberPlace)
	if n := rows(); n != 0 {
		t.Fatalf("%d counters after a month", n)
	}
}

func TestPostgresClearAttempts(t *testing.T) {
	ctx := context.Background()
	st, l, _ := limitFixture(t)
	sam, kim := identityTestUser(t, st, "sam", RoleViewer), identityTestUser(t, st, "kim", RoleViewer)
	all := func(user User) [][]limit.Rule {
		return [][]limit.Rule{l.SignIn(user.UsernameNormalized, "a"+user.ID), l.SignIn(user.EmailNormalized, "b"+user.ID), l.Confirm(user.ID, "s"+user.ID), l.MFA(user.ID, "s"+user.ID)}
	}
	for _, user := range []User{sam, kim} {
		for _, rules := range all(user) {
			for reserve(t, st, rules).Allowed {
			}
		}
	}
	// A person is found by either name, in any case.
	if n, err := st.ClearAttempts(ctx, " SAM@example.com "); err != nil || n != 8 {
		t.Fatalf("cleared %d, %v", n, err)
	}
	for i, rules := range all(sam) {
		if !reserve(t, st, rules).Allowed {
			t.Errorf("sam is still limited by %d", i)
		}
		if reserve(t, st, all(kim)[i]).Allowed {
			t.Errorf("kim was cleared by %d", i)
		}
	}
	if n := limitEvents(t, st, "sign_in.limit_cleared"); n != 1 {
		t.Errorf("%d events", n)
	}
	if n, err := st.ClearAttempts(ctx, "nobody"); err != nil || n != 0 || limitEvents(t, st, "sign_in.limit_cleared") != 1 {
		t.Errorf("cleared %d for nobody, %v", n, err)
	}
	for n := 0; reserve(t, st, l.SignIn(fmt.Sprint("person", n), "2001:db8:1:2::/64")).Allowed; n++ {
	}
	if n, err := st.ClearAttempts(ctx, "2001:db8:1:2::99"); err != nil || n != 1 || !reserve(t, st, l.SignIn("someone", "2001:db8:1:2::/64")).Allowed {
		t.Errorf("cleared %d for an address, %v", n, err)
	}
}
