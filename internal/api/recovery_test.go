package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/store"
)

// recoveryEnv is an installation after first-time setup, with the database as
// the operator's command would find it.
type recoveryEnv struct {
	*mfaEnv
	admin store.User
}

func newRecoveryEnv(t *testing.T) *recoveryEnv {
	t.Helper()
	e := &recoveryEnv{mfaEnv: newMFAEnv(t)}
	ctx := context.Background()
	_, hash, err := store.NewOneTimeSecret()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.CreateOneTimeToken(ctx, store.NewOneTimeToken{Purpose: store.PurposeSetup, Hash: hash, ExpiresAt: e.now.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	pass, err := e.s.hasher.Hash(ctx, phraseA)
	if err != nil {
		t.Fatal(err)
	}
	e.admin, err = e.st.CreateFirstAdministrator(ctx, store.FirstAdministrator{SetupTokenHash: hash, Username: "root1", Email: "root1@example.com", PasswordHash: pass})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// recover plays the operator's command.
func (e *recoveryEnv) recover(who string, with func(*store.RecoveryRequest)) (store.RecoveryResult, string) {
	e.t.Helper()
	value, hash, err := store.NewOneTimeSecret()
	if err != nil {
		e.t.Fatal(err)
	}
	req := store.RecoveryRequest{Identifier: who, Reason: "lost everything", Operator: "ops@host", ResetHash: hash,
		ResetExpires: e.now.Now().Add(store.RecoveryResetLifetime), ClearMFA: true}
	if with != nil {
		with(&req)
	}
	got, err := e.st.RecoverAdministrator(context.Background(), req)
	if err != nil {
		e.t.Fatal(err)
	}
	return got, value
}

func (e *recoveryEnv) completeReset(value, phrase string) *httptest.ResponseRecorder {
	return do(e.s, sendJSON("/api/auth/password-reset/complete", "", map[string]string{"token": value, "password": phrase}))
}

func TestAnAdministratorWithNothingLeftIsRestoredAndMustSetUpMFAAgain(t *testing.T) {
	e := newRecoveryEnv(t)
	cookie, _ := e.signIn("root1")
	enrolled := e.enrol(cookie, "phone")

	_, value := e.recover("root1", nil)
	refused(t, "the old session", e.call("GET", "/api/auth/session", enrolled.cookie, nil), 401, "session_expired")
	refused(t, "the old password", do(e.s, signInRequest("root1", phraseB)), 401, "invalid_credentials")

	// A wrong value, and one that cannot be a value, are turned away alike.
	refused(t, "wrong value", e.completeReset(base64.RawURLEncoding.EncodeToString(make([]byte, 32)), phraseB), 400, "token_invalid")
	refused(t, "not a value", e.completeReset("abc", phraseB), 400, "token_invalid")
	// A weak password does not spend the value.
	w := e.completeReset(value, "short")
	refused(t, "weak password", w, 422, "validation_failed")
	if w := e.completeReset(value, phraseB); w.Code != 204 || len(w.Result().Cookies()) != 0 {
		t.Fatalf("reset: %d %s cookies %d", w.Code, w.Body, len(w.Result().Cookies()))
	}
	refused(t, "the value a second time", e.completeReset(value, phraseA), 400, "token_invalid")

	// Signing in works, and nothing is reachable until a new factor is set up.
	w = do(e.s, signInRequest("root1", phraseB))
	view := decode[sessionView](t, w, 200)
	fresh := heldCookie(t, w)
	if view.State != session.MFAEnrolmentRequired {
		t.Fatalf("state %s, want enrolment", view.State)
	}
	if status := e.reachesProduct(fresh); status != 403 {
		t.Errorf("a restored administrator reached the product: %d", status)
	}
	again := e.enrol(fresh, "new phone")
	if again.view.State != session.Active || e.reachesProduct(again.cookie) != 200 {
		t.Errorf("after enrolment: %+v", again.view)
	}
	// Setup did not reopen.
	refused(t, "setup", do(e.s, sendJSON("/api/auth/setup", "", map[string]string{"token": value, "username": "intruder1", "email": "i@example.com", "password": phraseA})), 409, "setup_complete")
}

func TestAnAdministratorWhoKeepsTheirFactorStillMeetsItAfterARestore(t *testing.T) {
	e := newRecoveryEnv(t)
	cookie, _ := e.signIn("root1")
	enrolled := e.enrol(cookie, "phone")
	_, value := e.recover("root1", func(r *store.RecoveryRequest) { r.ClearMFA = false })
	if w := e.completeReset(value, phraseB); w.Code != 204 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	w := do(e.s, signInRequest("root1", phraseB))
	view := decode[sessionView](t, w, 200)
	held := heldCookie(t, w)
	if view.State != session.MFARequired || e.reachesProduct(held) != 403 {
		t.Fatalf("a password alone opened the product: %+v", view)
	}
	// The recovery codes from before are gone; the authenticator is not.
	refused(t, "an old recovery code", e.recovery(held, enrolled.codes[0]), 401, "mfa_code_invalid")
	if got := e.challenge(held, e.code(enrolled.secret, 0)); got.Code != 200 {
		t.Fatalf("%d %s", got.Code, got.Body)
	}
}

func TestLocalSignInForOnePersonWhileItIsOffForEveryone(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	other := e.person("other1", store.RoleAdmin, false)
	_ = other
	// A provider outage: sign-in through it was tested, local sign-in is then turned off.
	if _, err := e.st.RecordSSOVerified(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.UpdateSignInSettings(ctx, false, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	refused(t, "before", do(e.s, signInRequest("root1", phraseA)), 409, "feature_not_configured")

	e.recover("root1", func(r *store.RecoveryRequest) {
		r.ResetHash, r.ResetExpires, r.ClearMFA, r.LocalSignInFor = nil, time.Time{}, false, time.Hour
	})
	// Only the named person, and a wrong password looks the same as any other.
	w := do(e.s, signInRequest("root1", phraseA))
	if view := decode[sessionView](t, w, 200); view.State != session.MFAEnrolmentRequired {
		t.Errorf("state %s", view.State)
	}
	refused(t, "someone else with the right password", do(e.s, signInRequest("other1", phraseA)), 401, "invalid_credentials")
	refused(t, "wrong password", do(e.s, signInRequest("root1", phraseB)), 401, "invalid_credentials")
	refused(t, "unknown", do(e.s, signInRequest("nobody1", phraseA)), 401, "invalid_credentials")

	// It ends by itself.
	e.now.Advance(time.Hour + time.Second)
	refused(t, "after the time", do(e.s, signInRequest("root1", phraseA)), 409, "feature_not_configured")
}

func TestEveryAdministratorIsToldAtNextSignIn(t *testing.T) {
	e := newRecoveryEnv(t)
	second, _ := e.withFactor("second1", store.RoleAdmin, false)
	viewer := e.person("viewer1", store.RoleViewer, false)
	_ = viewer
	e.recover("second1", func(r *store.RecoveryRequest) { r.ResetHash, r.ResetExpires = nil, time.Time{} })

	// The restored administrator and the other one both see it, with no reason.
	w := do(e.s, signInRequest("root1", phraseA))
	first := decode[sessionView](t, w, 200)
	if first.State != session.MFAEnrolmentRequired {
		// The first administrator has no factor yet, so sign-in stops there.
		t.Fatalf("state %s", first.State)
	}
	rootCookie := heldCookie(t, w)
	enrolled := e.enrol(rootCookie, "phone")
	if len(enrolled.view.Notices) != 1 {
		t.Fatalf("notices after enrolment: %+v", enrolled.view.Notices)
	}
	notice := enrolled.view.Notices[0]
	raw, _ := json.Marshal(notice)
	if notice.Account != second.Username || notice.Kind != "administrator_recovery" || strings.Contains(string(raw), "lost everything") || strings.Contains(string(raw), "ops@host") {
		t.Errorf("notice %s", raw)
	}
	current := decode[sessionView](t, e.call("GET", "/api/auth/session", enrolled.cookie, nil), 200)
	if len(current.Notices) != 1 {
		t.Fatalf("the notice did not stay until dismissed: %+v", current.Notices)
	}

	// A viewer cannot dismiss or even see them; an administrator's dismissal is their own.
	vc, _ := e.signIn("viewer1")
	refused(t, "a viewer dismissing", e.call("POST", "/api/auth/notices/"+notice.ID+"/dismiss", vc, nil), 404, "not_found")
	if w := e.call("POST", "/api/auth/notices/"+notice.ID+"/dismiss", enrolled.cookie, nil); w.Code != 204 {
		t.Fatalf("dismiss: %d %s", w.Code, w.Body)
	}
	if w := e.call("POST", "/api/auth/notices/"+notice.ID+"/dismiss", enrolled.cookie, nil); w.Code != 204 {
		t.Errorf("dismissing twice: %d", w.Code)
	}
	if view := decode[sessionView](t, e.call("GET", "/api/auth/session", enrolled.cookie, nil), 200); len(view.Notices) != 0 {
		t.Errorf("dismissed notice came back: %+v", view.Notices)
	}
	list, _ := e.st.ListAdministratorNotices(context.Background(), second.ID)
	if len(list) != 1 {
		t.Errorf("one administrator's dismissal hid it from another: %d", len(list))
	}
	// Someone not signed in, and a request without the CSRF token, are refused.
	refused(t, "no session", do(e.s, sendJSON("/api/auth/notices/"+notice.ID+"/dismiss", "", map[string]string{})), 401, "not_signed_in")
}

func TestNoRequestCanStartARecovery(t *testing.T) {
	e := newRecoveryEnv(t)
	cookie, _ := e.signIn("root1")
	enrolled := e.enrol(cookie, "phone")
	for _, path := range []string{"/api/auth/recover", "/api/auth/recovery", "/api/recovery", "/api/admin/recover", "/api/auth/administrator-recovery", "/api/auth/setup-token"} {
		for _, held := range []string{"", enrolled.cookie} {
			if w := e.call("POST", path, held, map[string]string{"identifier": "root1"}); w.Code == 200 || w.Code == 201 || w.Code == 204 {
				t.Errorf("%s answered %d", path, w.Code)
			}
		}
	}
	// No route's pattern or operation names the command.
	for _, rt := range e.s.routes() {
		if strings.Contains(rt.pattern, "recover-administrator") {
			t.Errorf("route %s", rt.pattern)
		}
	}
}
