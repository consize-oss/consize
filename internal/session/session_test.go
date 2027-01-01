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
		// Someone with no factor has just typed their password, so enrolling is not
		// held up by a second prompt. Someone with a factor has proven nothing yet.
		if recent := !current.RecentAuthUntil().IsZero(); recent != (c.want != MFARequired) {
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
	st.AddFactor("admin", store.FactorTOTP, true)
	partial, _ := start(t, m, "admin", store.AuthLocal)
	if _, err := m.Reauthenticated(ctx, partial); !errors.Is(err, ErrMFAIncomplete) {
		t.Fatalf("a session waiting for MFA was confirmed: %v", err)
	}
	// Someone who has no factor yet may confirm their identity to set one up,
	// and stays limited while they do.
	setup, _ := start(t, m, "approver", store.AuthLocal)
	st.Advance(5 * time.Minute)
	renewed, err := m.Reauthenticated(ctx, setup)
	if err != nil {
		t.Fatal(err)
	}
	if c, err := m.Resolve(ctx, renewed); err != nil || c.State != MFAEnrolmentRequired || !c.RecentAuthUntil().Equal(st.Now.Add(RecentAuth)) {
		t.Fatalf("after confirming while setting up: %s %v", c.State, err)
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

func TestAVerifiedSessionFallsBackWhenTheFactorIsGoneForSomeoneWhoNeedsOne(t *testing.T) {
	ctx := context.Background()
	m, st := fixture(t)
	st.AddFactor("admin", store.FactorTOTP, true)
	token, _ := start(t, m, "admin", store.AuthLocal)
	next, err := m.CompleteMFA(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := m.Resolve(ctx, next); c.State != Active {
		t.Fatalf("before: %s", c.State)
	}
	st.Factors["admin"] = nil
	if c, err := m.Resolve(ctx, next); err != nil || c.State != MFAEnrolmentRequired {
		t.Fatalf("after the factor went: %s %v", c.State, err)
	}
	// Someone who does not need one keeps their session.
	st.AddFactor("viewer", store.FactorTOTP, true)
	vt, _ := start(t, m, "viewer", store.AuthLocal)
	vn, _ := m.CompleteMFA(ctx, vt)
	st.Factors["viewer"] = nil
	if c, _ := m.Resolve(ctx, vn); c.State != Active {
		t.Fatalf("a person who does not need MFA: %s", c.State)
	}
	// ...until they are given a role that does.
	st.SetUser("viewer", func(u *store.User) { u.CanApprove = true })
	if c, _ := m.Resolve(ctx, vn); c.State != MFAEnrolmentRequired {
		t.Fatalf("after gaining approval: %s", c.State)
	}
}

func TestASessionWithoutMFAMustPassOnceAFactorExists(t *testing.T) {
	ctx := context.Background()
	m, st := fixture(t)
	token, current := start(t, m, "viewer", store.AuthLocal)
	if current.State != Active {
		t.Fatal(current.State)
	}
	st.AddFactor("viewer", store.FactorTOTP, true)
	if c, _ := m.Resolve(ctx, token); c.State != MFARequired {
		t.Fatalf("a session begun before the factor existed: %s", c.State)
	}
	// An unconfirmed factor changes nothing.
	m2, st2 := fixture(t)
	t2, _ := start(t, m2, "viewer", store.AuthLocal)
	st2.AddFactor("viewer", store.FactorTOTP, false)
	if c, _ := m2.Resolve(ctx, t2); c.State != Active {
		t.Fatalf("with an unconfirmed factor: %s", c.State)
	}
}

func TestRecoverySessionIsLimitedUntilTheFactorIsReplaced(t *testing.T) {
	ctx := context.Background()
	m, st := fixture(t)
	st.AddFactor("admin", store.FactorTOTP, true)
	token, _ := start(t, m, "admin", store.AuthLocal)
	recovered, err := m.RecoveryUsed(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	c, err := m.Resolve(ctx, recovered)
	if err != nil || c.State != MFAEnrolmentRequired || !c.Recovered {
		t.Fatalf("after recovery: %s recovered=%t %v", c.State, c.Recovered, err)
	}
	if c.RecentAuthUntil().IsZero() {
		t.Fatal("a recovery sign-in includes the password, so it is recent")
	}
	// It is short, like a partial session, even when used.
	st.Advance(PartialLifetime - time.Second)
	if _, err := m.Resolve(ctx, recovered); err != nil {
		t.Fatal(err)
	}
	st.Advance(2 * time.Second)
	if _, err := m.Resolve(ctx, recovered); !errors.Is(err, ErrEnded) {
		t.Fatalf("a recovery session outlived its limit: %v", err)
	}
}

func TestRecoverySessionBecomesFullOnlyWhenTheReplacementIsConfirmed(t *testing.T) {
	ctx := context.Background()
	m, st := fixture(t)
	st.AddFactor("admin", store.FactorTOTP, true)
	token, _ := start(t, m, "admin", store.AuthLocal)
	recovered, _ := m.RecoveryUsed(ctx, token)
	full, err := m.EnrolmentConfirmed(ctx, recovered)
	if err != nil || full == recovered {
		t.Fatalf("new token: %v", err)
	}
	if _, err := m.Resolve(ctx, recovered); !errors.Is(err, ErrUnknown) {
		t.Fatalf("the restricted token still works: %v", err)
	}
	c, err := m.Resolve(ctx, full)
	if err != nil || c.State != Active || c.Recovered {
		t.Fatalf("after replacing: %s recovered=%t %v", c.State, c.Recovered, err)
	}
	if want := st.Now.Add(AbsoluteLifetime); !c.Session.AbsoluteExpiresAt.Equal(want) {
		t.Fatalf("absolute expiry %s, want %s", c.Session.AbsoluteExpiresAt, want)
	}
}

func TestARecoverySessionOfSomeoneWhoNeedsNothingEndsUpActiveWithoutFactors(t *testing.T) {
	ctx := context.Background()
	m, st := fixture(t)
	st.AddFactor("viewer", store.FactorTOTP, true)
	token, _ := start(t, m, "viewer", store.AuthLocal)
	recovered, _ := m.RecoveryUsed(ctx, token)
	if c, _ := m.Resolve(ctx, recovered); c.State != MFAEnrolmentRequired {
		t.Fatalf("with the lost factor still registered: %s", c.State)
	}
	// Removing the lost factor leaves nothing to replace.
	st.Factors["viewer"] = nil
	if c, _ := m.Resolve(ctx, recovered); c.State != Active {
		t.Fatalf("with no factor and none needed: %s", c.State)
	}
}

func TestEnrolmentByAnActiveSessionKeepsItsExpiry(t *testing.T) {
	ctx := context.Background()
	m, st := fixture(t)
	token, _ := start(t, m, "viewer", store.AuthLocal)
	st.Advance(30 * time.Minute)
	before, _ := m.Resolve(ctx, token)
	next, err := m.EnrolmentConfirmed(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := m.Resolve(ctx, next)
	if !after.Session.AbsoluteExpiresAt.Equal(before.Session.AbsoluteExpiresAt) {
		t.Fatal("enrolling extended the absolute expiry")
	}
}

func TestAPendingSessionCannotBeTurnedIntoARecoveredOneTwice(t *testing.T) {
	ctx := context.Background()
	m, st := fixture(t)
	st.AddFactor("admin", store.FactorTOTP, true)
	token, _ := start(t, m, "admin", store.AuthLocal)
	if _, err := m.RecoveryUsed(ctx, token); err != nil {
		t.Fatal(err)
	}
	if _, err := m.RecoveryUsed(ctx, token); !errors.Is(err, ErrUnknown) {
		t.Fatalf("the same token recovered twice: %v", err)
	}
}

func TestSingleSignOnSessionIsNeverHeldForALocalFactor(t *testing.T) {
	ctx := context.Background()
	m, st := fixture(t)
	token, current := start(t, m, "admin", store.AuthOIDC)
	if current.State != Active {
		t.Fatal(current.State)
	}
	// Setting up a local factor moves the session to verified. It stays active,
	// and stays active if that factor is later removed.
	next, err := m.EnrolmentConfirmed(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	for _, factors := range []bool{true, false} {
		if factors {
			st.AddFactor("admin", store.FactorTOTP, true)
		} else {
			st.Factors["admin"] = nil
		}
		if c, err := m.Resolve(ctx, next); err != nil || c.State != Active {
			t.Fatalf("with factors=%t: %s %v", factors, c.State, err)
		}
	}
}
