package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestPostgresRotateSession(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	user := identityTestUser(t, st, "alice", RoleAdmin)
	now := time.Now()
	old := fixtureHash(1)
	session, err := st.CreateSession(ctx, NewSession{TokenHash: old, UserID: user.ID, AuthMethod: AuthLocal, MFAState: MFAPending, IdleExpiresAt: now.Add(10 * time.Minute), AbsoluteExpiresAt: now.Add(10 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	rotation := func(next byte) SessionRotation {
		return SessionRotation{ID: session.ID, OldTokenHash: old, NewTokenHash: fixtureHash(next), MFAState: MFAVerified, StrongAuth: true, IdleExpiresAt: now.Add(time.Hour), AbsoluteExpiresAt: now.Add(12 * time.Hour)}
	}
	// Two tabs finish MFA together: one wins and no second token exists.
	errs := runTogether(12, func(i int) error { _, err := st.RotateSession(ctx, rotation(byte(i+10))); return err })
	winner := -1
	for i, err := range errs {
		switch {
		case err == nil && winner < 0:
			winner = i
		case !errors.Is(err, ErrSessionInactive):
			t.Fatalf("rotation %d: %v", i, err)
		}
	}
	if winner < 0 {
		t.Fatal("no rotation succeeded")
	}
	if _, err := st.GetSessionByTokenHash(ctx, old); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatalf("old token: %v", err)
	}
	for i := range errs {
		got, err := st.GetSessionByTokenHash(ctx, fixtureHash(byte(i+10)))
		if (err == nil) != (i == winner) {
			t.Fatalf("token %d: %v", i, err)
		}
		if i == winner && (got.ID != session.ID || got.MFAState != MFAVerified || got.LastStrongAuthAt == nil || !got.AbsoluteExpiresAt.After(now.Add(11*time.Hour))) {
			t.Fatalf("rotated session: %+v", got)
		}
	}
	// A revoked session cannot be brought back.
	if err := st.RevokeSession(ctx, session.ID, "sign_out"); err != nil {
		t.Fatal(err)
	}
	again := rotation(40)
	again.OldTokenHash = fixtureHash(byte(winner + 10))
	if _, err := st.RotateSession(ctx, again); !errors.Is(err, ErrSessionInactive) {
		t.Fatalf("revoked session rotated: %v", err)
	}
	again.NewTokenHash = []byte("plain")
	if _, err := st.RotateSession(ctx, again); !errors.Is(err, ErrInvalidCredential) {
		t.Fatalf("unhashed token: %v", err)
	}
}

func TestPostgresRevokeOtherSessions(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	user, other := identityTestUser(t, st, "alice", RoleAdmin), identityTestUser(t, st, "bob", RoleViewer)
	now := time.Now()
	create := func(fill byte, userID string) Session {
		t.Helper()
		session, err := st.CreateSession(ctx, NewSession{TokenHash: fixtureHash(fill), UserID: userID, AuthMethod: AuthLocal, MFAState: MFAVerified, IdleExpiresAt: now.Add(time.Hour), AbsoluteExpiresAt: now.Add(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	keep := create(1, user.ID)
	create(2, user.ID)
	create(3, user.ID)
	create(4, other.ID)
	if n, err := st.RevokeOtherSessions(ctx, user.ID, keep.ID, "revoked_by_user"); err != nil || n != 2 {
		t.Fatalf("revoked %d: %v", n, err)
	}
	for fill, live := range map[byte]bool{1: true, 2: false, 3: false, 4: true} {
		if _, err := st.GetSessionByTokenHash(ctx, fixtureHash(fill)); (err == nil) != live {
			t.Errorf("session %d: %v", fill, err)
		}
	}
}

func passwordSession(userID string, fill byte, changedAt time.Time) NewSession {
	now := time.Now()
	return NewSession{TokenHash: fixtureHash(fill), UserID: userID, AuthMethod: AuthLocal, MFAState: MFANotRequired, StrongAuth: true,
		CredentialChangedAt: &changedAt, IdleExpiresAt: now.Add(time.Hour), AbsoluteExpiresAt: now.Add(time.Hour)}
}

const (
	storedHashA = "$argon2id$v=19$m=64,t=1,p=1$c2FsdHNhbHQ$aaaa"
	storedHashB = "$argon2id$v=19$m=64,t=1,p=1$c2FsdHNhbHQ$bbbb"
)

func TestPostgresChangePassword(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	user, other := identityTestUser(t, st, "alice", RoleViewer), identityTestUser(t, st, "bob", RoleViewer)
	for _, id := range []string{user.ID, other.ID} {
		if err := st.SetPasswordHash(ctx, id, storedHashA); err != nil {
			t.Fatal(err)
		}
	}
	credential, err := st.GetPasswordCredential(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	keep, err := st.CreateSession(ctx, passwordSession(user.ID, 1, credential.ChangedAt))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.CreateSession(ctx, passwordSession(user.ID, 2, credential.ChangedAt)); err != nil {
		t.Fatal(err)
	}
	for i, owner := range []string{user.ID, other.ID} {
		if _, err = st.CreateOneTimeToken(ctx, NewOneTimeToken{Purpose: PurposeReset, Hash: fixtureHash(byte(50 + i)), UserID: owner, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	change := PasswordChange{UserID: user.ID, Hash: storedHashB, CheckedAt: credential.ChangedAt, Session: SessionRotation{ID: keep.ID,
		OldTokenHash: fixtureHash(9), NewTokenHash: fixtureHash(3), MFAState: MFANotRequired, IdleExpiresAt: now.Add(time.Hour), AbsoluteExpiresAt: now.Add(time.Hour)}}
	// If the session cannot be kept, nothing changes.
	if err = st.ChangePassword(ctx, change); !errors.Is(err, ErrSessionInactive) {
		t.Fatalf("wrong token: %v", err)
	}
	if got, _ := st.GetPasswordCredential(ctx, user.ID); got != credential {
		t.Fatalf("a failed change was kept: %+v", got)
	}
	change.Session.OldTokenHash = fixtureHash(1)
	if err = st.ChangePassword(ctx, change); err != nil {
		t.Fatal(err)
	}
	after, _ := st.GetPasswordCredential(ctx, user.ID)
	if after.Hash != storedHashB || !after.ChangedAt.After(credential.ChangedAt) {
		t.Fatalf("%+v", after)
	}
	for fill, live := range map[byte]bool{1: false, 2: false, 3: true} {
		if _, err := st.GetSessionByTokenHash(ctx, fixtureHash(fill)); (err == nil) != live {
			t.Errorf("session %d: %v", fill, err)
		}
	}
	if _, err = st.ConsumeOneTimeToken(ctx, PurposeReset, fixtureHash(50)); !errors.Is(err, ErrSingleUseInvalid) {
		t.Errorf("reset link still works: %v", err)
	}
	if _, err = st.ConsumeOneTimeToken(ctx, PurposeReset, fixtureHash(51)); err != nil {
		t.Errorf("another person's reset link was cancelled: %v", err)
	}
	// A check made against the old password is worth nothing now.
	change.Session.OldTokenHash, change.Session.NewTokenHash = fixtureHash(3), fixtureHash(4)
	if err = st.ChangePassword(ctx, change); !errors.Is(err, ErrCredentialChanged) {
		t.Errorf("second change: %v", err)
	}
	if _, err = st.CreateSession(ctx, passwordSession(user.ID, 5, credential.ChangedAt)); !errors.Is(err, ErrCredentialChanged) {
		t.Errorf("sign-in with the old password: %v", err)
	}
	// Upgrading the hash is not a change of password.
	if err = st.UpgradePasswordHash(ctx, user.ID, storedHashA, storedHashA); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetPasswordCredential(ctx, user.ID); got != after {
		t.Errorf("a stale upgrade was stored: %+v", got)
	}
	if err = st.UpgradePasswordHash(ctx, user.ID, storedHashB, storedHashA); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetPasswordCredential(ctx, user.ID); got.Hash != storedHashA || !got.ChangedAt.Equal(after.ChangedAt) {
		t.Errorf("upgrade: %+v", got)
	}
	if err = st.UpgradePasswordHash(ctx, user.ID, storedHashA, "kestrel orbit lantern"); !errors.Is(err, ErrInvalidCredential) {
		t.Errorf("plain text accepted: %v", err)
	}
}

// Sign-ins with the old password race the change. None may outlive it.
func TestPostgresOldPasswordSessionsDoNotOutliveAChange(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	user := identityTestUser(t, st, "alice", RoleViewer)
	if err := st.SetPasswordHash(ctx, user.ID, storedHashA); err != nil {
		t.Fatal(err)
	}
	fill := byte(0)
	for round := range 12 {
		credential, err := st.GetPasswordCredential(ctx, user.ID)
		if err != nil {
			t.Fatal(err)
		}
		base := fill
		fill += 12
		keep, err := st.CreateSession(ctx, passwordSession(user.ID, base+10, credential.ChangedAt))
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		errs := runTogether(8, func(i int) error {
			if i == 4 {
				return st.ChangePassword(ctx, PasswordChange{UserID: user.ID, Hash: storedHashB, CheckedAt: credential.ChangedAt, Session: SessionRotation{ID: keep.ID,
					OldTokenHash: fixtureHash(base + 10), NewTokenHash: fixtureHash(base + 11), MFAState: MFANotRequired, IdleExpiresAt: now.Add(time.Hour), AbsoluteExpiresAt: now.Add(time.Hour)}})
			}
			_, err := st.CreateSession(ctx, passwordSession(user.ID, base+byte(i), credential.ChangedAt))
			return err
		})
		for i, err := range errs {
			if err != nil && (i == 4 || !errors.Is(err, ErrCredentialChanged)) {
				t.Fatalf("round %d call %d: %v", round, i, err)
			}
			if i == 4 {
				continue
			}
			if _, err := st.GetSessionByTokenHash(ctx, fixtureHash(base+byte(i))); err == nil {
				t.Fatalf("round %d: session %d outlived the change", round, i)
			}
		}
		if _, err := st.GetSessionByTokenHash(ctx, fixtureHash(base+11)); err != nil {
			t.Fatalf("round %d: the kept session ended: %v", round, err)
		}
	}
}
