package store

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func passkeySession(t *testing.T, st *Postgres, userID string) Session {
	t.Helper()
	_, hash, _ := NewOneTimeSecret()
	now := st.identityNow()
	s, err := st.CreateSession(context.Background(), NewSession{TokenHash: hash, UserID: userID, AuthMethod: AuthLocal, MFAState: MFAPending, IdleExpiresAt: now.Add(time.Hour), AbsoluteExpiresAt: now.Add(12 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func passkeyCodes(fill byte) []RecoveryCodeHash {
	codes := make([]RecoveryCodeHash, 10)
	for i := range codes {
		codes[i] = RecoveryCodeHash{Salt: bytes.Repeat([]byte{fill + byte(i)}, 16), Hash: bytes.Repeat([]byte{fill + byte(i)}, 32)}
	}
	return codes
}

func fixturePasskey(userID, id, host string) NewPasskey {
	return NewPasskey{UserID: userID, Label: " Laptop ", CredentialID: []byte(id), PublicKey: []byte("public"), SignCount: 3, Transports: []string{"usb"}, BackupEligible: true, RelyingParty: host}
}

func TestPostgresPasskeyChallengeIsTakenOnce(t *testing.T) {
	ctx, st := context.Background(), identityTestStore(t)
	base := time.Now().UTC().Truncate(time.Microsecond)
	st.now = func() time.Time { return base }
	user := identityTestUser(t, st, "alice", RoleAdmin)
	one, two := passkeySession(t, st, user.ID), passkeySession(t, st, user.ID)
	start := func(session, purpose, challenge string) string {
		t.Helper()
		id, err := st.StartPasskeyChallenge(ctx, PasskeyChallenge{SessionID: session, Purpose: purpose, Challenge: strings.Repeat(challenge, 43), RelyingParty: "a.example", ExpiresAt: base.Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := start(one.ID, PasskeyRegister, "a")
	second := start(one.ID, PasskeyRegister, "b")
	start(one.ID, PasskeySignIn, "c")
	for name, try := range map[string][3]string{
		"another session": {two.ID, PasskeyRegister, second}, "a replaced one": {one.ID, PasskeyRegister, first}, "another purpose": {one.ID, PasskeyConfirm, ""}, "not an id": {one.ID, PasskeyRegister, "x"},
	} {
		if _, err := st.TakePasskeyChallenge(ctx, try[0], try[1], try[2]); !errors.Is(err, ErrIdentityNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
	results := runTogether(8, func(int) error {
		got, err := st.TakePasskeyChallenge(ctx, one.ID, PasskeyRegister, second)
		if err == nil && (got.Challenge != strings.Repeat("b", 43) || got.RelyingParty != "a.example") {
			return errors.New("the wrong challenge")
		}
		return err
	})
	if ok, failures := countErrors(results); ok != 1 || failures[ErrIdentityNotFound] != 7 {
		t.Fatalf("taken %d times: %v", ok, failures)
	}
	st.now = func() time.Time { return base.Add(time.Minute) }
	if _, err := st.TakePasskeyChallenge(ctx, one.ID, PasskeySignIn, ""); !errors.Is(err, ErrIdentityNotFound) {
		t.Errorf("expired: %v", err)
	}
	// Abandoned challenges are cleaned up.
	start(two.ID, PasskeySignIn, "d")
	if _, err := st.PurgeExpiredIdentity(ctx, st.identityNow()); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM passkey_challenges`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d challenges left: %v", left, err)
	}
}

func TestPostgresRegisterPasskeyInput(t *testing.T) {
	ctx, st := context.Background(), identityTestStore(t)
	user := identityTestUser(t, st, "alice", RoleAdmin)
	for name, change := range map[string]func(*NewPasskey){
		"no id": func(n *NewPasskey) { n.CredentialID = nil }, "no key": func(n *NewPasskey) { n.PublicKey = nil },
		"no host": func(n *NewPasskey) { n.RelyingParty = "" }, "a control character": func(n *NewPasskey) { n.Label = "a\x00b" },
		"a first factor without recovery codes": func(*NewPasskey) {},
	} {
		n := fixturePasskey(user.ID, "id-1", "a.example")
		change(&n)
		if _, _, err := st.RegisterPasskey(ctx, n); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if factors, _ := st.ListMFAFactors(ctx, user.ID); len(factors) != 0 {
		t.Fatalf("a refused passkey was stored: %+v", factors)
	}
	n := fixturePasskey(user.ID, "id-1", "a.example")
	n.RecoveryCodes = passkeyCodes(1)
	factor, first, err := st.RegisterPasskey(ctx, n)
	if err != nil || !first || factor.Label != "Laptop" || factor.ConfirmedAt == nil || !factor.BackupEligible || factor.BackedUp || factor.SignCount != 3 {
		t.Fatalf("registered: %+v %v %v", factor, first, err)
	}
	if _, _, err := st.RegisterPasskey(ctx, n); !errors.Is(err, ErrPasskeyRegistered) {
		t.Errorf("registered twice: %v", err)
	}
	for i := range MaxConfirmedFactors - 1 {
		if _, _, err := st.RegisterPasskey(ctx, fixturePasskey(user.ID, "more-"+string(rune('a'+i)), "a.example")); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := st.RegisterPasskey(ctx, fixturePasskey(user.ID, "too-many", "a.example")); !errors.Is(err, ErrTooManyFactors) {
		t.Errorf("over the limit: %v", err)
	}
}

func TestPostgresUsePasskey(t *testing.T) {
	ctx, st := context.Background(), identityTestStore(t)
	user, other := identityTestUser(t, st, "alice", RoleAdmin), identityTestUser(t, st, "bob", RoleAdmin)
	n := fixturePasskey(user.ID, "id-1", "a.example")
	n.RecoveryCodes = passkeyCodes(1)
	factor, _, err := st.RegisterPasskey(ctx, n)
	if err != nil {
		t.Fatal(err)
	}
	use := PasskeyUse{UserID: user.ID, FactorID: factor.ID, RelyingParty: "a.example", SignCount: 4, BackedUp: true}
	for name, change := range map[string]func(*PasskeyUse){
		"another person": func(u *PasskeyUse) { u.UserID = other.ID }, "another host": func(u *PasskeyUse) { u.RelyingParty = "b.example" },
		"the same counter": func(u *PasskeyUse) { u.SignCount = 3 }, "a lower counter": func(u *PasskeyUse) { u.SignCount = 2 }, "zero": func(u *PasskeyUse) { u.SignCount = 0 },
	} {
		try := use
		change(&try)
		if _, err := st.UsePasskey(ctx, try); !errors.Is(err, ErrPasskeyCounter) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if ok, failures := countErrors(runTogether(8, func(int) error { _, err := st.UsePasskey(ctx, use); return err })); ok != 1 || failures[ErrPasskeyCounter] != 7 {
		t.Errorf("one counter value accepted %d times: %v", ok, failures)
	}
	if got, _ := st.ListMFAFactors(ctx, user.ID); got[0].SignCount != 4 || !got[0].BackedUp {
		t.Errorf("stored: %+v", got[0])
	}
}

func TestPostgresPasskeysElsewhere(t *testing.T) {
	ctx, st := context.Background(), identityTestStore(t)
	people := map[string]User{}
	add := func(name, id, host string) User {
		t.Helper()
		user, known := people[name]
		if !known {
			user = identityTestUser(t, st, name, RoleAdmin)
			people[name] = user
		}
		n := fixturePasskey(user.ID, id, host)
		n.RecoveryCodes = passkeyCodes(id[0])
		if _, _, err := st.RegisterPasskey(ctx, n); err != nil {
			t.Fatal(err)
		}
		return user
	}
	identityTestUser(t, st, "keeper", RoleAdmin)
	add("alice", "a1", "old.example")
	add("alice", "a2", "older.example")
	add("bob", "b1", "old.example")
	add("bob", "b2", "new.example")
	gone := add("carol", "c1", "old.example")
	if _, err := st.pool.Exec(ctx, `UPDATE users SET status = 'disabled', disabled_at = now() WHERE id = $1`, gone.ID); err != nil {
		t.Fatal(err)
	}
	got, err := st.PasskeysElsewhere(ctx, "new.example")
	if err != nil || got.Passkeys != 3 || got.People != 2 || got.WithoutAnother != 1 || strings.Join(got.Hosts, ",") != "old.example,older.example" {
		t.Errorf("%+v %v", got, err)
	}
	if got, err := st.PasskeysElsewhere(ctx, ""); err != nil || got.Passkeys != 4 || got.WithoutAnother != 2 {
		t.Errorf("with no address: %+v %v", got, err)
	}
}
