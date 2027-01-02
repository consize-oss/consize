package store

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/email"
	"github.com/consize-oss/consize/internal/limit"
)

// identityAuditContext is what the API attaches to each request.
func identityAuditContext(actorID string) context.Context {
	ctx := audit.WithActor(context.Background(), audit.Actor{Type: audit.ActorPerson, ID: actorID, Display: "Ada Admin"})
	ctx = audit.WithCorrelation(ctx, "request-"+actorID)
	return audit.WithOrigin(ctx, audit.Origin{SourceAddress: "203.0.113.9", Browser: "Firefox on macOS"})
}

func identityEvents(t *testing.T, st *Postgres, eventType string) []audit.Event {
	t.Helper()
	var out []audit.Event
	query := audit.Query{Limit: 500}
	for {
		page, err := st.QueryAuditEvents(context.Background(), query)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range page.Events {
			if event.Type == eventType {
				out = append(out, event)
			}
		}
		if page.NextCursor == "" {
			return out
		}
		query.After = page.NextCursor
	}
}

func onlyEvent(t *testing.T, st *Postgres, eventType string) audit.Event {
	t.Helper()
	events := identityEvents(t, st, eventType)
	if len(events) != 1 {
		t.Fatalf("%s recorded %d times, want once", eventType, len(events))
	}
	return events[0]
}

func TestPostgresIdentityChangesRecordOneEventEach(t *testing.T) {
	st := identityTestStore(t)
	// The administrator comes from first-time setup, so that flow is covered too.
	fixtureSetupA, _ := NewOneTimeSecretForTest(t)
	if _, err := st.CreateOneTimeToken(context.Background(), NewOneTimeToken{Purpose: PurposeSetup, Hash: fixtureSetupA, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	admin, err := st.CreateFirstAdministrator(context.Background(), FirstAdministrator{SetupTokenHash: fixtureSetupA, Username: "admin1", Email: "admin1@example.com", PasswordHash: fixturePasswordHash})
	if err != nil {
		t.Fatal(err)
	}
	member := identityTestUser(t, st, "member1", RoleViewer)
	ctx := identityAuditContext(admin.ID)

	// Role and approval changes are separate events with before and after.
	if _, err := st.UpdateUserAccess(ctx, member.ID, RoleOperator, true); err != nil {
		t.Fatal(err)
	}
	role := onlyEvent(t, st, audit.EventUserRoleChanged)
	if role.Actor.ID != admin.ID || role.Actor.Type != audit.ActorPerson || role.Actor.Display != "Ada Admin" || role.CorrelationID != "request-"+admin.ID ||
		role.Details["target_user_id"] != member.ID || role.Details["previous_role"] != RoleViewer || role.Details["role"] != RoleOperator {
		t.Fatalf("role event: %+v", role)
	}
	if role.Details["source_address"] != "203.0.113.9" || role.Details["browser"] != "Firefox on macOS" {
		t.Fatalf("origin missing: %+v", role.Details)
	}
	approval := onlyEvent(t, st, audit.EventUserApprovalChanged)
	if approval.Details["previous_can_approve"] != false || approval.Details["can_approve"] != true {
		t.Fatalf("approval event: %+v", approval.Details)
	}
	// An update that changes nothing is not an event.
	if _, err := st.UpdateUserAccess(ctx, member.ID, RoleOperator, true); err != nil {
		t.Fatal(err)
	}
	if len(identityEvents(t, st, audit.EventUserRoleChanged)) != 1 || len(identityEvents(t, st, audit.EventUserApprovalChanged)) != 1 {
		t.Fatal("an unchanged role was recorded as a change")
	}

	// Password, email, factors and recovery codes record the person, never a value.
	if err := st.SetPasswordHash(ctx, member.ID, fixturePasswordHash); err != nil {
		t.Fatal(err)
	}
	if onlyEvent(t, st, audit.EventPassChanged).Details["target_user_id"] != member.ID {
		t.Fatal("password change names the wrong person")
	}
	for i := 0; i < 2; i++ {
		if _, err := st.MarkEmailVerified(ctx, member.ID); err != nil {
			t.Fatal(err)
		}
	}
	onlyEvent(t, st, audit.EventEmailVerified)

	factor, err := st.AddTOTPFactor(ctx, member.ID, "phone", []byte("12345678901234567890"))
	if err != nil {
		t.Fatal(err)
	}
	if len(identityEvents(t, st, audit.EventMFAFactorAdded)) != 0 {
		t.Fatal("an enrolment that is not confirmed was recorded as an added factor")
	}
	for i := 0; i < 2; i++ {
		if _, err := st.ConfirmMFAFactor(ctx, factor.ID); err != nil {
			t.Fatal(err)
		}
	}
	if added := onlyEvent(t, st, audit.EventMFAFactorAdded); added.Details["factor_type"] != FactorTOTP {
		t.Fatalf("factor event: %+v", added.Details)
	}

	set := func(fill byte, n int) []RecoveryCodeHash {
		var codes []RecoveryCodeHash
		for i := 0; i < n; i++ {
			codes = append(codes, RecoveryCodeHash{Salt: bytes.Repeat([]byte{fill}, 16), Hash: bytes.Repeat([]byte{fill + byte(i)}, 32)})
		}
		return codes
	}
	if _, err := st.ReplaceRecoveryCodes(ctx, member.ID, set(10, 10)); err != nil {
		t.Fatal(err)
	}
	if generated := onlyEvent(t, st, audit.EventMFACodesGenerated); fmt.Sprint(generated.Details["count"]) != "10" {
		t.Fatalf("generated: %+v", generated.Details)
	}
	if _, err := st.ReplaceRecoveryCodes(ctx, member.ID, set(40, 10)); err != nil {
		t.Fatal(err)
	}
	onlyEvent(t, st, audit.EventMFACodesReplaced)
	unused, err := st.ListUnusedRecoveryCodes(ctx, member.ID)
	if err != nil || len(unused) == 0 {
		t.Fatalf("codes: %v %d", err, len(unused))
	}
	if err := st.UseRecoveryCode(ctx, unused[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := st.UseRecoveryCode(ctx, unused[0].ID); !errors.Is(err, ErrRecoveryCodeUsed) {
		t.Fatalf("second use: %v", err)
	}
	if used := onlyEvent(t, st, audit.EventMFARecoveryUsed); used.Details["target_user_id"] != member.ID {
		t.Fatalf("recovery use: %+v", used.Details)
	}

	// Removing a factor is recorded, and removing one that was never confirmed is not.
	leaver := identityTestUser(t, st, "leaver1", RoleViewer)
	pending, err := st.StartTOTPEnrolment(ctx, leaver.ID, []byte("12345678901234567890"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RemoveMFAFactor(ctx, leaver.ID, pending.ID, ""); err != nil {
		t.Fatal(err)
	}
	if len(identityEvents(t, st, audit.EventMFAFactorRemoved)) != 0 {
		t.Fatal("dropping an unfinished enrolment was recorded as a removed factor")
	}
	kept, err := st.AddTOTPFactor(ctx, leaver.ID, "phone", []byte("12345678901234567890"))
	if err == nil {
		_, err = st.ConfirmMFAFactor(ctx, kept.ID)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RemoveMFAFactor(ctx, leaver.ID, kept.ID, ""); err != nil {
		t.Fatal(err)
	}
	if removed := onlyEvent(t, st, audit.EventMFAFactorRemoved); removed.Details["factor_type"] != FactorTOTP || removed.Details["target_user_id"] != leaver.ID {
		t.Fatalf("factor removal: %+v", removed.Details)
	}

	// Sessions: revoking is recorded, signing out is the request's own event.
	base := time.Now()
	newSession := func(hash []byte) Session {
		session, err := st.CreateSession(ctx, NewSession{TokenHash: hash, UserID: member.ID, AuthMethod: AuthLocal, MFAState: MFANotRequired, IdleExpiresAt: base.Add(time.Hour), AbsoluteExpiresAt: base.Add(2 * time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	signedOut := newSession(fixtureHash(21))
	if err := st.RevokeSession(ctx, signedOut.ID, "sign_out"); err != nil {
		t.Fatal(err)
	}
	if len(identityEvents(t, st, audit.EventSessionRevoked)) != 0 {
		t.Fatal("a sign-out was recorded as a revocation")
	}
	first, second := newSession(fixtureHash(22)), newSession(fixtureHash(23))
	if err := st.RevokeSession(ctx, first.ID, "admin_revoked"); err != nil {
		t.Fatal(err)
	}
	if err := st.RevokeSession(ctx, first.ID, "admin_revoked"); err != nil {
		t.Fatal(err)
	}
	if n, err := st.RevokeUserSessions(ctx, member.ID, "password_changed"); err != nil || n != 1 {
		t.Fatalf("revoke all: %d %v", n, err)
	}
	if n, err := st.RevokeUserSessions(ctx, member.ID, "password_changed"); err != nil || n != 0 {
		t.Fatalf("revoke none: %d %v", n, err)
	}
	revoked := identityEvents(t, st, audit.EventSessionRevoked)
	if len(revoked) != 2 || revoked[0].Details["reason"] != "admin_revoked" || fmt.Sprint(revoked[1].Details["count"]) != "1" {
		t.Fatalf("revocations: %+v", revoked)
	}
	_ = second

	// Disabling records the account and the sessions it ended, once.
	live := newSession(fixtureHash(24))
	for i := 0; i < 2; i++ {
		if _, err := st.DisableUser(ctx, member.ID); err != nil {
			t.Fatal(err)
		}
	}
	onlyEvent(t, st, audit.EventUserDisabled)
	if ended := identityEvents(t, st, audit.EventSessionRevoked); len(ended) != 3 || ended[2].ReasonCode != "user_disabled" {
		t.Fatalf("sessions ended by disabling: %+v", ended)
	}
	_ = live

	// Invitations.
	hash1, hash2 := fixtureHash(31), fixtureHash(32)
	expires := time.Now().Add(24 * time.Hour)
	if _, err := st.CreateInvitation(ctx, NewInvitation{Email: "guest@example.com", Role: RoleViewer, InvitedBy: admin.ID, TokenHash: hash1, ExpiresAt: expires}); err != nil {
		t.Fatal(err)
	}
	current, err := st.CreateInvitation(ctx, NewInvitation{Email: "Guest@Example.com", Role: RoleViewer, InvitedBy: admin.ID, TokenHash: hash2, ExpiresAt: expires})
	if err != nil {
		t.Fatal(err)
	}
	if created := identityEvents(t, st, audit.EventInvitationCreated); len(created) != 2 || created[1].Details["target"] != current.ID {
		t.Fatalf("created: %+v", created)
	}
	if replaced := onlyEvent(t, st, audit.EventInvitationCancelled); replaced.ReasonCode != "invitation_replaced" {
		t.Fatalf("replaced: %+v", replaced)
	}
	accepted, err := st.AcceptInvitation(context.Background(), AcceptInvitationInput{TokenHash: hash2, Username: "guest1", PasswordHash: fixturePasswordHash})
	if err != nil {
		t.Fatal(err)
	}
	accept := onlyEvent(t, st, audit.EventInvitationAccepted)
	if accept.Actor.ID != accepted.ID || accept.Details["method"] != "local" || accept.Details["target"] != current.ID {
		t.Fatalf("accepted: %+v", accept)
	}
	sso, err := st.CreateInvitation(ctx, NewInvitation{Email: "sso@example.com", Role: RoleViewer, InvitedBy: admin.ID, TokenHash: fixtureHash(33), ExpiresAt: expires})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RevokeInvitation(ctx, sso.ID); err != nil {
		t.Fatal(err)
	}
	if len(identityEvents(t, st, audit.EventInvitationCancelled)) != 2 {
		t.Fatal("a cancelled invitation was not recorded")
	}
	if _, err := st.RevokeInvitation(ctx, sso.ID); !errors.Is(err, ErrInvitationUnavailable) {
		t.Fatalf("second cancel: %v", err)
	}
	if len(identityEvents(t, st, audit.EventInvitationCancelled)) != 2 {
		t.Fatal("a refused cancel was recorded")
	}

	// Linking an identity and changing sign-in settings.
	if _, err := st.LinkExternalIdentity(ctx, "https://idp.example.com", "subject-1", admin.ID); err != nil {
		t.Fatal(err)
	}
	if onlyEvent(t, st, audit.EventSSOIdentityLinked).Details["target_user_id"] != admin.ID {
		t.Fatal("link event names the wrong person")
	}
	if _, err := st.UpdateSignInSettings(ctx, true, json.RawMessage(`{"issuer": "https://idp.example.com"}`)); err != nil {
		t.Fatal(err)
	}
	if changed := onlyEvent(t, st, audit.EventSSOSettingsChanged); len(changed.Details["changed_fields"].([]any)) != 1 {
		t.Fatalf("settings: %+v", changed.Details)
	}
	// The same settings in another key order change nothing.
	if _, err := st.UpdateSignInSettings(ctx, true, json.RawMessage(`{ "issuer":"https://idp.example.com" }`)); err != nil {
		t.Fatal(err)
	}
	if len(identityEvents(t, st, audit.EventSSOSettingsChanged)) != 1 {
		t.Fatal("unchanged settings were recorded as a change")
	}
	for i := 0; i < 2; i++ {
		if _, err := st.RecordSSOVerified(ctx); err != nil {
			t.Fatal(err)
		}
	}
	onlyEvent(t, st, audit.EventSSOTested)

	// A reset link an administrator makes, cancels and then sees used, and an
	// account enabled again.
	link := ResetLink{UserID: accepted.ID, CreatedBy: admin.ID, Reason: "forgot it", Hash: fixtureHash(34)}
	if _, err := st.CreateResetLink(ctx, link); err != nil {
		t.Fatal(err)
	}
	if err := st.CancelResetLinks(ctx, accepted.ID); err != nil {
		t.Fatal(err)
	}
	link.Hash = fixtureHash(35)
	if _, err := st.CreateResetLink(ctx, link); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CompletePasswordReset(ctx, link.Hash, "$argon2id$v=19$example$c2FsdA$aGFzaA"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DisableUser(ctx, accepted.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.EnableUser(ctx, accepted.ID); err != nil {
		t.Fatal(err)
	}
	onlyEvent(t, st, audit.EventPassResetCancelled)
	if onlyEvent(t, st, audit.EventUserEnabled).Details["target_user_id"] != accepted.ID {
		t.Fatal("enable event names the wrong person")
	}
	if err := st.ResetMFA(ctx, MFAReset{UserID: accepted.ID, ResetBy: admin.ID, Reason: "lost the phone"}); err != nil {
		t.Fatal(err)
	}
	if onlyEvent(t, st, audit.EventMFAReset).Details["target_user_id"] != accepted.ID {
		t.Fatal("reset event names the wrong person")
	}

	// Reaching an attempt limit, and clearing it.
	limits, err := limit.New(limit.Config{})
	if err != nil {
		t.Fatal(err)
	}
	rules := limits.SignIn(admin.UsernameNormalized, "203.0.113.7")
	for i := 0; i <= limit.DefaultAttempts+1; i++ {
		if _, err := st.ReserveAttempt(ctx, rules); err != nil {
			t.Fatal(err)
		}
	}
	onlyEvent(t, st, audit.EventSignInRateLimited)
	if n, err := st.ClearAttempts(ctx, admin.Username); err != nil || n == 0 {
		t.Fatalf("cleared %d, %v", n, err)
	}
	if onlyEvent(t, st, audit.EventSignInLimitCleared).Details["target_user_id"] != admin.ID {
		t.Fatal("the cleared limit names the wrong person")
	}

	// A local recovery run, and one that is refused.
	_, resetHash, err := NewOneTimeSecret()
	if err != nil {
		t.Fatal(err)
	}
	recovery := RecoveryRequest{Identifier: member.Username, Reason: "audit test", Operator: "ops@test", ResetHash: resetHash, ResetExpires: time.Now().Add(time.Hour), Promote: false}
	if _, err := st.RecoverAdministrator(ctx, recovery); !errors.Is(err, ErrRecoveryNotAdministrator) {
		t.Fatalf("a refused recovery: %v", err)
	}
	recovery.Identifier = admin.Username
	if _, err := st.RecoverAdministrator(ctx, recovery); err != nil {
		t.Fatal(err)
	}
	onlyEvent(t, st, audit.EventRecoveryFailed)
	onlyEvent(t, st, audit.EventRecoveryCompleted)
	if n := len(identityEvents(t, st, audit.EventRecoveryStarted)); n != 2 {
		t.Fatalf("%d recovery.started events, want 2", n)
	}
	// Email settings, and a message that could not be sent.
	smtp := email.Settings{Host: "smtp.example.com", Port: 587, Encryption: email.StartTLS, SenderAddress: "consize@example.com", Timeout: email.DefaultTimeout}
	for i := 0; i < 2; i++ {
		if err := st.SaveEmailSettings(ctx, smtp, nil); err != nil {
			t.Fatal(err)
		}
	}
	onlyEvent(t, st, audit.EventEmailSettingsChanged)
	if err := st.EnqueueEmail(ctx, email.PurposeNotice, email.Message{ID: "notice-1"}, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	queued, err := st.ClaimEmail(ctx)
	if err != nil || queued == nil {
		t.Fatalf("claim: %v %v", queued, err)
	}
	for i := 0; i < 2; i++ {
		if err := st.FinishEmail(ctx, *queued, &email.SendError{Reason: email.ReasonRejected, Permanent: true}, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	onlyEvent(t, st, audit.EventEmailDeliveryFailed)

	exerciseServiceCredentialEvents(t, st)
	exerciseSSOAccessEvents(t, st, admin)

	report := st.CheckAuditIntegrity(context.Background())
	if !report.Valid {
		t.Fatalf("integrity: %+v", report)
	}
	assertGuideMatchesIdentityStoreEvents(t, st)
	page, err := st.QueryAuditEvents(context.Background(), audit.Query{ActorID: admin.ID, Limit: 500})
	if err != nil || len(page.Events) == 0 {
		t.Fatalf("events by actor: %d %v", len(page.Events), err)
	}
}

func TestPostgresIdentitySetupIsRecorded(t *testing.T) {
	st := identityTestStore(t)
	ctx := context.Background()
	hash, _ := NewOneTimeSecretForTest(t)
	if _, err := st.CreateOneTimeToken(ctx, NewOneTimeToken{Purpose: PurposeSetup, Hash: hash, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	issued := onlyEvent(t, st, audit.EventSetupCodeIssued)
	if issued.Actor.Type != audit.ActorConsize {
		t.Fatalf("issuer: %+v", issued.Actor)
	}
	user, err := st.CreateFirstAdministrator(ctx, FirstAdministrator{SetupTokenHash: hash, Username: "root1", Email: "root@example.com", PasswordHash: fixturePasswordHash})
	if err != nil {
		t.Fatal(err)
	}
	created := onlyEvent(t, st, audit.EventFirstAdminCreated)
	consumed := onlyEvent(t, st, audit.EventSetupCodeConsumed)
	if created.Actor.ID != user.ID || created.Details["target_user_id"] != user.ID || consumed.CorrelationID != created.CorrelationID {
		t.Fatalf("setup events: %+v %+v", created, consumed)
	}
	// A refused attempt leaves no setup event behind.
	if _, err := st.CreateFirstAdministrator(ctx, FirstAdministrator{SetupTokenHash: hash, Username: "root2", Email: "root2@example.com", PasswordHash: fixturePasswordHash}); err == nil {
		t.Fatal("setup ran twice")
	}
	if len(identityEvents(t, st, audit.EventFirstAdminCreated)) != 1 {
		t.Fatal("a refused setup was recorded as a creation")
	}
}

// NewOneTimeSecretForTest returns a token hash and its plain value.
func NewOneTimeSecretForTest(t *testing.T) ([]byte, string) {
	t.Helper()
	value, hash, err := NewOneTimeSecret()
	if err != nil {
		t.Fatal(err)
	}
	return hash, value
}

// A security-critical change never succeeds without its record.
func TestPostgresIdentityChangeFailsWhenItsAuditEventCannotBeWritten(t *testing.T) {
	st := identityTestStore(t)
	ctx := identityAuditContext("actor")
	admin := identityTestUser(t, st, "admin1", RoleAdmin)
	member := identityTestUser(t, st, "member1", RoleViewer)
	if err := st.SetPasswordHash(ctx, member.ID, fixturePasswordHash); err != nil {
		t.Fatal(err)
	}
	session, err := st.CreateSession(ctx, NewSession{TokenHash: fixtureHash(5), UserID: member.ID, AuthMethod: AuthLocal, MFAState: MFANotRequired, IdleExpiresAt: time.Now().Add(time.Hour), AbsoluteExpiresAt: time.Now().Add(2 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	before := len(identityEvents(t, st, audit.EventUserRoleChanged)) + len(identityEvents(t, st, audit.EventPassChanged))

	for _, statement := range []string{
		`CREATE FUNCTION refuse_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'audit unavailable'; END $$`,
		`CREATE TRIGGER refuse_audit BEFORE INSERT ON audit_events FOR EACH ROW EXECUTE FUNCTION refuse_audit()`,
	} {
		if _, err := st.pool.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	changes := map[string]func() error{
		"role":    func() error { _, err := st.UpdateUserAccess(ctx, member.ID, RoleOperator, false); return err },
		"disable": func() error { _, err := st.DisableUser(ctx, member.ID); return err },
		"password": func() error {
			return st.SetPasswordHash(ctx, member.ID, strings.Replace(fixturePasswordHash, "hashhash", "otherrrr", 1))
		},
		"revoke":    func() error { return st.RevokeSession(ctx, session.ID, "admin_revoked") },
		"revokeall": func() error { _, err := st.RevokeUserSessions(ctx, member.ID, "admin_revoked"); return err },
		"invitation": func() error {
			_, err := st.CreateInvitation(ctx, NewInvitation{Email: "new@example.com", Role: RoleViewer, InvitedBy: admin.ID, TokenHash: fixtureHash(9), ExpiresAt: time.Now().Add(time.Hour)})
			return err
		},
		"settings": func() error { _, err := st.UpdateSignInSettings(ctx, true, json.RawMessage(`{"a":1}`)); return err },
		"codes": func() error {
			_, err := st.ReplaceRecoveryCodes(ctx, member.ID, []RecoveryCodeHash{{Salt: bytes.Repeat([]byte{1}, 16), Hash: bytes.Repeat([]byte{2}, 32)}})
			return err
		},
	}
	for name, change := range changes {
		if err := change(); err == nil {
			t.Errorf("%s succeeded without an audit record", name)
		}
	}
	got, err := st.GetUser(ctx, member.ID)
	if err != nil || got.Role != RoleViewer || got.Status != "active" {
		t.Fatalf("member changed: %+v %v", got, err)
	}
	if live, err := st.GetSessionByTokenHash(ctx, fixtureHash(5)); err != nil || live.RevokedAt != nil {
		t.Fatalf("session changed: %+v %v", live, err)
	}
	if instance, err := st.GetIdentityInstance(ctx); err != nil || string(instance.SignInSettings) != "{}" {
		t.Fatalf("settings changed: %+v %v", instance, err)
	}
	if _, err := st.pool.Exec(ctx, `DROP TRIGGER refuse_audit ON audit_events`); err != nil {
		t.Fatal(err)
	}
	if after := len(identityEvents(t, st, audit.EventUserRoleChanged)) + len(identityEvents(t, st, audit.EventPassChanged)); after != before {
		t.Fatalf("events appeared without their changes: %d -> %d", before, after)
	}
}

// No secret from any authentication flow reaches the audit history or the logs.
func TestPostgresIdentityAuditNeverHoldsASecret(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	st := identityTestStore(t)
	ctx := identityAuditContext("actor")
	fixtureCanaryPHC := "$argon2id$v=19$example$Y2FuYXJ5c2FsdA$CanaryPhcHashValueForTheAuditTest"
	canarySeed := []byte("canary-totp-seed-for-audit")
	canarySalt, canaryHash := bytes.Repeat([]byte{0xC4}, 16), bytes.Repeat([]byte{0xA7}, 32)
	fixtureCanarySetup, fixtureCanaryInvite := fixtureHash(0xE1), fixtureHash(0xE2)
	canaryMail := "canary.person@example.org"
	canaryIssuer, canarySubject := "https://canary-idp.example.org", "canary-subject-7741"
	canarySettings := `{"client_reference":"canary-client-reference-9032"}`

	expires := time.Now().Add(time.Hour)
	if _, err := st.CreateOneTimeToken(ctx, NewOneTimeToken{Purpose: PurposeSetup, Hash: fixtureCanarySetup, ExpiresAt: expires}); err != nil {
		t.Fatal(err)
	}
	admin, err := st.CreateFirstAdministrator(ctx, FirstAdministrator{SetupTokenHash: fixtureCanarySetup, Username: "canaryadmin", Email: "canary.admin@example.org", PasswordHash: fixtureCanaryPHC})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetPasswordHash(ctx, admin.ID, fixtureCanaryPHC+"2"); err != nil {
		t.Fatal(err)
	}
	factor, err := st.AddTOTPFactor(ctx, admin.ID, "canary-label", canarySeed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ConfirmMFAFactor(ctx, factor.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReplaceRecoveryCodes(ctx, admin.ID, []RecoveryCodeHash{{Salt: canarySalt, Hash: canaryHash}}); err != nil {
		t.Fatal(err)
	}
	codes, _ := st.ListUnusedRecoveryCodes(ctx, admin.ID)
	if err := st.UseRecoveryCode(ctx, codes[0].ID); err != nil {
		t.Fatal(err)
	}
	invitation, err := st.CreateInvitation(ctx, NewInvitation{Email: canaryMail, Role: RoleViewer, InvitedBy: admin.ID, TokenHash: fixtureCanaryInvite, ExpiresAt: expires})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: fixtureCanaryInvite, Username: "canaryguest", External: &ExternalIdentityInput{Issuer: canaryIssuer, Subject: canarySubject}}); err != nil {
		t.Fatal(err)
	}
	_ = invitation
	if _, err := st.UpdateSignInSettings(ctx, true, json.RawMessage(canarySettings)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RotateSecretKey(ctx); err != nil {
		t.Fatal(err)
	}

	var canaries []string
	for _, value := range [][]byte{canarySeed, canarySalt, canaryHash, fixtureCanarySetup, fixtureCanaryInvite} {
		canaries = append(canaries, string(value), base64.StdEncoding.EncodeToString(value), base64.RawStdEncoding.EncodeToString(value),
			base64.URLEncoding.EncodeToString(value), base64.RawURLEncoding.EncodeToString(value), hex.EncodeToString(value))
	}
	canaries = append(canaries, fixtureCanaryPHC, "CanaryPhcHashValue", canaryMail, canaryIssuer, canarySubject, "canary-client-reference", "canary-label", "canaryadmin", "canaryguest")
	rows, err := st.pool.Query(ctx, `SELECT payload::text FROM audit_events`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			t.Fatal(err)
		}
		count++
		for _, canary := range canaries {
			if strings.Contains(payload, canary) {
				t.Errorf("audit event holds a secret or personal value %q: %s", canary, payload)
			}
		}
	}
	if count < 10 {
		t.Fatalf("only %d events were written", count)
	}
	for _, canary := range canaries {
		if strings.Contains(logs.String(), canary) {
			t.Errorf("logs hold %q", canary)
		}
	}
}

// The audit guide says which events the identity store writes. This holds that
// claim to what the store wrote in the test above.
// exerciseSSOAccessEvents disconnects the administrator and leaves the only
// administrator who can sign in to the provider's groups.
func exerciseSSOAccessEvents(t *testing.T, st *Postgres, admin User) {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	f := accessFixture{t: t, st: st, admin: admin}
	f.save(func(p *SSOProvider) {
		p.GroupClaim = "groups"
		p.TestedRevision, p.TestedAt, p.TestedCallback, p.Enabled = p.Revision, &now, "cb", true
	})
	f.must(st.SetPasswordHash(ctx, admin.ID, fixturePasswordHash))
	f.must(st.UnlinkSSO(ctx, admin.ID))
	onlyEvent(t, st, audit.EventSSOIdentityUnlinked)
	f.mapping("admins", RoleAdmin, false)
	onlyEvent(t, st, audit.EventSSOAccessMapChanged)
	f.enter(person("nina", "admins"))
	_, err := st.pool.Exec(ctx, `DELETE FROM password_credentials`)
	f.must(err)
	f.admit(person("nina"))
	onlyEvent(t, st, audit.EventSSOAdminKept)
}

func assertGuideMatchesIdentityStoreEvents(t *testing.T, st *Postgres) {
	t.Helper()
	page, err := os.ReadFile("../../docs/engineering/audit-subsystem.md")
	if err != nil {
		t.Fatal(err)
	}
	_, table, _ := strings.Cut(string(page), "### Catalogue")
	claimed := map[string]bool{}
	for _, m := range regexp.MustCompile("(?m)^\\| `([a-z_.]+)` \\| [a-z]+ \\| identity store \\|$").FindAllStringSubmatch(table, -1) {
		claimed[m[1]] = true
	}
	rows, err := st.pool.Query(context.Background(), `SELECT DISTINCT event_type FROM audit_events`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	written := map[string]bool{}
	for rows.Next() {
		var eventType string
		if err := rows.Scan(&eventType); err != nil {
			t.Fatal(err)
		}
		written[eventType] = true
	}
	for eventType := range claimed {
		if !written[eventType] {
			t.Errorf("the guide says the identity store writes %s, and this test did not see it", eventType)
		}
	}
	for eventType := range written {
		if !claimed[eventType] {
			t.Errorf("the identity store wrote %s, and the guide does not say so", eventType)
		}
	}
}

// Failed sign-in attempts can be left out while selecting, and paging still
// fills each page and ends.
func TestPostgresAuditQueryCanHideRestrictedEvents(t *testing.T) {
	st := identityTestStore(t)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		for _, eventType := range []string{audit.EventSignInFailed, audit.EventUserRoleChanged, audit.EventSetupCodeRejected} {
			spec, _ := audit.Lookup(eventType)
			event, err := spec.Event(audit.Occurrence{Actor: audit.Actor{Type: audit.ActorConsize, ID: "consize"}, CorrelationID: "c"}, st.identityNow().Add(time.Duration(i)*time.Millisecond))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.AppendAuditEvent(ctx, event); err != nil {
				t.Fatal(err)
			}
		}
	}
	count := func(hide bool) (total int, short bool) {
		query := audit.Query{Limit: 2, HideRestricted: hide}
		for {
			page, err := st.QueryAuditEvents(ctx, query)
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range page.Events {
				if hide && (event.Type == audit.EventSignInFailed || event.Type == audit.EventSetupCodeRejected) {
					t.Fatalf("a restricted event came back: %s", event.Type)
				}
			}
			total += len(page.Events)
			if page.NextCursor == "" {
				return total, short
			}
			short = short || len(page.Events) != 2
			query.After = page.NextCursor
		}
	}
	if total, short := count(true); total != 5 || short {
		t.Fatalf("hidden: %d events, short page %v", total, short)
	}
	if total, _ := count(false); total != 15 {
		t.Fatalf("all: %d events", total)
	}
}
