package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/email"
	"github.com/consize-oss/consize/internal/email/emailtest"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/sso/ssotest"
	"github.com/consize-oss/consize/internal/store"
)

// inviteEnv is an installation with one signed-in administrator.
type inviteEnv struct {
	*mfaEnv
	admin  store.User
	cookie string
	seed   []byte
}

// relogin signs the administrator in again, for a test that moves the clock
// past the life of a session.
func (e *inviteEnv) relogin() {
	e.t.Helper()
	cookie, _ := e.signIn("root1")
	w := e.challenge(cookie, e.code(e.seed, 0))
	e.cookie = heldCookie(e.t, w)
}

func newInviteEnv(t *testing.T) *inviteEnv {
	t.Helper()
	e := &inviteEnv{mfaEnv: newMFAEnv(t)}
	e.s.now = e.now.Now
	e.admin = e.person("root1", store.RoleAdmin, true)
	cookie, _ := e.signIn("root1")
	enrolled := e.enrol(cookie, "phone")
	e.cookie, e.seed = enrolled.cookie, enrolled.secret
	return e
}

func (e *inviteEnv) invite(address, role string, approve bool) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.call("POST", "/api/invitations", e.cookie, map[string]any{"email": address, "role": role, "can_approve": approve})
}

func (e *inviteEnv) issued(address, role string) (invitationIssued, string) {
	e.t.Helper()
	got := decode[invitationIssued](e.t, e.invite(address, role, false), http.StatusCreated)
	return got, tokenIn(e.t, got.InvitationLink)
}

// tokenIn reads the secret from a link's fragment.
func tokenIn(t *testing.T, link string) string {
	t.Helper()
	_, fragment, found := strings.Cut(link, "#")
	values, err := url.ParseQuery(fragment)
	if !found || err != nil || values.Get("token") == "" || !strings.HasPrefix(link, siteOrigin+invitePage+"#") {
		t.Fatalf("link %q", link)
	}
	return values.Get("token")
}

func (e *inviteEnv) inspect(token string) *httptest.ResponseRecorder {
	return do(e.s, sendJSON("/api/auth/invitations/inspect", "", map[string]string{"token": token}))
}

func (e *inviteEnv) accept(token, username, phrase string, headers ...string) *httptest.ResponseRecorder {
	return do(e.s, sendJSON("/api/auth/invitations/accept", "", map[string]string{"token": token, "username": username, "password": phrase}, headers...))
}

func TestInvitationByHandMakesOneAccountWithTheInvitedRole(t *testing.T) {
	e := newInviteEnv(t)
	got, token := e.issued("Kim.Lee@Example.com", store.RoleOperator)
	if got.Invitation.Status != "pending" || got.Invitation.Delivery != "not_configured" || got.Invitation.Role != store.RoleOperator ||
		got.Invitation.InvitedBy != e.admin.ID || got.Invitation.CanApprove || got.Warnings != nil {
		t.Fatalf("%+v", got)
	}
	if lifetime := got.Invitation.ExpiresAt.Sub(got.Invitation.CreatedAt); lifetime != 24*time.Hour {
		t.Fatalf("lifetime %s", lifetime)
	}

	// The list never shows the link, and neither does a second look.
	list := e.call("GET", "/api/invitations", e.cookie, nil)
	if list.Code != 200 || strings.Contains(list.Body.String(), token) || strings.Contains(list.Body.String(), "invitation_link") {
		t.Fatalf("list: %d %s", list.Code, list.Body)
	}

	w := e.inspect(token)
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("headers: %v", w.Header())
	}
	seen := decode[map[string]any](t, w, 200)
	if seen["email"] != "Kim.Lee@Example.com" || seen["role"] != "operator" || seen["installation_name"] != "Consize" || seen["mfa_required"] != false ||
		len(seen["join_methods"].([]any)) != 1 || seen["join_methods"].([]any)[0] != "password" {
		t.Fatalf("inspect: %v", seen)
	}
	for _, leaked := range []string{"token", "invited_by", "delivery", "id"} {
		if _, ok := seen[leaked]; ok {
			t.Errorf("a stranger with the link sees %q", leaked)
		}
	}

	// The form cannot choose anything the invitation decided.
	for _, extra := range []map[string]any{{"role": "admin"}, {"email": "other@example.com"}, {"can_approve": true}} {
		body := map[string]any{"token": token, "username": "kim.lee", "password": phraseA}
		for k, v := range extra {
			body[k] = v
		}
		refused(t, "extra field", do(e.s, sendJSON("/api/auth/invitations/accept", "", body)), 400, "invalid_request")
	}
	w = e.accept(token, "kim.lee", phraseA)
	view := decode[sessionView](t, w, http.StatusCreated)
	if view.State != session.Active || view.User.Role != store.RoleOperator || view.AuthMethod != store.AuthLocal {
		t.Fatalf("session: %+v", view)
	}
	cookie := heldCookie(t, w)
	user, err := e.st.FindUser(context.Background(), "kim.lee@example.com")
	if err != nil || user.EmailVerifiedAt != nil || user.Role != store.RoleOperator || user.CanApprove || user.Email != "Kim.Lee@Example.com" {
		t.Fatalf("account: %+v %v", user, err)
	}
	if w := e.call("GET", "/api/auth/session", cookie, nil); w.Code != 200 {
		t.Fatalf("the new session: %d %s", w.Code, w.Body)
	}
	// It is used up, and says so.
	refused(t, "replay", e.accept(token, "kim2", phraseA), 410, "token_used")
	refused(t, "inspect after", e.inspect(token), 410, "token_used")
	if w := do(e.s, signInRequest("kim.lee", phraseA)); w.Code != 200 {
		t.Fatalf("signing in with the new password: %d %s", w.Code, w.Body)
	}
	listed := decode[struct {
		Invitations []invitationView `json:"invitations"`
	}](t, e.call("GET", "/api/invitations?status=accepted", e.cookie, nil), 200)
	if len(listed.Invitations) != 1 || listed.Invitations[0].ID != got.Invitation.ID {
		t.Fatalf("accepted list: %+v", listed)
	}
}

func TestAnInvitedAdministratorMustSetUpMFABeforeAnythingElse(t *testing.T) {
	e := newInviteEnv(t)
	_, token := e.issued("second@example.com", store.RoleAdmin)
	seen := decode[map[string]any](t, e.inspect(token), 200)
	if seen["mfa_required"] != true {
		t.Fatalf("%v", seen)
	}
	view := decode[sessionView](t, e.accept(token, "second1", phraseA), http.StatusCreated)
	if view.State != session.MFAEnrolmentRequired || len(view.Permissions) != 0 {
		t.Fatalf("a new administrator has access before MFA: %+v", view)
	}
	// The approval permission asks for the same.
	got := decode[invitationIssued](t, e.invite("approver@example.com", store.RoleOperator, true), http.StatusCreated)
	if !got.Invitation.CanApprove {
		t.Fatalf("%+v", got)
	}
	view = decode[sessionView](t, e.accept(tokenIn(t, got.InvitationLink), "approver1", phraseA), http.StatusCreated)
	if view.State != session.MFAEnrolmentRequired {
		t.Fatalf("an approver has access before MFA: %+v", view)
	}
}

func TestOnlyASignedInAdministratorManagesInvitations(t *testing.T) {
	e := newInviteEnv(t)
	got, _ := e.issued("target@example.com", store.RoleViewer)
	e.person("viewer1", store.RoleViewer, false)
	e.person("operator1", store.RoleOperator, false)
	viewer, _ := e.signIn("viewer1")
	operator, _ := e.signIn("operator1")
	type request struct{ method, path string }
	for _, r := range []request{{"GET", "/api/invitations"}, {"POST", "/api/invitations"}, {"POST", "/api/invitations/" + got.Invitation.ID + "/resend"}, {"POST", "/api/invitations/" + got.Invitation.ID + "/cancel"}} {
		body := map[string]any{"email": "x@example.com", "role": "viewer"}
		refused(t, "anonymous "+r.path, e.call(r.method, r.path, "", body), 401, "not_signed_in")
		refused(t, "viewer "+r.path, e.call(r.method, r.path, viewer, body), 403, "permission_denied")
		refused(t, "operator "+r.path, e.call(r.method, r.path, operator, body), 403, "permission_denied")
		// A deployment token is not a person, whatever its role.
		refused(t, "token "+r.path, do(e.s, browser(r.method, r.path, "", "Authorization", "Bearer "+bearer("admin"))), 401, "not_signed_in")
	}
	// Changing takes a recent confirmation; reading does not.
	e.now.Advance(session.RecentAuth + time.Minute)
	for _, r := range []request{{"POST", "/api/invitations"}, {"POST", "/api/invitations/" + got.Invitation.ID + "/resend"}, {"POST", "/api/invitations/" + got.Invitation.ID + "/cancel"}} {
		refused(t, "stale "+r.path, e.call(r.method, r.path, e.cookie, map[string]any{"email": "y@example.com", "role": "viewer"}), 403, "recent_authentication_required")
	}
	if w := e.call("GET", "/api/invitations", e.cookie, nil); w.Code != 200 {
		t.Fatalf("reading after a while: %d %s", w.Code, w.Body)
	}
	if page := decode[struct {
		Invitations []invitationView `json:"invitations"`
	}](t, e.call("GET", "/api/invitations?status=pending", e.cookie, nil), 200); len(page.Invitations) != 1 {
		t.Fatalf("the invitation made before the refusals: %+v", page)
	}
}

func TestCreatingAnInvitationChecksTheRequest(t *testing.T) {
	e := newInviteEnv(t)
	for name, body := range map[string]map[string]any{
		"no address":       {"role": "viewer"},
		"bad address":      {"email": "not-an-address", "role": "viewer"},
		"long address":     {"email": strings.Repeat("a", 250) + "@example.com", "role": "viewer"},
		"no role":          {"email": "a@example.com"},
		"unknown role":     {"email": "a@example.com", "role": "owner"},
		"viewer approving": {"email": "a@example.com", "role": "viewer", "can_approve": true},
	} {
		if w := e.call("POST", "/api/invitations", e.cookie, body); w.Code != 422 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	refused(t, "unknown field", e.call("POST", "/api/invitations", e.cookie, map[string]any{"email": "a@example.com", "role": "viewer", "invited_by": "x"}), 400, "invalid_request")
	if page := decode[struct {
		Invitations []invitationView `json:"invitations"`
	}](t, e.call("GET", "/api/invitations", e.cookie, nil), 200); len(page.Invitations) != 0 {
		t.Fatalf("a refused request created something: %+v", page)
	}

	first, _ := e.issued("dup@example.com", store.RoleViewer)
	refused(t, "a live invitation", e.invite("DUP@example.com", store.RoleAdmin, false), 409, "invitation_pending")
	refused(t, "an account", e.invite("ROOT1@example.com", store.RoleViewer, false), 409, "identifier_taken")
	// Sending it again is the way to replace a link.
	w := e.call("POST", "/api/invitations/"+first.Invitation.ID+"/resend", e.cookie, nil)
	if again := decode[invitationIssued](t, w, 200); again.Invitation.ID != first.Invitation.ID || again.InvitationLink == "" || again.InvitationLink == first.InvitationLink {
		t.Fatalf("resend: %+v", again)
	}
	refused(t, "unknown invitation", e.call("POST", "/api/invitations/00000000-0000-0000-0000-000000000000/resend", e.cookie, nil), 404, "not_found")
	refused(t, "malformed id", e.call("POST", "/api/invitations/not-an-id/cancel", e.cookie, nil), 404, "not_found")

	for _, bad := range []string{"?limit=0", "?limit=500", "?limit=x", "?status=bogus", "?cursor=garbage", "?cursor=" + url.QueryEscape("MXx4")} {
		refused(t, "list "+bad, e.call("GET", "/api/invitations"+bad, e.cookie, nil), 400, "invalid_request")
	}
}

func TestInvitationsNeedAnAddressForTheLink(t *testing.T) {
	e := newInviteEnv(t)
	var err error
	// No public address, and the request is not from this computer.
	if e.s.transport, err = session.NewTransport(auth.Config{TrustedProxies: []string{"10.0.0.5"}}); err != nil {
		t.Fatal(err)
	}
	r := browser("POST", "/api/invitations", "")
	if _, _, ok := e.s.handLink(r, "x"); ok {
		t.Fatal("a link was built from a request's own host name")
	}
	// From this computer, a link is made, and it says that it works only here.
	local := httptest.NewRequest("POST", "http://localhost:3000/api/invitations", nil)
	local.RemoteAddr = "127.0.0.1:5000"
	link, isLocal, ok := e.s.handLink(local, "abc")
	if !ok || !isLocal || link != "http://localhost:3000/invite#token=abc" {
		t.Fatalf("%q %v %v", link, isLocal, ok)
	}
}

func TestInvitationEmailIsSentByConsizeAndVerifiesTheAddress(t *testing.T) {
	e := newInviteEnv(t)
	server := emailtest.Start(t, emailtest.Options{})
	if err := e.st.SaveEmailSettings(context.Background(), email.Settings{Host: "127.0.0.1", Port: server.Port, Encryption: email.StartTLS,
		SenderAddress: "consize@example.com", CACertificate: server.CA, Timeout: email.DefaultTimeout}, nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = e.s.RunWorker(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	got := decode[invitationIssued](t, e.invite("mail@example.com", store.RoleViewer, false), http.StatusCreated)
	if got.InvitationLink != "" || got.Invitation.Delivery != "sent" {
		t.Fatalf("the link came back as well as by email: %+v", got)
	}
	token := waitForLink(t, server)
	if w := e.inspect(token); w.Code != 200 {
		t.Fatalf("the emailed link: %d %s", w.Code, w.Body)
	}
	// Sending again makes a new link and ends the old one.
	again := decode[invitationIssued](t, e.call("POST", "/api/invitations/"+got.Invitation.ID+"/resend", e.cookie, nil), 200)
	if again.InvitationLink != "" || again.Invitation.Delivery != "sent" {
		t.Fatalf("%+v", again)
	}
	next := waitForLink(t, server)
	if next == token {
		t.Fatal("the same link was sent twice")
	}
	refused(t, "old link", e.inspect(token), 410, "token_cancelled")
	refused(t, "old link accepted", e.accept(token, "mail1", phraseA), 410, "token_cancelled")
	view := decode[sessionView](t, e.accept(next, "mail1", phraseA), http.StatusCreated)
	if view.User.EmailVerified == nil || !*view.User.EmailVerified {
		t.Fatalf("an address Consize sent the link to is not verified: %+v", view.User)
	}
	for _, m := range server.Received() {
		if strings.Contains(m.Data, "invitation_link") {
			t.Fatal("internal field names in the message")
		}
	}
}

// waitForLink returns the secret in the newest message the mail server took.
func waitForLink(t *testing.T, server *emailtest.Server) string {
	t.Helper()
	for limit := time.Now().Add(10 * time.Second); time.Now().Before(limit); time.Sleep(10 * time.Millisecond) {
		received := server.Received()
		if len(received) == 0 {
			continue
		}
		data := strings.ReplaceAll(received[len(received)-1].Data, "=\r\n", "")
		data = strings.ReplaceAll(data, "=\n", "")
		data = strings.ReplaceAll(data, "=3D", "=")
		if m := regexp.MustCompile("#tok" + "en=([A-Za-z0-9_-]{43})").FindStringSubmatch(data); m != nil && !consumed[m[1]] {
			consumed[m[1]] = true
			return m[1]
		}
	}
	for _, m := range server.Received() {
		t.Logf("received to=%s data=%q", m.To, m.Data[:min(len(m.Data), 1500)])
	}
	t.Fatal("no message arrived")
	return ""
}

// consumed stops a test from reading the same message twice.
var consumed = map[string]bool{}

// failingQueue is a mail store that cannot take a message.
type failingQueue struct{ *store.Postgres }

func (failingQueue) EnqueueEmail(context.Context, string, email.Message, time.Time) error {
	return context.DeadlineExceeded
}

func TestAnInvitationWhoseMessageCouldNotBeQueuedSaysSo(t *testing.T) {
	e := newInviteEnv(t)
	server := emailtest.Start(t, emailtest.Options{})
	if err := e.st.SaveEmailSettings(context.Background(), email.Settings{Host: "127.0.0.1", Port: server.Port, Encryption: email.StartTLS,
		SenderAddress: "consize@example.com", CACertificate: server.CA, Timeout: email.DefaultTimeout}, nil); err != nil {
		t.Fatal(err)
	}
	working := e.s.mailer
	e.s.mailer = email.New(failingQueue{e.st}, nil, siteOrigin)
	got := decode[invitationIssued](t, e.invite("down@example.com", store.RoleViewer, false), http.StatusCreated)
	if got.Invitation.Delivery != "failed" || got.InvitationLink != "" || got.Invitation.Status != "pending" {
		t.Fatalf("%+v", got)
	}
	listed := decode[struct {
		Invitations []invitationView `json:"invitations"`
	}](t, e.call("GET", "/api/invitations", e.cookie, nil), 200)
	if len(listed.Invitations) != 1 || listed.Invitations[0].Delivery != "failed" {
		t.Fatalf("%+v", listed)
	}
	// The administrator sends it again once mail works.
	e.s.mailer = working
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = e.s.RunWorker(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	again := decode[invitationIssued](t, e.call("POST", "/api/invitations/"+got.Invitation.ID+"/resend", e.cookie, nil), 200)
	if again.Invitation.Delivery != "sent" {
		t.Fatalf("%+v", again)
	}
	if w := e.inspect(waitForLink(t, server)); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestInvitationLifetimeCancelAndReplace(t *testing.T) {
	e := newInviteEnv(t)
	first, token := e.issued("life@example.com", store.RoleViewer)
	e.now.Advance(24*time.Hour - time.Second)
	if w := e.inspect(token); w.Code != 200 {
		t.Fatalf("one second before it ends: %d %s", w.Code, w.Body)
	}
	e.now.Advance(time.Second)
	refused(t, "expired", e.inspect(token), 410, "token_expired")
	refused(t, "expired accept", e.accept(token, "life1", phraseA), 410, "token_expired")
	e.relogin()
	if _, err := e.st.FindUser(context.Background(), "life@example.com"); err == nil {
		t.Fatal("an expired link made an account")
	}
	page := decode[struct {
		Invitations []invitationView `json:"invitations"`
	}](t, e.call("GET", "/api/invitations?status=expired", e.cookie, nil), 200)
	if len(page.Invitations) != 1 || page.Invitations[0].Status != "expired" {
		t.Fatalf("%+v", page)
	}
	// It can be sent again, which starts the lifetime over.
	again := decode[invitationIssued](t, e.call("POST", "/api/invitations/"+first.Invitation.ID+"/resend", e.cookie, nil), 200)
	if again.Invitation.Status != "pending" || !again.Invitation.ExpiresAt.After(e.now.Now().Add(23*time.Hour)) {
		t.Fatalf("%+v", again)
	}
	// Cancelling ends the link, and only once.
	if w := e.call("POST", "/api/invitations/"+first.Invitation.ID+"/cancel", e.cookie, nil); w.Code != 204 {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	refused(t, "cancelled", e.inspect(tokenIn(t, again.InvitationLink)), 410, "token_cancelled")
	refused(t, "cancel twice", e.call("POST", "/api/invitations/"+first.Invitation.ID+"/cancel", e.cookie, nil), 409, "invitation_not_pending")
	refused(t, "resend cancelled", e.call("POST", "/api/invitations/"+first.Invitation.ID+"/resend", e.cookie, nil), 409, "invitation_not_pending")
	// The address can be invited again afterwards.
	if w := e.invite("life@example.com", store.RoleOperator, false); w.Code != http.StatusCreated {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestInvitationsListInPages(t *testing.T) {
	e := newInviteEnv(t)
	var ids []string
	for _, address := range []string{"a@example.com", "b@example.com", "c@example.com", "d@example.com", "e@example.com"} {
		got, _ := e.issued(address, store.RoleViewer)
		ids = append(ids, got.Invitation.ID)
		e.now.Advance(time.Second)
	}
	type page struct {
		Invitations []invitationView `json:"invitations"`
		NextCursor  string           `json:"next_cursor"`
		HasMore     bool             `json:"has_more"`
	}
	var seen []string
	cursor := ""
	for i := 0; i < 5; i++ {
		got := decode[page](t, e.call("GET", "/api/invitations?limit=2&cursor="+url.QueryEscape(cursor), e.cookie, nil), 200)
		for _, invitation := range got.Invitations {
			seen = append(seen, invitation.ID)
		}
		if !got.HasMore {
			if got.NextCursor != "" {
				t.Fatal("a last page has a cursor")
			}
			break
		}
		cursor = got.NextCursor
	}
	if len(seen) != 5 {
		t.Fatalf("saw %d", len(seen))
	}
	for i := range seen {
		if seen[i] != ids[4-i] {
			t.Fatalf("not newest first: %v", seen)
		}
	}
}

func TestAnInvitationEndsWhenItsInviterLosesAdministratorAccess(t *testing.T) {
	e := newInviteEnv(t)
	second := e.person("root2", store.RoleAdmin, true)
	ctx := context.Background()
	cookie, _ := e.signIn("root2")
	cookie = e.enrol(cookie, "phone").cookie
	made := decode[invitationIssued](t, e.call("POST", "/api/invitations", cookie, map[string]any{"email": "guest@example.com", "role": "admin"}), http.StatusCreated)
	token := tokenIn(t, made.InvitationLink)
	if _, err := e.st.UpdateUserAccess(ctx, second.ID, store.RoleOperator, false); err != nil {
		t.Fatal(err)
	}
	refused(t, "inspect", e.inspect(token), 410, "token_cancelled")
	refused(t, "accept", e.accept(token, "guest1", phraseA), 410, "token_cancelled")
	page := decode[struct {
		Invitations []invitationView `json:"invitations"`
	}](t, e.call("GET", "/api/invitations?status=cancelled", e.cookie, nil), 200)
	if len(page.Invitations) != 1 {
		t.Fatalf("%+v", page)
	}
	// The demoted person can no longer invite.
	refused(t, "the demoted person", e.call("POST", "/api/invitations", cookie, map[string]any{"email": "again@example.com", "role": "viewer"}), 403, "permission_denied")
}

func TestAcceptingAnInvitationRefusesWhatItShould(t *testing.T) {
	e := newInviteEnv(t)
	e.person("taken1", store.RoleViewer, false)
	_, token := e.issued("guest@example.com", store.RoleViewer)

	refused(t, "not a token", e.accept("abc", "guest1", phraseA), 400, "token_invalid")
	refused(t, "an unknown token", e.accept(strings.Repeat("A", 43), "guest1", phraseA), 400, "token_invalid")
	if w := do(e.s, sendJSON("/api/auth/invitations/accept", "", map[string]string{"token": token, "username": "guest1"})); w.Code != 422 {
		t.Fatalf("no password: %d %s", w.Code, w.Body)
	}
	// Mistakes in the form do not use the link.
	if w := e.accept(token, "ab", phraseA); w.Code != 422 {
		t.Fatalf("a short username: %d %s", w.Code, w.Body)
	}
	if w := e.accept(token, "guest1", "short"); w.Code != 422 {
		t.Fatalf("a weak password: %d %s", w.Code, w.Body)
	}
	refused(t, "taken username", e.accept(token, "Taken1", phraseA), 409, "identifier_taken")
	if w := e.inspect(token); w.Code != 200 {
		t.Fatalf("the link was used by a mistake: %d %s", w.Code, w.Body)
	}
	// Other sites and plain connections cannot do it.
	refused(t, "another site", e.accept(token, "guest1", phraseA, "Origin", "https://elsewhere.example"), 403, "csrf_failed")
	insecure := httptest.NewRequest("POST", "http://consize.example/api/auth/invitations/accept", strings.NewReader(fmt.Sprintf(`{"token":%q,"username":"guest1","password":%q}`, token, phraseA)))
	insecure.Header.Set("Content-Type", "application/json")
	insecure.RemoteAddr = "198.51.100.7:4000"
	refused(t, "plain http", do(e.s, insecure), 403, "insecure_transport")
	if w := e.inspect(token); w.Code != 200 {
		t.Fatalf("the link was used by a refusal: %d %s", w.Code, w.Body)
	}
	// Someone signed in cannot join as someone else.
	signedIn := do(e.s, sendJSON("/api/auth/invitations/accept", e.cookie, map[string]string{"token": token, "username": "guest1", "password": phraseA}))
	refused(t, "signed in", signedIn, 409, "already_signed_in")
	if _, err := e.st.FindUser(context.Background(), "guest@example.com"); err == nil {
		t.Fatal("a refusal made an account")
	}
	// With local sign-in off there is nothing to set a password for.
	if _, err := e.st.RecordSSOVerified(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.UpdateSignInSettings(context.Background(), false, nil); err != nil {
		t.Fatal(err)
	}
	refused(t, "local sign-in off", e.accept(token, "guest1", phraseA), 409, "feature_not_configured")
	if seen := decode[map[string]any](t, e.inspect(token), 200); len(seen["join_methods"].([]any)) != 0 {
		t.Fatalf("a way to join that does not exist: %v", seen)
	}
}

func TestAnInvitationLinkCannotBeGuessedAtAnUnlimitedRate(t *testing.T) {
	e := newInviteEnv(t)
	limited := false
	for i := 0; i < 400 && !limited; i++ {
		w := e.inspect(strings.Repeat("B", 42) + string(rune('A'+i%26)))
		if w.Code == 429 {
			limited = w.Header().Get("Retry-After") != ""
		}
	}
	if !limited {
		t.Fatal("400 wrong links in a row were all answered")
	}
}

func TestInvitationEventsAreRecordedAndNeverHoldTheLinkOrAddress(t *testing.T) {
	e := newInviteEnv(t)
	made, token := e.issued("Secret.Person@Example.com", store.RoleViewer)
	again := decode[invitationIssued](t, e.call("POST", "/api/invitations/"+made.Invitation.ID+"/resend", e.cookie, nil), 200)
	second := tokenIn(t, again.InvitationLink)
	refused(t, "old link", e.accept(token, "person1", phraseA), 410, "token_cancelled")
	if w := e.accept(second, "person1", phraseA); w.Code != http.StatusCreated {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	cancelled, _ := e.issued("gone@example.com", store.RoleViewer)
	if w := e.call("POST", "/api/invitations/"+cancelled.Invitation.ID+"/cancel", e.cookie, nil); w.Code != 204 {
		t.Fatal(w.Code)
	}
	page, err := e.s.st.(audit.Store).QueryAuditEvents(context.Background(), audit.Query{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	types := map[string]int{}
	var everything strings.Builder
	for _, event := range page.Events {
		types[event.Type]++
		raw, _ := json.Marshal(event)
		everything.Write(raw)
	}
	for _, want := range []string{audit.EventInvitationCreated, audit.EventInvitationResent, audit.EventInvitationCancelled, audit.EventInvitationAccepted, audit.EventInvitationFailed} {
		if types[want] == 0 {
			t.Errorf("no %s event: %v", want, types)
		}
	}
	for _, secret := range []string{token, second, strings.ToLower("Secret.Person@Example.com"), "Secret.Person", "gone@example.com"} {
		if strings.Contains(strings.ToLower(everything.String()), strings.ToLower(secret)) {
			t.Errorf("the audit history holds %q", secret)
		}
	}
}

// ---- joining through the provider ----

func inviteSSO(t *testing.T, e *inviteEnv) *ssoHarness {
	t.Helper()
	h := &ssoHarness{t: t, s: e.s, data: &ssoFake{attempts: map[string]store.SSOTestAttempt{}, signIns: map[string]store.SSOSignInAttempt{}}, idp: ssotest.New(t), admin: e.cookie}
	ring, err := store.NewKeyring(store.SecretKey{ID: "k1", Key: []byte(strings.Repeat("k", 32))})
	if err != nil {
		t.Fatal(err)
	}
	e.s.sso.store, e.s.sso.keys, e.s.sso.publicOrigin, e.s.sso.allowLoopback = h.data, ring, siteOrigin, true
	e.s.sso.signInServed, e.s.sso.environment = true, map[string]string{}
	h.put(h.settings())
	if got := h.signInTest(); got.Get("sso_test") != "passed" {
		t.Fatal(got)
	}
	on := h.settings()
	on["enabled"] = true
	delete(on, "client_secret")
	if status, body := h.put(on); status != http.StatusOK {
		t.Fatal(status, body)
	}
	return h
}

func (h *ssoHarness) claims(subject, address string, verified any) {
	h.idp.Claims = func(c map[string]any) {
		c["sub"] = subject
		if address != "" {
			c["email"] = address
		}
		if verified != nil {
			c["email_verified"] = verified
		}
	}
}

func joinBody(token string) string {
	raw, _ := json.Marshal(map[string]string{"purpose": "accept_invitation", "invitation_token": token, "return_to": "/welcome"})
	return string(raw)
}

func TestAnInvitedPersonJoinsThroughTheProviderOnlyWithTheInvitedAddress(t *testing.T) {
	e := newInviteEnv(t)
	h := inviteSSO(t, e)
	ctx := context.Background()
	_, token := e.issued("Kim.Lee@Example.com", store.RoleOperator)
	if seen := decode[map[string]any](t, e.inspect(token), 200); len(seen["join_methods"].([]any)) != 2 {
		t.Fatalf("%v", seen)
	}
	attempt := func(subject, address string, verified any) (string, string) {
		h.claims(subject, address, verified)
		query, cookie := h.startSignIn(joinBody(token))
		return h.finish(query, cookie)
	}
	stillOpen := func(what string) {
		t.Helper()
		if w := e.inspect(token); w.Code != 200 {
			t.Fatalf("%s used the invitation: %d %s", what, w.Code, w.Body)
		}
		if _, err := e.st.FindExternalIdentity(ctx, h.idp.URL, "kim-sub"); err == nil {
			t.Fatalf("%s linked the identity", what)
		}
		if _, err := e.st.FindUser(ctx, "kim.lee@example.com"); err == nil {
			t.Fatalf("%s made an account", what)
		}
	}
	for name, c := range map[string]struct {
		address  string
		verified any
		check    string
	}{
		"another address":     {"someone.else@example.com", true, "invitation_email"},
		"an unverified claim": {"kim.lee@example.com", false, "invitation_email_unverified"},
		"no verified claim":   {"kim.lee@example.com", nil, "invitation_email_unverified"},
		"a word for true":     {"kim.lee@example.com", "yes", "invitation_email_unverified"},
		"no address":          {"", true, "invitation_email"},
	} {
		to, session := attempt("kim-sub", c.address, c.verified)
		if to != "/sign-in?check="+c.check+"&error=sso_failed" || session != "" {
			t.Errorf("%s: %q %q", name, to, session)
		}
		stillOpen(name)
	}

	to, held := attempt("kim-sub", "KIM.LEE@example.com", true)
	if to != "/welcome" || held == "" {
		t.Fatalf("%q %q", to, held)
	}
	current, err := e.s.sessions.Resolve(ctx, held)
	if err != nil || current.Session.AuthMethod != store.AuthOIDC || current.User.Role != store.RoleOperator || current.User.EmailVerifiedAt == nil ||
		current.User.Username != "kim.lee" || current.User.Email != "Kim.Lee@Example.com" {
		t.Fatalf("%+v %v", current, err)
	}
	if link, err := e.st.FindExternalIdentity(ctx, h.idp.URL, "kim-sub"); err != nil || link.UserID != current.User.ID {
		t.Fatalf("%+v %v", link, err)
	}
	refused(t, "used", e.inspect(token), 410, "token_used")
	// The same invitation cannot be used again from the provider.
	refused(t, "start again", do(e.s, h.startRequest(joinBody(token))), 410, "token_used")
}

func (h *ssoHarness) startRequest(body string) *http.Request {
	r := browser("POST", "/api/auth/sso/start", "", "Origin", siteOrigin)
	r.Body, r.ContentLength = nopBody(body), int64(len(body))
	r.Header.Set("Content-Type", "application/json")
	return r
}

func TestAnIdentityThatBelongsToSomeoneIsNeverGivenAnInvitedAccount(t *testing.T) {
	e := newInviteEnv(t)
	h := inviteSSO(t, e)
	ctx := context.Background()
	owner := e.person("owner1", store.RoleViewer, false)
	if _, err := e.st.LinkExternalIdentity(ctx, h.idp.URL, "taken-sub", owner.ID); err != nil {
		t.Fatal(err)
	}
	_, token := e.issued("new@example.com", store.RoleAdmin)
	h.claims("taken-sub", "new@example.com", true)
	query, cookie := h.startSignIn(joinBody(token))
	to, held := h.finish(query, cookie)
	if to != "/sign-in?check=already_linked&error=sso_failed" || held != "" {
		t.Fatalf("%q %q", to, held)
	}
	if w := e.inspect(token); w.Code != 200 {
		t.Fatalf("the invitation was used: %d %s", w.Code, w.Body)
	}
	if _, err := e.st.FindUser(ctx, "new@example.com"); err == nil {
		t.Fatal("an account was made")
	}
	// A person who matches an existing account by address alone gets nothing:
	// the ordinary sign-in still finds no link.
	h.claims("stranger-sub", "owner1@example.com", true)
	query, cookie = h.startSignIn(`{"purpose":"sign_in"}`)
	if to, held := h.finish(query, cookie); to != "/sign-in?check=not_linked&error=sso_failed" || held != "" {
		t.Fatalf("%q %q", to, held)
	}
}

func TestStartingToJoinThroughTheProviderChecksTheRequest(t *testing.T) {
	e := newInviteEnv(t)
	h := inviteSSO(t, e)
	_, token := e.issued("new@example.com", store.RoleViewer)
	start := func(body string, cookie string) *httptest.ResponseRecorder {
		r := h.startRequest(body)
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: session.SecureCookieName, Value: cookie})
		}
		return do(e.s, r)
	}
	refused(t, "no token", start(`{"purpose":"accept_invitation"}`, ""), 400, "invalid_request")
	refused(t, "a token for sign-in", start(fmt.Sprintf(`{"purpose":"sign_in","invitation_token":%q}`, token), ""), 400, "invalid_request")
	refused(t, "reauthenticate", start(fmt.Sprintf(`{"purpose":"reauthenticate","invitation_token":%q}`, token), ""), 400, "invalid_request")
	refused(t, "not a token", start(`{"purpose":"accept_invitation","invitation_token":"abc"}`, ""), 400, "token_invalid")
	refused(t, "unknown token", start(fmt.Sprintf(`{"purpose":"accept_invitation","invitation_token":%q}`, strings.Repeat("A", 43)), ""), 400, "token_invalid")
	refused(t, "signed in", start(joinBody(token), e.cookie), 409, "already_signed_in")
	e.now.Advance(25 * time.Hour)
	refused(t, "expired", start(joinBody(token), ""), 410, "token_expired")
	// No attempt was stored for a refusal.
	if len(h.data.signIns) != 0 {
		t.Fatalf("%d attempts kept", len(h.data.signIns))
	}
}
