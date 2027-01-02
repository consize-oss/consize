package api

import (
	"context"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/email"
	"github.com/consize-oss/consize/internal/email/emailtest"
	"github.com/consize-oss/consize/internal/store"
)

var linkInMail = regexp.MustCompile(`https://consize\.example\.com/([a-z-]+)#(?:token)=([A-Za-z0-9_-]+)`)

// mailText returns the plain text of a received message.
func mailText(t *testing.T, data string) string {
	t.Helper()
	message, err := mail.ReadMessage(strings.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	_, params, err := mime.ParseMediaType(message.Header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	part, err := multipart.NewReader(message.Body, params["boundary"]).NextRawPart()
	if err != nil {
		t.Fatal(err)
	}
	var body io.Reader = part
	if strings.EqualFold(part.Header.Get("Content-Transfer-Encoding"), "quoted-printable") {
		body = quotedprintable.NewReader(part)
	}
	raw, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// slowFind holds up the account lookup until released.
type slowFind struct {
	store.IdentityStore
	release chan struct{}
}

func (f slowFind) FindUser(ctx context.Context, identifier string) (store.User, error) {
	<-f.release
	return f.IdentityStore.FindUser(ctx, identifier)
}

func TestPostgresEmailVerificationAndPasswordReset(t *testing.T) {
	s, st := postgresServer(t)()
	t.Cleanup(func() { st.Close() })
	st.SetIdentityKeyring(testKeyring(t))
	ctx := context.Background()
	do := func(r *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	post := func(path string, body map[string]string) *httptest.ResponseRecorder {
		return do(sendJSON(path, "", body))
	}
	askReset := func(identifier string) *httptest.ResponseRecorder {
		w := post("/api/auth/password-reset/request", map[string]string{"identifier": identifier})
		s.background.Wait()
		return w
	}

	// Without email configured, nothing is offered, whoever is named.
	refused(t, "no email", askReset("nobody"), 409, "feature_not_configured")

	server := emailtest.Start(t, emailtest.Options{})
	if err := st.SaveEmailSettings(ctx, email.Settings{Host: "127.0.0.1", Port: server.Port, Encryption: email.StartTLS, SenderAddress: "consize@example.com", CACertificate: server.CA, Timeout: email.DefaultTimeout}, nil); err != nil {
		t.Fatal(err)
	}
	workerCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = s.RunWorker(workerCtx); close(done) }()
	t.Cleanup(func() { stop(); <-done })

	read := 0
	nextLink := func(page string) string {
		t.Helper()
		for limit := time.Now().Add(10 * time.Second); len(server.Received()) <= read; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(limit) {
				t.Fatal("no message arrived")
			}
		}
		text := mailText(t, server.Received()[read].Data)
		read++
		if page == "" {
			return text
		}
		found := linkInMail.FindStringSubmatch(text)
		if found == nil || found[1] != page {
			t.Fatalf("no %s link in %q", page, text)
		}
		return found[2]
	}

	session := emailSession(t, s, st, "sam", store.RoleAdmin)
	sam, err := st.FindUser(ctx, "sam")
	if err != nil {
		t.Fatal(err)
	}
	const old, next = "correct horse battery staple", "a different long passphrase"
	hashed, err := s.hasher.Hash(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetPasswordHash(ctx, sam.ID, hashed); err != nil {
		t.Fatal(err)
	}

	// Creating the account with email on sends its first verification link.
	nextLink("verify-email")

	// An unverified address gets no reset link, and neither does anyone unknown.
	for _, identifier := range []string{"sam", "sam@example.com", "nobody"} {
		if w := askReset(identifier); w.Code != 202 || w.Body.Len() != 0 {
			t.Fatalf("%s: %d %s", identifier, w.Code, w.Body)
		}
	}
	time.Sleep(200 * time.Millisecond)
	if got := server.Received(); len(got) != read {
		t.Fatalf("sent to an unverified address: %+v", got)
	}

	// Verification.
	resend := func() *httptest.ResponseRecorder {
		return do(sendJSON("/api/account/email/verification", session, map[string]string{}))
	}
	if w := resend(); w.Code != 202 {
		t.Fatalf("resend: %d %s", w.Code, w.Body)
	}
	first := nextLink("verify-email")
	if w := resend(); w.Code != 202 {
		t.Fatalf("resend: %d %s", w.Code, w.Body)
	}
	second := nextLink("verify-email")
	verify := func(token string) *httptest.ResponseRecorder {
		return post("/api/auth/email/verify", map[string]string{"token": token})
	}
	refused(t, "a replaced link", verify(first), 400, "token_invalid")
	if w := do(sendJSON("/api/auth/email/verify", "", map[string]string{"token": second}, "Origin", "https://elsewhere.example")); w.Code != 403 {
		t.Fatalf("another origin: %d", w.Code)
	}
	if w := post("/api/auth/password-reset/complete", map[string]string{"token": second, "password": next}); w.Code != 400 {
		t.Fatalf("a verification link reset a password: %d %s", w.Code, w.Body)
	}
	if w := verify(second); w.Code != 204 || len(w.Result().Cookies()) != 0 {
		t.Fatalf("verify: %d %s", w.Code, w.Body)
	}
	refused(t, "a second use", verify(second), 410, "token_used")
	if sam, err = st.FindUser(ctx, "sam"); err != nil || sam.EmailVerifiedAt == nil {
		t.Fatalf("not verified: %+v %v", sam, err)
	}
	refused(t, "nothing left to verify", resend(), 409, "feature_not_configured")

	// Reset.
	if w := askReset("sam@example.com"); w.Code != 202 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	link := nextLink("reset-password")
	complete := func(token, phrase string) *httptest.ResponseRecorder {
		return post("/api/auth/password-reset/complete", map[string]string{"token": token, "password": phrase})
	}
	if w := complete(link, "short"); w.Code != 422 {
		t.Fatalf("weak password: %d %s", w.Code, w.Body)
	}
	// Of simultaneous uses, one wins.
	var group sync.WaitGroup
	codes := make([]int, 4)
	for i := range codes {
		group.Add(1)
		go func() { defer group.Done(); codes[i] = complete(link, next).Code }()
	}
	group.Wait()
	wins := 0
	for _, code := range codes {
		if code == 204 {
			wins++
		} else if code != 400 && code != 429 {
			t.Fatalf("codes %v", codes)
		}
	}
	if wins != 1 {
		t.Fatalf("codes %v", codes)
	}
	if text := nextLink(""); !strings.Contains(text, "was reset") || strings.Contains(text, "#token=") {
		t.Fatalf("notice %q", text)
	}
	if w := do(browser("GET", "/api/auth/session", session)); w.Code != 401 {
		t.Fatalf("the session survived the reset: %d %s", w.Code, w.Body)
	}
	credential, err := st.GetPasswordCredential(ctx, sam.ID)
	if err != nil {
		t.Fatal(err)
	}
	for phrase, want := range map[string]bool{old: false, next: true} {
		ok, err := s.hasher.Verify(ctx, credential.Hash, phrase)
		if err != nil || ok != want {
			t.Fatalf("%q: %v %v", phrase, ok, err)
		}
	}
	// The factor is still asked for: a reset does not get past MFA.
	if w := do(signInRequest("sam", next)); w.Code != 200 || !strings.Contains(w.Body.String(), "mfa") {
		t.Fatalf("sign in with the new password: %d %s", w.Code, w.Body)
	}

	// The response does not wait for the account to be looked up, so its time
	// says nothing about whether there is one.
	identities, release := s.identities, make(chan struct{})
	s.identities = slowFind{identities, release}
	answered := make(chan int, 1)
	go func() {
		answered <- post("/api/auth/password-reset/request", map[string]string{"identifier": "sam"}).Code
	}()
	select {
	case code := <-answered:
		if code != 202 {
			t.Fatalf("%d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the response waited for the account lookup")
	}
	close(release)
	s.background.Wait()
	s.identities = identities
	nextLink("reset-password")

	// A link stops working when the account is disabled.
	if w := askReset("sam"); w.Code != 202 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	last := nextLink("reset-password")
	if _, err := st.CreateUser(ctx, store.NewUser{Username: "other", Email: "other@example.com", DisplayName: "other", Role: store.RoleAdmin}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DisableUser(ctx, sam.ID); err != nil {
		t.Fatal(err)
	}
	refused(t, "a disabled account", complete(last, next), 400, "token_invalid")
}
