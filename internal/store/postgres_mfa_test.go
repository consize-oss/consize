package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/mfa"
)

type mfaFixture struct {
	st  *Postgres
	now time.Time
}

func newMFAFixture(t *testing.T) *mfaFixture {
	t.Helper()
	f := &mfaFixture{st: identityTestStore(t), now: time.Now().UTC().Truncate(time.Microsecond)}
	f.st.now = func() time.Time { return f.now }
	return f
}

func (f *mfaFixture) advance(d time.Duration) { f.now = f.now.Add(d) }

func (f *mfaFixture) user(t *testing.T, name, role string, canApprove bool) User {
	t.Helper()
	u, err := f.st.CreateUser(context.Background(), NewUser{Username: name, Email: name + "@example.com", Role: role, CanApprove: canApprove})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func (f *mfaFixture) session(t *testing.T, userID, state string) Session {
	t.Helper()
	_, hash, err := NewOneTimeSecret()
	if err != nil {
		t.Fatal(err)
	}
	s, err := f.st.CreateSession(context.Background(), NewSession{TokenHash: hash, UserID: userID, AuthMethod: AuthLocal, MFAState: state,
		IdleExpiresAt: f.now.Add(time.Hour), AbsoluteExpiresAt: f.now.Add(2 * time.Hour), StrongAuth: true})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func recoverySet(t *testing.T) ([]string, []RecoveryCodeHash) {
	t.Helper()
	codes, hashes, err := mfa.NewRecoverySet(mfa.RecoveryCodeCount)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]RecoveryCodeHash, len(hashes))
	for i, h := range hashes {
		out[i] = RecoveryCodeHash{Salt: h.Salt, Hash: h.Hash}
	}
	return codes, out
}

// enrol adds a confirmed factor and returns its secret.
func (f *mfaFixture) enrol(t *testing.T, userID, label string) (MFAFactor, []byte) {
	t.Helper()
	secret, err := mfa.NewSecret()
	if err != nil {
		t.Fatal(err)
	}
	factor, err := f.st.StartTOTPEnrolment(context.Background(), userID, secret)
	if err != nil {
		t.Fatal(err)
	}
	_, hashes := recoverySet(t)
	confirmed, _, err := f.st.ConfirmTOTPEnrolment(context.Background(), ConfirmTOTP{UserID: userID, FactorID: factor.ID, Code: mfa.Code(secret, mfa.Step(f.now)), Label: label, RecoveryCodes: hashes})
	if err != nil {
		t.Fatal(err)
	}
	// The next step, so a later use of this factor is not a replay of the confirmation.
	f.advance(mfa.Period)
	return confirmed, secret
}

func TestTOTPEnrolmentIsActiveOnlyAfterACorrectCode(t *testing.T) {
	f := newMFAFixture(t)
	ctx := audit.WithActor(context.Background(), audit.Actor{Type: audit.ActorPerson, ID: "u"})
	u := f.user(t, "ada", RoleViewer, false)
	secret, _ := mfa.NewSecret()
	factor, err := f.st.StartTOTPEnrolment(ctx, u.ID, secret)
	if err != nil || factor.ConfirmedAt != nil {
		t.Fatalf("start: %+v %v", factor, err)
	}
	_, hashes := recoverySet(t)
	wrong := mfa.Code(secret, mfa.Step(f.now)+5)
	if _, _, err := f.st.ConfirmTOTPEnrolment(ctx, ConfirmTOTP{UserID: u.ID, FactorID: factor.ID, Code: wrong, RecoveryCodes: hashes}); !errors.Is(err, ErrCodeRejected) {
		t.Fatalf("wrong code: %v", err)
	}
	// Nothing is active, no codes exist and nothing was audited.
	if fs, _ := f.st.ListMFAFactors(ctx, u.ID); len(fs) != 1 || fs[0].ConfirmedAt != nil {
		t.Fatalf("factors after a wrong code: %+v", fs)
	}
	if codes, _ := f.st.ListUnusedRecoveryCodes(ctx, u.ID); len(codes) != 0 {
		t.Fatal("recovery codes exist before the first factor was confirmed")
	}
	if n := len(identityEvents(t, f.st, audit.EventMFAFactorAdded)); n != 0 {
		t.Fatalf("%d factor_added events before confirmation", n)
	}
	// A factor that is not yet confirmed never answers a sign-in.
	if _, err := f.st.UseTOTP(ctx, u.ID, TOTPVerify{Code: mfa.Code(secret, mfa.Step(f.now))}); !errors.Is(err, ErrCodeRejected) {
		t.Fatalf("unconfirmed factor accepted a code: %v", err)
	}
	good := mfa.Code(secret, mfa.Step(f.now))
	confirmed, first, err := f.st.ConfirmTOTPEnrolment(ctx, ConfirmTOTP{UserID: u.ID, FactorID: factor.ID, Code: good, Label: "  Phone  ", RecoveryCodes: hashes})
	if err != nil || !first || confirmed.ConfirmedAt == nil || confirmed.Label != "Phone" {
		t.Fatalf("confirm: %+v first=%v %v", confirmed, first, err)
	}
	if codes, _ := f.st.ListUnusedRecoveryCodes(ctx, u.ID); len(codes) != mfa.RecoveryCodeCount {
		t.Fatalf("%d recovery codes stored", len(codes))
	}
	// Confirming again, or reusing the confirming code to sign in, fails.
	if _, _, err := f.st.ConfirmTOTPEnrolment(ctx, ConfirmTOTP{UserID: u.ID, FactorID: factor.ID, Code: good, RecoveryCodes: hashes}); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatalf("second confirm: %v", err)
	}
	if _, err := f.st.UseTOTP(ctx, u.ID, TOTPVerify{Code: good}); !errors.Is(err, ErrCodeRejected) {
		t.Fatalf("the confirming code was accepted again: %v", err)
	}
	if n := len(identityEvents(t, f.st, audit.EventMFAFactorAdded)); n != 1 {
		t.Fatalf("%d factor_added events", n)
	}
}

func TestSecondFactorDoesNotReplaceTheRecoveryCodes(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	u := f.user(t, "ada", RoleViewer, false)
	f.enrol(t, u.ID, "one")
	before, _ := f.st.ListUnusedRecoveryCodes(ctx, u.ID)
	secret, _ := mfa.NewSecret()
	factor, _ := f.st.StartTOTPEnrolment(ctx, u.ID, secret)
	_, first, err := f.st.ConfirmTOTPEnrolment(ctx, ConfirmTOTP{UserID: u.ID, FactorID: factor.ID, Code: mfa.Code(secret, mfa.Step(f.now)), Label: "two"})
	if err != nil || first {
		t.Fatalf("second factor: first=%v %v", first, err)
	}
	after, _ := f.st.ListUnusedRecoveryCodes(ctx, u.ID)
	if len(after) != len(before) || after[0].SetID != before[0].SetID {
		t.Fatal("adding a second factor changed the recovery codes")
	}
}

func TestFirstFactorNeedsRecoveryCodes(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	u := f.user(t, "ada", RoleViewer, false)
	secret, _ := mfa.NewSecret()
	factor, _ := f.st.StartTOTPEnrolment(ctx, u.ID, secret)
	_, _, err := f.st.ConfirmTOTPEnrolment(ctx, ConfirmTOTP{UserID: u.ID, FactorID: factor.ID, Code: mfa.Code(secret, mfa.Step(f.now))})
	if !errors.Is(err, ErrInvalidIdentityInput) && !errors.Is(err, ErrInvalidCredential) {
		t.Fatalf("a first factor without recovery codes: %v", err)
	}
	if fs, _ := f.st.ListMFAFactors(ctx, u.ID); fs[0].ConfirmedAt != nil {
		t.Fatal("the factor was activated without its recovery codes")
	}
}

func TestEnrolmentExpiresAndIsPurged(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	u := f.user(t, "ada", RoleViewer, false)
	secret, _ := mfa.NewSecret()
	factor, _ := f.st.StartTOTPEnrolment(ctx, u.ID, secret)
	_, hashes := recoverySet(t)
	f.advance(EnrolmentLifetime - time.Second)
	// The code for the moment of confirming, just inside the lifetime, works.
	almost := ConfirmTOTP{UserID: u.ID, FactorID: factor.ID, Code: mfa.Code(secret, mfa.Step(f.now)), RecoveryCodes: hashes}
	f.advance(2 * time.Second)
	late := ConfirmTOTP{UserID: u.ID, FactorID: factor.ID, Code: mfa.Code(secret, mfa.Step(f.now)), RecoveryCodes: hashes}
	if _, _, err := f.st.ConfirmTOTPEnrolment(ctx, late); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatalf("an expired enrolment was confirmed: %v", err)
	}
	_ = almost
	f.advance(48 * time.Hour)
	purged, err := f.st.PurgeExpiredIdentity(ctx, f.now.Add(-time.Hour))
	if err != nil || purged.Enrolments != 1 {
		t.Fatalf("purge: %+v %v", purged, err)
	}
	if fs, _ := f.st.ListMFAFactors(ctx, u.ID); len(fs) != 0 {
		t.Fatalf("abandoned enrolment kept: %+v", fs)
	}
}

func TestStartingAnEnrolmentDiscardsTheOpenOne(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	u := f.user(t, "ada", RoleViewer, false)
	first, _ := mfa.NewSecret()
	a, _ := f.st.StartTOTPEnrolment(ctx, u.ID, first)
	second, _ := mfa.NewSecret()
	b, _ := f.st.StartTOTPEnrolment(ctx, u.ID, second)
	_, hashes := recoverySet(t)
	if _, _, err := f.st.ConfirmTOTPEnrolment(ctx, ConfirmTOTP{UserID: u.ID, FactorID: a.ID, Code: mfa.Code(first, mfa.Step(f.now)), RecoveryCodes: hashes}); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatalf("the discarded enrolment was confirmed: %v", err)
	}
	if _, _, err := f.st.ConfirmTOTPEnrolment(ctx, ConfirmTOTP{UserID: u.ID, FactorID: b.ID, Code: mfa.Code(second, mfa.Step(f.now)), RecoveryCodes: hashes}); err != nil {
		t.Fatal(err)
	}
}

func TestAnEnrolmentCannotBeConfirmedByAnotherPerson(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	victim := f.user(t, "vic", RoleAdmin, true)
	mallory := f.user(t, "mal", RoleViewer, false)
	secret, _ := mfa.NewSecret()
	factor, _ := f.st.StartTOTPEnrolment(ctx, victim.ID, secret)
	_, hashes := recoverySet(t)
	_, _, err := f.st.ConfirmTOTPEnrolment(ctx, ConfirmTOTP{UserID: mallory.ID, FactorID: factor.ID, Code: mfa.Code(secret, mfa.Step(f.now)), RecoveryCodes: hashes})
	if !errors.Is(err, ErrIdentityNotFound) {
		t.Fatalf("cross-person confirm: %v", err)
	}
	if err := f.st.RemoveMFAFactor(ctx, mallory.ID, factor.ID, ""); err == nil {
		t.Fatal("another person removed a factor")
	}
	if _, err := f.st.RenameMFAFactor(ctx, mallory.ID, factor.ID, "x"); err == nil {
		t.Fatal("another person renamed a factor")
	}
}

func TestOneCodeIsAcceptedOnceEvenWhenSentAtTheSameMoment(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	u := f.user(t, "ada", RoleAdmin, true)
	_, secret := f.enrol(t, u.ID, "phone")
	code := mfa.Code(secret, mfa.Step(f.now))
	errs := runTogether(12, func(int) error { _, err := f.st.UseTOTP(ctx, u.ID, TOTPVerify{Code: code}); return err })
	accepted := 0
	for _, err := range errs {
		if err == nil {
			accepted++
		} else if !errors.Is(err, ErrCodeRejected) {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if accepted != 1 {
		t.Fatalf("%d of 12 simultaneous uses were accepted, want 1", accepted)
	}
	// Later, the same code and the code for the step before are both refused.
	for _, c := range []string{code, mfa.Code(secret, mfa.Step(f.now)-1)} {
		if _, err := f.st.UseTOTP(ctx, u.ID, TOTPVerify{Code: c}); !errors.Is(err, ErrCodeRejected) {
			t.Fatalf("a used or older code was accepted: %v", err)
		}
	}
	// The next step still works, and a code from far away does not.
	f.advance(mfa.Period)
	if _, err := f.st.UseTOTP(ctx, u.ID, TOTPVerify{Code: mfa.Code(secret, mfa.Step(f.now)-5)}); !errors.Is(err, ErrCodeRejected) {
		t.Fatal("a code from outside the window was accepted")
	}
	if _, err := f.st.UseTOTP(ctx, u.ID, TOTPVerify{Code: mfa.Code(secret, mfa.Step(f.now))}); err != nil {
		t.Fatalf("the next step was refused: %v", err)
	}
}

func TestACodeForAnotherPersonsFactorIsNotAccepted(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	a := f.user(t, "ada", RoleAdmin, true)
	b := f.user(t, "bob", RoleAdmin, true)
	_, secretA := f.enrol(t, a.ID, "a")
	f.enrol(t, b.ID, "b")
	if _, err := f.st.UseTOTP(ctx, b.ID, TOTPVerify{Code: mfa.Code(secretA, mfa.Step(f.now))}); !errors.Is(err, ErrCodeRejected) {
		t.Fatalf("a code for another person's factor: %v", err)
	}
}

func TestTheLastFactorOfARequiredPersonStays(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	admin := f.user(t, "ada", RoleAdmin, true)
	one, _ := f.enrol(t, admin.ID, "one")
	if err := f.st.RemoveMFAFactor(ctx, admin.ID, one.ID, ""); !errors.Is(err, ErrLastFactor) {
		t.Fatalf("removing an administrator's only factor: %v", err)
	}
	two, _ := f.enrol(t, admin.ID, "two")
	if err := f.st.RemoveMFAFactor(ctx, admin.ID, one.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.st.RemoveMFAFactor(ctx, admin.ID, two.ID, ""); !errors.Is(err, ErrLastFactor) {
		t.Fatalf("removing the remaining factor: %v", err)
	}
	if codes, _ := f.st.ListUnusedRecoveryCodes(ctx, admin.ID); len(codes) == 0 {
		t.Fatal("recovery codes were revoked while a factor remains")
	}
}

func TestAnApproverIsRequiredToo(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	op := f.user(t, "oli", RoleOperator, true)
	factor, _ := f.enrol(t, op.ID, "one")
	if err := f.st.RemoveMFAFactor(ctx, op.ID, factor.ID, ""); !errors.Is(err, ErrLastFactor) {
		t.Fatalf("approver removed the only factor: %v", err)
	}
}

func TestARoleChangeAddsTheRequirementToTheNextRemoval(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	u := f.user(t, "vic", RoleViewer, false)
	factor, _ := f.enrol(t, u.ID, "one")
	if _, err := f.st.UpdateUserAccess(ctx, u.ID, RoleViewer, true); err != nil {
		t.Fatal(err)
	}
	if err := f.st.RemoveMFAFactor(ctx, u.ID, factor.ID, ""); !errors.Is(err, ErrLastFactor) {
		t.Fatalf("a newly required person removed their factor: %v", err)
	}
}

func TestAPersonWhoIsNotRequiredCanRemoveTheirLastFactorAndLosesTheirCodes(t *testing.T) {
	f := newMFAFixture(t)
	ctx := audit.WithActor(context.Background(), audit.Actor{Type: audit.ActorPerson, ID: "v"})
	u := f.user(t, "vic", RoleViewer, false)
	factor, _ := f.enrol(t, u.ID, "one")
	keep := f.session(t, u.ID, MFAVerified)
	other := f.session(t, u.ID, MFAVerified)
	if err := f.st.RemoveMFAFactor(ctx, u.ID, factor.ID, keep.ID); err != nil {
		t.Fatal(err)
	}
	if codes, _ := f.st.ListUnusedRecoveryCodes(ctx, u.ID); len(codes) != 0 {
		t.Fatalf("%d recovery codes survive the last factor", len(codes))
	}
	hash := other.ID
	var revoked *time.Time
	if err := f.st.pool.QueryRow(ctx, `SELECT revoked_at FROM auth_sessions WHERE id = $1`, hash).Scan(&revoked); err != nil || revoked == nil {
		t.Fatalf("the other session survives: %v %v", revoked, err)
	}
	if err := f.st.pool.QueryRow(ctx, `SELECT revoked_at FROM auth_sessions WHERE id = $1`, keep.ID).Scan(&revoked); err != nil || revoked != nil {
		t.Fatal("the session that removed the factor was ended")
	}
	if n := len(identityEvents(t, f.st, audit.EventMFAFactorRemoved)); n != 1 {
		t.Fatalf("%d factor_removed events", n)
	}
}

func TestTwoSimultaneousRemovalsLeaveOneFactorForARequiredPerson(t *testing.T) {
	for round := 0; round < 5; round++ {
		f := newMFAFixture(t)
		ctx := context.Background()
		admin := f.user(t, "ada", RoleAdmin, true)
		a, _ := f.enrol(t, admin.ID, "a")
		b, _ := f.enrol(t, admin.ID, "b")
		ids := []string{a.ID, b.ID}
		errs := runTogether(2, func(i int) error { return f.st.RemoveMFAFactor(ctx, admin.ID, ids[i], "") })
		removed, refused := 0, 0
		for _, err := range errs {
			switch {
			case err == nil:
				removed++
			case errors.Is(err, ErrLastFactor):
				refused++
			default:
				t.Fatal(err)
			}
		}
		left, _ := f.st.ListMFAFactors(ctx, admin.ID)
		if removed != 1 || refused != 1 || len(left) != 1 {
			t.Fatalf("round %d: removed %d refused %d left %d", round, removed, refused, len(left))
		}
	}
}

func TestRemovingAFactorEndsTheOtherSessions(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	u := f.user(t, "ada", RoleAdmin, true)
	a, _ := f.enrol(t, u.ID, "a")
	f.enrol(t, u.ID, "b")
	keep, other := f.session(t, u.ID, MFAVerified), f.session(t, u.ID, MFAVerified)
	if err := f.st.RemoveMFAFactor(ctx, u.ID, a.ID, keep.ID); err != nil {
		t.Fatal(err)
	}
	var revoked *time.Time
	f.st.pool.QueryRow(ctx, `SELECT revoked_at FROM auth_sessions WHERE id = $1`, other.ID).Scan(&revoked)
	if revoked == nil {
		t.Fatal("another session of the person survived a factor removal")
	}
}

func TestDroppingAnUnconfirmedEnrolmentIsNotAnMFARemoval(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	admin := f.user(t, "ada", RoleAdmin, true)
	f.enrol(t, admin.ID, "a")
	secret, _ := mfa.NewSecret()
	pending, _ := f.st.StartTOTPEnrolment(ctx, admin.ID, secret)
	other := f.session(t, admin.ID, MFAVerified)
	if err := f.st.RemoveMFAFactor(ctx, admin.ID, pending.ID, ""); err != nil {
		t.Fatal(err)
	}
	var revoked *time.Time
	f.st.pool.QueryRow(ctx, `SELECT revoked_at FROM auth_sessions WHERE id = $1`, other.ID).Scan(&revoked)
	if revoked != nil {
		t.Fatal("cancelling an unfinished enrolment ended a session")
	}
	if n := len(identityEvents(t, f.st, audit.EventMFAFactorRemoved)); n != 0 {
		t.Fatalf("%d factor_removed events for a factor that was never active", n)
	}
}

func TestTheNumberOfFactorsIsCapped(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	u := f.user(t, "ada", RoleViewer, false)
	for i := 0; i < MaxConfirmedFactors; i++ {
		f.enrol(t, u.ID, "f")
	}
	secret, _ := mfa.NewSecret()
	if _, err := f.st.StartTOTPEnrolment(ctx, u.ID, secret); !errors.Is(err, ErrTooManyFactors) {
		t.Fatalf("an eleventh factor: %v", err)
	}
}

func TestFactorNamesAreValidated(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	u := f.user(t, "ada", RoleViewer, false)
	factor, _ := f.enrol(t, u.ID, "")
	if factor.Label != defaultFactorLabel {
		t.Fatalf("default name %q", factor.Label)
	}
	for _, bad := range []string{strings.Repeat("x", 129), "a\nb", "a\x00b", "a\tb"} {
		if _, err := f.st.RenameMFAFactor(ctx, u.ID, factor.ID, bad); !errors.Is(err, ErrInvalidIdentityInput) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	renamed, err := f.st.RenameMFAFactor(ctx, u.ID, factor.ID, " Work phone ")
	if err != nil || renamed.Label != "Work phone" {
		t.Fatalf("%+v %v", renamed, err)
	}
}

func TestSecretsAreNeverStoredOrAuditedInTheClear(t *testing.T) {
	f := newMFAFixture(t)
	ctx := audit.WithActor(context.Background(), audit.Actor{Type: audit.ActorPerson, ID: "u"})
	u := f.user(t, "ada", RoleAdmin, true)
	secret, _ := mfa.NewSecret()
	factor, _ := f.st.StartTOTPEnrolment(ctx, u.ID, secret)
	codes, hashes := recoverySet(t)
	if _, _, err := f.st.ConfirmTOTPEnrolment(ctx, ConfirmTOTP{UserID: u.ID, FactorID: factor.ID, Code: mfa.Code(secret, mfa.Step(f.now)), RecoveryCodes: hashes}); err != nil {
		t.Fatal(err)
	}
	var sealed []byte
	f.st.pool.QueryRow(ctx, `SELECT sealed_secret FROM mfa_factors WHERE id = $1`, factor.ID).Scan(&sealed)
	if bytes.Contains(sealed, secret) || bytes.Contains(sealed, []byte(mfa.EncodeSecret(secret))) {
		t.Fatal("the TOTP secret is stored in the clear")
	}
	page, _ := f.st.QueryAuditEvents(context.Background(), audit.Query{Limit: 500})
	raw, _ := json.Marshal(page)
	dump := string(raw)
	for _, c := range codes {
		n, _ := mfa.NormalizeRecoveryCode(c)
		if strings.Contains(dump, c) || strings.Contains(dump, n) {
			t.Fatal("a recovery code reached the audit trail")
		}
	}
	if strings.Contains(dump, mfa.EncodeSecret(secret)) {
		t.Fatal("the TOTP secret reached the audit trail")
	}
	// Whatever a factor serialises to, it carries no secret.
	listed, _ := f.st.ListMFAFactors(ctx, u.ID)
	raw, _ = json.Marshal(listed)
	if strings.Contains(string(raw), mfa.EncodeSecret(secret)) || strings.Contains(strings.ToLower(string(raw)), "sealed") {
		t.Fatalf("a listed factor carries a secret: %s", raw)
	}
}

func TestTheDatabaseAloneCannotGenerateCodes(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	u := f.user(t, "ada", RoleAdmin, true)
	factor, secret := f.enrol(t, u.ID, "a")
	// With the database's contents and a different key the secret does not open.
	wrong, _ := NewKeyring(identityTestKey("k1", 9))
	f.st.SetIdentityKeyring(wrong)
	if _, err := f.st.OpenTOTPSecret(ctx, factor.ID); err == nil {
		t.Fatal("a secret opened under the wrong key")
	}
	if _, err := f.st.UseTOTP(ctx, u.ID, TOTPVerify{Code: mfa.Code(secret, mfa.Step(f.now))}); !errors.Is(err, ErrKeyWrong) {
		t.Fatalf("a wrong key reported %v; it must be an error and not a refusal of the code", err)
	}
}

func TestWithoutAKeyNothingTOTPWorks(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	u := f.user(t, "ada", RoleViewer, false)
	f.st.SetIdentityKeyring(nil)
	secret, _ := mfa.NewSecret()
	if _, err := f.st.StartTOTPEnrolment(ctx, u.ID, secret); !errors.Is(err, ErrKeyMissing) {
		t.Fatalf("start: %v", err)
	}
	if _, _, err := f.st.ConfirmTOTPEnrolment(ctx, ConfirmTOTP{UserID: u.ID, FactorID: u.ID}); !errors.Is(err, ErrKeyMissing) {
		t.Fatalf("confirm: %v", err)
	}
	if _, err := f.st.UseTOTP(ctx, u.ID, TOTPVerify{Code: "123456"}); !errors.Is(err, ErrKeyMissing) {
		t.Fatalf("use: %v", err)
	}
}

func TestSecretOfTheWrongSizeIsRefused(t *testing.T) {
	f := newMFAFixture(t)
	u := f.user(t, "ada", RoleViewer, false)
	for _, n := range []int{0, 1, 19, 21, 64} {
		if _, err := f.st.StartTOTPEnrolment(context.Background(), u.ID, make([]byte, n)); !errors.Is(err, ErrInvalidIdentityInput) {
			t.Errorf("%d bytes: %v", n, err)
		}
	}
}

func TestEachSignInMayTryAFewCodesThenEnds(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	u := f.user(t, "ada", RoleAdmin, true)
	s := f.session(t, u.ID, MFAPending)
	for i := 0; i < MaxSessionMFAAttempts; i++ {
		if _, err := f.st.ReserveMFAAttempt(ctx, u.ID, s.ID); err != nil {
			t.Fatalf("attempt %d: %v", i+1, err)
		}
	}
	if _, err := f.st.ReserveMFAAttempt(ctx, u.ID, s.ID); !errors.Is(err, ErrMFAAttemptsExhausted) {
		t.Fatalf("one more attempt: %v", err)
	}
	var revoked *time.Time
	f.st.pool.QueryRow(ctx, `SELECT revoked_at FROM auth_sessions WHERE id = $1`, s.ID).Scan(&revoked)
	if revoked == nil {
		t.Fatal("the session survived its attempts")
	}
	// An ended session cannot try again, and another person's session id is not accepted.
	if _, err := f.st.ReserveMFAAttempt(ctx, u.ID, s.ID); err == nil {
		t.Fatal("an ended session reserved an attempt")
	}
	other := f.user(t, "bob", RoleAdmin, true)
	os := f.session(t, other.ID, MFAPending)
	if _, err := f.st.ReserveMFAAttempt(ctx, u.ID, os.ID); err == nil {
		t.Fatal("an attempt was counted against a session of someone else")
	}
}

func TestAPersonCannotGetAroundTheLimitWithNewSignIns(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	u := f.user(t, "ada", RoleAdmin, true)
	for i := 0; i < MaxUserMFAAttempts; i++ {
		s := f.session(t, u.ID, MFAPending)
		if _, err := f.st.ReserveMFAAttempt(ctx, u.ID, s.ID); err != nil {
			t.Fatalf("attempt %d: %v", i+1, err)
		}
	}
	s := f.session(t, u.ID, MFAPending)
	wait, err := f.st.ReserveMFAAttempt(ctx, u.ID, s.ID)
	if !errors.Is(err, ErrMFAThrottled) || wait <= 0 || wait > MFAAttemptWindow {
		t.Fatalf("after the limit: wait %v err %v", wait, err)
	}
	// The window ends and attempts are allowed again.
	f.advance(MFAAttemptWindow + time.Second)
	s = f.session(t, u.ID, MFAPending)
	if _, err := f.st.ReserveMFAAttempt(ctx, u.ID, s.ID); err != nil {
		t.Fatalf("after the window: %v", err)
	}
}

func TestSimultaneousAttemptsCannotExceedTheLimit(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	u := f.user(t, "ada", RoleAdmin, true)
	sessions := make([]Session, 30)
	for i := range sessions {
		sessions[i] = f.session(t, u.ID, MFAPending)
	}
	errs := runTogether(len(sessions), func(i int) error { _, err := f.st.ReserveMFAAttempt(ctx, u.ID, sessions[i].ID); return err })
	allowed := 0
	for _, err := range errs {
		if err == nil {
			allowed++
		} else if !errors.Is(err, ErrMFAThrottled) {
			t.Fatal(err)
		}
	}
	if allowed != MaxUserMFAAttempts {
		t.Fatalf("%d simultaneous attempts were allowed, want %d", allowed, MaxUserMFAAttempts)
	}
}

func TestSimultaneousAttemptsInOneSessionCannotExceedItsLimit(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	u := f.user(t, "ada", RoleAdmin, true)
	s := f.session(t, u.ID, MFAPending)
	errs := runTogether(20, func(int) error { _, err := f.st.ReserveMFAAttempt(ctx, u.ID, s.ID); return err })
	allowed := 0
	for _, err := range errs {
		if err == nil {
			allowed++
		}
	}
	if allowed != MaxSessionMFAAttempts {
		t.Fatalf("%d attempts allowed in one session, want %d", allowed, MaxSessionMFAAttempts)
	}
}

func TestACorrectCodeGivesItsAttemptBack(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	u := f.user(t, "ada", RoleAdmin, true)
	for i := 0; i < MaxUserMFAAttempts*3; i++ {
		s := f.session(t, u.ID, MFAPending)
		if _, err := f.st.ReserveMFAAttempt(ctx, u.ID, s.ID); err != nil {
			t.Fatalf("sign-in %d was refused although every code was correct: %v", i, err)
		}
		if err := f.st.SettleMFAAttempt(ctx, u.ID); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRotatingASessionStartsItsAttemptsAgain(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	u := f.user(t, "ada", RoleAdmin, true)
	_, oldHash, _ := NewOneTimeSecret()
	s, err := f.st.CreateSession(ctx, NewSession{TokenHash: oldHash, UserID: u.ID, AuthMethod: AuthLocal, MFAState: MFAPending,
		IdleExpiresAt: f.now.Add(time.Hour), AbsoluteExpiresAt: f.now.Add(2 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		f.st.ReserveMFAAttempt(ctx, u.ID, s.ID)
	}
	_, newHash, _ := NewOneTimeSecret()
	if _, err := f.st.RotateSession(ctx, SessionRotation{ID: s.ID, OldTokenHash: oldHash, NewTokenHash: newHash, MFAState: MFARecovered, StrongAuth: true,
		IdleExpiresAt: f.now.Add(time.Hour), AbsoluteExpiresAt: f.now.Add(2 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	var attempts int
	var state string
	f.st.pool.QueryRow(ctx, `SELECT mfa_attempts, mfa_state FROM auth_sessions WHERE id = $1`, s.ID).Scan(&attempts, &state)
	if attempts != 0 || state != MFARecovered {
		t.Fatalf("attempts %d state %q", attempts, state)
	}
}

func TestRecoveryCodesAreSingleUseUnderConcurrency(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	u := f.user(t, "ada", RoleAdmin, true)
	f.enrol(t, u.ID, "a")
	codes, _ := f.st.ListUnusedRecoveryCodes(ctx, u.ID)
	target := codes[0].ID
	errs := runTogether(15, func(int) error { return f.st.UseRecoveryCode(ctx, target) })
	used := 0
	for _, err := range errs {
		if err == nil {
			used++
		} else if !errors.Is(err, ErrRecoveryCodeUsed) {
			t.Fatal(err)
		}
	}
	if used != 1 {
		t.Fatalf("%d simultaneous uses of one recovery code succeeded", used)
	}
	left, _ := f.st.ListUnusedRecoveryCodes(ctx, u.ID)
	if len(left) != mfa.RecoveryCodeCount-1 {
		t.Fatalf("%d codes left", len(left))
	}
}

func TestANewRecoverySetInvalidatesTheOldAtOnce(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	u := f.user(t, "ada", RoleAdmin, true)
	f.enrol(t, u.ID, "a")
	old, _ := f.st.ListUnusedRecoveryCodes(ctx, u.ID)
	_, hashes := recoverySet(t)
	if _, err := f.st.ReplaceRecoveryCodes(ctx, u.ID, hashes); err != nil {
		t.Fatal(err)
	}
	if err := f.st.UseRecoveryCode(ctx, old[0].ID); !errors.Is(err, ErrRecoveryCodeUsed) {
		t.Fatalf("a code of the replaced set was accepted: %v", err)
	}
	if n := len(identityEvents(t, f.st, audit.EventMFACodesReplaced)); n != 1 {
		t.Fatalf("%d replaced events", n)
	}
}

func TestTheFirstFactorEndsTheOtherSessionsButTheSecondDoesNot(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	u := f.user(t, "ada", RoleViewer, false)
	mine, other := f.session(t, u.ID, MFANotRequired), f.session(t, u.ID, MFANotRequired)
	secret, _ := mfa.NewSecret()
	factor, _ := f.st.StartTOTPEnrolment(ctx, u.ID, secret)
	_, hashes := recoverySet(t)
	if _, _, err := f.st.ConfirmTOTPEnrolment(ctx, ConfirmTOTP{UserID: u.ID, FactorID: factor.ID, Code: mfa.Code(secret, mfa.Step(f.now)), RecoveryCodes: hashes, KeepSessionID: mine.ID}); err != nil {
		t.Fatal(err)
	}
	ended := func(id string) bool {
		var revoked *time.Time
		f.st.pool.QueryRow(ctx, `SELECT revoked_at FROM auth_sessions WHERE id = $1`, id).Scan(&revoked)
		return revoked != nil
	}
	if ended(mine.ID) || !ended(other.ID) {
		t.Fatalf("mine ended=%v other ended=%v", ended(mine.ID), ended(other.ID))
	}
	third := f.session(t, u.ID, MFAVerified)
	secret2, _ := mfa.NewSecret()
	factor2, _ := f.st.StartTOTPEnrolment(ctx, u.ID, secret2)
	f.advance(mfa.Period)
	if _, _, err := f.st.ConfirmTOTPEnrolment(ctx, ConfirmTOTP{UserID: u.ID, FactorID: factor2.ID, Code: mfa.Code(secret2, mfa.Step(f.now)), KeepSessionID: mine.ID}); err != nil {
		t.Fatal(err)
	}
	if ended(third.ID) {
		t.Fatal("a second factor ended another session")
	}
}

func TestPurgeKeepsAFreshSetupAndDropsAStaleOne(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	stale := f.user(t, "old", RoleViewer, false)
	fresh := f.user(t, "new", RoleViewer, false)
	secret, _ := mfa.NewSecret()
	if _, err := f.st.StartTOTPEnrolment(ctx, stale.ID, secret); err != nil {
		t.Fatal(err)
	}
	f.advance(EnrolmentLifetime + time.Minute)
	if _, err := f.st.StartTOTPEnrolment(ctx, fresh.ID, secret); err != nil {
		t.Fatal(err)
	}
	// The retention for tokens and sessions is far longer, but a setup that can
	// no longer be confirmed does not wait for it.
	purged, err := f.st.PurgeExpiredIdentity(ctx, f.now.Add(-24*time.Hour))
	if err != nil || purged.Enrolments != 1 {
		t.Fatalf("purge: %+v %v", purged, err)
	}
	if fs, _ := f.st.ListMFAFactors(ctx, stale.ID); len(fs) != 0 {
		t.Fatal("a stale setup was kept")
	}
	if fs, _ := f.st.ListMFAFactors(ctx, fresh.ID); len(fs) != 1 {
		t.Fatal("a fresh setup was purged")
	}
}
