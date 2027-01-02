package store

import (
	"context"
	"errors"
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
	if _, err := st.ResetPasswordWithLink(ctx, reset, stored); !errors.Is(err, ErrLinkInvalid) {
		t.Errorf("gave an account a password: %v", err)
	}
	// The failed reset left nothing half done.
	want("after a failed reset", PurposeReset, reset, nil)
}
