package limit

import (
	"net/netip"
	"testing"
	"time"
)

var start = time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)

func defaults(t *testing.T) *Limits {
	t.Helper()
	l, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// guess makes wrong attempts as fast as the limits allow until end, and
// returns how many were allowed.
func guess(rules func(n int) []Rule, states map[Key]State, from, end time.Time) int {
	n := 0
	for now := from; now.Before(end); {
		d := Reserve(rules(n), states, now)
		if d.Allowed {
			n++
			continue
		}
		now = now.Add(d.Wait)
	}
	return n
}

func TestEveryOperationIsLimited(t *testing.T) {
	l := defaults(t)
	for _, tc := range []struct {
		name string
		// rules for guess n by an attacker who varies whatever they can.
		rules func(n int) []Rule
		free  int
		// most attempts possible in the first hour
		hour int
	}{
		{"sign-in, one account from one address", func(int) []Rule { return l.SignIn("sam", "203.0.113.1") }, 5, 12},
		{"sign-in, one account from many addresses", func(n int) []Rule { return l.SignIn("sam", string(rune('a'+n))) }, 20, 27},
		{"sign-in, many accounts from one address", func(n int) []Rule { return l.SignIn(string(rune('a'+n)), "203.0.113.1") }, 50, 59},
		{"setup from one address", func(int) []Rule { return l.Setup("203.0.113.1") }, 5, 12},
		{"setup from many addresses", func(n int) []Rule { return l.Setup(string(rune('a' + n))) }, 100, 3700},
		{"confirm identity in one session", func(int) []Rule { return l.Confirm("u1", "s1") }, 5, 12},
		{"confirm identity in many sessions", func(n int) []Rule { return l.Confirm("u1", string(rune('a'+n))) }, 20, 27},
		{"MFA in one pending session", func(int) []Rule { return l.MFA("u1", "s1") }, 5, 5},
		{"MFA in many pending sessions", func(n int) []Rule { return l.MFA("u1", string(rune('a'+n))) }, 10, 17},
		{"one link from many addresses", func(n int) []Rule { return l.Link("t1", string(rune('a'+n))) }, 20, 27},
		{"many links from one address", func(n int) []Rule { return l.Link(string(rune('a'+n)), "203.0.113.1") }, 50, 59},
		{"messages to one person", func(n int) []Rule { return l.Email("sam@example.com", string(rune('a'+n))) }, 3, 9},
		{"messages from one address", func(n int) []Rule { return l.Email(string(rune('a'+n)), "203.0.113.1") }, 50, 59},
		{"SSO", func(int) []Rule { return l.SSO("203.0.113.1") }, 50, 59},
		{"connection tests", func(int) []Rule { return l.ConnectionTest("u1") }, 10, 26},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := guess(tc.rules, map[Key]State{}, start, start.Add(time.Nanosecond)); got != tc.free {
				t.Errorf("%d attempts at once, want %d", got, tc.free)
			}
			if got := guess(tc.rules, map[Key]State{}, start, start.Add(time.Hour)); got > tc.hour || got <= tc.free {
				if tc.hour != tc.free || got != tc.free {
					t.Errorf("%d attempts in the first hour, want %d at most", got, tc.hour)
				}
			}
		})
	}
}

// docs/engineering/attempt-limits.md states these numbers.
func TestMFAGuessesAreFew(t *testing.T) {
	l := defaults(t)
	rules := func(n int) []Rule { return l.MFA("u1", string(rune('a'+n))) }
	states := map[Key]State{}
	first := guess(rules, states, start, start.Add(time.Hour))
	day := first + guess(rules, states, start.Add(time.Hour), start.Add(24*time.Hour))
	if first != 17 || day < 105 || day > 110 {
		t.Fatalf("%d guesses in the first hour and %d in a day; update the document", first, day)
	}
}

func TestDelayGrowsAndStops(t *testing.T) {
	p := Policy{Free: 3, Base: 30 * time.Second, Max: 4 * time.Minute, Window: time.Hour}
	for n, want := range []time.Duration{0, 0, 0, 30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 4 * time.Minute} {
		if got := p.delay(n); got != want {
			t.Errorf("after attempt %d: %v, want %v", n, got, want)
		}
	}
	if got := p.delay(1 << 30); got != 4*time.Minute {
		t.Errorf("after very many: %v", got)
	}
}

func TestCountStartsAgainAfterAQuietWindow(t *testing.T) {
	r := defaults(t).SignIn("sam", "a")[0]
	s := State{}
	for range 5 {
		s = r.Count(s, start)
	}
	s.Reported = true
	if early := r.Count(s, start.Add(r.Window-time.Second)); early.Attempts != 6 || !early.Reported {
		t.Errorf("%+v", early)
	}
	if later := r.Count(s, start.Add(r.Window)); later.Attempts != 1 || later.Reported || !later.BlockedUntil.IsZero() {
		t.Errorf("%+v", later)
	}
}

// An attacker elsewhere must not keep a person out of an address they use.
func TestAKnownPlaceIsSparedAttacksFromElsewhere(t *testing.T) {
	l, states := defaults(t), map[Key]State{}
	home := l.SignIn("sam", "home")
	d := Reserve(home, states, start)
	for _, rule := range d.Counted {
		states[rule.Key()] = rule.Settle(states[rule.Key()], true, start)
	}
	now := start.Add(time.Hour)
	guess(func(n int) []Rule { return l.SignIn("sam", string(rune('a'+n))) }, states, now, now.Add(time.Nanosecond))
	if Check(l.SignIn("sam", "elsewhere"), states, now).Allowed {
		t.Fatal("the attack did not reach the limit")
	}
	if !Check(home, states, now).Allowed {
		t.Fatal("the attack locked the person out")
	}
	// The known place still limits guesses made from it.
	if got := guess(func(int) []Rule { return home }, states, now, now.Add(time.Nanosecond)); got != 5 {
		t.Fatalf("%d attempts from the known place", got)
	}
	later := start.Add(RememberPlace + time.Second)
	if got := len(Check(home, states, later).Counted); got != 3 {
		t.Fatalf("the place is still known after %v: %d rules", RememberPlace, got)
	}
}

func TestSuccessDoesNotHideAnAttack(t *testing.T) {
	l, states := defaults(t), map[Key]State{}
	for n := range 15 {
		Reserve(l.SignIn("sam", string(rune('a'+n))), states, start)
	}
	account := Key{"sign_in.account", "sam"}
	d := Reserve(l.SignIn("sam", "new place"), states, start)
	for _, rule := range d.Counted {
		states[rule.Key()] = rule.Settle(states[rule.Key()], true, start)
	}
	if got := states[account].Attempts; got != 15 {
		t.Fatalf("%d attempts remain counted, want 15", got)
	}
}

func TestSettingsCannotTurnLimitsOff(t *testing.T) {
	for _, c := range []Config{{Attempts: -1}, {Attempts: 2}, {Attempts: 11}, {SourceAttempts: -1}, {SourceAttempts: 19}, {SourceAttempts: 1001},
		{MaxDelay: "0s"}, {MaxDelay: "59s"}, {MaxDelay: "61m"}, {MaxDelay: "-1h"}, {MaxDelay: "soon"}} {
		if _, err := New(c); err == nil {
			t.Errorf("%+v was accepted", c)
		}
	}
	l, err := New(Config{Attempts: 10, SourceAttempts: 1000, MaxDelay: "1h"})
	if err != nil {
		t.Fatal(err)
	}
	for _, rules := range [][]Rule{l.SignIn("a", "b"), l.Setup("b"), l.Confirm("a", "b"), l.MFA("a", "b"), l.Link("a", "b"), l.Email("a", "b"), l.SSO("b"), l.ConnectionTest("a")} {
		for _, r := range rules {
			if r.Free < 1 || r.Base <= 0 || r.Max < r.Base || r.Window <= r.Max {
				t.Errorf("%s: %+v", r.Scope, r.Policy)
			}
		}
	}
}

func TestSource(t *testing.T) {
	for in, want := range map[string]string{"203.0.113.9": "203.0.113.9", "::ffff:203.0.113.9": "203.0.113.9",
		"2001:db8:1:2:3:4:5:6": "2001:db8:1:2::/64", "2001:db8:1:2:ffff::1": "2001:db8:1:2::/64", "2001:db8:1:3::1": "2001:db8:1:3::/64"} {
		if got := Source(netip.MustParseAddr(in)); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
	if Source(netip.Addr{}) != "unknown" {
		t.Error("an unreadable address is not counted")
	}
}

func TestACorrectAttemptStartsNoWait(t *testing.T) {
	l := defaults(t)
	for _, rules := range [][]Rule{l.Confirm("u1", "s1"), l.SignIn("sam", "a"), l.Setup("a")} {
		for _, succeeded := range []bool{true, false} {
			states, now := map[Key]State{}, start
			for range 5 {
				Reserve(rules, states, now)
			}
			now = now.Add(30 * time.Second)
			d := Reserve(rules, states, now)
			if !d.Allowed {
				t.Fatalf("%s: still limited", rules[0].Scope)
			}
			for _, rule := range d.Counted {
				states[rule.Key()] = rule.Settle(states[rule.Key()], succeeded, now)
			}
			if !Check(rules, states, now).Allowed {
				t.Errorf("%s: a right answer (success=%v) was followed by a wait", rules[0].Scope, succeeded)
			}
			want := 5
			if succeeded {
				want = 0
			}
			if got := states[rules[0].Key()].Attempts; got != want {
				t.Errorf("%s: %d attempts counted, want %d", rules[0].Scope, got, want)
			}
		}
	}
}
