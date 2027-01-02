package api

import (
	"context"
	"strings"
	"testing"

	"github.com/consize-oss/consize/internal/email"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/store"
)

// queuedEmail returns the next waiting message, or nil.
func queuedEmail(t *testing.T, st *store.Postgres) *email.Queued {
	t.Helper()
	q, err := st.ClaimEmail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func TestAdministratorResetsLostFactors(t *testing.T) {
	e := newMFAEnv(t)
	e.s.directory = e.st
	e.s.mailer = email.New(e.st, &email.Settings{Host: "mail.example.com", Port: 587, Encryption: "starttls", SenderAddress: "consize@example.com"}, siteOrigin)
	ctx := context.Background()
	admin, held := e.withFactor("ada", store.RoleAdmin, false)
	// A viewer need not use MFA, so only the reset can make them enrol.
	vic, lost := e.withFactor("vic", store.RoleViewer, false)
	if _, err := e.st.MarkEmailVerified(ctx, vic.ID); err != nil {
		t.Fatal(err)
	}
	path := "/api/users/" + vic.ID + "/reset-mfa"
	why := map[string]string{"reason": "lost the phone, confirmed in person"}

	refused(t, "own factors", e.call("POST", "/api/users/"+admin.ID+"/reset-mfa", held.cookie, why), 409, "own_account_change")
	if w := e.call("POST", path, held.cookie, map[string]string{"reason": " "}); w.Code != 422 {
		t.Fatalf("no reason: %d %s", w.Code, w.Body)
	}
	refused(t, "by a viewer", e.call("POST", "/api/users/"+admin.ID+"/reset-mfa", lost.cookie, why), 403, "permission_denied")
	if queuedEmail(t, e.st) != nil {
		t.Fatal("a refused reset sent a notice")
	}

	if w := e.call("POST", path, held.cookie, why); w.Code != 204 {
		t.Fatalf("reset: %d %s", w.Code, w.Body)
	}
	refused(t, "the old session", e.call("GET", "/api/auth/session", lost.cookie, nil), 401, "session_expired")
	factors, err := e.st.ListMFAFactors(ctx, vic.ID)
	if err != nil || len(factors) != 0 {
		t.Fatalf("factors: %v %v", factors, err)
	}
	if codes, err := e.st.ListUnusedRecoveryCodes(ctx, vic.ID); err != nil || len(codes) != 0 {
		t.Fatalf("recovery codes: %d %v", len(codes), err)
	}
	notice := queuedEmail(t, e.st)
	if notice == nil || notice.Message.To != "vic@example.com" || !strings.Contains(notice.Message.Subject, "two-factor") || strings.Contains(notice.Message.Text, "#token") {
		t.Fatalf("notice: %+v", notice)
	}

	// The next sign-in reaches nothing until a factor is set up.
	cookie, view := e.signIn("vic")
	if view.State != session.MFAEnrolmentRequired || e.reachesProduct(cookie) != 403 {
		t.Fatalf("sign-in after reset: %+v", view)
	}
	done := e.enrol(cookie, "new phone")
	if done.view.State != session.Active || e.reachesProduct(done.cookie) != 200 {
		t.Fatalf("after enrolling: %+v", done.view)
	}
	// Enrolling settles it, so a viewer may drop the factor again.
	if user, err := e.st.GetUser(ctx, vic.ID); err != nil || user.MustEnrolMFA {
		t.Fatalf("still required: %+v %v", user, err)
	}
}

func TestResetLinkNoticesGoOnlyToVerifiedAddresses(t *testing.T) {
	e := newMFAEnv(t)
	e.s.directory = e.st
	e.s.mailer = email.New(e.st, &email.Settings{Host: "mail.example.com", Port: 587, Encryption: "starttls", SenderAddress: "consize@example.com"}, siteOrigin)
	_, held := e.withFactor("ada", store.RoleAdmin, false)
	vic, sam := e.person("vic", store.RoleViewer, false), e.person("sam", store.RoleViewer, false)
	if _, err := e.st.MarkEmailVerified(context.Background(), vic.ID); err != nil {
		t.Fatal(err)
	}
	for _, person := range []store.User{sam, vic} {
		w := e.call("POST", "/api/users/"+person.ID+"/password-reset", held.cookie, map[string]string{"reason": "forgot"})
		link := decode[struct {
			URL string `json:"url"`
		}](t, w, 201).URL
		_, token, found := strings.Cut(link, "token=")
		if !found {
			t.Fatalf("link: %q", link)
		}
		if w := e.call("POST", "/api/auth/password-reset/complete", "", map[string]string{"token": token, "password": "another long passphrase"}); w.Code != 204 {
			t.Fatalf("complete: %d %s", w.Code, w.Body)
		}
		var subjects []string
		for q := queuedEmail(t, e.st); q != nil; q = queuedEmail(t, e.st) {
			if q.Message.To != "vic@example.com" || strings.Contains(q.Message.Text+q.Message.HTML, token) {
				t.Fatalf("message: %+v", q.Message)
			}
			subjects = append(subjects, q.Message.Subject)
		}
		want := 0
		if person.ID == vic.ID {
			want = 2
		}
		if len(subjects) != want {
			t.Fatalf("%s: %v", person.Username, subjects)
		}
	}
}
