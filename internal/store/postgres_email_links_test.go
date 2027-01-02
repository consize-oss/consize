package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestPostgresEmailLinksStopWorking(t *testing.T) {
	st := identityTestStore(t)
	ctx := context.Background()
	user := identityTestUser(t, st, "sam", RoleViewer)
	const stored = "$argon2id$v=19$m=65536,t=3,p=4$c2FsdHNhbHRzYWx0c2FsdA$aGFzaGhhc2hoYXNoaGFzaGhhc2hoYXNoaGFzaGhhc2g"
	issue := func(purpose string) []byte {
		t.Helper()
		_, hash, err := NewOneTimeSecret()
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.IssueEmailLink(ctx, purpose, user.ID, hash, time.Hour); err != nil {
			t.Fatal(err)
		}
		return hash
	}
	want := func(what, purpose string, hash []byte, target error) {
		t.Helper()
		if _, err := st.CheckEmailLink(ctx, purpose, hash); !errors.Is(err, target) {
			t.Errorf("%s: %v, want %v", what, err, target)
		}
	}
	setAddress := func(address string) {
		t.Helper()
		if _, err := st.pool.Exec(ctx, `UPDATE users SET email = $2, email_normalized = $2 WHERE id = $1`, user.ID, address); err != nil {
			t.Fatal(err)
		}
	}

	verification := issue(PurposeEmailVerification)
	want("as the other purpose", PurposeReset, verification, ErrLinkInvalid)
	setAddress("new@example.com")
	want("after the address changed", PurposeEmailVerification, verification, ErrLinkInvalid)
	if err := st.VerifyEmailWithLink(ctx, verification); !errors.Is(err, ErrLinkInvalid) {
		t.Errorf("verified an address the link was not sent to: %v", err)
	}
	setAddress("sam@example.com")

	// A token made some other way carries no address, so it opens nothing.
	loose, _ := identityTestToken(t, st, PurposeEmailVerification, user.ID, time.Hour)
	want("no address", PurposeEmailVerification, loose, ErrLinkInvalid)

	verification = issue(PurposeEmailVerification)
	start := st.now
	st.now = func() time.Time { return start().Add(2 * time.Hour) }
	want("expired", PurposeEmailVerification, verification, ErrLinkExpired)
	if err := st.VerifyEmailWithLink(ctx, verification); !errors.Is(err, ErrLinkExpired) {
		t.Errorf("used an expired link: %v", err)
	}
	st.now = start
	if err := st.VerifyEmailWithLink(ctx, verification); err != nil {
		t.Fatal(err)
	}

	// No password, no reset: a link cannot give an account its first one.
	_, hash, _ := NewOneTimeSecret()
	if _, _, err := st.IssueEmailLink(ctx, PurposeReset, user.ID, hash, time.Hour); !errors.Is(err, ErrIdentityNotFound) {
		t.Errorf("reset link without a password: %v", err)
	}
	if err := st.SetPasswordHash(ctx, user.ID, stored); err != nil {
		t.Fatal(err)
	}
	reset := issue(PurposeReset)
	replaced := reset
	reset = issue(PurposeReset)
	want("replaced", PurposeReset, replaced, ErrLinkInvalid)
	if _, err := st.pool.Exec(ctx, `DELETE FROM password_credentials WHERE user_id = $1`, user.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CompletePasswordReset(ctx, reset, stored); !errors.Is(err, ErrSingleUseInvalid) {
		t.Errorf("gave an account a password: %v", err)
	}
	// The failed reset left nothing half done.
	want("after a failed reset", PurposeReset, reset, nil)
	if err := st.SetPasswordHash(ctx, user.ID, stored); err != nil {
		t.Fatal(err)
	}
	setAddress("moved@example.com")
	if _, err := st.CompletePasswordReset(ctx, reset, stored); !errors.Is(err, ErrSingleUseInvalid) {
		t.Errorf("reset with a link sent to an old address: %v", err)
	}
	if _, err := st.pool.Exec(ctx, `UPDATE users SET email_verified_at = now() WHERE id = $1`, user.ID); err != nil {
		t.Fatal(err)
	}

	// Anyone can ask for a reset, so asking must not cancel the operator's.
	operator, _ := identityTestToken(t, st, PurposeReset, user.ID, time.Hour)
	issue(PurposeReset)
	if _, err := st.CompletePasswordReset(ctx, operator, stored); err != nil {
		t.Errorf("the operator's link after an emailed request: %v", err)
	}
}

func TestPostgresAccountChangesOweMail(t *testing.T) {
	st := identityTestStore(t)
	ctx := context.Background()
	identityTestUser(t, st, "root", RoleAdmin)
	user := identityTestUser(t, st, "sam", RoleViewer)
	drain := func() []string {
		t.Helper()
		var got []string
		for {
			more, err := st.SendAccountMail(ctx, func(_ context.Context, m AccountMail) error {
				if m.UserID == user.ID {
					got = append(got, m.Kind+" "+m.Recipient)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if !more {
				slices.Sort(got)
				return got
			}
		}
	}
	want := func(what string, messages ...string) {
		t.Helper()
		if got := drain(); !slices.Equal(got, messages) {
			t.Errorf("%s: %q, want %q", what, got, messages)
		}
	}
	want("a new account", "verification sam@example.com")

	// An unverified address is told nothing about the account.
	if _, err := st.UpdateUserAccess(ctx, user.ID, RoleAdmin, false); err != nil {
		t.Fatal(err)
	}
	want("a change before verification")
	if _, err := st.MarkEmailVerified(ctx, user.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateUserAccess(ctx, user.ID, RoleViewer, true); err != nil {
		t.Fatal(err)
	}
	want("role and approval", "user.approval_permission_changed sam@example.com", "user.role_changed sam@example.com")

	// The old and the new address both hear of a change, and the new one is
	// not verified.
	if _, err := st.pool.Exec(ctx, `UPDATE users SET email = 'new@example.com', email_normalized = 'new@example.com' WHERE id = $1`, user.ID); err != nil {
		t.Fatal(err)
	}
	want("a new address", "email.changed new@example.com", "email.changed sam@example.com", "verification new@example.com")
	if changed, err := st.GetUser(ctx, user.ID); err != nil || changed.EmailVerifiedAt != nil {
		t.Fatalf("the new address counts as verified: %+v %v", changed, err)
	}

	// A provider verifies only the address the account has.
	if err := st.VerifyEmailFromProvider(ctx, user.ID, "sam@example.com"); err != nil {
		t.Fatal(err)
	}
	if other, _ := st.GetUser(ctx, user.ID); other.EmailVerifiedAt != nil {
		t.Fatal("another address verified this one")
	}
	if err := st.VerifyEmailFromProvider(ctx, user.ID, "new@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DisableUser(ctx, user.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DisableUser(ctx, user.ID); err != nil {
		t.Fatal(err)
	}
	want("disabled twice", "user.disabled new@example.com")

	// A message that cannot be queued waits, and does not block the next.
	identityTestUser(t, st, "kim", RoleViewer)
	more, err := st.SendAccountMail(ctx, func(context.Context, AccountMail) error { return errors.New("mail is down") })
	if !more || err == nil {
		t.Fatalf("%v %v", more, err)
	}
	if more, err = st.SendAccountMail(ctx, func(context.Context, AccountMail) error { return nil }); more || err != nil {
		t.Fatalf("retried at once: %v %v", more, err)
	}
	var waiting int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM account_mail`).Scan(&waiting); err != nil || waiting != 1 {
		t.Fatalf("%d %v", waiting, err)
	}
}
