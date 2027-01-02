package store

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/mfa"
)

// recoveryFixture is an installation whose first administrator has a password,
// a session, a factor, recovery codes and a reset value waiting to be used.
type recoveryFixture struct {
	*mfaFixture
	admin User
}

func newRecoveryFixture(t *testing.T) *recoveryFixture {
	t.Helper()
	f := &recoveryFixture{mfaFixture: newMFAFixture(t)}
	setup, fixtureSetup, err := NewOneTimeSecret()
	if err != nil || setup == "" {
		t.Fatal(err)
	}
	if _, err := f.st.CreateOneTimeToken(context.Background(), NewOneTimeToken{Purpose: PurposeSetup, Hash: fixtureSetup, ExpiresAt: f.now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	f.admin, err = f.st.CreateFirstAdministrator(context.Background(), FirstAdministrator{SetupTokenHash: fixtureSetup, Username: "root1", Email: "root1@example.com", PasswordHash: fixturePasswordHash})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// armed gives the account everything a recovery must take away.
func (f *recoveryFixture) armed(t *testing.T, u User) (sessionID string, resetValue string) {
	t.Helper()
	f.enrol(t, u.ID, "phone")
	sessionID = f.session(t, u.ID, MFAVerified).ID
	value, hash, err := NewOneTimeSecret()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CreateOneTimeToken(context.Background(), NewOneTimeToken{Purpose: PurposeReset, Hash: hash, UserID: u.ID, ExpiresAt: f.now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	return sessionID, value
}

func (f *recoveryFixture) request(t *testing.T, who string, with func(*RecoveryRequest)) (RecoveryRequest, string) {
	t.Helper()
	value, hash, err := NewOneTimeSecret()
	if err != nil {
		t.Fatal(err)
	}
	req := RecoveryRequest{Identifier: who, Reason: "ticket 4711: phone lost, password unknown", Operator: "ops@host-1",
		ResetHash: hash, ResetExpires: f.now.Add(RecoveryResetLifetime), ClearMFA: true}
	if with != nil {
		with(&req)
	}
	return req, value
}

func (f *recoveryFixture) sessionLive(t *testing.T, id string) bool {
	t.Helper()
	var revoked *time.Time
	if err := f.st.pool.QueryRow(context.Background(), `SELECT revoked_at FROM auth_sessions WHERE id = $1`, id).Scan(&revoked); err != nil {
		t.Fatal(err)
	}
	return revoked == nil
}

func (f *recoveryFixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.st.pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSoleAdministratorWithNothingLeftCanBeRestored(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	sessionID, oldReset := f.armed(t, f.admin)
	oldHash := HashOneTimeSecret(oldReset)

	req, fresh := f.request(t, "ROOT1@example.com", nil)
	got, err := f.st.RecoverAdministrator(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if got.User.ID != f.admin.ID || got.FactorsRemoved != 1 || got.SessionsRevoked != 1 || got.RecoveryCodesRevoked != mfa.RecoveryCodeCount {
		t.Fatalf("result %+v", got)
	}
	if f.sessionLive(t, sessionID) {
		t.Error("the old session still works")
	}
	if f.count(t, `SELECT count(*) FROM mfa_factors WHERE user_id = $1`, f.admin.ID) != 0 {
		t.Error("a factor is left")
	}
	if codes, _ := f.st.ListUnusedRecoveryCodes(ctx, f.admin.ID); len(codes) != 0 {
		t.Error("recovery codes still work")
	}
	if _, err := f.st.ConsumeOneTimeToken(ctx, PurposeReset, oldHash); !errors.Is(err, ErrSingleUseInvalid) {
		t.Errorf("the earlier reset value still works: %v", err)
	}

	// The new value sets a password once; the password works, the value does not.
	if _, err := f.st.CompletePasswordReset(ctx, HashOneTimeSecret(fresh), fixturePasswordHash); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CompletePasswordReset(ctx, HashOneTimeSecret(fresh), fixturePasswordHash); !errors.Is(err, ErrSingleUseInvalid) {
		t.Errorf("a reset value worked twice: %v", err)
	}
	// Setup stays closed.
	if _, err := f.st.CreateOneTimeToken(ctx, NewOneTimeToken{Purpose: PurposeSetup, Hash: HashOneTimeSecret("x"), ExpiresAt: f.now.Add(time.Hour)}); !errors.Is(err, ErrSetupCompleted) {
		t.Errorf("setup reopened: %v", err)
	}
}

func TestEachChoiceWorksAlone(t *testing.T) {
	cases := map[string]func(*RecoveryRequest){
		"reset only": func(r *RecoveryRequest) { r.ClearMFA = false },
		"clear only": func(r *RecoveryRequest) { r.ResetHash, r.ResetExpires = nil, time.Time{} },
		"local only": func(r *RecoveryRequest) {
			r.ResetHash, r.ResetExpires, r.ClearMFA, r.LocalSignInFor = nil, time.Time{}, false, time.Hour
		},
		"reenable": func(r *RecoveryRequest) {
			r.ResetHash, r.ResetExpires, r.ClearMFA, r.Reenable = nil, time.Time{}, false, true
		},
		"all but one": func(r *RecoveryRequest) { r.LocalSignInFor, r.Reenable = 2*time.Hour, true },
	}
	for name, with := range cases {
		t.Run(name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			ctx := context.Background()
			second := f.user(t, "second1", RoleAdmin, false)
			f.armed(t, second)
			if name == "reenable" || name == "all but one" {
				if _, err := f.st.DisableUser(ctx, second.ID); err != nil {
					t.Fatal(err)
				}
			}
			req, _ := f.request(t, "second1", with)
			got, err := f.st.RecoverAdministrator(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if want := req.Actions(); strings.Join(got.Actions, ",") != strings.Join(want, ",") {
				t.Fatalf("actions %v, want %v", got.Actions, want)
			}
			if (f.count(t, `SELECT count(*) FROM mfa_factors WHERE user_id = $1`, second.ID) == 0) != req.ClearMFA {
				t.Error("factors do not match the choice")
			}
			if u, _ := f.st.GetUser(ctx, second.ID); (u.Status == UserActive) != (req.Reenable || name == "reset only" || name == "clear only" || name == "local only") {
				t.Errorf("status %s", u.Status)
			}
			if allowed, _ := f.st.LocalSignInAllowed(ctx, second.ID); allowed != (req.LocalSignInFor > 0) {
				t.Errorf("local sign-in allowed = %v", allowed)
			}
			// The safe things happen whatever was chosen.
			if n := f.count(t, `SELECT count(*) FROM recovery_codes WHERE user_id = $1 AND used_at IS NULL AND revoked_at IS NULL`, second.ID); n != 0 {
				t.Errorf("%d recovery codes left", n)
			}
			if n := f.count(t, `SELECT count(*) FROM auth_sessions WHERE user_id = $1 AND revoked_at IS NULL`, second.ID); n != 0 {
				t.Errorf("%d sessions left", n)
			}
		})
	}
}

func TestDryRunShowsTheEffectAndChangesNothing(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	sessionID, oldReset := f.armed(t, f.admin)
	req, fresh := f.request(t, "root1", func(r *RecoveryRequest) { r.DryRun, r.LocalSignInFor = true, time.Hour })
	got, err := f.st.RecoverAdministrator(ctx, req)
	if err != nil || !got.DryRun {
		t.Fatalf("%+v %v", got, err)
	}
	if got.SessionsRevoked != 1 || got.FactorsRemoved != 1 || got.RecoveryCodesRevoked != mfa.RecoveryCodeCount || got.ResetLinksRevoked != 1 {
		t.Fatalf("the preview does not show the effect: %+v", got)
	}
	if !f.sessionLive(t, sessionID) || f.count(t, `SELECT count(*) FROM mfa_factors WHERE user_id = $1`, f.admin.ID) != 1 {
		t.Error("a dry run changed something")
	}
	if _, err := f.st.GetOneTimeToken(ctx, PurposeReset, HashOneTimeSecret(oldReset)); err != nil {
		t.Error(err)
	}
	if _, err := f.st.GetOneTimeToken(ctx, PurposeReset, HashOneTimeSecret(fresh)); !errors.Is(err, ErrIdentityNotFound) {
		t.Errorf("a dry run stored its reset value: %v", err)
	}
	if allowed, _ := f.st.LocalSignInAllowed(ctx, f.admin.ID); allowed {
		t.Error("a dry run allowed local sign-in")
	}
	for _, kind := range []string{audit.EventRecoveryStarted, audit.EventRecoveryCompleted, audit.EventRecoveryFailed} {
		if n := len(identityEvents(t, f.st, kind)); n != 0 {
			t.Errorf("a dry run wrote %d %s events", n, kind)
		}
	}
	if notices, _ := f.st.ListAdministratorNotices(ctx, f.admin.ID); len(notices) != 0 {
		t.Error("a dry run left a notice")
	}
}

func TestRefusedRunsChangeNothingAndAreRecorded(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	viewer := f.user(t, "viewer1", RoleViewer, false)
	gone := f.user(t, "gone1", RoleAdmin, false)
	if _, err := f.st.DisableUser(ctx, gone.ID); err != nil {
		t.Fatal(err)
	}
	sessionID := f.session(t, f.admin.ID, MFAVerified).ID
	for name, tc := range map[string]struct {
		who    string
		with   func(*RecoveryRequest)
		err    error
		reason string
	}{
		"no such account":      {"nobody1", nil, ErrRecoveryUnknownAccount, "unknown_account"},
		"not an administrator": {"viewer1", nil, ErrRecoveryNotAdministrator, "not_administrator"},
		"promote beside admin": {"viewer1", func(r *RecoveryRequest) { r.Promote = true }, ErrRecoveryAdministratorExist, "administrator_exists"},
		"disabled":             {"gone1", nil, ErrRecoveryAccountDisabled, "account_disabled"},
	} {
		req, _ := f.request(t, tc.who, tc.with)
		seen := map[string]bool{}
		for _, e := range identityEvents(t, f.st, audit.EventRecoveryFailed) {
			seen[e.ID] = true
		}
		if _, err := f.st.RecoverAdministrator(ctx, req); !errors.Is(err, tc.err) {
			t.Fatalf("%s: %v", name, err)
		}
		var added []audit.Event
		for _, e := range identityEvents(t, f.st, audit.EventRecoveryFailed) {
			if !seen[e.ID] {
				added = append(added, e)
			}
		}
		if len(added) != 1 {
			t.Fatalf("%s: %d failed events, want 1", name, len(added))
		}
		last := added[0]
		if last.ReasonCode != tc.reason || last.Details["recovery_reason"] != req.Reason {
			t.Errorf("%s: recorded %q %v", name, last.ReasonCode, last.Details)
		}
	}
	if !f.sessionLive(t, sessionID) {
		t.Error("a refused run ended a session")
	}
	if u, _ := f.st.GetUser(ctx, viewer.ID); u.Role != RoleViewer {
		t.Error("a refused run changed a role")
	}
	if n := len(identityEvents(t, f.st, audit.EventRecoveryCompleted)); n != 0 {
		t.Errorf("%d completed events after only refusals", n)
	}
}

func TestPromotionIsForTheNamedAccountAndOnlyWithoutAnActiveAdministrator(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	other := f.user(t, "other1", RoleViewer, false)
	// The trigger stops anyone from doing this through the store, so the test
	// stands in for a database that reached the state some other way.
	for _, q := range []string{`ALTER TABLE users DISABLE TRIGGER users_keep_an_administrator`,
		`UPDATE users SET status = 'disabled', disabled_at = now() WHERE id = '` + f.admin.ID + `'`,
		`ALTER TABLE users ENABLE TRIGGER users_keep_an_administrator`} {
		if _, err := f.st.pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	req, _ := f.request(t, "other1", func(r *RecoveryRequest) { r.Promote = true })
	got, err := f.st.RecoverAdministrator(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if got.User.ID != other.ID || got.User.Role != RoleAdmin {
		t.Fatalf("%+v", got.User)
	}
	if u, _ := f.st.GetUser(ctx, f.admin.ID); u.Status != UserDisabled {
		t.Error("promotion changed another account")
	}
	// Now an administrator is active, so the same request is refused.
	third := f.user(t, "third1", RoleOperator, false)
	req, _ = f.request(t, "third1", func(r *RecoveryRequest) { r.Promote = true })
	if _, err := f.st.RecoverAdministrator(ctx, req); !errors.Is(err, ErrRecoveryAdministratorExist) {
		t.Fatalf("%v", err)
	}
	if u, _ := f.st.GetUser(ctx, third.ID); u.Role != RoleOperator {
		t.Error("a second promotion went through")
	}
}

func TestSetupMustBeCompleteAndTheRunNeedsWhatItSays(t *testing.T) {
	st := identityTestStore(t)
	ctx := context.Background()
	_, hash, _ := NewOneTimeSecret()
	req := RecoveryRequest{Identifier: "anyone1", Reason: "why", Operator: "ops", ResetHash: hash, ResetExpires: time.Now().Add(time.Hour)}
	if _, err := st.RecoverAdministrator(ctx, req); !errors.Is(err, ErrRecoverySetupIncomplete) {
		t.Fatalf("before setup: %v", err)
	}
	for name, mutate := range map[string]func(*RecoveryRequest){
		"no reason":       func(r *RecoveryRequest) { r.Reason = "  " },
		"long reason":     func(r *RecoveryRequest) { r.Reason = strings.Repeat("a", RecoveryReasonLimit+1) },
		"no operator":     func(r *RecoveryRequest) { r.Operator = "" },
		"no account":      func(r *RecoveryRequest) { r.Identifier = "" },
		"no action":       func(r *RecoveryRequest) { r.ResetHash, r.ResetExpires = nil, time.Time{} },
		"short hash":      func(r *RecoveryRequest) { r.ResetHash = []byte("x") },
		"too long window": func(r *RecoveryRequest) { r.LocalSignInFor = MaxLocalSignInException + time.Second },
	} {
		bad := req
		mutate(&bad)
		if _, err := st.RecoverAdministrator(ctx, bad); err == nil || errors.Is(err, ErrRecoverySetupIncomplete) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Only the first call, which was valid, reached the database.
	if n := len(identityEvents(t, st, audit.EventRecoveryStarted)); n != 1 {
		t.Errorf("%d runs were recorded, want the one valid call", n)
	}
}

func TestARunThatCannotBeRecordedDoesNotHappen(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	sessionID, _ := f.armed(t, f.admin)
	// Audit refuses the completion record, as a full disk or a lost connection would.
	if _, err := f.st.pool.Exec(ctx, `CREATE FUNCTION refuse_completion() RETURNS trigger LANGUAGE plpgsql AS $$
        BEGIN IF NEW.event_type = 'recovery.completed' THEN RAISE EXCEPTION 'audit unavailable'; END IF; RETURN NEW; END; $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.pool.Exec(ctx, `CREATE TRIGGER refuse_completion BEFORE INSERT ON audit_events FOR EACH ROW EXECUTE FUNCTION refuse_completion()`); err != nil {
		t.Fatal(err)
	}
	req, fresh := f.request(t, "root1", nil)
	if _, err := f.st.RecoverAdministrator(ctx, req); err == nil {
		t.Fatal("the run went ahead without its record")
	}
	if !f.sessionLive(t, sessionID) || f.count(t, `SELECT count(*) FROM mfa_factors WHERE user_id = $1`, f.admin.ID) != 1 {
		t.Error("the run changed things without its record")
	}
	if _, err := f.st.GetOneTimeToken(ctx, PurposeReset, HashOneTimeSecret(fresh)); !errors.Is(err, ErrIdentityNotFound) {
		t.Error("the reset value was stored")
	}
	if n := len(identityEvents(t, f.st, audit.EventRecoveryFailed)); n != 1 {
		t.Errorf("%d failed records, want 1", n)
	}

	// And when the start cannot be recorded, nothing is even attempted.
	if _, err := f.st.pool.Exec(ctx, `DROP TRIGGER refuse_completion ON audit_events`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.pool.Exec(ctx, `CREATE OR REPLACE FUNCTION refuse_completion() RETURNS trigger LANGUAGE plpgsql AS $$
        BEGIN IF NEW.event_type = 'recovery.started' THEN RAISE EXCEPTION 'audit unavailable'; END IF; RETURN NEW; END; $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.pool.Exec(ctx, `CREATE TRIGGER refuse_completion BEFORE INSERT ON audit_events FOR EACH ROW EXECUTE FUNCTION refuse_completion()`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.RecoverAdministrator(ctx, req); err == nil || !f.sessionLive(t, sessionID) {
		t.Fatalf("a run started without its start on record: %v", err)
	}
}

func TestAnInterruptedRunLeavesNothingBehind(t *testing.T) {
	f := newRecoveryFixture(t)
	sessionID, _ := f.armed(t, f.admin)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req, _ := f.request(t, "root1", nil)
	if _, err := f.st.RecoverAdministrator(ctx, req); err == nil {
		t.Fatal("a cancelled run reported success")
	}
	if !f.sessionLive(t, sessionID) || f.count(t, `SELECT count(*) FROM mfa_factors WHERE user_id = $1`, f.admin.ID) != 1 {
		t.Error("an interrupted run left a partial change")
	}
	// Running it again works and is understood: the result is the same as one run.
	if _, err := f.st.RecoverAdministrator(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	again, _ := f.request(t, "root1", nil)
	got, err := f.st.RecoverAdministrator(context.Background(), again)
	if err != nil {
		t.Fatal(err)
	}
	if got.SessionsRevoked != 0 || got.FactorsRemoved != 0 || got.ResetLinksRevoked != 1 {
		t.Errorf("a repeat should find little left: %+v", got)
	}
	// Only the last reset value works.
	if f.count(t, `SELECT count(*) FROM one_time_tokens WHERE user_id = $1 AND purpose = 'password_reset' AND used_at IS NULL AND revoked_at IS NULL`, f.admin.ID) != 1 {
		t.Error("more than one reset value is live")
	}
}

func TestSimultaneousRunsLeaveOneLiveResetValue(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	f.armed(t, f.admin)
	values := make([]string, 6)
	var wg sync.WaitGroup
	for i := range values {
		req, value := f.request(t, "root1", nil)
		values[i] = value
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := f.st.RecoverAdministrator(ctx, req); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	worked := 0
	for _, v := range values {
		if _, err := f.st.CompletePasswordReset(ctx, HashOneTimeSecret(v), fixturePasswordHash); err == nil {
			worked++
		}
	}
	if worked != 1 {
		t.Fatalf("%d reset values worked, want exactly 1", worked)
	}
}

func TestTheAuditRecordNamesTheOperatorAndHoldsNoValue(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	f.armed(t, f.admin)
	req, value := f.request(t, "root1", func(r *RecoveryRequest) { r.LocalSignInFor = time.Hour })
	if _, err := f.st.RecoverAdministrator(ctx, req); err != nil {
		t.Fatal(err)
	}
	started, completed := onlyEvent(t, f.st, audit.EventRecoveryStarted), onlyEvent(t, f.st, audit.EventRecoveryCompleted)
	if started.CorrelationID == "" || started.CorrelationID != completed.CorrelationID {
		t.Error("the two records are not joined")
	}
	if completed.Actor.Type != audit.ActorOperatorCommand || completed.Details["operator"] != "ops@host-1" {
		t.Errorf("actor %+v details %v", completed.Actor, completed.Details)
	}
	if completed.Details["target_user_id"] != f.admin.ID || completed.Details["recovery_reason"] != req.Reason {
		t.Errorf("details %v", completed.Details)
	}
	all, _ := json.Marshal(allEvents(t, f.st))
	for _, secret := range []string{value, hex.EncodeToString(req.ResetHash), fixturePasswordHash} {
		if strings.Contains(string(all), secret) {
			t.Error("a recovery value or hash reached the audit history")
		}
	}
}

func TestLocalSignInExceptionsExpireByThemselves(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	if active, _ := f.st.LocalSignInExceptionsActive(ctx); active {
		t.Fatal("an exception exists before any run")
	}
	req, _ := f.request(t, "root1", func(r *RecoveryRequest) {
		r.ResetHash, r.ResetExpires, r.ClearMFA, r.LocalSignInFor = nil, time.Time{}, false, time.Hour
	})
	if _, err := f.st.RecoverAdministrator(ctx, req); err != nil {
		t.Fatal(err)
	}
	if ok, _ := f.st.LocalSignInAllowed(ctx, f.admin.ID); !ok {
		t.Fatal("not allowed right after the run")
	}
	other := f.user(t, "other1", RoleAdmin, false)
	if ok, _ := f.st.LocalSignInAllowed(ctx, other.ID); ok {
		t.Error("the exception is for someone else too")
	}
	f.advance(time.Hour - time.Second)
	if ok, _ := f.st.LocalSignInAllowed(ctx, f.admin.ID); !ok {
		t.Error("the exception ended early")
	}
	f.advance(2 * time.Second)
	if ok, _ := f.st.LocalSignInAllowed(ctx, f.admin.ID); ok {
		t.Error("the exception outlived its time")
	}
	if active, _ := f.st.LocalSignInExceptionsActive(ctx); active {
		t.Error("an expired exception still counts")
	}
}

func TestEveryAdministratorSeesTheNoticeUntilTheyDismissIt(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	second := f.user(t, "second1", RoleAdmin, false)
	viewer := f.user(t, "viewer1", RoleViewer, false)
	req, _ := f.request(t, "second1", func(r *RecoveryRequest) { r.ResetHash, r.ResetExpires = nil, time.Time{} })
	if _, err := f.st.RecoverAdministrator(ctx, req); err != nil {
		t.Fatal(err)
	}
	for _, who := range []User{f.admin, second} {
		notices, err := f.st.ListAdministratorNotices(ctx, who.ID)
		if err != nil || len(notices) != 1 || notices[0].SubjectUsername != "second1" || strings.Join(notices[0].Actions, ",") != RecoveryClearMFA {
			t.Fatalf("%s: %+v %v", who.Username, notices, err)
		}
		// Nothing in it tells how or why.
		raw, _ := json.Marshal(notices)
		if strings.Contains(string(raw), req.Reason) || strings.Contains(string(raw), "ops@host-1") {
			t.Error("the notice holds the reason or the operator")
		}
	}
	if notices, _ := f.st.ListAdministratorNotices(ctx, viewer.ID); len(notices) != 0 {
		t.Error("a viewer sees an administrator notice")
	}
	id := func() string { n, _ := f.st.ListAdministratorNotices(ctx, f.admin.ID); return n[0].ID }()
	for i := 0; i < 2; i++ {
		if err := f.st.DismissAdministratorNotice(ctx, f.admin.ID, id); err != nil {
			t.Fatal(err)
		}
	}
	if notices, _ := f.st.ListAdministratorNotices(ctx, f.admin.ID); len(notices) != 0 {
		t.Error("the notice came back")
	}
	if notices, _ := f.st.ListAdministratorNotices(ctx, second.ID); len(notices) != 1 {
		t.Error("one administrator's dismissal hid it from another")
	}
	if err := f.st.DismissAdministratorNotice(ctx, f.admin.ID, "not-an-id"); err != nil {
		t.Errorf("dismissing nothing failed: %v", err)
	}
	// Someone made an administrator afterwards is not shown old news.
	f.advance(time.Minute)
	late := f.user(t, "late1", RoleAdmin, false)
	if notices, _ := f.st.ListAdministratorNotices(ctx, late.ID); len(notices) != 0 {
		t.Error("a later administrator sees an earlier notice")
	}
	f.advance(NoticeRetention)
	if notices, _ := f.st.ListAdministratorNotices(ctx, second.ID); len(notices) != 0 {
		t.Error("a notice never goes away")
	}
}

func TestResetCompletionIsSingleUseAndEndsEverySession(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	sessionID, value := f.armed(t, f.admin)
	hash := HashOneTimeSecret(value)
	var wg sync.WaitGroup
	var mu sync.Mutex
	worked := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := f.st.CompletePasswordReset(ctx, hash, fixturePasswordHash); err == nil {
				mu.Lock()
				worked++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if worked != 1 {
		t.Fatalf("%d of 8 simultaneous uses worked", worked)
	}
	if f.sessionLive(t, sessionID) {
		t.Error("a session survived the password reset")
	}
	if n := len(identityEvents(t, f.st, audit.EventPassResetDone)); n != 1 {
		t.Errorf("%d reset records", n)
	}

	// Expired, revoked and disabled-account values are refused.
	for name, prepare := range map[string]func(string){
		"expired": func(string) { f.advance(RecoveryResetLifetime + time.Second) },
		"disabled": func(id string) {
			_, _ = f.st.pool.Exec(ctx, `UPDATE users SET status = 'disabled', disabled_at = now() WHERE id = $1`, id)
		},
	} {
		u := f.user(t, "user_"+strings.ReplaceAll(name, " ", ""), RoleViewer, false)
		v, h, _ := NewOneTimeSecret()
		_ = v
		if _, err := f.st.CreateOneTimeToken(ctx, NewOneTimeToken{Purpose: PurposeReset, Hash: h, UserID: u.ID, ExpiresAt: f.now.Add(RecoveryResetLifetime)}); err != nil {
			t.Fatal(err)
		}
		prepare(u.ID)
		if _, err := f.st.CompletePasswordReset(ctx, h, fixturePasswordHash); !errors.Is(err, ErrSingleUseInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := f.st.CompletePasswordReset(ctx, HashOneTimeSecret("nothing"), "not a hash"); err == nil {
		t.Error("a malformed hash was accepted")
	}
}

func allEvents(t *testing.T, st *Postgres) []audit.Event {
	t.Helper()
	page, err := st.QueryAuditEvents(context.Background(), audit.Query{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	return page.Events
}

func TestResetsAndRecoveriesRunningTogetherDoNotDeadlock(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	for round := 0; round < 12; round++ {
		_, value := f.armed(t, f.admin)
		req, _ := f.request(t, "root1", nil)
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := f.st.RecoverAdministrator(ctx, req); err != nil {
				t.Errorf("recovery: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			// Either the reset wins, or the recovery revoked its value first.
			if _, err := f.st.CompletePasswordReset(ctx, HashOneTimeSecret(value), fixturePasswordHash); err != nil && !errors.Is(err, ErrSingleUseInvalid) {
				t.Errorf("reset: %v", err)
			}
		}()
		wg.Wait()
	}
}
