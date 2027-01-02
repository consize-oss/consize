package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
)

func ssoTestSave(st *Postgres, change func(*SSOProvider)) (SSOProvider, error) {
	return st.UpdateSSOProvider(context.Background(), func(current *SSOProvider) (SSOProvider, error) {
		next := SSOProvider{DisplayName: "SSO", IssuerURL: "https://idp.example.com", ClientID: "consize", CredentialEnv: "CONSIZE_SSO_VALUE",
			UninvitedAccess: "deny", DefaultRole: RoleViewer, Revision: 1}
		if current != nil {
			next = *current
		}
		if change != nil {
			change(&next)
		}
		return next, nil
	})
}

func TestPostgresSSOProviderCannotBeEnabledUntested(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	if _, err := st.GetSSOProvider(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty store: %v", err)
	}
	if _, err := ssoTestSave(st, func(p *SSOProvider) { p.Enabled = true }); err == nil {
		t.Fatal("an untested provider was enabled")
	}
	saved, err := ssoTestSave(st, func(p *SSOProvider) {
		p.Scopes = []string{"groups"}
		p.CredentialEnv = ""
		p.CredentialKeyID, p.SealedCredential = "k1", []byte{1, 2, 3}
	})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := st.GetSSOProvider(ctx)
	if err != nil || stored.Revision != 1 || stored.CredentialKeyID != "k1" || len(stored.SealedCredential) != 3 || len(stored.Scopes) != 1 || stored.TestedAt != nil || stored.EnabledAt != nil {
		t.Fatalf("%+v %v", stored, err)
	}
	now := time.Now()
	saved, err = ssoTestSave(st, func(p *SSOProvider) {
		p.TestedRevision, p.TestedAt, p.TestedCallback, p.Enabled = 1, &now, "https://c.example.com/cb", true
	})
	if err != nil || saved.EnabledAt == nil {
		t.Fatalf("%+v %v", saved, err)
	}
	if _, err := ssoTestSave(st, func(p *SSOProvider) { p.Revision++ }); err == nil {
		t.Fatal("stayed enabled with untested settings")
	}
}

func TestPostgresSSOProviderCannotStrandPeople(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	now := time.Now()
	enable := func(p *SSOProvider) {
		p.TestedRevision, p.TestedAt, p.TestedCallback, p.Enabled = p.Revision, &now, "cb", true
	}
	disable := func(p *SSOProvider) { p.Enabled = false }
	if _, err := ssoTestSave(st, enable); err != nil {
		t.Fatal(err)
	}
	// The only administrator has no password.
	admin := identityTestUser(t, st, "alice", RoleAdmin)
	if _, err := st.LinkExternalIdentity(ctx, "https://idp.example.com", "sub-1", admin.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := st.CountSSOOnlyUsers(ctx); err != nil || n != 1 {
		t.Fatalf("SSO-only users = %d %v", n, err)
	}
	if _, err := ssoTestSave(st, disable); !errors.Is(err, ErrLastAdministrator) {
		t.Fatalf("disable: %v", err)
	}
	if _, err := ssoTestSave(st, func(p *SSOProvider) {
		p.IssuerURL, p.Revision, p.Enabled, p.TestedRevision = "https://new.example.com", p.Revision+1, false, 0
	}); !errors.Is(err, ErrLastAdministrator) {
		t.Fatalf("new issuer: %v", err)
	}
	if err := st.SetPasswordHash(ctx, admin.ID, fixturePasswordHash); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.CountSSOOnlyUsers(ctx); n != 0 {
		t.Fatalf("SSO-only users = %d", n)
	}
	// With local sign-in disabled, the provider stays as it is.
	if _, err := st.RecordSSOVerified(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateSignInSettings(ctx, false, nil); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*SSOProvider){
		"disable":      disable,
		"new revision": func(p *SSOProvider) { p.Revision++; p.Enabled, p.TestedRevision = false, 0 },
	} {
		if _, err := ssoTestSave(st, change); !errors.Is(err, ErrSSORequired) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if _, err := ssoTestSave(st, func(p *SSOProvider) { p.DisplayName = "Renamed" }); err != nil {
		t.Fatalf("a rename: %v", err)
	}
	if _, err := st.UpdateSignInSettings(ctx, true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ssoTestSave(st, func(p *SSOProvider) { p.Revision++; p.Enabled, p.TestedRevision = false, 0 }); err != nil {
		t.Fatal(err)
	}
	if instance, err := st.GetIdentityInstance(ctx); err != nil || instance.SSOVerifiedAt != nil {
		t.Fatalf("a new revision kept the verification: %+v %v", instance, err)
	}
}

func TestPostgresSSOTestAttemptIsUsedOnce(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	admin := identityTestUser(t, st, "alice", RoleAdmin)
	digest := HashOneTimeSecret("session")
	session, err := st.CreateSession(ctx, NewSession{UserID: admin.ID, TokenHash: digest, AuthMethod: AuthLocal, MFAState: MFANotRequired,
		IdleExpiresAt: time.Now().Add(time.Hour), AbsoluteExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	hash := HashOneTimeSecret("state")
	attempt := SSOTestAttempt{StateHash: hash, SessionID: session.ID, Nonce: "n", CodeVerifier: "v", Revision: 3, CallbackURL: "cb", ExpiresAt: time.Now().Add(time.Minute)}
	if err := st.CreateSSOTestAttempt(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TakeSSOTestAttempt(ctx, hash, admin.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another session: %v", err)
	}
	results := runTogether(12, func(int) error {
		got, err := st.TakeSSOTestAttempt(ctx, hash, session.ID)
		if err == nil && (got.Nonce != "n" || got.Revision != 3) {
			return errors.New("wrong attempt")
		}
		return err
	})
	used := 0
	for _, err := range results {
		if err == nil {
			used++
		} else if !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	}
	if used != 1 {
		t.Fatalf("used %d times", used)
	}
	attempt.StateHash, attempt.ExpiresAt = HashOneTimeSecret("old"), time.Now().Add(-time.Second)
	if err := st.CreateSSOTestAttempt(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TakeSSOTestAttempt(ctx, attempt.StateHash, session.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired: %v", err)
	}
}

func TestPostgresSSOSavesAreAuditedByName(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	if _, err := ssoTestSave(st, nil); err != nil {
		t.Fatal(err)
	}
	// Saving the same again records nothing.
	if _, err := ssoTestSave(st, nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := ssoTestSave(st, func(p *SSOProvider) { p.TestedRevision, p.TestedAt, p.TestedCallback = 1, &now, "cb" }); err != nil {
		t.Fatal(err)
	}
	if _, err := ssoTestSave(st, func(p *SSOProvider) { p.Enabled, p.EnabledCallback = true, "cb" }); err != nil {
		t.Fatal(err)
	}
	page, err := st.QueryAuditEvents(ctx, audit.Query{Family: string(audit.FamilyConfiguration), Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	for _, e := range page.Events {
		count[e.Type]++
		if raw, _ := json.Marshal(e.Details); strings.Contains(string(raw), "idp.example.com") {
			t.Fatalf("a setting was recorded: %s", raw)
		}
	}
	if count[audit.EventSSOSettingsChanged] != 2 || count[audit.EventSSOTested] != 1 {
		t.Fatalf("events = %v", count)
	}
}

func TestPostgresSSOSignInAttemptIsUsedOnceByItsBrowser(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	state, binding, other := HashOneTimeSecret("state"), HashOneTimeSecret("browser"), HashOneTimeSecret("another browser")
	attempt := SSOSignInAttempt{StateHash: state, BindingHash: binding, Nonce: "n", CodeVerifier: "v", Revision: 2,
		CallbackURL: "https://c.example.com/cb", ReturnTo: "/policies", ExpiresAt: time.Now().Add(time.Minute)}
	if err := st.CreateSSOSignInAttempt(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TakeSSOSignInAttempt(ctx, state, other); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another browser: %v", err)
	}
	got, err := st.TakeSSOSignInAttempt(ctx, state, binding)
	if err != nil || got.Nonce != "n" || got.CodeVerifier != "v" || got.Revision != 2 || got.ReturnTo != "/policies" || got.CallbackURL != attempt.CallbackURL {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := st.TakeSSOSignInAttempt(ctx, state, binding); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a replay: %v", err)
	}
	attempt.ExpiresAt = time.Now().Add(-time.Second)
	if err := st.CreateSSOSignInAttempt(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TakeSSOSignInAttempt(ctx, state, binding); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an expired attempt: %v", err)
	}
	// Unfinished sign-ins are bounded, and expired ones do not count.
	if _, err := st.pool.Exec(ctx, `INSERT INTO sso_sign_in_attempts SELECT sha256(convert_to(n::text, 'UTF8')), $1, 'n', 'v', 1, 'c', '/', $2 FROM generate_series(1, $3::int) n`,
		binding, time.Now().Add(time.Minute), MaxSSOSignInAttempts); err != nil {
		t.Fatal(err)
	}
	attempt.ExpiresAt = time.Now().Add(time.Minute)
	if err := st.CreateSSOSignInAttempt(ctx, attempt); !errors.Is(err, ErrSSOAttemptLimit) {
		t.Fatalf("over the limit: %v", err)
	}
}
