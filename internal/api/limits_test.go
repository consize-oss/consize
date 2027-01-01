package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/store"
)

const wrongPhrase = "wrong " + phraseA

// limited checks for the rate-limit answer with this many seconds to wait.
func limited(t *testing.T, what string, w *httptest.ResponseRecorder, seconds int) {
	t.Helper()
	want := fmt.Sprintf(`{"error":"too many attempts, try again later","code":"rate_limited","retry_after_seconds":%d}`, seconds)
	if w.Code != 429 || w.Header().Get("Retry-After") != fmt.Sprint(seconds) || strings.TrimSpace(w.Body.String()) != want || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("%s: %d %v %s, want a wait of %d", what, w.Code, w.Header(), w.Body, seconds)
	}
}

func from(address string) []string { return []string{"X-Forwarded-For", address} }

func TestSignInLimitIsTheSameForEveryAccount(t *testing.T) {
	s, st := withPasswords(t)
	for i, name := range []string{"viewer", "VIEWER@example.com", "admin", "disabled", "sso", "nobody", "nobody@example.com", "not an identifier !!"} {
		place := from(fmt.Sprintf("203.0.113.%d", i+1))
		for n := range 5 {
			refused(t, fmt.Sprint(name, n), do(s, signInRequest(name, wrongPhrase, place...)), 401, "invalid_credentials")
		}
		limited(t, name, do(s, signInRequest(name, wrongPhrase, place...)), 30)
		limited(t, name+" with the right password", do(s, signInRequest(name, phraseA, place...)), 30)
	}
	// Limits are temporary: waiting is enough.
	st.Advance(29 * time.Second)
	limited(t, "a second early", do(s, signInRequest("viewer", phraseA, from("203.0.113.1")...)), 1)
	st.Advance(time.Second)
	if w := do(s, signInRequest("viewer", phraseA, from("203.0.113.1")...)); w.Code != 200 {
		t.Fatalf("after waiting: %d %s", w.Code, w.Body)
	}
	// The success cleared this person's own count.
	for n := range 5 {
		refused(t, fmt.Sprint("after success ", n), do(s, signInRequest("viewer", wrongPhrase, from("203.0.113.1")...)), 401, "invalid_credentials")
	}
	limited(t, "after success", do(s, signInRequest("viewer", wrongPhrase, from("203.0.113.1")...)), 30)
}

func TestAttackFromElsewhereDoesNotLockAPersonOut(t *testing.T) {
	s, _ := withPasswords(t)
	home, away := from("198.51.100.7"), from("198.51.100.8")
	if w := do(s, signInRequest("viewer", phraseA, home...)); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	for n := range 20 {
		refused(t, "attack", do(s, signInRequest("viewer", wrongPhrase, from(fmt.Sprintf("203.0.113.%d", n+1))...)), 401, "invalid_credentials")
	}
	limited(t, "from a new address", do(s, signInRequest("viewer", phraseA, away...)), 30)
	if w := do(s, signInRequest("viewer", phraseA, home...)); w.Code != 200 {
		t.Fatalf("from the usual address: %d %s", w.Code, w.Body)
	}
}

func TestForwardedAddressCannotBeMadeUp(t *testing.T) {
	s, _ := withPasswords(t)
	for n := range 51 {
		// The proxy appends the address it saw after whatever the client sent.
		w := do(s, signInRequest(fmt.Sprintf("person%d", n), wrongPhrase, from(fmt.Sprintf("192.0.2.%d, 203.0.113.9", n+1))...))
		if n < 50 {
			refused(t, "through the proxy", w, 401, "invalid_credentials")
		} else {
			limited(t, "through the proxy", w, 10)
		}
	}
	// A caller that is not a trusted proxy is counted by its own address.
	for n := range 6 {
		r := signInRequest("sam", wrongPhrase, from(fmt.Sprintf("192.0.2.%d", n+1))...)
		r.RemoteAddr, r.Host = "127.0.0.1:4000", "127.0.0.1:3030"
		r.Header.Del("X-Forwarded-Proto")
		r.Header.Del("X-Forwarded-Host")
		r.Header.Set("Origin", "http://127.0.0.1:3030")
		if w := do(s, r); n < 5 {
			refused(t, "direct", w, 401, "invalid_credentials")
		} else {
			limited(t, "direct", w, 30)
		}
	}
}

func TestConfirmingIdentityIsLimited(t *testing.T) {
	s, st := withPasswords(t)
	held := signIn(t, s, "viewer", false)
	confirm := func(phrase string) *httptest.ResponseRecorder {
		return do(s, sendJSON("/api/auth/reauthenticate", held, map[string]string{"method": "password", "password": phrase}))
	}
	change := func(phrase string) *httptest.ResponseRecorder {
		return do(s, sendJSON("/api/account/password", held, map[string]string{"current_password": phrase, "new_password": phraseB}))
	}
	// Both ask for the same password, so they share a count.
	for range 3 {
		refused(t, "confirm", confirm(wrongPhrase), 401, "invalid_credentials")
	}
	for range 2 {
		refused(t, "change", change(wrongPhrase), 401, "invalid_credentials")
	}
	limited(t, "confirm", confirm(phraseA), 30)
	limited(t, "change", change(phraseA), 30)
	st.Advance(30 * time.Second)
	w := confirm(phraseA)
	if w.Code != 200 {
		t.Fatalf("after waiting: %d %s", w.Code, w.Body)
	}
	held = heldCookie(t, w)
	refused(t, "a new mistake", confirm(wrongPhrase), 401, "invalid_credentials")
	if w := change(phraseA); w.Code != http.StatusNoContent {
		t.Fatalf("change: %d %s", w.Code, w.Body)
	}
}

func TestSetupIsLimited(t *testing.T) {
	s, st, value := withSetupToken(t)
	other := strings.Repeat("A", 43)
	for n := range 5 {
		path := []string{verifyPath, setupPath}[n%2]
		refused(t, path, do(s, sendJSON(path, "", bodyFor(path, other))), 400, "token_invalid")
	}
	limited(t, "verify", do(s, sendJSON(verifyPath, "", bodyFor(verifyPath, value))), 30)
	limited(t, "create", do(s, sendJSON(setupPath, "", setupBody(value))), 30)
	st.Advance(30 * time.Second)
	// The right token is not a guess, however often the form is corrected.
	weak := setupBody(value)
	weak["password"] = "short"
	for range 12 {
		refused(t, "form mistakes", do(s, sendJSON(setupPath, "", weak)), 422, "validation_failed")
	}
}

func TestUnavailableLimitsRefuseEverything(t *testing.T) {
	s, st, value := withSetupToken(t)
	held := signIn(t, s, "viewer", false)
	before := len(securityEvents(t, s))
	st.LimitErr = errors.New("storage is down")
	for what, r := range map[string]*http.Request{
		"sign-in":         signInRequest("viewer", phraseA),
		"confirm":         sendJSON("/api/auth/reauthenticate", held, map[string]string{"method": "password", "password": phraseA}),
		"password change": sendJSON("/api/account/password", held, map[string]string{"current_password": phraseA, "new_password": phraseB}),
		"verify setup":    sendJSON(verifyPath, "", bodyFor(verifyPath, value)),
		"setup":           sendJSON(setupPath, "", setupBody(value)),
	} {
		w := do(s, r)
		refused(t, what, w, 503, "unavailable")
		if len(w.Result().Cookies()) != 0 {
			t.Errorf("%s gave out a session", what)
		}
	}
	if got := len(securityEvents(t, s)); got != before {
		t.Errorf("%d events were written", got-before)
	}
}

func TestOnlyWrongGuessesStayCounted(t *testing.T) {
	s, st := withPasswords(t)
	st.Err = errors.New("storage is down")
	for range 8 {
		refused(t, "outage", do(s, signInRequest("viewer", phraseA)), 503, "unavailable")
	}
	st.Err = nil
	if w := do(s, signInRequest("viewer", phraseA)); w.Code != 200 {
		t.Fatalf("an outage used up the attempts: %d %s", w.Code, w.Body)
	}
	// Dropping the connection does not buy a free guess.
	for range 5 {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		do(s, signInRequest("operator", wrongPhrase).WithContext(ctx))
	}
	limited(t, "after abandoned attempts", do(s, signInRequest("operator", phraseA)), 30)
}

// Against PostgreSQL: two API servers and a restart share one count.
func TestPostgresLimitsHoldAcrossServers(t *testing.T) {
	ctx, open := context.Background(), postgresServer(t)
	first, st := open()
	second, other := open()
	hasher := testHasher(t, 64)
	first.hasher, second.hasher = hasher, hasher
	hash, err := hasher.Hash(ctx, phraseA)
	if err != nil {
		t.Fatal(err)
	}
	user, err := st.CreateUser(ctx, store.NewUser{Username: "sam", Email: "sam@example.com", Role: store.RoleViewer})
	if err == nil {
		err = st.SetPasswordHash(ctx, user.ID, hash)
	}
	if err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	codes := make([]int, 24)
	for i := range codes {
		group.Add(1)
		go func() {
			defer group.Done()
			codes[i] = do([]*Server{first, second}[i%2], signInRequest("sam", wrongPhrase)).Code
		}()
	}
	group.Wait()
	count := map[int]int{}
	for _, code := range codes {
		count[code]++
	}
	if count[401] != 5 || count[429] != 19 {
		t.Fatalf("answers %v, want 5 checked and 19 refused", count)
	}
	reported := 0
	for _, event := range securityEvents(t, first) {
		if event.Type == "sign_in.rate_limited" {
			reported++
			if event.Details["operation"] != "sign_in.place" || event.Details["source_address"] == nil || event.Actor.ID != "anonymous" ||
				len(audit.Restrict([]audit.Event{event}, false)) != 0 {
				t.Errorf("%+v", event)
			}
		}
	}
	if reported != 1 {
		t.Errorf("%d limit events for one limited period", reported)
	}
	st.Close()
	other.Close()
	third, st := open()
	t.Cleanup(func() { st.Close() })
	third.hasher = hasher
	if w := do(third, signInRequest("sam", phraseA)); w.Code != 429 {
		t.Fatalf("after a restart: %d %s", w.Code, w.Body)
	}
	if n, err := st.ClearAttempts(ctx, "sam@example.com"); err != nil || n == 0 {
		t.Fatalf("cleared %d, %v", n, err)
	}
	if w := do(third, signInRequest("sam", phraseA)); w.Code != 200 {
		t.Fatalf("after clearing: %d %s", w.Code, w.Body)
	}
}
