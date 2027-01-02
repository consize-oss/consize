package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
)

func inviteIn(t *testing.T, st *Postgres, inviter User, email, role string, delivery string, ttl time.Duration) (Invitation, []byte) {
	t.Helper()
	_, hash, err := NewOneTimeSecret()
	if err != nil {
		t.Fatal(err)
	}
	invitation, err := st.CreateInvitation(context.Background(), NewInvitation{Email: email, Role: role, InvitedBy: inviter.ID, TokenHash: hash, ExpiresAt: st.now().Add(ttl), Delivery: delivery})
	if err != nil {
		t.Fatalf("invite %s: %v", email, err)
	}
	return invitation, hash
}

func TestInvitationsRefuseInvitersWhoMayNotGrantAccess(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	admin := identityTestUser(t, st, "admin1", RoleAdmin)
	operator := identityTestUser(t, st, "operator1", RoleOperator)
	viewer := identityTestUser(t, st, "viewer1", RoleViewer)
	disabled := identityTestUser(t, st, "admin2", RoleAdmin)
	if _, err := st.DisableUser(ctx, disabled.ID); err != nil {
		t.Fatal(err)
	}
	for name, inviter := range map[string]User{"operator": operator, "viewer": viewer, "disabled administrator": disabled} {
		_, err := st.CreateInvitation(ctx, NewInvitation{Email: "x@example.com", Role: RoleViewer, InvitedBy: inviter.ID, TokenHash: fixtureHash(40), ExpiresAt: time.Now().Add(time.Hour)})
		if !errors.Is(err, ErrInviterNotAuthorized) {
			t.Errorf("%s invited: %v", name, err)
		}
	}
	if _, err := st.CreateInvitation(ctx, NewInvitation{Email: "x@example.com", Role: RoleViewer, InvitedBy: "00000000-0000-0000-0000-000000000000", TokenHash: fixtureHash(40), ExpiresAt: time.Now().Add(time.Hour)}); !errors.Is(err, ErrInviterNotAuthorized) {
		t.Errorf("an unknown inviter: %v", err)
	}
	// A viewer cannot be given the approval permission, and a role must exist.
	if _, err := st.CreateInvitation(ctx, NewInvitation{Email: "x@example.com", Role: RoleViewer, CanApprove: true, InvitedBy: admin.ID, TokenHash: fixtureHash(41), ExpiresAt: time.Now().Add(time.Hour)}); !errors.Is(err, ErrInvalidIdentityInput) {
		t.Errorf("a viewer who approves: %v", err)
	}
	if _, err := st.CreateInvitation(ctx, NewInvitation{Email: "x@example.com", Role: "owner", InvitedBy: admin.ID, TokenHash: fixtureHash(42), ExpiresAt: time.Now().Add(time.Hour)}); !errors.Is(err, ErrInvalidIdentityInput) {
		t.Errorf("an unknown role: %v", err)
	}
	for _, role := range []string{RoleViewer, RoleOperator, RoleAdmin} {
		if _, err := st.CreateInvitation(ctx, NewInvitation{Email: role + "@example.com", Role: role, InvitedBy: admin.ID, TokenHash: fixtureNamedHash(role), ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Errorf("an administrator inviting a %s: %v", role, err)
		}
	}
}

// fixtureNamedHash is a stable 32-byte value for a name.
func fixtureNamedHash(name string) []byte {
	out := make([]byte, 32)
	copy(out, name)
	return out
}

func TestInvitationLinksStateWhyTheyFail(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	admin := identityTestUser(t, st, "admin1", RoleAdmin)
	base := time.Now()
	st.now = func() time.Time { return base }

	live, fixtureLive := inviteIn(t, st, admin, "live@example.com", RoleViewer, DeliveryNotConfigured, 24*time.Hour)
	if got, err := st.InspectInvitation(ctx, fixtureLive); err != nil || got.ID != live.ID || got.Role != RoleViewer {
		t.Fatalf("inspect: %+v %v", got, err)
	}
	// Looking does not use the link.
	if _, err := st.InspectInvitation(ctx, fixtureLive); err != nil {
		t.Fatalf("inspecting twice: %v", err)
	}
	if _, err := st.InspectInvitation(ctx, fixtureHash(99)); !errors.Is(err, ErrSingleUseInvalid) {
		t.Fatalf("an unknown link: %v", err)
	}
	if _, err := st.InspectInvitation(ctx, []byte("short")); !errors.Is(err, ErrSingleUseInvalid) {
		t.Fatalf("a malformed link: %v", err)
	}

	cancelled, cancelledHash := inviteIn(t, st, admin, "cancelled@example.com", RoleViewer, DeliveryNotConfigured, time.Hour)
	if _, err := st.RevokeInvitation(ctx, cancelled.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.InspectInvitation(ctx, cancelledHash); !errors.Is(err, ErrInvitationCancelled) {
		t.Fatalf("a cancelled link: %v", err)
	}

	sent, oldHash := inviteIn(t, st, admin, "sent@example.com", RoleViewer, DeliveryNotConfigured, time.Hour)
	_, newHash, _ := NewOneTimeSecret()
	resent, err := st.ResendInvitation(ctx, ResendInvitation{ID: sent.ID, TokenHash: newHash, ExpiresAt: base.Add(5 * time.Hour), Delivery: DeliveryNotConfigured})
	if err != nil {
		t.Fatal(err)
	}
	if resent.ID != sent.ID || resent.TokenID == sent.TokenID || !resent.ExpiresAt.After(sent.ExpiresAt) || resent.ResentAt == nil {
		t.Fatalf("resent: %+v from %+v", resent, sent)
	}
	if _, err := st.InspectInvitation(ctx, oldHash); !errors.Is(err, ErrInvitationCancelled) {
		t.Fatalf("a replaced link: %v", err)
	}
	if _, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: oldHash, Username: "sent1", PasswordHash: fixturePasswordHash}); !errors.Is(err, ErrInvitationCancelled) {
		t.Fatalf("accepting a replaced link: %v", err)
	}

	used, fixtureUsed := inviteIn(t, st, admin, "used@example.com", RoleViewer, DeliveryNotConfigured, time.Hour)
	if _, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: fixtureUsed, Username: "used1", PasswordHash: fixturePasswordHash}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.InspectInvitation(ctx, fixtureUsed); !errors.Is(err, ErrInvitationUsed) {
		t.Fatalf("a used link: %v", err)
	}
	if _, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: fixtureUsed, Username: "used2", PasswordHash: fixturePasswordHash}); !errors.Is(err, ErrInvitationUsed) {
		t.Fatalf("a used link accepted again: %v", err)
	}
	if _, err := st.RevokeInvitation(ctx, used.ID); !errors.Is(err, ErrInvitationUnavailable) {
		t.Fatalf("cancelling an accepted invitation: %v", err)
	}
	if _, err := st.ResendInvitation(ctx, ResendInvitation{ID: used.ID, TokenHash: fixtureHash(50), ExpiresAt: base.Add(time.Hour), Delivery: DeliveryNotConfigured}); !errors.Is(err, ErrInvitationUnavailable) {
		t.Fatalf("resending an accepted invitation: %v", err)
	}
	if _, err := st.RevokeInvitation(ctx, "00000000-0000-0000-0000-000000000000"); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatalf("cancelling an unknown invitation: %v", err)
	}

	// The lifetime is exact, and sending again starts it over.
	st.now = func() time.Time { return base.Add(24*time.Hour - time.Second) }
	if _, err := st.InspectInvitation(ctx, fixtureLive); err != nil {
		t.Fatalf("one second before expiry: %v", err)
	}
	st.now = func() time.Time { return base.Add(24 * time.Hour) }
	if _, err := st.InspectInvitation(ctx, fixtureLive); !errors.Is(err, ErrInvitationExpired) {
		t.Fatalf("at expiry: %v", err)
	}
	if _, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: fixtureLive, Username: "live1", PasswordHash: fixturePasswordHash}); !errors.Is(err, ErrInvitationExpired) {
		t.Fatalf("accepting an expired link: %v", err)
	}
	if _, err := st.FindUser(ctx, "live@example.com"); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatalf("an expired link made an account: %v", err)
	}
	_, fixtureFresh, _ := NewOneTimeSecret()
	if _, err := st.ResendInvitation(ctx, ResendInvitation{ID: live.ID, TokenHash: fixtureFresh, ExpiresAt: st.now().Add(24 * time.Hour), Delivery: DeliveryNotConfigured}); err != nil {
		t.Fatalf("resending an expired invitation: %v", err)
	}
	if _, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: fixtureFresh, Username: "live1", PasswordHash: fixturePasswordHash}); err != nil {
		t.Fatalf("accepting the new link: %v", err)
	}
	st.now = time.Now
}

func TestInvitationsAllowOneLiveOnePerAddress(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	admin := identityTestUser(t, st, "admin1", RoleAdmin)
	_, _ = inviteIn(t, st, admin, "one@example.com", RoleViewer, DeliveryNotConfigured, time.Hour)
	for _, address := range []string{"one@example.com", "ONE@Example.COM", " one@example.com "} {
		if _, err := st.CreateInvitation(ctx, NewInvitation{Email: address, Role: RoleOperator, InvitedBy: admin.ID, TokenHash: fixtureHash(60), ExpiresAt: time.Now().Add(time.Hour)}); !errors.Is(err, ErrInvitationPending) {
			t.Errorf("%q invited twice: %v", address, err)
		}
	}
	// Someone who already has an account is told so, and gets no invitation.
	if _, err := st.CreateInvitation(ctx, NewInvitation{Email: "ADMIN1@example.com", Role: RoleViewer, InvitedBy: admin.ID, TokenHash: fixtureHash(61), ExpiresAt: time.Now().Add(time.Hour)}); !errors.Is(err, ErrIdentifierTaken) {
		t.Errorf("an existing account: %v", err)
	}
	// Eight administrators racing to invite one address make one invitation.
	results := runTogether(8, func(i int) error {
		_, err := st.CreateInvitation(ctx, NewInvitation{Email: "race@example.com", Role: RoleViewer, InvitedBy: admin.ID, TokenHash: fixtureHash(byte(70 + i)), ExpiresAt: time.Now().Add(time.Hour)})
		return err
	})
	if ok, failures := countErrors(results); ok != 1 || failures[ErrInvitationPending] != 7 {
		t.Fatalf("racing invitations: %d created, %v", ok, failures)
	}
}

func TestInvitationsListByStatusInPages(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	admin := identityTestUser(t, st, "admin1", RoleAdmin)
	base := time.Now().Add(-48 * time.Hour)
	st.now = func() time.Time { return base }
	expired, _ := inviteIn(t, st, admin, "expired@example.com", RoleViewer, DeliveryNotConfigured, time.Hour)
	st.now = func() time.Time { return base.Add(time.Minute) }
	cancelled, _ := inviteIn(t, st, admin, "cancelled@example.com", RoleViewer, DeliveryNotConfigured, 100*time.Hour)
	st.now = func() time.Time { return base.Add(2 * time.Minute) }
	accepted, fixtureAccepted := inviteIn(t, st, admin, "accepted@example.com", RoleViewer, DeliveryNotConfigured, 100*time.Hour)
	st.now = func() time.Time { return base.Add(3 * time.Minute) }
	pending, _ := inviteIn(t, st, admin, "pending@example.com", RoleOperator, DeliveryEmail, 100*time.Hour)
	if _, err := st.RevokeInvitation(ctx, cancelled.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: fixtureAccepted, Username: "accepted1", PasswordHash: fixturePasswordHash}); err != nil {
		t.Fatal(err)
	}
	st.now = time.Now

	ids := func(query InvitationQuery) []string {
		page, err := st.ListInvitations(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, invitation := range page.Invitations {
			out = append(out, invitation.ID)
		}
		return out
	}
	for status, want := range map[string]string{"pending": pending.ID, "expired": expired.ID, "cancelled": cancelled.ID, "accepted": accepted.ID} {
		if got := ids(InvitationQuery{Status: status, Limit: 50}); len(got) != 1 || got[0] != want {
			t.Errorf("status %s: %v, want %s", status, got, want)
		}
	}
	all := ids(InvitationQuery{Limit: 50})
	if len(all) != 4 || all[0] != pending.ID || all[3] != expired.ID {
		t.Fatalf("newest first: %v", all)
	}
	first, err := st.ListInvitations(ctx, InvitationQuery{Limit: 3})
	if err != nil || len(first.Invitations) != 3 || !first.HasMore {
		t.Fatalf("first page: %+v %v", first, err)
	}
	last := first.Invitations[2]
	second, err := st.ListInvitations(ctx, InvitationQuery{Limit: 3, After: &InvitationCursor{CreatedAt: last.CreatedAt, ID: last.ID}})
	if err != nil || len(second.Invitations) != 1 || second.HasMore || second.Invitations[0].ID != expired.ID {
		t.Fatalf("second page: %+v %v", second, err)
	}
	if _, err := st.ListInvitations(ctx, InvitationQuery{Status: "bogus"}); err == nil {
		t.Fatal("an unknown status was accepted")
	}
}

func TestInvitationAddressIsVerifiedOnlyWhenConsizeSentTheLink(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	admin := identityTestUser(t, st, "admin1", RoleAdmin)
	accept := func(email, delivery string) User {
		invitation, hash := inviteIn(t, st, admin, email, RoleViewer, delivery, time.Hour)
		if delivery == DeliveryEmail && invitation.Delivery != DeliveryEmail {
			t.Fatalf("delivery: %+v", invitation)
		}
		user, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: hash, Username: "person-" + email[:3], PasswordHash: fixturePasswordHash})
		if err != nil {
			t.Fatal(err)
		}
		return user
	}
	if user := accept("byhand@example.com", DeliveryNotConfigured); user.EmailVerifiedAt != nil {
		t.Errorf("a link delivered by hand verified the address: %+v", user)
	}
	if user := accept("bymail@example.com", DeliveryEmail); user.EmailVerifiedAt == nil {
		t.Errorf("a link Consize emailed did not verify the address: %+v", user)
	}
	// If the message could not be queued nobody holds the link, and nothing is verified.
	failed, hash := inviteIn(t, st, admin, "failed@example.com", RoleViewer, DeliveryEmail, time.Hour)
	if err := st.MarkInvitationDeliveryFailed(ctx, failed.ID, failed.TokenID); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetInvitation(ctx, failed.ID)
	if got.Delivery != DeliveryFailed {
		t.Fatalf("delivery after failure: %+v", got)
	}
	// Marking a replaced link's delivery changes nothing.
	_, next, _ := NewOneTimeSecret()
	resent, err := st.ResendInvitation(ctx, ResendInvitation{ID: failed.ID, TokenHash: next, ExpiresAt: time.Now().Add(time.Hour), Delivery: DeliveryEmail})
	if err != nil || resent.Delivery != DeliveryEmail {
		t.Fatalf("resend after failure: %+v %v", resent, err)
	}
	if err := st.MarkInvitationDeliveryFailed(ctx, failed.ID, failed.TokenID); err != nil {
		t.Fatal(err)
	}
	if again, _ := st.GetInvitation(ctx, failed.ID); again.Delivery != DeliveryEmail {
		t.Fatalf("an old link's failure changed the new one: %+v", again)
	}
	_ = hash
}

func TestInvitationEndsWhenTheInviterLosesAccess(t *testing.T) {
	ctx := context.Background()
	for name, lose := range map[string]func(*Postgres, User) error{
		"demoted": func(st *Postgres, u User) error {
			_, err := st.UpdateUserAccess(ctx, u.ID, RoleOperator, false)
			return err
		},
		"disabled": func(st *Postgres, u User) error { _, err := st.DisableUser(ctx, u.ID); return err },
	} {
		t.Run(name, func(t *testing.T) {
			st := identityTestStore(t)
			first := identityTestUser(t, st, "admin1", RoleAdmin)
			second := identityTestUser(t, st, "admin2", RoleAdmin)
			invitation, hash := inviteIn(t, st, second, "guest@example.com", RoleViewer, DeliveryNotConfigured, time.Hour)
			kept, fixtureKept := inviteIn(t, st, first, "kept@example.com", RoleViewer, DeliveryNotConfigured, time.Hour)
			if err := lose(st, second); err != nil {
				t.Fatal(err)
			}
			if _, err := st.InspectInvitation(ctx, hash); !errors.Is(err, ErrInvitationCancelled) {
				t.Fatalf("the link of a former administrator: %v", err)
			}
			if _, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: hash, Username: "guest1", PasswordHash: fixturePasswordHash}); !errors.Is(err, ErrInvitationCancelled) {
				t.Fatalf("accepting it: %v", err)
			}
			if got, _ := st.GetInvitation(ctx, invitation.ID); got.Status != InvitationRevoked {
				t.Fatalf("the invitation stayed %s", got.Status)
			}
			// Only the inviter's own invitations end.
			if got, _ := st.GetInvitation(ctx, kept.ID); got.Status != InvitationPending {
				t.Fatalf("someone else's invitation ended: %+v", got)
			}
			if _, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: fixtureKept, Username: "kept1", PasswordHash: fixturePasswordHash}); err != nil {
				t.Fatalf("accepting another administrator's invitation: %v", err)
			}
			events := identityEvents(t, st, audit.EventInvitationCancelled)
			if len(events) != 1 || events[0].Details["target"] != invitation.ID {
				t.Fatalf("cancellation events: %+v", events)
			}
		})
	}
}

// A change that bypasses the store's own hooks still cannot create access:
// acceptance looks at the inviter again.
func TestAcceptanceChecksTheInviterAgain(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	identityTestUser(t, st, "admin1", RoleAdmin)
	second := identityTestUser(t, st, "admin2", RoleAdmin)
	invitation, hash := inviteIn(t, st, second, "guest@example.com", RoleAdmin, DeliveryNotConfigured, time.Hour)
	if _, err := st.pool.Exec(ctx, `UPDATE users SET role = 'viewer' WHERE id = $1`, second.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: hash, Username: "guest1", PasswordHash: fixturePasswordHash}); !errors.Is(err, ErrInvitationCancelled) {
		t.Fatalf("an administrator invitation from a viewer: %v", err)
	}
	if _, err := st.FindUser(ctx, "guest@example.com"); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatal("an account was made for a former inviter")
	}
	if got, _ := st.GetInvitation(ctx, invitation.ID); got.Status != InvitationRevoked {
		t.Fatalf("status: %s", got.Status)
	}
	if ev := identityEvents(t, st, audit.EventInvitationCancelled); len(ev) != 1 || ev[0].ReasonCode != "inviter_lost_access" {
		t.Fatalf("events: %+v", ev)
	}
}

func TestInvitationAcceptanceFailsWithoutLeavingAnAccount(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	admin := identityTestUser(t, st, "admin1", RoleAdmin)
	identityTestUser(t, st, "taken", RoleViewer)
	invitation, hash := inviteIn(t, st, admin, "guest@example.com", RoleViewer, DeliveryEmail, time.Hour)
	if _, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: hash, Username: "Taken", PasswordHash: fixturePasswordHash}); !errors.Is(err, ErrIdentifierTaken) {
		t.Fatalf("a taken username: %v", err)
	}
	if _, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: hash, Username: "no", PasswordHash: fixturePasswordHash}); err == nil {
		t.Fatal("a malformed username was accepted")
	}
	if _, err := st.FindUser(ctx, "guest@example.com"); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatal("a failed acceptance left an account")
	}
	if got, _ := st.GetInvitation(ctx, invitation.ID); got.Status != InvitationPending {
		t.Fatalf("a failed acceptance used the invitation: %+v", got)
	}
	if ev := identityEvents(t, st, audit.EventInvitationAccepted); len(ev) != 0 {
		t.Fatalf("a failed acceptance was recorded as accepted: %+v", ev)
	}
	user, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: hash, Username: "guest1", DisplayName: "Guest", PasswordHash: fixturePasswordHash})
	if err != nil || user.Role != RoleViewer || user.Status != UserActive {
		t.Fatalf("the invitation was not usable after a failure: %+v %v", user, err)
	}
	// The role is the invitation's. Nothing the person sends can change it.
	if user.Email != "guest@example.com" {
		t.Fatalf("email: %s", user.Email)
	}
	// An account made with the address since, by any route, ends acceptance.
	late, fixtureLate := inviteIn(t, st, admin, "late@example.com", RoleViewer, DeliveryNotConfigured, time.Hour)
	if _, err := st.CreateUser(ctx, NewUser{Username: "interloper", Email: "Late@Example.com", Role: RoleAdmin}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: fixtureLate, Username: "late1", PasswordHash: fixturePasswordHash}); !errors.Is(err, ErrInvitationCancelled) {
		t.Fatalf("an address that gained an account: %v", err)
	}
	if got, _ := st.GetInvitation(ctx, late.ID); got.Status == InvitationAccepted {
		t.Fatal("the invitation was accepted over an existing account")
	}
}

func TestInvitationSSOIdentityMustVouchForTheInvitedAddress(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	admin := identityTestUser(t, st, "admin1", RoleAdmin)
	invitation, hash := inviteIn(t, st, admin, "Kim.Lee@Example.com", RoleOperator, DeliveryNotConfigured, time.Hour)
	const issuer = "https://idp.example.com"
	for name, external := range map[string]ExternalIdentityInput{
		"another address":    {Issuer: issuer, Subject: "s1", Email: "other@example.com", EmailVerified: true},
		"not verified":       {Issuer: issuer, Subject: "s1", Email: "kim.lee@example.com", EmailVerified: false},
		"no address":         {Issuer: issuer, Subject: "s1", EmailVerified: true},
		"malformed address":  {Issuer: issuer, Subject: "s1", Email: "kim.lee", EmailVerified: true},
		"no subject":         {Issuer: issuer, Email: "kim.lee@example.com", EmailVerified: true},
		"suffix of address":  {Issuer: issuer, Subject: "s1", Email: "xkim.lee@example.com", EmailVerified: true},
		"address as a label": {Issuer: issuer, Subject: "s1", Email: "kim.lee@example.com.evil.test", EmailVerified: true},
	} {
		if _, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: hash, External: &external}); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if _, err := st.FindExternalIdentity(ctx, issuer, "s1"); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatal("a refused identity was linked")
	}
	if got, _ := st.GetInvitation(ctx, invitation.ID); got.Status != InvitationPending {
		t.Fatalf("refusals used the invitation: %+v", got)
	}
	user, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: hash, External: &ExternalIdentityInput{Issuer: issuer, Subject: "s1", Email: "KIM.LEE@example.com", EmailVerified: true}})
	if err != nil {
		t.Fatal(err)
	}
	if user.Role != RoleOperator || user.Username != "kim.lee" || user.EmailVerifiedAt == nil {
		t.Fatalf("the new account: %+v", user)
	}
	if link, err := st.FindExternalIdentity(ctx, issuer, "s1"); err != nil || link.UserID != user.ID {
		t.Fatalf("link: %+v %v", link, err)
	}
	if _, err := st.GetPasswordCredential(ctx, user.ID); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatalf("an SSO account has a password: %v", err)
	}

	// A subject that already belongs to someone cannot be used, and the
	// invitation survives.
	_, again := inviteIn(t, st, admin, "again@example.com", RoleViewer, DeliveryNotConfigured, time.Hour)
	if _, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: again, External: &ExternalIdentityInput{Issuer: issuer, Subject: "s1", Email: "again@example.com", EmailVerified: true}}); !errors.Is(err, ErrExternalIdentityLinked) {
		t.Fatalf("a linked subject: %v", err)
	}
	if _, err := st.FindUser(ctx, "again@example.com"); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatal("a refused acceptance left an account")
	}
	// Derived usernames stay unique and valid.
	identityTestUser(t, st, "sam", RoleViewer)
	for i, address := range []string{"sam@corp.example", "s@corp.example", "a+b@corp.example"} {
		_, h := inviteIn(t, st, admin, address, RoleViewer, DeliveryNotConfigured, time.Hour)
		u, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: h, External: &ExternalIdentityInput{Issuer: issuer, Subject: "d" + string(rune('0'+i)), Email: address, EmailVerified: true}})
		if err != nil {
			t.Fatalf("%s: %v", address, err)
		}
		if _, _, err := NormalizeUsername(u.Username); err != nil {
			t.Errorf("%s got the username %q", address, u.Username)
		}
	}
	if u, _ := st.FindUser(ctx, "sam@corp.example"); u.Username != "sam-2" {
		t.Errorf("a taken name was not numbered: %q", u.Username)
	}
}

func TestInvitationOperationsDoNotDeadlockOrDoubleUp(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	identityTestUser(t, st, "admin1", RoleAdmin)
	inviter := identityTestUser(t, st, "admin2", RoleAdmin)
	for round := 0; round < 6; round++ {
		invitation, hash := inviteIn(t, st, inviter, "guest"+string(rune('a'+round))+"@example.com", RoleViewer, DeliveryNotConfigured, time.Hour)
		done := make(chan []error, 1)
		go func() {
			done <- runTogether(12, func(i int) error {
				switch i % 4 {
				case 0, 1:
					_, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: hash, Username: "racer" + string(rune('a'+round)) + string(rune('a'+i)), PasswordHash: fixturePasswordHash})
					return err
				case 2:
					_, err := st.RevokeInvitation(ctx, invitation.ID)
					return err
				default:
					_, err := st.ResendInvitation(ctx, ResendInvitation{ID: invitation.ID, TokenHash: fixtureHash(byte(100 + round*8 + i)), ExpiresAt: time.Now().Add(time.Hour), Delivery: DeliveryNotConfigured})
					return err
				}
			})
		}()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("invitation operations waited on each other")
		}
		var accounts int
		if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE email_normalized = $1`, "guest"+string(rune('a'+round))+"@example.com").Scan(&accounts); err != nil || accounts > 1 {
			t.Fatalf("round %d made %d accounts: %v", round, accounts, err)
		}
	}
	// Demoting the inviter while people accept never leaves a stranded account.
	for round := 0; round < 4; round++ {
		boss := identityTestUser(t, st, "boss"+string(rune('a'+round)), RoleAdmin)
		var fixtureHashes [][]byte
		for i := 0; i < 4; i++ {
			_, h := inviteIn(t, st, boss, "n"+string(rune('a'+round))+string(rune('a'+i))+"@example.com", RoleAdmin, DeliveryNotConfigured, time.Hour)
			fixtureHashes = append(fixtureHashes, h)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			runTogether(5, func(i int) error {
				if i == 4 {
					_, err := st.UpdateUserAccess(ctx, boss.ID, RoleViewer, false)
					return err
				}
				_, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: fixtureHashes[i], Username: "n" + string(rune('a'+round)) + string(rune('a'+i)), PasswordHash: fixturePasswordHash})
				return err
			})
		}()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("demoting an inviter and accepting waited on each other")
		}
		// Whatever order won, nobody was made an administrator by a viewer afterwards.
		var pending int
		if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM invitations WHERE invited_by = $1 AND status = 'pending'`, boss.ID).Scan(&pending); err != nil || pending != 0 {
			t.Fatalf("a former administrator still has %d pending invitations: %v", pending, err)
		}
	}
}
