package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/mfa"
	"github.com/consize-oss/consize/internal/passkey"
	"github.com/consize-oss/consize/internal/passkey/passkeytest"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/store"
)

type askedPasskey struct {
	EnrolmentID string          `json:"enrolment_id"`
	PublicKey   json.RawMessage `json:"public_key"`
}

type addedPasskey struct {
	Factor        factorView  `json:"factor"`
	Session       sessionView `json:"session"`
	RecoveryCodes []string    `json:"recovery_codes"`
}

const (
	enrolOptions   = "/api/auth/mfa/passkeys/options"
	signInOptions  = "/api/auth/mfa/challenge/passkey-options"
	confirmOptions = "/api/auth/reauthenticate/passkey-options"
)

func (e *mfaEnv) device() *passkeytest.Device { return passkeytest.New(e.t, siteOrigin, siteHost) }

func (e *mfaEnv) ask(path, cookie string) askedPasskey {
	e.t.Helper()
	return decode[askedPasskey](e.t, e.call("POST", path, cookie, nil), 200)
}

func (e *mfaEnv) register(cookie, label string, asked askedPasskey, answer json.RawMessage) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.call("POST", "/api/auth/mfa/passkeys", cookie, map[string]any{"enrolment_id": asked.EnrolmentID, "label": label, "credential": answer})
}

// addPasskey registers a device and returns the new cookie.
func (e *mfaEnv) addPasskey(cookie, label string, d *passkeytest.Device) (addedPasskey, string) {
	e.t.Helper()
	asked := e.ask(enrolOptions, cookie)
	w := e.register(cookie, label, asked, d.Create(asked.PublicKey))
	return decode[addedPasskey](e.t, w, 201), heldCookie(e.t, w)
}

func (e *mfaEnv) answer(path, cookie string, credential json.RawMessage) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.call("POST", path, cookie, map[string]any{"method": "passkey", "credential": credential})
}

const (
	challengePath = "/api/auth/mfa/challenge"
	confirmPath   = "/api/auth/reauthenticate"
)

func (e *mfaEnv) events(kind string) []audit.Event {
	e.t.Helper()
	page, err := e.st.QueryAuditEvents(context.Background(), audit.Query{Limit: 500})
	if err != nil {
		e.t.Fatal(err)
	}
	var out []audit.Event
	for _, event := range page.Events {
		if string(event.Type) == kind {
			out = append(out, event)
		}
	}
	return out
}

func TestPasskeyAsTheFirstFactor(t *testing.T) {
	e := newMFAEnv(t)
	e.person("ada", store.RoleAdmin, false)
	other, _ := e.signIn("ada")
	cookie, _ := e.signIn("ada")
	d := e.device()
	added, active := e.addPasskey(cookie, "  Laptop ", d)
	if added.Factor.Type != "passkey" || added.Factor.Label != "Laptop" || !added.Factor.Usable || added.Session.State != session.Active || len(added.RecoveryCodes) != mfa.RecoveryCodeCount {
		t.Fatalf("added: %+v", added)
	}
	if e.reachesProduct(active) != 200 {
		t.Fatal("the session did not open")
	}
	refused(t, "the cookie from before", e.call("GET", "/api/resources", cookie, nil), 401, "not_signed_in")
	refused(t, "a session from before the factor", e.call("GET", "/api/resources", other, nil), 401, "session_expired")
	if got := e.events("mfa.factor_added"); len(got) != 1 || got[0].Details["factor_type"] != "passkey" {
		t.Fatalf("audit: %+v", got)
	}

	// Signing in again asks for the passkey.
	cookie, view := e.signIn("ada")
	if view.State != session.MFARequired || strings.Join(view.MFAMethods, ",") != "passkey,recovery_code" {
		t.Fatalf("after the password: %+v", view)
	}
	refused(t, "before the passkey", e.call("GET", "/api/resources", cookie, nil), 403, "mfa_required")
	e.now.Advance(time.Minute)
	asked := e.ask(signInOptions, cookie)
	if asked.EnrolmentID != "" {
		t.Error("sign-in options carry an enrolment id")
	}
	w := e.answer(challengePath, cookie, d.Sign(asked.PublicKey))
	done := decode[sessionView](t, w, 200)
	if done.State != session.Active || done.RecentAuthExpiresAt == nil || e.reachesProduct(heldCookie(t, w)) != 200 {
		t.Fatalf("after the passkey: %+v", done)
	}
	refused(t, "the limited cookie", e.call("GET", "/api/resources", cookie, nil), 401, "not_signed_in")
	factors, _ := e.st.ListMFAFactors(context.Background(), done.User.ID)
	if len(factors) != 1 || factors[0].SignCount != 2 || !factors[0].LastUsedAt.Equal(e.now.Now()) || factors[0].RelyingParty != siteHost || len(factors[0].Transports) != 2 {
		t.Fatalf("stored: %+v", factors)
	}
	// Nothing about the credential is in the log or the audit trail.
	page, _ := e.st.QueryAuditEvents(context.Background(), audit.Query{Limit: 500})
	trail, _ := json.Marshal(page)
	for _, secret := range added.RecoveryCodes {
		if strings.Contains(e.logs.String()+string(trail), secret) {
			t.Error("a recovery code was recorded")
		}
	}
}

func TestPasskeysAndTOTPTogether(t *testing.T) {
	e := newMFAEnv(t)
	_, en := e.withFactor("ada", store.RoleAdmin, false)
	first, second := e.device(), e.device()
	added, cookie := e.addPasskey(en.cookie, "laptop", first)
	if added.RecoveryCodes != nil {
		t.Error("a later factor returned new recovery codes")
	}
	_, cookie = e.addPasskey(cookie, "phone", second)
	// The browser is told which passkeys are registered, and a repeat is refused.
	asked := e.ask(enrolOptions, cookie)
	var options struct {
		Exclude []any `json:"excludeCredentials"`
	}
	if err := json.Unmarshal(asked.PublicKey, &options); err != nil || len(options.Exclude) != 2 {
		t.Fatalf("excluded %d: %v", len(options.Exclude), err)
	}
	refused(t, "registered twice", e.register(cookie, "again", asked, first.Create(asked.PublicKey)), 422, "validation_failed")

	for name, d := range map[string]*passkeytest.Device{"first": first, "second": second} {
		c, view := e.signIn("ada")
		if strings.Join(view.MFAMethods, ",") != "totp,passkey,recovery_code" {
			t.Fatalf("methods %v", view.MFAMethods)
		}
		if w := e.answer(challengePath, c, d.Sign(e.ask(signInOptions, c).PublicKey)); w.Code != 200 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	// An abandoned passkey prompt leaves the authenticator app working.
	c, _ := e.signIn("ada")
	e.ask(signInOptions, c)
	if w := e.challenge(c, e.code(en.secret, 0)); w.Code != 200 {
		t.Errorf("code after an abandoned prompt: %d %s", w.Code, w.Body)
	}
}

func TestAnotherPersonsPasskeyIsRefused(t *testing.T) {
	e := newMFAEnv(t)
	e.person("ada", store.RoleAdmin, false)
	e.person("eve", store.RoleAdmin, false)
	adas, eves := e.device(), e.device()
	cookie, _ := e.signIn("ada")
	_, adaActive := e.addPasskey(cookie, "laptop", adas)
	cookie, _ = e.signIn("eve")
	_, eveActive := e.addPasskey(cookie, "laptop", eves)

	c, _ := e.signIn("ada")
	asked := e.ask(signInOptions, c)
	if strings.Contains(string(asked.PublicKey), strings.TrimRight(json64(eves.ID), "=")) {
		t.Error("another person's credential id was listed")
	}
	refused(t, "eve's passkey for ada", e.answer(challengePath, c, eves.Sign(asked.PublicKey)), 401, "mfa_code_invalid")
	// A passkey belongs to one account.
	asked = e.ask(enrolOptions, eveActive)
	refused(t, "ada's passkey for eve", e.register(eveActive, "stolen", asked, adas.Create(asked.PublicKey)), 422, "validation_failed")
	// Nor can one person's registration be finished by another.
	asked = e.ask(enrolOptions, adaActive)
	refused(t, "another session's registration", e.register(eveActive, "x", asked, e.device().Create(asked.PublicKey)), 422, "validation_failed")
}

func json64(b []byte) string {
	out, _ := json.Marshal(b)
	return strings.NewReplacer("+", "-", "/", "_", `"`, "").Replace(string(out))
}

func TestPasskeyAnswersThatAreRefused(t *testing.T) {
	e := newMFAEnv(t)
	e.person("ada", store.RoleAdmin, false)
	cookie, _ := e.signIn("ada")
	d := e.device()
	_, active := e.addPasskey(cookie, "laptop", d)
	for name, change := range map[string]func(*passkeytest.Device){
		"origin":    func(d *passkeytest.Device) { d.Origin = "https://consize.example.net" },
		"host":      func(d *passkeytest.Device) { d.RPID = "example.com" },
		"challenge": func(d *passkeytest.Device) { d.Challenge = strings.Repeat("A", 43) },
		"signature": func(d *passkeytest.Device) { d.BadSignature = true },
		"verified":  func(d *passkeytest.Device) { d.Flags = passkeytest.Present },
		"counter":   func(d *passkeytest.Device) { d.Count = 1 },
	} {
		// Each has its own time, so the attempt limit does not answer instead.
		e.now.Advance(20 * time.Minute)
		other := *d
		other.Count = 50
		change(&other)
		c, _ := e.signIn("ada")
		refused(t, name, e.answer(challengePath, c, other.Sign(e.ask(signInOptions, c).PublicKey)), 401, "mfa_code_invalid")
		if e.reachesProduct(c) != 403 {
			t.Errorf("%s: the session opened", name)
		}
	}
	reasons := map[string]int{}
	for _, event := range e.events("sign_in.mfa_failed") {
		reasons[event.ReasonCode]++
	}
	if reasons["counter"] != 1 || reasons["not_verified"] != 5 {
		t.Errorf("audit reasons: %v", reasons)
	}

	// Registration checks the same things, and a failure uses up the challenge.
	c, _ := e.signIn("ada")
	w := e.answer(challengePath, c, func() json.RawMessage { d.Count = 60; return d.Sign(e.ask(signInOptions, c).PublicKey) }())
	active = heldCookie(t, w)
	bad := e.device()
	bad.Origin = "https://consize.example.net"
	asked := e.ask(enrolOptions, active)
	refused(t, "registered elsewhere", e.register(active, "x", asked, bad.Create(asked.PublicKey)), 422, "validation_failed")
	refused(t, "the same challenge again", e.register(active, "x", asked, e.device().Create(asked.PublicKey)), 422, "validation_failed")
	asked = e.ask(enrolOptions, active)
	for name, body := range map[string]any{
		"no credential":   map[string]any{"enrolment_id": asked.EnrolmentID, "label": "x"},
		"null credential": map[string]any{"enrolment_id": asked.EnrolmentID, "label": "x", "credential": nil},
		"no enrolment":    map[string]any{"label": "x", "credential": map[string]any{"id": "x"}},
		"extra":           map[string]any{"enrolment_id": asked.EnrolmentID, "label": "x", "credential": map[string]any{"id": "x"}, "origin": siteOrigin},
		"malformed":       map[string]any{"enrolment_id": asked.EnrolmentID, "label": "x", "credential": map[string]any{"id": "x"}},
	} {
		refused(t, name, e.call("POST", "/api/auth/mfa/passkeys", active, body), 400, "invalid_request")
	}
	asked = e.ask(enrolOptions, active)
	refused(t, "no name", e.register(active, "", asked, e.device().Create(asked.PublicKey)), 422, "validation_failed")
	// A missing name does not use up the challenge.
	if w := e.register(active, "spare", asked, e.device().Create(asked.PublicKey)); w.Code != 201 {
		t.Errorf("after giving a name: %d %s", w.Code, w.Body)
	}
}

func TestPasskeyChallengeIsUsedOnce(t *testing.T) {
	e := newMFAEnv(t)
	e.person("ada", store.RoleAdmin, false)
	cookie, _ := e.signIn("ada")
	d := e.device()
	// Synced passkeys always report zero, so only the challenge stops a replay.
	d.Count, d.Step = 0, 0
	e.addPasskey(cookie, "phone", d)

	one, _ := e.signIn("ada")
	two, _ := e.signIn("ada")
	asked := e.ask(signInOptions, one)
	e.ask(signInOptions, two)
	answer := d.Sign(asked.PublicKey)
	refused(t, "another session", e.answer(challengePath, two, answer), 401, "mfa_code_invalid")
	refused(t, "no challenge asked", e.answer(challengePath, two, answer), 401, "mfa_code_invalid")
	if got := e.events("sign_in.mfa_failed"); got[0].ReasonCode != "no_challenge" && got[1].ReasonCode != "no_challenge" {
		t.Errorf("an answer without a challenge reached the signature check: %+v", got)
	}

	var wg sync.WaitGroup
	// Fewer than the five failures that end a sign-in.
	results := make([]int, 4)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := sendJSON(challengePath, one, map[string]any{"method": "passkey", "credential": answer})
			results[i] = do(e.s, r).Code
		}()
	}
	wg.Wait()
	ok := 0
	for _, status := range results {
		if status == 200 {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("one answer sent four times was accepted %d times: %v", ok, results)
	}

	e.now.Advance(20 * time.Minute)
	three, _ := e.signIn("ada")
	old := e.ask(signInOptions, three)
	current := e.ask(signInOptions, three)
	refused(t, "a replaced challenge", e.answer(challengePath, three, d.Sign(old.PublicKey)), 401, "mfa_code_invalid")
	current = e.ask(signInOptions, three)
	e.now.Advance(passkey.Lifetime)
	refused(t, "an expired challenge", e.answer(challengePath, three, d.Sign(current.PublicKey)), 401, "mfa_code_invalid")
	current = e.ask(signInOptions, three)
	e.now.Advance(passkey.Lifetime - time.Second)
	w := e.answer(challengePath, three, d.Sign(current.PublicKey))
	if w.Code != 200 {
		t.Fatalf("just before it expires: %d %s", w.Code, w.Body)
	}
	// An expired registration is refused too, and a sign-in challenge is not one.
	active := heldCookie(t, w)
	asked = e.ask(enrolOptions, active)
	e.now.Advance(passkey.Lifetime)
	refused(t, "an expired registration", e.register(active, "x", asked, e.device().Create(asked.PublicKey)), 422, "validation_failed")
	confirm := e.ask(confirmOptions, active)
	refused(t, "a confirm challenge used to register", e.register(active, "x", askedPasskey{EnrolmentID: asked.EnrolmentID}, e.device().Create(confirm.PublicKey)), 422, "validation_failed")
}

func TestPasskeyAttemptsAreLimited(t *testing.T) {
	e := newMFAEnv(t)
	_, en := e.withFactor("ada", store.RoleAdmin, false)
	d := e.device()
	e.addPasskey(en.cookie, "laptop", d)
	d.BadSignature = true
	for range 2 {
		c, _ := e.signIn("ada")
		for range 5 {
			refused(t, "a bad signature", e.answer(challengePath, c, d.Sign(e.ask(signInOptions, c).PublicKey)), 401, "mfa_code_invalid")
		}
		refused(t, "the sign-in after five failures", e.call("POST", signInOptions, c, nil), 401, "session_expired")
	}
	// Codes and passkeys share the person's limit.
	c, _ := e.signIn("ada")
	refused(t, "a code after the limit", e.challenge(c, e.code(en.secret, 0)), 429, "rate_limited")
}

func TestConfirmIdentityWithAPasskey(t *testing.T) {
	e := newMFAEnv(t)
	_, en := e.withFactor("ada", store.RoleAdmin, false)
	d := e.device()
	_, cookie := e.addPasskey(en.cookie, "laptop", d)
	e.now.Advance(11 * time.Minute)
	refused(t, "recent authentication is over", e.call("POST", enrolOptions, cookie, nil), 403, "recent_authentication_required")
	for name, body := range map[string]any{
		"both factors":  map[string]any{"method": "passkey", "password": phraseA, "credential": map[string]any{"id": "x"}},
		"code as well":  map[string]any{"method": "passkey", "code": "123456", "credential": map[string]any{"id": "x"}},
		"no credential": map[string]any{"method": "passkey"},
	} {
		refused(t, name, e.call("POST", confirmPath, cookie, body), 400, "invalid_request")
	}
	refused(t, "no challenge asked", e.answer(confirmPath, cookie, d.Sign(json.RawMessage(`{"challenge":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}`))), 401, "mfa_code_invalid")
	w := e.answer(confirmPath, cookie, d.Sign(e.ask(confirmOptions, cookie).PublicKey))
	if w.Code != 200 {
		t.Fatalf("confirm: %d %s", w.Code, w.Body)
	}
	fresh := heldCookie(t, w)
	refused(t, "the earlier cookie", e.call("GET", "/api/resources", cookie, nil), 401, "not_signed_in")
	e.ask(enrolOptions, fresh)
}

func TestPasskeysAreOfferedOnlyAtThePublicAddress(t *testing.T) {
	e := newMFAEnv(t)
	user, en := e.withFactor("ada", store.RoleAdmin, false)
	_, cookie := e.addPasskey(en.cookie, "laptop", e.device())
	status := func(r *http.Request) signInStatus { return decode[signInStatus](t, do(e.s, r), 200) }
	if got := status(browser("GET", "/api/auth/status", "")); !got.PasskeysAvailable || got.PasskeysReason != "" {
		t.Errorf("at the public address: %+v", got)
	}
	// The same installation through a port-forward.
	local := httptest.NewRequest("GET", "http://127.0.0.1:8080/api/auth/status", nil)
	local.RemoteAddr = "127.0.0.1:4000"
	if got := status(local); got.PasskeysAvailable || got.PasskeysReason != passkey.ReasonDifferentAddress {
		t.Errorf("through a port-forward: %+v", got)
	}
	if methods := mfaMethods(mustFactors(t, e, user.ID), 10, ""); strings.Join(methods, ",") != "totp,recovery_code" {
		t.Errorf("methods away from the public address: %v", methods)
	}

	// Installations without an address a passkey can belong to.
	for address, reason := range map[string]string{"": passkey.ReasonNoAddress, "http://127.0.0.1:3000": passkey.ReasonNotHTTPS, "https://10.1.2.3": passkey.ReasonIPAddress} {
		transport, err := session.NewTransport(auth.Config{PublicURL: address, TrustedProxies: []string{"10.0.0.5"}})
		if err != nil {
			t.Fatalf("%q: %v", address, err)
		}
		e.s.transport = transport
		e.s.configurePasskeys(e.st)
		r := browser("GET", "/api/auth/status", "")
		if got := status(r); got.PasskeysAvailable || got.PasskeysReason != reason {
			t.Errorf("%q: %+v", address, got)
		}
		w := httptest.NewRecorder()
		if _, ok := e.s.needPasskeySite(w, r); ok {
			t.Errorf("%q: passkeys were allowed", address)
		}
		refused(t, address, w, 409, "passkey_unavailable")
	}
	_ = cookie
}

func mustFactors(t *testing.T, e *mfaEnv, id string) []store.MFAFactor {
	t.Helper()
	factors, err := e.st.ListMFAFactors(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return factors
}

func TestPasskeyNeedsOneToAskFor(t *testing.T) {
	e := newMFAEnv(t)
	_, en := e.withFactor("ada", store.RoleAdmin, false)
	refused(t, "confirm without a passkey", e.call("POST", confirmOptions, en.cookie, nil), 409, "passkey_unavailable")
	c, _ := e.signIn("ada")
	refused(t, "sign in without a passkey", e.call("POST", signInOptions, c, nil), 409, "passkey_unavailable")
	refused(t, "enrolling before the second factor", e.call("POST", enrolOptions, c, nil), 403, "mfa_required")
}

func TestRemovingPasskeysKeepsAWorkingFactor(t *testing.T) {
	e := newMFAEnv(t)
	e.person("ada", store.RoleAdmin, false)
	cookie, _ := e.signIn("ada")
	first, cookie := e.addPasskey(cookie, "laptop", e.device())
	remove := func(id string) *httptest.ResponseRecorder {
		return e.call("DELETE", "/api/auth/mfa/factors/"+id, cookie, nil)
	}
	refused(t, "the only factor", remove(first.Factor.ID), 409, "last_factor_required")
	renamed := decode[factorView](t, e.call("PATCH", "/api/auth/mfa/factors/"+first.Factor.ID, cookie, map[string]string{"label": "Old laptop"}), 200)
	if renamed.Label != "Old laptop" || renamed.Type != "passkey" {
		t.Errorf("renamed: %+v", renamed)
	}
	second, next := e.addPasskey(cookie, "phone", e.device())
	cookie = next
	if w := remove(first.Factor.ID); w.Code >= 300 {
		t.Fatalf("one of two: %d %s", w.Code, w.Body)
	}
	refused(t, "the one that is left", remove(second.Factor.ID), 409, "last_factor_required")
}

// The public address moves to another host name.
func TestChangedHostName(t *testing.T) {
	e := newMFAEnv(t)
	_, en := e.withFactor("both", store.RoleAdmin, false)
	_, bothCookie := e.addPasskey(en.cookie, "laptop", e.device())
	e.person("only", store.RoleAdmin, false)
	cookie, _ := e.signIn("only")
	d := e.device()
	only, _ := e.addPasskey(cookie, "laptop", d)

	transport, err := session.NewTransport(auth.Config{PublicURL: "https://new.example.com", TrustedProxies: []string{"10.0.0.5"}})
	if err != nil {
		t.Fatal(err)
	}
	e.s.transport = transport
	e.s.configurePasskeys(e.st)
	for _, want := range []string{"passkeys=2", "people=2", "people_without_another_factor=1", siteHost, "new.example.com"} {
		if !strings.Contains(e.logs.String(), want) {
			t.Errorf("the start-up warning lacks %q: %s", want, e.logs)
		}
	}
	at := func(method, path, cookie string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		r := browser(method, path, cookie, "X-Forwarded-Host", "new.example.com", "Origin", "https://new.example.com", "Content-Type", "application/json")
		replaced := httptest.NewRequest(method, path, bytes.NewReader(raw))
		r.Body, r.ContentLength = replaced.Body, replaced.ContentLength
		return do(e.s, r)
	}
	signIn := func(name string) (string, sessionView) {
		w := at("POST", "/api/auth/sign-in", "", map[string]string{"identifier": name, "password": phraseA})
		return heldCookie(t, w), decode[sessionView](t, w, 200)
	}

	// With an authenticator app nothing is lost.
	c, view := signIn("both")
	if strings.Join(view.MFAMethods, ",") != "totp,recovery_code" {
		t.Errorf("methods: %v", view.MFAMethods)
	}
	w := at("POST", challengePath, c, map[string]string{"method": "totp", "code": e.code(en.secret, 0)})
	if w.Code != 200 {
		t.Fatalf("code: %d %s", w.Code, w.Body)
	}
	bothCookie = heldCookie(t, w)
	list := decode[struct {
		Factors []factorView `json:"factors"`
	}](t, at("GET", "/api/auth/mfa/factors", bothCookie, nil), 200).Factors
	usable := fmt.Sprint(list[0].Type, list[0].Usable, list[1].Type, list[1].Usable)
	if usable != "totptruepasskeyfalse" && usable != "passkeyfalsetotptrue" {
		t.Errorf("listed: %s", usable)
	}
	// The stale passkey does not count, so the app is now the last factor.
	refused(t, "the only working factor", at("DELETE", "/api/auth/mfa/factors/"+en.factor.ID, bothCookie, nil), 409, "last_factor_required")

	// With only a passkey, a recovery code is the way in.
	c, view = signIn("only")
	if view.State != session.MFARequired || strings.Join(view.MFAMethods, ",") != "recovery_code" {
		t.Errorf("only a passkey: %+v", view)
	}
	refused(t, "the earlier passkey", at("POST", signInOptions, c, nil), 409, "passkey_unavailable")
	w = at("POST", "/api/auth/mfa/recovery", c, map[string]string{"code": only.RecoveryCodes[0]})
	if w.Code != 200 {
		t.Fatalf("recovery: %d %s", w.Code, w.Body)
	}
	c = heldCookie(t, w)
	asked := decode[askedPasskey](t, at("POST", enrolOptions, c, nil), 200)
	fresh := passkeytest.New(t, "https://new.example.com", "new.example.com")
	w = at("POST", "/api/auth/mfa/passkeys", c, map[string]any{"enrolment_id": asked.EnrolmentID, "label": "laptop", "credential": fresh.Create(asked.PublicKey)})
	added := decode[addedPasskey](t, w, 201)
	c = heldCookie(t, w)
	refused(t, "the new passkey is the only one that works", at("DELETE", "/api/auth/mfa/factors/"+added.Factor.ID, c, nil), 409, "last_factor_required")
	if w := at("DELETE", "/api/auth/mfa/factors/"+only.Factor.ID, c, nil); w.Code >= 300 {
		t.Errorf("the stale passkey cannot be removed: %d %s", w.Code, w.Body)
	}
}
