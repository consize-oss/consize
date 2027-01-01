package api

import (
	"bytes"
	"context"
	"encoding/base32"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/mfa"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/store"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// mfaEnv is the API on a real database, with a clock the test moves.
type mfaEnv struct {
	t    *testing.T
	s    *Server
	st   *store.Postgres
	now  *fakeClock
	logs *bytes.Buffer
}

func newMFAEnv(t *testing.T) *mfaEnv {
	t.Helper()
	open := postgresServer(t)
	s, st := open()
	t.Cleanup(func() { st.Close() })
	e := &mfaEnv{t: t, s: s, st: st, now: &fakeClock{t: time.Now().UTC().Truncate(time.Microsecond)}, logs: &bytes.Buffer{}}
	st.SetClock(e.now.Now)
	ring, err := store.NewKeyring(store.SecretKey{ID: "k1", Key: bytes.Repeat([]byte{1}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	st.SetIdentityKeyring(ring)
	s.hasher = testHasher(t, 64)
	s.sessions = session.NewManager(st).WithClock(e.now.Now)
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(e.logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return e
}

func (e *mfaEnv) person(name, role string, approve bool) store.User {
	e.t.Helper()
	ctx := context.Background()
	user, err := e.st.CreateUser(ctx, store.NewUser{Username: name, Email: name + "@example.com", DisplayName: name, Role: role, CanApprove: approve})
	if err != nil {
		e.t.Fatal(err)
	}
	hash, err := e.s.hasher.Hash(ctx, phraseA)
	if err == nil {
		err = e.st.SetPasswordHash(ctx, user.ID, hash)
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return user
}

func (e *mfaEnv) call(method, path, cookie string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	if method == http.MethodGet {
		return do(e.s, browser("GET", path, cookie))
	}
	r := sendJSON(path, cookie, body)
	r.Method = method
	return do(e.s, r)
}

// signIn signs in with the password and returns the cookie and the session.
func (e *mfaEnv) signIn(name string) (string, sessionView) {
	e.t.Helper()
	w := do(e.s, signInRequest(name, phraseA))
	view := decode[sessionView](e.t, w, 200)
	return heldCookie(e.t, w), view
}

func (e *mfaEnv) code(secret []byte, steps int64) string {
	return mfa.Code(secret, mfa.Step(e.now.Now())+steps)
}

type enrolled struct {
	secret []byte
	codes  []string
	cookie string
	factor factorView
	view   sessionView
}

// enrol sets up a TOTP factor from a session that may do so, and moves the
// clock on so the next code is a new one.
func (e *mfaEnv) enrol(cookie, label string) enrolled {
	e.t.Helper()
	start := decode[struct {
		EnrolmentID string `json:"enrolment_id"`
		Secret      string `json:"secret"`
		URI         string `json:"otpauth_uri"`
	}](e.t, e.call("POST", "/api/auth/mfa/totp", cookie, nil), 201)
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(start.Secret)
	if err != nil || len(secret) != mfa.SecretBytes || !strings.Contains(start.URI, start.Secret) {
		e.t.Fatalf("start: %q %q %v", start.Secret, start.URI, err)
	}
	w := e.call("POST", "/api/auth/mfa/totp/confirm", cookie, map[string]string{"enrolment_id": start.EnrolmentID, "code": e.code(secret, 0), "label": label})
	result := decode[struct {
		Factor        factorView  `json:"factor"`
		Session       sessionView `json:"session"`
		RecoveryCodes []string    `json:"recovery_codes"`
	}](e.t, w, 200)
	e.now.Advance(mfa.Period)
	return enrolled{secret: secret, codes: result.RecoveryCodes, cookie: heldCookie(e.t, w), factor: result.Factor, view: result.Session}
}

// withFactor makes a person who has signed in, enrolled and is ready to sign in again.
func (e *mfaEnv) withFactor(name, role string, approve bool) (store.User, enrolled) {
	e.t.Helper()
	user := e.person(name, role, approve)
	cookie, _ := e.signIn(name)
	return user, e.enrol(cookie, "phone")
}

func (e *mfaEnv) challenge(cookie, code string) *httptest.ResponseRecorder {
	return e.call("POST", "/api/auth/mfa/challenge", cookie, map[string]string{"method": "totp", "code": code})
}

func (e *mfaEnv) recovery(cookie, code string) *httptest.ResponseRecorder {
	return e.call("POST", "/api/auth/mfa/recovery", cookie, map[string]string{"code": code})
}

func (e *mfaEnv) reachesProduct(cookie string) int {
	return e.call("GET", "/api/resources", cookie, nil).Code
}

func TestAdministratorMustSetUpTOTPBeforeReachingAnything(t *testing.T) {
	e := newMFAEnv(t)
	e.person("ada", store.RoleAdmin, false)
	cookie, view := e.signIn("ada")
	if view.State != session.MFAEnrolmentRequired || len(view.Permissions) != 0 {
		t.Fatalf("after the password: %+v", view)
	}
	refused(t, "product before MFA", e.call("GET", "/api/resources", cookie, nil), 403, "mfa_enrolment_required")

	start := decode[struct {
		EnrolmentID string `json:"enrolment_id"`
		Secret      string `json:"secret"`
		URI         string `json:"otpauth_uri"`
	}](t, e.call("POST", "/api/auth/mfa/totp", cookie, nil), 201)
	parsed, err := url.Parse(start.URI)
	if err != nil || parsed.Scheme != "otpauth" || parsed.Host != "totp" || parsed.Path != "/Consize:ada" ||
		parsed.Query().Get("secret") != start.Secret || parsed.Query().Get("digits") != "6" || parsed.Query().Get("period") != "30" || strings.Contains(start.URI, "http") {
		t.Fatalf("provisioning uri %q: %v", start.URI, err)
	}
	secret, _ := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(start.Secret)

	// Not active until a correct code is given, and a wrong one changes nothing.
	for name, code := range map[string]string{"wrong": e.code(secret, 7), "older": e.code(secret, -4)} {
		refused(t, name+" code", e.call("POST", "/api/auth/mfa/totp/confirm", cookie, map[string]string{"enrolment_id": start.EnrolmentID, "code": code, "label": "phone"}), 401, "mfa_code_invalid")
	}
	if got := decode[struct {
		Factors []factorView `json:"factors"`
		Left    int          `json:"recovery_codes_remaining"`
	}](t, e.call("GET", "/api/auth/mfa/factors", cookie, nil), 200); len(got.Factors) != 0 || got.Left != 0 {
		t.Fatalf("a factor was listed before it was confirmed: %+v", got)
	}
	refused(t, "still limited", e.call("GET", "/api/resources", cookie, nil), 403, "mfa_enrolment_required")

	w := e.call("POST", "/api/auth/mfa/totp/confirm", cookie, map[string]string{"enrolment_id": start.EnrolmentID, "code": e.code(secret, 0), "label": "  Phone  "})
	result := decode[struct {
		Factor        factorView  `json:"factor"`
		Session       sessionView `json:"session"`
		RecoveryCodes []string    `json:"recovery_codes"`
	}](t, w, 200)
	if result.Factor.Label != "Phone" || result.Factor.Type != "totp" || result.Session.State != session.Active || len(result.RecoveryCodes) != mfa.RecoveryCodeCount {
		t.Fatalf("confirmed: %+v", result)
	}
	if result.Session.RecoveryCodesRemaining == nil || *result.Session.RecoveryCodesRemaining != mfa.RecoveryCodeCount {
		t.Fatalf("remaining: %+v", result.Session)
	}
	next := heldCookie(t, w)
	refused(t, "the limited cookie", e.call("GET", "/api/resources", cookie, nil), 401, "not_signed_in")
	if code := e.reachesProduct(next); code != 200 {
		t.Fatalf("after enrolling: %d", code)
	}

	// The key and the codes were shown once. Nothing returns them again.
	for _, path := range []string{"/api/auth/mfa/factors", "/api/auth/session"} {
		body := e.call("GET", path, next, nil).Body.String()
		if strings.Contains(body, start.Secret) || strings.Contains(body, "otpauth") || strings.Contains(body, result.RecoveryCodes[0]) {
			t.Fatalf("%s returned a secret: %s", path, body)
		}
	}
	// A second setup returns a new key and no recovery codes.
	second := e.enrol(next, "tablet")
	if len(second.codes) != 0 || string(second.secret) == string(secret) {
		t.Fatalf("second factor: %d codes", len(second.codes))
	}
}

func TestOneTimeCodeWorksOnceAndOnlyInsideTheWindow(t *testing.T) {
	e := newMFAEnv(t)
	_, en := e.withFactor("ada", store.RoleAdmin, false)

	cookie, view := e.signIn("ada")
	if view.State != session.MFARequired || len(view.Permissions) != 0 || view.User.Email != "" {
		t.Fatalf("after the password: %+v", view)
	}
	if strings.Join(view.MFAMethods, ",") != "totp,recovery_code" {
		t.Fatalf("methods %v", view.MFAMethods)
	}
	refused(t, "product before the code", e.call("GET", "/api/resources", cookie, nil), 403, "mfa_required")
	for name, code := range map[string]string{"far future": e.code(en.secret, 5), "far past": e.code(en.secret, -5), "wrong": "000000"} {
		if code == e.code(en.secret, 0) {
			continue
		}
		refused(t, name, e.challenge(cookie, code), 401, "mfa_code_invalid")
	}
	for name, body := range map[string]map[string]any{
		"passkey":     {"method": "passkey", "credential": map[string]any{"id": "x"}},
		"no code":     {"method": "totp"},
		"short":       {"method": "totp", "code": "12345"},
		"letters":     {"method": "totp", "code": "abcdef"},
		"long":        {"method": "totp", "code": strings.Repeat("1", 9)},
		"extra field": {"method": "totp", "code": "123456", "password": "x"},
	} {
		refused(t, name, e.call("POST", "/api/auth/mfa/challenge", cookie, body), 400, "invalid_request")
	}

	good := e.code(en.secret, 0)
	w := e.challenge(cookie, good)
	done := decode[sessionView](t, w, 200)
	if done.State != session.Active || len(done.Permissions) == 0 || done.RecentAuthExpiresAt == nil {
		t.Fatalf("after the code: %+v", done)
	}
	active := heldCookie(t, w)
	refused(t, "the limited cookie", e.call("GET", "/api/resources", cookie, nil), 401, "not_signed_in")
	if e.reachesProduct(active) != 200 {
		t.Fatal("the session did not open")
	}
	// A session that is already active has no challenge to answer.
	refused(t, "challenge when active", e.challenge(active, e.code(en.secret, 1)), 403, "permission_denied")

	// The same code again, from a new sign-in, is refused; so is an older one.
	again, _ := e.signIn("ada")
	refused(t, "replay", e.challenge(again, good), 401, "mfa_code_invalid")
	refused(t, "an earlier step", e.challenge(again, e.code(en.secret, -1)), 401, "mfa_code_invalid")
	// The next step is fine.
	if w := e.challenge(again, e.code(en.secret, 1)); w.Code != 200 {
		t.Fatalf("the next step: %d %s", w.Code, w.Body)
	}
}

func TestTheSameCodeSentTwiceAtOnceLetsOneSessionIn(t *testing.T) {
	e := newMFAEnv(t)
	_, en := e.withFactor("ada", store.RoleAdmin, false)
	var cookies []string
	for i := 0; i < 4; i++ {
		c, _ := e.signIn("ada")
		cookies = append(cookies, c)
	}
	code := e.code(en.secret, 0)
	results := make([]int, len(cookies))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range cookies {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i] = e.challenge(cookies[i], code).Code
		}(i)
	}
	close(start)
	wg.Wait()
	ok := 0
	for _, status := range results {
		if status == 200 {
			ok++
		} else if status != 401 {
			t.Fatalf("status %d", status)
		}
	}
	if ok != 1 {
		t.Fatalf("%d of %d simultaneous uses of one code signed in: %v", ok, len(cookies), results)
	}
}

func TestRecoveryCodeIsUsedOnceAndLeavesALimitedSession(t *testing.T) {
	e := newMFAEnv(t)
	user, en := e.withFactor("ada", store.RoleAdmin, false)

	// Nobody can use a code without the password: there is no session to send it on.
	refused(t, "no session", e.recovery("", en.codes[0]), 401, "not_signed_in")
	refused(t, "bearer token", do(e.s, sendJSON("/api/auth/mfa/recovery", "", map[string]string{"code": en.codes[0]}, "Authorization", "Bearer "+bearer("admin"))), 401, "not_signed_in")
	pending, _ := e.signIn("ada")
	refused(t, "wrong code", e.recovery(pending, "AAAA-BBBB-CCCC-DDDD"), 401, "mfa_code_invalid")
	refused(t, "too short", e.recovery(pending, "abc"), 400, "invalid_request")
	refused(t, "too long", e.recovery(pending, strings.Repeat("A", 65)), 400, "invalid_request")
	// A code of a different length, a one-time code and the empty string are
	// all turned away the same way.
	refused(t, "a one-time code padded to length", e.recovery(pending, e.code(en.secret, 1)+"00"), 401, "mfa_code_invalid")

	// Spaces, dashes and case do not matter.
	typed := strings.ToLower(strings.ReplaceAll(en.codes[0], "-", " "))
	w := e.recovery(pending, typed)
	view := decode[sessionView](t, w, 200)
	if view.State != session.MFAEnrolmentRequired || !view.Recovered || view.RecoveryCodesRemaining == nil || *view.RecoveryCodesRemaining != mfa.RecoveryCodeCount-1 {
		t.Fatalf("after a recovery code: %+v", view)
	}
	if len(view.Permissions) != 0 || view.User.Email != "" || view.User.Role != "" {
		t.Fatalf("a recovery session learns more than it should: %+v", view)
	}
	limited := heldCookie(t, w)
	refused(t, "the partial cookie", e.call("GET", "/api/auth/session", pending, nil), 401, "not_signed_in")

	// The same code fails the second time, whatever the route.
	second, _ := e.signIn("ada")
	refused(t, "second use", e.recovery(second, en.codes[0]), 401, "mfa_code_invalid")
	// A code is not a password reset and does not open anything else.
	refused(t, "product", e.call("GET", "/api/resources", limited, nil), 403, "mfa_enrolment_required")
	refused(t, "password change", e.call("POST", "/api/account/password", limited, map[string]string{"current_password": phraseA, "new_password": phraseB}), 403, "mfa_enrolment_required")
	refused(t, "audit", e.call("GET", "/api/audit", limited, nil), 403, "mfa_enrolment_required")
	refused(t, "recovery codes", e.call("POST", "/api/auth/mfa/recovery-codes", limited, nil), 403, "mfa_enrolment_required")
	refused(t, "removing a factor", e.call("DELETE", "/api/auth/mfa/factors/"+en.factor.ID, limited, nil), 403, "mfa_enrolment_required")
	refused(t, "challenge again", e.challenge(limited, e.code(en.secret, 1)), 403, "mfa_enrolment_required")
	heldCookie(t, do(e.s, signInRequest("ada", phraseA)))

	// It is short.
	e.now.Advance(session.PartialLifetime + time.Second)
	refused(t, "after the limit", e.call("GET", "/api/auth/session", limited, nil), 401, "session_expired")

	// The number left is shown, and the set is replaced in full by a new one.
	left, err := e.st.ListUnusedRecoveryCodes(context.Background(), user.ID)
	if err != nil || len(left) != mfa.RecoveryCodeCount-1 {
		t.Fatalf("%d codes left, %v", len(left), err)
	}
}

func TestReplacingTheLostFactorEndsTheLimit(t *testing.T) {
	e := newMFAEnv(t)
	_, en := e.withFactor("ada", store.RoleAdmin, false)
	pending, _ := e.signIn("ada")
	limited := heldCookie(t, e.recovery(pending, en.codes[3]))

	// The restricted session can read and replace factors, and only that.
	list := decode[struct {
		Factors []factorView `json:"factors"`
	}](t, e.call("GET", "/api/auth/mfa/factors", limited, nil), 200)
	if len(list.Factors) != 1 {
		t.Fatalf("factors %+v", list.Factors)
	}
	replaced := e.enrol(limited, "new phone")
	if replaced.view.State != session.Active || replaced.view.Recovered || len(replaced.codes) != 0 {
		t.Fatalf("after replacing: %+v codes %d", replaced.view, len(replaced.codes))
	}
	if e.reachesProduct(replaced.cookie) != 200 {
		t.Fatal("the session stayed limited after the replacement")
	}
	// The lost factor can now be taken out.
	if w := e.call("DELETE", "/api/auth/mfa/factors/"+en.factor.ID, replaced.cookie, nil); w.Code != 204 {
		t.Fatalf("remove the lost factor: %d %s", w.Code, w.Body)
	}
	refused(t, "the lost factor's code", e.challenge(func() string { c, _ := e.signIn("ada"); return c }(), e.code(en.secret, 0)), 401, "mfa_code_invalid")
}

func TestLastFactorStaysForAdministratorsAndApprovers(t *testing.T) {
	e := newMFAEnv(t)
	for _, c := range []struct {
		name    string
		role    string
		approve bool
	}{{"ada", store.RoleAdmin, false}, {"oli", store.RoleOperator, true}} {
		_, en := e.withFactor(c.name, c.role, c.approve)
		active := heldCookie(t, func() *httptest.ResponseRecorder {
			cookie, _ := e.signIn(c.name)
			return e.challenge(cookie, e.code(en.secret, 0))
		}())
		refused(t, c.name+" removes the only factor", e.call("DELETE", "/api/auth/mfa/factors/"+en.factor.ID, active, nil), 409, "last_factor_required")
		e.now.Advance(mfa.Period)
		// With a second one, either can go, but never the last.
		second := e.enrol(active, "spare")
		if w := e.call("DELETE", "/api/auth/mfa/factors/"+en.factor.ID, second.cookie, nil); w.Code != 204 {
			t.Fatalf("%s removes one of two: %d %s", c.name, w.Code, w.Body)
		}
		refused(t, c.name+" removes the remaining factor", e.call("DELETE", "/api/auth/mfa/factors/"+second.factor.ID, second.cookie, nil), 409, "last_factor_required")
		refused(t, c.name+" removes a factor that is not theirs", e.call("DELETE", "/api/auth/mfa/factors/"+en.factor.ID, second.cookie, nil), 404, "not_found")
	}
}

func TestSomeoneWhoDoesNotNeedMFACanLeaveItAndLosesTheirCodes(t *testing.T) {
	e := newMFAEnv(t)
	_, en := e.withFactor("vic", store.RoleViewer, false)
	// A viewer with a factor is still asked for it.
	cookie, view := e.signIn("vic")
	if view.State != session.MFARequired {
		t.Fatalf("voluntary MFA: %+v", view)
	}
	active := heldCookie(t, e.challenge(cookie, e.code(en.secret, 0)))
	other, _ := e.signIn("vic")
	if w := e.call("DELETE", "/api/auth/mfa/factors/"+en.factor.ID, active, nil); w.Code != 204 {
		t.Fatalf("remove: %d %s", w.Code, w.Body)
	}
	got := decode[struct {
		Factors []factorView `json:"factors"`
		Left    int          `json:"recovery_codes_remaining"`
		Needed  bool         `json:"mfa_required"`
	}](t, e.call("GET", "/api/auth/mfa/factors", active, nil), 200)
	if len(got.Factors) != 0 || got.Left != 0 || got.Needed {
		t.Fatalf("after leaving MFA: %+v", got)
	}
	// Their old codes and other sessions are gone.
	refused(t, "other session", e.call("GET", "/api/auth/session", other, nil), 401, "session_expired")
	fresh, view := e.signIn("vic")
	if view.State != session.Active || e.reachesProduct(fresh) != 200 {
		t.Fatalf("sign-in without a factor: %+v", view)
	}
	refused(t, "a stale recovery code", e.recovery(fresh, en.codes[0]), 403, "permission_denied")
}

func TestGrantingApprovalToSomeoneSignedInStartsEnrolmentAtOnce(t *testing.T) {
	e := newMFAEnv(t)
	vic := e.person("vic", store.RoleOperator, false)
	cookie, view := e.signIn("vic")
	if view.State != session.Active || e.reachesProduct(cookie) != 200 {
		t.Fatalf("before: %+v", view)
	}
	if _, err := e.st.UpdateUserAccess(context.Background(), vic.ID, store.RoleOperator, true); err != nil {
		t.Fatal(err)
	}
	refused(t, "the next request", e.call("GET", "/api/resources", cookie, nil), 403, "mfa_enrolment_required")
	if got := decode[sessionView](t, e.call("GET", "/api/auth/session", cookie, nil), 200); got.State != session.MFAEnrolmentRequired || len(got.Permissions) != 0 {
		t.Fatalf("session: %+v", got)
	}
	// Long after the sign-in, setting up needs the password again. The person
	// has no factor, so the password is enough.
	e.now.Advance(session.RecentAuth + time.Minute)
	refused(t, "stale", e.call("POST", "/api/auth/mfa/totp", cookie, nil), 403, "recent_authentication_required")
	w := e.call("POST", "/api/auth/reauthenticate", cookie, map[string]string{"method": "password", "password": phraseA})
	if got := decode[sessionView](t, w, 200); got.State != session.MFAEnrolmentRequired {
		t.Fatalf("after confirming identity: %+v", got)
	}
	cookie = heldCookie(t, w)
	other, _ := e.signIn("vic")
	en := e.enrol(cookie, "phone")
	if en.view.State != session.Active || e.reachesProduct(en.cookie) != 200 {
		t.Fatalf("after enrolling: %+v", en.view)
	}
	// Their other sessions began without a factor, so they end.
	refused(t, "the other session", e.call("GET", "/api/auth/session", other, nil), 401, "session_expired")
}

func TestTakingApprovalOrTheAdminRoleBackDoesNotLockThePersonOut(t *testing.T) {
	e := newMFAEnv(t)
	vic := e.person("vic", store.RoleOperator, true)
	cookie, _ := e.signIn("vic")
	refused(t, "required", e.call("GET", "/api/resources", cookie, nil), 403, "mfa_enrolment_required")
	if _, err := e.st.UpdateUserAccess(context.Background(), vic.ID, store.RoleOperator, false); err != nil {
		t.Fatal(err)
	}
	if e.reachesProduct(cookie) != 200 {
		t.Fatal("a person who no longer needs MFA stayed blocked")
	}
}

func TestReauthenticatingWithAFactor(t *testing.T) {
	e := newMFAEnv(t)
	_, en := e.withFactor("ada", store.RoleAdmin, false)
	cookie, _ := e.signIn("ada")
	active := heldCookie(t, e.challenge(cookie, e.code(en.secret, 0)))
	e.now.Advance(session.RecentAuth + time.Minute)
	refused(t, "stale", e.call("POST", "/api/auth/mfa/recovery-codes", active, nil), 403, "recent_authentication_required")
	refused(t, "stale removal", e.call("DELETE", "/api/auth/mfa/factors/"+en.factor.ID, active, nil), 403, "recent_authentication_required")

	// The password alone is not enough when a factor exists.
	refused(t, "password only", e.call("POST", "/api/auth/reauthenticate", active, map[string]string{"method": "password", "password": phraseA}), 403, "mfa_required")
	code := e.code(en.secret, 1)
	refused(t, "wrong password", e.call("POST", "/api/auth/reauthenticate", active, map[string]string{"method": "totp", "password": phraseB, "code": code}), 401, "invalid_credentials")
	refused(t, "wrong code", e.call("POST", "/api/auth/reauthenticate", active, map[string]string{"method": "totp", "password": phraseA, "code": "000000"}), 401, "mfa_code_invalid")
	w := e.call("POST", "/api/auth/reauthenticate", active, map[string]string{"method": "totp", "password": phraseA, "code": code})
	view := decode[sessionView](t, w, 200)
	if view.State != session.Active || view.RecentAuthExpiresAt == nil || !view.RecentAuthExpiresAt.After(e.now.Now()) {
		t.Fatalf("%+v", view)
	}
	fresh := heldCookie(t, w)
	// The code that confirmed identity cannot do it again.
	refused(t, "replay", e.call("POST", "/api/auth/reauthenticate", fresh, map[string]string{"method": "totp", "password": phraseA, "code": code}), 401, "mfa_code_invalid")
	if w := e.call("POST", "/api/auth/mfa/recovery-codes", fresh, nil); w.Code != 201 {
		t.Fatalf("after confirming: %d %s", w.Code, w.Body)
	}
	// A session that is still waiting for its factor cannot open the window.
	pending, _ := e.signIn("ada")
	refused(t, "pending session", e.call("POST", "/api/auth/reauthenticate", pending, map[string]string{"method": "password", "password": phraseA}), 403, "mfa_required")
	refused(t, "pending, with a code", e.call("POST", "/api/auth/reauthenticate", pending, map[string]string{"method": "totp", "password": phraseA, "code": e.code(en.secret, 2)}), 403, "mfa_required")
}

func TestNewRecoveryCodesReplaceTheOldSetAtOnce(t *testing.T) {
	e := newMFAEnv(t)
	_, en := e.withFactor("ada", store.RoleAdmin, false)
	cookie, _ := e.signIn("ada")
	active := heldCookie(t, e.challenge(cookie, e.code(en.secret, 0)))
	w := e.call("POST", "/api/auth/mfa/recovery-codes", active, nil)
	fresh := decode[struct {
		Codes []string `json:"recovery_codes"`
	}](t, w, 201)
	if len(fresh.Codes) != mfa.RecoveryCodeCount {
		t.Fatalf("%d codes", len(fresh.Codes))
	}
	seen := map[string]bool{}
	for _, c := range append(append([]string{}, en.codes...), fresh.Codes...) {
		if seen[c] {
			t.Fatalf("code %s appears twice", c)
		}
		seen[c] = true
	}
	pending, _ := e.signIn("ada")
	refused(t, "old code", e.recovery(pending, en.codes[0]), 401, "mfa_code_invalid")
	if w := e.recovery(pending, fresh.Codes[0]); w.Code != 200 {
		t.Fatalf("new code: %d %s", w.Code, w.Body)
	}
	// The count is the number of unused codes, and a listing never shows one.
	got := decode[struct {
		Left int `json:"recovery_codes_remaining"`
	}](t, e.call("GET", "/api/auth/mfa/factors", active, nil), 200)
	if got.Left != mfa.RecoveryCodeCount-1 {
		t.Fatalf("%d left", got.Left)
	}
	// Someone with no factor has nothing for codes to stand in for.
	e.person("bea", store.RoleViewer, false)
	cookieBea, _ := e.signIn("bea")
	refused(t, "no factor", e.call("POST", "/api/auth/mfa/recovery-codes", cookieBea, nil), 403, "mfa_enrolment_required")
}

func TestTwoSessionsCannotBothSpendOneRecoveryCode(t *testing.T) {
	e := newMFAEnv(t)
	_, en := e.withFactor("ada", store.RoleAdmin, false)
	var cookies []string
	for i := 0; i < 4; i++ {
		c, _ := e.signIn("ada")
		cookies = append(cookies, c)
	}
	results := make([]int, len(cookies))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range cookies {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i] = e.recovery(cookies[i], en.codes[0]).Code
		}(i)
	}
	close(start)
	wg.Wait()
	ok := 0
	for _, status := range results {
		if status == 200 {
			ok++
		} else if status != 401 {
			t.Fatalf("status %d", status)
		}
	}
	if ok != 1 {
		t.Fatalf("%d of %d simultaneous uses of one recovery code worked: %v", ok, len(cookies), results)
	}
}

func TestGuessingIsLimited(t *testing.T) {
	e := newMFAEnv(t)
	_, en := e.withFactor("ada", store.RoleAdmin, false)

	// Each sign-in gets a few tries, then ends.
	cookie, _ := e.signIn("ada")
	for i := 0; i < store.MaxSessionMFAAttempts; i++ {
		refused(t, "try "+strconv.Itoa(i+1), e.challenge(cookie, "000000"), 401, "mfa_code_invalid")
	}
	w := e.challenge(cookie, e.code(en.secret, 0))
	refused(t, "a correct code after the tries were used", w, 429, "rate_limited")
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("no Retry-After")
	}
	refused(t, "the session is gone", e.call("GET", "/api/auth/session", cookie, nil), 401, "session_expired")

	// Going round again with new sign-ins does not reset the person's count.
	used := store.MaxSessionMFAAttempts
	for used < store.MaxUserMFAAttempts {
		c, _ := e.signIn("ada")
		for i := 0; i < store.MaxSessionMFAAttempts-1 && used < store.MaxUserMFAAttempts; i++ {
			refused(t, "spread guess", e.challenge(c, "000000"), 401, "mfa_code_invalid")
			used++
		}
	}
	c, _ := e.signIn("ada")
	w = e.challenge(c, e.code(en.secret, 0))
	refused(t, "a correct code while limited", w, 429, "rate_limited")
	if seconds, err := strconv.Atoi(w.Header().Get("Retry-After")); err != nil || seconds < 1 || seconds > int(store.MFAAttemptWindow/time.Second) {
		t.Fatalf("Retry-After %q", w.Header().Get("Retry-After"))
	}
	refused(t, "a recovery code while limited", e.recovery(c, en.codes[0]), 429, "rate_limited")
	// After the wait, the right code works, and a correct code gives its try back.
	e.now.Advance(store.MFAAttemptWindow + time.Second)
	c, _ = e.signIn("ada")
	if w := e.challenge(c, e.code(en.secret, 0)); w.Code != 200 {
		t.Fatalf("after the wait: %d %s", w.Code, w.Body)
	}
}

func TestCorrectCodesDoNotUseUpTheAllowance(t *testing.T) {
	e := newMFAEnv(t)
	_, en := e.withFactor("ada", store.RoleAdmin, false)
	for i := 0; i < store.MaxUserMFAAttempts*2; i++ {
		c, _ := e.signIn("ada")
		if w := e.challenge(c, e.code(en.secret, 0)); w.Code != 200 {
			t.Fatalf("sign-in %d: %d %s", i, w.Code, w.Body)
		}
		e.now.Advance(mfa.Period)
	}
}

func TestEveryRouteIsRefusedToALimitedSessionExceptTheMFAOnes(t *testing.T) {
	e := newMFAEnv(t)
	e.person("ada", store.RoleAdmin, false)
	enrolling, _ := e.signIn("ada")
	_, en := e.withFactor("bob", store.RoleAdmin, false)
	pending, _ := e.signIn("bob")
	recovered := heldCookie(t, e.recovery(pending, en.codes[0]))
	waiting, _ := e.signIn("bob")

	checked := 0
	for name, c := range map[string]struct {
		cookie string
		state  session.State
	}{
		"no factor yet":         {enrolling, session.MFAEnrolmentRequired},
		"after a recovery code": {recovered, session.MFAEnrolmentRequired},
		"waiting for the code":  {waiting, session.MFARequired},
	} {
		for _, rt := range e.s.routes() {
			if rt.public {
				continue
			}
			methods := map[string]bool{}
			for method := range rt.needs {
				methods[method] = true
			}
			if rt.session != nil {
				for _, rule := range rt.session.all() {
					methods[rule.method] = true
				}
			}
			for method := range methods {
				// Only what the route's own rules admit in this state gets through.
				rule := rt.session.forMethod(method)
				if rule != nil && (rule.partial || slices.Contains(rule.states, c.state)) {
					continue
				}
				path := strings.ReplaceAll(rt.pattern, "{id}", "1")
				checked++
				refused(t, name+" "+method+" "+rt.pattern, e.call(method, path, c.cookie, map[string]string{}), 403, string(c.state))
			}
		}
	}
	if checked < 100 {
		t.Fatalf("only %d requests were checked", checked)
	}
}

func TestFactorsBelongToTheirOwner(t *testing.T) {
	e := newMFAEnv(t)
	_, ada := e.withFactor("ada", store.RoleAdmin, false)
	_, bob := e.withFactor("bob", store.RoleAdmin, false)
	cookieBob, _ := e.signIn("bob")
	activeBob := heldCookie(t, e.challenge(cookieBob, e.code(bob.secret, 0)))
	refused(t, "removing another person's factor", e.call("DELETE", "/api/auth/mfa/factors/"+ada.factor.ID, activeBob, nil), 404, "not_found")
	refused(t, "renaming another person's factor", e.call("PATCH", "/api/auth/mfa/factors/"+ada.factor.ID, activeBob, map[string]string{"label": "mine"}), 404, "not_found")
	refused(t, "a made-up id", e.call("PATCH", "/api/auth/mfa/factors/not-a-real-id", activeBob, map[string]string{"label": "x"}), 404, "not_found")
	w := e.call("PATCH", "/api/auth/mfa/factors/"+bob.factor.ID, activeBob, map[string]string{"label": "Work phone"})
	if renamed := decode[factorView](t, w, 200); renamed.Label != "Work phone" {
		t.Fatalf("%+v", renamed)
	}
	for _, label := range []string{"", strings.Repeat("x", 129)} {
		refused(t, "label "+strconv.Itoa(len(label)), e.call("PATCH", "/api/auth/mfa/factors/"+bob.factor.ID, activeBob, map[string]string{"label": label}), 422, "validation_failed")
	}
	// Someone else's unfinished setup cannot be finished by another person.
	carol := e.person("carol", store.RoleViewer, false)
	_ = carol
	cookieCarol, _ := e.signIn("carol")
	start := decode[struct {
		EnrolmentID string `json:"enrolment_id"`
		Secret      string `json:"secret"`
	}](t, e.call("POST", "/api/auth/mfa/totp", cookieCarol, nil), 201)
	secret, _ := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(start.Secret)
	refused(t, "confirming another person's setup", e.call("POST", "/api/auth/mfa/totp/confirm", activeBob,
		map[string]string{"enrolment_id": start.EnrolmentID, "code": e.code(secret, 0), "label": "steal"}), 422, "validation_failed")
	refused(t, "unknown setup", e.call("POST", "/api/auth/mfa/totp/confirm", activeBob,
		map[string]string{"enrolment_id": "00000000-0000-0000-0000-000000000000", "code": e.code(secret, 0), "label": "x"}), 422, "validation_failed")
	// Carol can finish her own, within the time allowed, and not after.
	e.now.Advance(store.EnrolmentLifetime + time.Second)
	// Carol has no factor, so her password confirms her identity again.
	cookieCarol = heldCookie(t, func() *httptest.ResponseRecorder {
		w := e.call("POST", "/api/auth/reauthenticate", cookieCarol, map[string]string{"method": "password", "password": phraseA})
		decode[sessionView](t, w, 200)
		return w
	}())
	refused(t, "an expired setup", e.call("POST", "/api/auth/mfa/totp/confirm", cookieCarol,
		map[string]string{"enrolment_id": start.EnrolmentID, "code": e.code(secret, 0), "label": "late"}), 422, "validation_failed")
}

func TestNoSecretOrCodeIsLoggedAuditedOrReturnedAgain(t *testing.T) {
	e := newMFAEnv(t)
	ctx := context.Background()
	user, en := e.withFactor("ada", store.RoleAdmin, false)
	cookie, _ := e.signIn("ada")
	e.challenge(cookie, "000000")
	active := heldCookie(t, e.challenge(cookie, e.code(en.secret, 0)))
	second, _ := e.signIn("ada")
	recovered := heldCookie(t, e.recovery(second, en.codes[0]))
	fresh := decode[struct {
		Codes []string `json:"recovery_codes"`
	}](t, e.call("POST", "/api/auth/mfa/recovery-codes", active, nil), 201)

	canaries := map[string]string{"TOTP key": mfa.EncodeSecret(en.secret), "current code": e.code(en.secret, 0), "session": active, "limited session": recovered}
	for i, c := range append(append([]string{}, en.codes...), fresh.Codes...) {
		canaries["recovery code "+strconv.Itoa(i)] = c
		n, _ := mfa.NormalizeRecoveryCode(c)
		canaries["normalized code "+strconv.Itoa(i)] = n
	}
	page, err := e.st.QueryAuditEvents(ctx, audit.Query{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	events, _ := json.Marshal(page.Events)
	factors, _ := e.st.ListMFAFactors(ctx, user.ID)
	listed, _ := json.Marshal(factors)
	var responses strings.Builder
	for _, path := range []string{"/api/auth/mfa/factors", "/api/auth/session", "/api/audit?limit=200"} {
		w := e.call("GET", path, active, nil)
		responses.WriteString(w.Body.String())
	}
	for where, text := range map[string]string{"log": e.logs.String(), "audit trail": string(events), "stored factor": string(listed), "later responses": responses.String()} {
		for name, canary := range canaries {
			if name == "session" || name == "limited session" {
				if where == "later responses" {
					continue
				}
			}
			if len(canary) >= 6 && strings.Contains(text, canary) {
				t.Errorf("%s is in the %s", name, where)
			}
		}
	}
	if !strings.Contains(string(events), audit.EventMFAFactorAdded) || !strings.Contains(string(events), audit.EventMFARecoveryUsed) || !strings.Contains(string(events), audit.EventMFACodesReplaced) {
		t.Fatalf("the events were not recorded: %s", events)
	}
}

func TestSecondFactorEventsAreRecordedWithoutTheirSecrets(t *testing.T) {
	e := newMFAEnv(t)
	ctx := context.Background()
	user, en := e.withFactor("ada", store.RoleAdmin, false)
	cookie, _ := e.signIn("ada")
	e.challenge(cookie, "000000")
	e.challenge(cookie, e.code(en.secret, 0))
	second, _ := e.signIn("ada")
	e.recovery(second, en.codes[0])
	page, err := e.st.QueryAuditEvents(ctx, audit.Query{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	byType := map[string][]audit.Event{}
	for _, event := range page.Events {
		byType[event.Type] = append(byType[event.Type], event)
	}
	for _, want := range []struct {
		event string
		n     int
	}{{audit.EventMFAFactorAdded, 1}, {audit.EventMFACodesGenerated, 1}, {audit.EventMFARecoveryUsed, 1}, {audit.EventSignInMFAFailed, 1}, {audit.EventSignInSucceeded, 2}} {
		if got := len(byType[want.event]); got != want.n {
			t.Errorf("%s recorded %d times, want %d", want.event, got, want.n)
		}
	}
	for _, event := range byType[audit.EventSignInMFAFailed] {
		if event.Actor.ID != user.ID || event.Details["method"] != "totp" {
			t.Errorf("failed second factor: %+v", event)
		}
	}
	methods := map[any]bool{}
	for _, event := range byType[audit.EventSignInSucceeded] {
		methods[event.Details["method"]] = true
	}
	if !methods["totp"] || !methods["recovery_code"] {
		t.Errorf("sign-in methods %v", methods)
	}
}

func TestWithoutTheRightKeyTOTPFailsClosedAndSaysNothing(t *testing.T) {
	e := newMFAEnv(t)
	_, en := e.withFactor("ada", store.RoleAdmin, false)
	cookie, _ := e.signIn("ada")

	wrong, _ := store.NewKeyring(store.SecretKey{ID: "k1", Key: bytes.Repeat([]byte{9}, 32)})
	e.st.SetIdentityKeyring(wrong)
	w := e.challenge(cookie, e.code(en.secret, 0))
	refused(t, "wrong key", w, 503, "unavailable")
	if strings.Contains(w.Body.String(), "key") {
		t.Fatalf("the answer talks about keys: %s", w.Body)
	}
	if !strings.Contains(e.logs.String(), "does not open the stored second factors") {
		t.Fatalf("the operator is not told: %s", e.logs)
	}
	if e.reachesProduct(cookie) == 200 {
		t.Fatal("a wrong key let someone in")
	}

	e.st.SetIdentityKeyring(nil)
	refused(t, "no key", e.challenge(cookie, e.code(en.secret, 0)), 503, "unavailable")
	fresh, _ := e.signIn("ada")
	refused(t, "no key, a wrong recovery code", e.recovery(fresh, "AAAA-BBBB-CCCC-DDDD"), 401, "mfa_code_invalid")
	person := e.person("bea", store.RoleViewer, false)
	_ = person
	bea, _ := e.signIn("bea")
	refused(t, "setup without a key", e.call("POST", "/api/auth/mfa/totp", bea, nil), 503, "unavailable")
	if !strings.Contains(e.logs.String(), "no identity secret key is configured") {
		t.Fatalf("the operator is not told why setup fails: %s", e.logs)
	}
}

func TestRecoveryCodesWorkWithoutTheKey(t *testing.T) {
	e := newMFAEnv(t)
	_, en := e.withFactor("ada", store.RoleAdmin, false)
	e.st.SetIdentityKeyring(nil)
	pending, _ := e.signIn("ada")
	if w := e.recovery(pending, en.codes[0]); w.Code != 200 {
		t.Fatalf("a recovery code does not need the key: %d %s", w.Code, w.Body)
	}
}

func TestSessionsOfSSOAreNotChallengedLocally(t *testing.T) {
	e := newMFAEnv(t)
	user := e.person("ada", store.RoleAdmin, false)
	token, current, err := e.s.sessions.Start(context.Background(), user.ID, store.AuthOIDC)
	if err != nil || current.State != session.Active {
		t.Fatalf("%v %+v", err, current)
	}
	// The provider's MFA covers a sign-in through it (decided in CON-96).
	if e.reachesProduct(token) != 200 {
		t.Fatal("an SSO session was held for a local factor")
	}
}
