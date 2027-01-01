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
