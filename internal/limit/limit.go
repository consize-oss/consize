// Package limit slows down guessing. It holds the rules and the arithmetic;
// the identity store keeps the counters, so they survive a restart and apply
// to every API server.
package limit

import (
	"fmt"
	"net/netip"
	"time"
)

// Policy says how many attempts are free and how the wait grows after them.
type Policy struct {
	// Free attempts can follow each other at once. After that each one starts
	// a wait of Base, doubling up to Max.
	Free      int
	Base, Max time.Duration
	// Window is the time without attempts after which counting starts again.
	Window time.Duration
}

// delay is the wait that follows attempt number n.
func (p Policy) delay(n int) time.Duration {
	if n < p.Free {
		return 0
	}
	wait := p.Base
	for ; n > p.Free && wait < p.Max; n-- {
		wait *= 2
	}
	return min(wait, p.Max)
}

// Rule counts attempts by one subject, such as an address. A request usually
// has several, and every one must allow it.
type Rule struct {
	// Scope names the counter. Subject is who or what is counted in it; the
	// store keeps only a keyed hash of it.
	Scope, Subject string
	// Owner groups counters that are cleared together for one person or address.
	Owner string
	Policy
	// Reset clears the count after a success. Without it a success only takes
	// back its own attempt, so a person who signs in does not wipe out an
	// attacker's count.
	Reset bool
	// Remember marks the subject as known for this long after a success.
	Remember time.Duration
	// UnlessKnown skips this rule when the rule with that scope is known.
	UnlessKnown string
}

// Key identifies a counter.
type Key struct{ Scope, Subject string }

func (r Rule) Key() Key { return Key{r.Scope, r.Subject} }

// State is a stored counter.
type State struct {
	Attempts     int
	LastAt       time.Time
	BlockedUntil time.Time
	KnownUntil   time.Time
	// Reported is set once the current limited period is in the audit history.
	Reported bool
}

// Decision is the answer for one attempt.
type Decision struct {
	Allowed bool
	// Wait is how long until another attempt is worth making.
	Wait time.Duration
	// By is the rule behind Wait.
	By Rule
	// Counted rules include this attempt. Pass them back when its result is known.
	Counted []Rule
	// Last means some rule allows no further attempt straight after this one.
	Last bool
}

// Check decides whether an attempt may go ahead, without counting it.
func Check(rules []Rule, states map[Key]State, now time.Time) Decision {
	d := Decision{Allowed: true}
	for _, rule := range rules {
		if rule.UnlessKnown != "" && known(rules, states, rule.UnlessKnown, now) {
			continue
		}
		d.Counted = append(d.Counted, rule)
		if wait := states[rule.Key()].BlockedUntil.Sub(now); wait > d.Wait {
			d.Allowed, d.Wait, d.By = false, wait, rule
		}
	}
	if !d.Allowed {
		d.Counted = nil
	}
	return d
}

func known(rules []Rule, states map[Key]State, scope string, now time.Time) bool {
	for _, rule := range rules {
		if rule.Scope == scope {
			return states[rule.Key()].KnownUntil.After(now)
		}
	}
	return false
}

// Count adds an attempt before its result is known, so attempts made at the
// same moment cannot all pass as the last free one.
func (r Rule) Count(s State, now time.Time) State {
	if now.Sub(s.LastAt) >= r.Window {
		s.Attempts, s.Reported = 0, false
	}
	s.Attempts++
	s.LastAt = now
	s.BlockedUntil = time.Time{}
	if wait := r.delay(s.Attempts); wait > 0 {
		s.BlockedUntil = now.Add(wait)
	}
	return s
}

// Reserve checks an attempt and, if it may go ahead, counts it in states.
func Reserve(rules []Rule, states map[Key]State, now time.Time) Decision {
	d := Check(rules, states, now)
	for _, rule := range d.Counted {
		next := rule.Count(states[rule.Key()], now)
		states[rule.Key()] = next
		d.Last = d.Last || next.BlockedUntil.After(now)
	}
	return d
}

// Settle takes back an attempt that was not a wrong guess. Attempts that were
// wrong are simply left counted.
func (r Rule) Settle(s State, succeeded bool, now time.Time) State {
	// Past the free attempts only one can be under way, so any wait is the one
	// this attempt started.
	s.BlockedUntil = time.Time{}
	if succeeded && r.Remember > 0 {
		s.KnownUntil = now.Add(r.Remember)
	}
	if succeeded && r.Reset {
		s.Attempts, s.Reported = 0, false
	} else if s.Attempts > 0 {
		s.Attempts--
	}
	return s
}

// KeepUntil is when a counter stops mattering and can be removed.
func (r Rule) KeepUntil(s State) time.Time {
	until := s.LastAt.Add(r.Window)
	for _, other := range []time.Time{s.BlockedUntil, s.KnownUntil} {
		if other.After(until) {
			until = other
		}
	}
	return until
}

// Source names the address an attempt came from. One IPv6 customer usually
// holds a whole /64, so it counts as one.
func Source(address netip.Addr) string {
	if !address.IsValid() {
		return "unknown"
	}
	address = address.Unmap().WithZone("")
	if address.Is6() {
		if prefix, err := address.Prefix(64); err == nil {
			return prefix.String()
		}
	}
	return address.String()
}

// Config adjusts the limits. There is no value that turns them off.
type Config struct {
	// Attempts a person can make in a row from one address. 3 to 10.
	Attempts int `json:"attempts,omitempty"`
	// SourceAttempts one address can make in a row, over all accounts. 20 to 1000.
	SourceAttempts int `json:"source_attempts,omitempty"`
	// MaxDelay is the longest wait, from 1m to 1h.
	MaxDelay string `json:"max_delay,omitempty"`
}

const (
	DefaultAttempts       = 5
	DefaultSourceAttempts = 50
	DefaultMaxDelay       = 15 * time.Minute
	// RememberPlace is how long an address where someone signed in is spared
	// the limits that an attacker elsewhere can trigger.
	RememberPlace = 30 * 24 * time.Hour
)

// Limits builds the rules for each operation.
type Limits struct {
	attempts, sourceAttempts int
	max                      time.Duration
}

// New checks the settings and fills in the defaults.
func New(c Config) (*Limits, error) {
	l := &Limits{attempts: DefaultAttempts, sourceAttempts: DefaultSourceAttempts, max: DefaultMaxDelay}
	if c.Attempts != 0 {
		if c.Attempts < 3 || c.Attempts > 10 {
			return nil, fmt.Errorf("auth.limits.attempts must be from 3 to 10, not %d", c.Attempts)
		}
		l.attempts = c.Attempts
	}
	if c.SourceAttempts != 0 {
		if c.SourceAttempts < 20 || c.SourceAttempts > 1000 {
			return nil, fmt.Errorf("auth.limits.source_attempts must be from 20 to 1000, not %d", c.SourceAttempts)
		}
		l.sourceAttempts = c.SourceAttempts
	}
	if c.MaxDelay != "" {
		d, err := time.ParseDuration(c.MaxDelay)
		if err != nil || d < time.Minute || d > time.Hour {
			return nil, fmt.Errorf("auth.limits.max_delay must be from 1m to 1h, not %q", c.MaxDelay)
		}
		l.max = d
	}
	return l, nil
}

// window must outlast the longest wait, or waiting would reset the count.
func (l *Limits) window() time.Duration { return max(time.Hour, 2*l.max) }

func (l *Limits) strict() Policy {
	return Policy{Free: l.attempts, Base: 30 * time.Second, Max: l.max, Window: l.window()}
}

// wide is for a counter that several places share.
func (l *Limits) wide() Policy {
	p := l.strict()
	p.Free *= 4
	return p
}

func (l *Limits) source(operation, source string) Rule {
	return Rule{Scope: operation + ".source", Subject: source, Owner: source,
		Policy: Policy{Free: l.sourceAttempts, Base: 10 * time.Second, Max: l.max, Window: l.window()}}
}

const signInPlace = "sign_in.place"

// SSOStart bounds single sign-on starts from one address. A whole office can
// share an address, so the burst is large.
func (l *Limits) SSOStart(source string) []Rule {
	return []Rule{{Scope: "sso.source", Subject: source, Owner: source,
		Policy: Policy{Free: 100, Base: time.Second, Max: time.Second, Window: time.Minute}}}
}

// SignIn limits a password sign-in. The identifier is counted as typed, known
// or not, so a limit says nothing about whether an account exists. Someone who
// has signed in from an address before is not held up by attacks from others.
func (l *Limits) SignIn(identifier, source string) []Rule {
	bySource := l.source("sign_in", source)
	bySource.UnlessKnown = signInPlace
	return []Rule{
		{Scope: signInPlace, Subject: identifier + "\x00" + source, Owner: identifier, Policy: l.strict(), Reset: true, Remember: RememberPlace},
		{Scope: "sign_in.account", Subject: identifier, Owner: identifier, Policy: l.wide(), UnlessKnown: signInPlace},
		bySource,
	}
}

// Setup limits setup tokens. The token cannot be guessed, so the installation
// limit only bounds the work and the audit history.
func (l *Limits) Setup(source string) []Rule {
	return []Rule{
		{Scope: "setup.source", Subject: source, Owner: source, Policy: l.strict(), Reset: true},
		{Scope: "setup.installation", Subject: "installation", Owner: "installation",
			Policy: Policy{Free: 100, Base: time.Second, Max: time.Second, Window: l.window()}},
	}
}

// Confirm limits a signed-in person proving who they are, which includes
// giving the current password to change it.
func (l *Limits) Confirm(userID, sessionID string) []Rule {
	return []Rule{
		{Scope: "confirm.session", Subject: sessionID, Owner: userID, Policy: l.strict(), Reset: true},
		{Scope: "confirm.user", Subject: userID, Owner: userID, Policy: l.wide()},
	}
}

// MFA limits codes, passkeys and recovery codes during sign-in. Whoever gets
// here already has the password. End the pending session when an attempt fails
// and the decision said Last. The day-long window keeps the number of guesses
// low however they are spread out; see docs/engineering/attempt-limits.md.
func (l *Limits) MFA(userID, sessionID string) []Rule {
	return []Rule{
		{Scope: "mfa.session", Subject: sessionID, Owner: userID, Policy: Policy{Free: 5, Base: time.Hour, Max: time.Hour, Window: 24 * time.Hour}},
		{Scope: "mfa.user", Subject: userID, Owner: userID, Policy: Policy{Free: 10, Base: 30 * time.Second, Max: 15 * time.Minute, Window: 24 * time.Hour}},
	}
}

// Link limits opening an invitation, verification or reset link.
func (l *Limits) Link(tokenHash, source string) []Rule {
	return []Rule{
		{Scope: "link.token", Subject: tokenHash, Owner: tokenHash, Policy: l.wide()},
		l.source("link", source),
	}
}

// Email limits asking for a verification or reset message. Every request
// counts, because each can send one. Do not settle it.
func (l *Limits) Email(identifier, source string) []Rule {
	return []Rule{
		{Scope: "email.account", Subject: identifier, Owner: identifier, Policy: Policy{Free: 3, Base: time.Minute, Max: time.Hour, Window: 24 * time.Hour}},
		l.source("email", source),
	}
}

// OwnEmail limits a signed-in person asking for a message to their own address.
// It is counted apart from Email, which anyone can use up by naming an account.
// Do not settle it.
func (l *Limits) OwnEmail(userID, source string) []Rule {
	rules := l.Email(userID, source)
	rules[0].Scope = "email.own"
	return rules
}

// SSO limits starting and finishing a sign-in at the provider.
func (l *Limits) SSO(source string) []Rule { return []Rule{l.source("sso", source)} }

// ConnectionTest limits tests that make Consize contact another system. Every
// test counts. Do not settle it.
func (l *Limits) ConnectionTest(userID string) []Rule {
	return []Rule{{Scope: "connection_test.user", Subject: userID, Owner: userID,
		Policy: Policy{Free: 10, Base: 10 * time.Second, Max: 5 * time.Minute, Window: 15 * time.Minute}}}
}
