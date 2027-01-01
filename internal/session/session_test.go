package session

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/session/sessiontest"
	"github.com/consize-oss/consize/internal/store"
)

func fixture(t *testing.T) (*Manager, *sessiontest.Store) {
	t.Helper()
	st := sessiontest.New()
	st.AddUser("viewer", store.RoleViewer, false)
	st.AddUser("operator", store.RoleOperator, false)
	st.AddUser("approver", store.RoleOperator, true)
	st.AddUser("admin", store.RoleAdmin, false)
	return NewManager(st).WithClock(st.Clock), st
}

func start(t *testing.T, m *Manager, user, method string) (string, Current) {
	t.Helper()
	token, current, err := m.Start(context.Background(), user, method)
	if err != nil {
		t.Fatal(err)
	}
	return token, current
}

func TestStartDecidesWhetherMFAIsNeeded(t *testing.T) {
	m, st := fixture(t)
	st.AddUser("optional", store.RoleViewer, false)
	st.AddFactor("optional", store.FactorTOTP, true)
	st.AddUser("unfinished", store.RoleAdmin, false)
	st.AddFactor("unfinished", store.FactorTOTP, false)
	for _, c := range []struct {
		user, method string
		want         State
	}{
		{"viewer", store.AuthLocal, Active},
		{"operator", store.AuthLocal, Active},
		{"approver", store.AuthLocal, MFAEnrolmentRequired},
		{"admin", store.AuthLocal, MFAEnrolmentRequired},
		{"unfinished", store.AuthLocal, MFAEnrolmentRequired},
		{"optional", store.AuthLocal, MFARequired},
		// The provider's MFA covers SSO.
		{"admin", store.AuthOIDC, Active},
	} {
		token, current := start(t, m, c.user, c.method)
		if current.State != c.want {
			t.Errorf("%s by %s: %s, want %s", c.user, c.method, current.State, c.want)
		}
		if resolved, err := m.Resolve(context.Background(), token); err != nil || resolved.State != c.want {
			t.Errorf("%s by %s resolved: %s %v", c.user, c.method, resolved.State, err)
		}
		if recent := !current.RecentAuthUntil().IsZero(); recent != (c.want == Active) {
			t.Errorf("%s by %s: recent authentication %t", c.user, c.method, recent)
		}
	}
}

func TestTokenIsRandomAndOnlyItsHashIsStored(t *testing.T) {
	m, st := fixture(t)
	one, _ := start(t, m, "viewer", store.AuthLocal)
	two, _ := start(t, m, "viewer", store.AuthLocal)
	// 43 base64url characters hold 256 bits.
	if one == two || len(one) != 43 {
		t.Fatalf("tokens %d and %d characters, equal %t", len(one), len(two), one == two)
	}
	if strings.Contains(st.Stored(), one) {
		t.Fatal("the token itself was stored")
	}
}

func TestIdleAndAbsoluteExpiry(t *testing.T) {
	ctx := context.Background()
	m, st := fixture(t)
	token, _ := start(t, m, "viewer", store.AuthLocal)
	st.Advance(IdleLifetime)
	if _, err := m.Resolve(ctx, token); !errors.Is(err, ErrEnded) {
		t.Fatalf("idle session: %v", err)
	}

	token, first := start(t, m, "viewer", store.AuthLocal)
	// Constant use keeps a session alive, but not past the absolute limit.
	for elapsed := time.Duration(0); elapsed < AbsoluteLifetime-30*time.Minute; elapsed += 30 * time.Minute {
		current, err := m.Resolve(ctx, token)
		if err != nil {
			t.Fatalf("active session after %s: %v", elapsed, err)
		}
		if current.Session.IdleExpiresAt.After(first.Session.AbsoluteExpiresAt) {
			t.Fatal("activity moved the session past its absolute expiry")
		}
		st.Advance(30 * time.Minute)
	}
	if _, err := m.Resolve(ctx, token); err != nil {
		t.Fatal(err)
	}
	st.Advance(30 * time.Minute)
	if _, err := m.Resolve(ctx, token); !errors.Is(err, ErrEnded) {
		t.Fatalf("session past its absolute expiry: %v", err)
	}
}

func TestPartialSessionEndsAfterTenMinutesEvenWhenUsed(t *testing.T) {
	m, st := fixture(t)
	token, _ := start(t, m, "admin", store.AuthLocal)
	for range 9 {
		st.Advance(time.Minute)
		if _, err := m.Resolve(context.Background(), token); err != nil {
			t.Fatal(err)
		}
	}
	st.Advance(time.Minute)
	if _, err := m.Resolve(context.Background(), token); !errors.Is(err, ErrEnded) {
		t.Fatalf("partial session: %v", err)
	}
}

func TestActivityIsWrittenAtMostOncePerMinute(t *testing.T) {
	m, st := fixture(t)
	token, _ := start(t, m, "viewer", store.AuthLocal)
	for range 60 {
		st.Advance(2 * time.Second)
		if _, err := m.Resolve(context.Background(), token); err != nil {
			t.Fatal(err)
		}
	}
	if st.Touches != 2 {
		t.Fatalf("%d writes in two minutes", st.Touches)
	}
}

// A token planted or seen before MFA is worthless afterwards.
func TestCompletingMFAReplacesTheToken(t *testing.T) {
	ctx := context.Background()
	m, st := fixture(t)
	old, _ := start(t, m, "admin", store.AuthLocal)
	st.AddFactor("admin", store.FactorTOTP, true)
	next, err := m.CompleteMFA(ctx, old)
	if err != nil || next == old {
		t.Fatalf("new token: %v", err)
	}
	if _, err := m.Resolve(ctx, old); !errors.Is(err, ErrUnknown) {
		t.Fatalf("old token: %v", err)
	}
	current, err := m.Resolve(ctx, next)
	if err != nil || current.State != Active {
		t.Fatalf("new token: %s %v", current.State, err)
	}
	if want := st.Now.Add(AbsoluteLifetime); !current.Session.AbsoluteExpiresAt.Equal(want) {
		t.Fatalf("absolute expiry %s, want %s", current.Session.AbsoluteExpiresAt, want)
	}
	if ValidCSRF(next, CSRFToken(old)) {
		t.Fatal("the old CSRF token still works")
	}
}

func TestOnlyOneOfManyRotationsSucceeds(t *testing.T) {
	m, _ := fixture(t)
	token, _ := start(t, m, "admin", store.AuthLocal)
	var wg sync.WaitGroup
	results := make([]error, 20)
	for i := range results {
		wg.Go(func() { _, results[i] = m.CompleteMFA(context.Background(), token) })
	}
	wg.Wait()
	succeeded := 0
	for _, err := range results {
		if err == nil {
			succeeded++
		} else if !errors.Is(err, ErrEnded) && !errors.Is(err, ErrUnknown) {
			t.Error(err)
		}
	}
	if succeeded != 1 {
		t.Fatalf("%d rotations succeeded", succeeded)
	}
}

func TestConfirmingIdentityReplacesTheTokenButNotTheLimit(t *testing.T) {
	ctx := context.Background()
	m, st := fixture(t)
	old, first := start(t, m, "viewer", store.AuthLocal)
	st.Advance(30 * time.Minute)
	if current, _ := m.Resolve(ctx, old); current.RecentAuthUntil().After(st.Now) {
		t.Fatal("authentication 30 minutes ago counts as recent")
	}
	next, err := m.Reauthenticated(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	current, err := m.Resolve(ctx, next)
	if err != nil || !current.RecentAuthUntil().Equal(st.Now.Add(RecentAuth)) {
		t.Fatalf("recent until %s: %v", current.RecentAuthUntil(), err)
	}
	if !current.Session.AbsoluteExpiresAt.Equal(first.Session.AbsoluteExpiresAt) {
		t.Fatal("confirming identity extended the session")
	}
	if _, err := m.Resolve(ctx, old); !errors.Is(err, ErrUnknown) {
		t.Fatalf("old token: %v", err)
	}
	// It must not be a way around MFA.
	partial, _ := start(t, m, "admin", store.AuthLocal)
	if _, err := m.Reauthenticated(ctx, partial); err == nil {
		t.Fatal("a session waiting for MFA was confirmed")
	}
}

func TestChangesToThePersonApplyToTheNextRequest(t *testing.T) {
	ctx := context.Background()
	m, st := fixture(t)
	token, _ := start(t, m, "operator", store.AuthLocal)
	st.SetUser("operator", func(u *store.User) { u.Role = store.RoleViewer })
	if current, err := m.Resolve(ctx, token); err != nil || current.Identity().Can("changes.request") {
		t.Fatalf("demoted operator can still request changes: %v", err)
	}
	// Promotion cannot skip MFA.
	st.SetUser("operator", func(u *store.User) { u.Role = store.RoleAdmin })
	if current, err := m.Resolve(ctx, token); err != nil || current.State != MFAEnrolmentRequired {
		t.Fatalf("promoted without MFA: %s %v", current.State, err)
	}
	st.SetUser("operator", func(u *store.User) { u.Status = store.UserDisabled })
	if _, err := m.Resolve(ctx, token); !errors.Is(err, ErrEnded) {
		t.Fatalf("disabled person: %v", err)
	}
}

func TestEndedSessionIsRefused(t *testing.T) {
	ctx := context.Background()
	m, _ := fixture(t)
	token, current := start(t, m, "viewer", store.AuthLocal)
	if err := m.End(ctx, current.Session.ID, "sign_out"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Resolve(ctx, token); !errors.Is(err, ErrEnded) {
		t.Fatalf("revoked session: %v", err)
	}
	if _, err := m.CompleteMFA(ctx, token); !errors.Is(err, ErrEnded) {
		t.Fatalf("revoked session rotated: %v", err)
	}
}

func TestStorageFailureIsNotASignOut(t *testing.T) {
	m, st := fixture(t)
	token, _ := start(t, m, "viewer", store.AuthLocal)
	st.Err = errors.New("database unavailable")
	if _, err := m.Resolve(context.Background(), token); err == nil || errors.Is(err, ErrUnknown) || errors.Is(err, ErrEnded) {
		t.Fatalf("got %v", err)
	}
}
