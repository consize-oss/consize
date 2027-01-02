package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Two administrators demote or disable each other at once: one stays.
func TestPostgresLastAdministratorUnderConcurrentChanges(t *testing.T) {
	ctx := context.Background()
	for name, change := range map[string]func(*Postgres, User) error{
		"demote": func(st *Postgres, u User) error {
			role := RoleViewer
			return st.ChangeUserAccess(ctx, u.ID, AccessChange{Role: &role, Version: 1})
		},
		"disable": func(st *Postgres, u User) error { _, err := st.DisableUser(ctx, u.ID); return err },
		// The path group mapping will use.
		"update": func(st *Postgres, u User) error {
			_, err := st.UpdateUserAccess(ctx, u.ID, RoleOperator, false)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			st := identityTestStore(t)
			admins := []User{identityTestUser(t, st, "alice", RoleAdmin), identityTestUser(t, st, "bob", RoleAdmin)}
			errs := runTogether(2, func(i int) error { return change(st, admins[i]) })
			refused := 0
			for _, err := range errs {
				if errors.Is(err, ErrLastAdministrator) {
					refused++
				} else if err != nil {
					t.Fatal(err)
				}
			}
			if refused != 1 {
				t.Fatalf("refused %d of 2: %v", refused, errs)
			}
		})
	}
}

func TestPostgresResetLinkExpiresAndIsUsedOnce(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	admin, member := identityTestUser(t, st, "alice", RoleAdmin), identityTestUser(t, st, "bob", RoleViewer)
	link := ResetLink{UserID: member.ID, CreatedBy: admin.ID, Reason: "forgot", Hash: fixtureHash(1)}
	if _, err := st.CreateResetLink(ctx, link); !errors.Is(err, ErrNoLocalSignIn) {
		t.Fatalf("account without a password: %v", err)
	}
	hash := "$argon2id$v=19$m=65536,t=3,p=1$c2FsdA$aGFzaA"
	if err := st.SetPasswordHash(ctx, member.ID, hash); err != nil {
		t.Fatal(err)
	}
	expires, err := st.CreateResetLink(ctx, link)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if got := expires.Sub(now); got < 29*time.Minute || got > 31*time.Minute {
		t.Fatalf("lifetime %s", got)
	}
	st.now = func() time.Time { return now.Add(ResetLinkLifetime + time.Minute) }
	if _, err := st.CompletePasswordReset(ctx, link.Hash, hash); !errors.Is(err, ErrSingleUseInvalid) {
		t.Fatalf("expired link: %v", err)
	}
	st.now = time.Now
	link.Hash = fixtureHash(2)
	if _, err := st.CreateResetLink(ctx, link); err != nil {
		t.Fatal(err)
	}
	won := 0
	for _, err := range runTogether(8, func(int) error { _, err := st.CompletePasswordReset(ctx, link.Hash, hash); return err }) {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, ErrSingleUseInvalid):
			t.Fatal(err)
		}
	}
	if won != 1 {
		t.Fatalf("%d uses of one link succeeded", won)
	}
}

// An administrator who resets an approver's password must not then obtain that
// account's approval of their own request.
func TestPostgresNoApprovalAfterAnAdministratorReset(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	approvalTestResource(t, st)
	admin, approver := identityTestUser(t, st, "alice", RoleAdmin), identityTestUser(t, st, "bob", RoleAdmin)
	other := identityTestUser(t, st, "carol", RoleAdmin)
	hash := "$argon2id$v=19$m=65536,t=3,p=1$c2FsdA$aGFzaA"
	if err := st.SetPasswordHash(ctx, approver.ID, hash); err != nil {
		t.Fatal(err)
	}
	link := ResetLink{UserID: approver.ID, CreatedBy: admin.ID, Reason: "forgot", Hash: fixtureHash(1)}
	if _, err := st.CreateResetLink(ctx, link); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CompletePasswordReset(ctx, link.Hash, hash); err != nil {
		t.Fatal(err)
	}
	request := func(recommendation int64, requester string) Approval {
		t.Helper()
		a, err := st.CreateApproval(ctx, directoryApproval(recommendation, requester))
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	decide := func(a Approval, by string, approve bool) error {
		_, err := st.DecideApproval(ctx, a.ID, ApprovalVerdict{By: by, Approve: approve, ChangeDigest: a.ChangeDigest, Reason: "reviewed"})
		return err
	}
	theirs := request(1, admin.ID)
	if err := decide(theirs, approver.ID, true); !errors.Is(err, ErrApprovalCooldown) {
		t.Fatalf("approval after reset: %v", err)
	}
	if err := decide(request(2, other.ID), approver.ID, true); err != nil {
		t.Fatalf("another requester: %v", err)
	}
	st.now = func() time.Time { return time.Now().Add(ResetApprovalCooldown + time.Minute) }
	if err := decide(request(3, admin.ID), approver.ID, true); err != nil {
		t.Fatalf("after the cooldown: %v", err)
	}
}

// Disabling a person withdraws what they asked for and what they approved.
func TestPostgresDisablingWithdrawsApprovals(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	approvalTestResource(t, st)
	admin, member := identityTestUser(t, st, "alice", RoleAdmin), identityTestUser(t, st, "bob", RoleAdmin)
	asked, err := st.CreateApproval(ctx, directoryApproval(1, member.ID))
	if err != nil {
		t.Fatal(err)
	}
	granted, err := st.CreateApproval(ctx, directoryApproval(2, admin.ID))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DecideApproval(ctx, granted.ID, ApprovalVerdict{By: member.ID, Approve: true, ChangeDigest: granted.ChangeDigest}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DisableUser(ctx, member.ID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{asked.ID, granted.ID} {
		if got, err := st.GetApproval(ctx, id); err != nil || got.Status != ApprovalStale {
			t.Fatalf("approval %s: %s %v", id, got.Status, err)
		}
	}
	later, err := st.CreateApproval(ctx, directoryApproval(3, admin.ID))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DecideApproval(ctx, later.ID, ApprovalVerdict{By: member.ID, Approve: true, ChangeDigest: later.ChangeDigest}); !errors.Is(err, ErrUserDisabled) {
		t.Fatalf("a disabled person decided: %v", err)
	}
}

// approvalTestResource stores the resource the audit history refers to.
func approvalTestResource(t *testing.T, st *Postgres) {
	t.Helper()
	res := completeResource("approval-resource")
	res.ID = approvalRequest(1, time.Now()).ResourceID
	if _, err := st.UpsertResource(context.Background(), res); err != nil {
		t.Fatal(err)
	}
}

func directoryApproval(recommendation int64, requester string) Approval {
	a := approvalRequest(recommendation, time.Now())
	a.Requester = requester
	a.ExpiresAt = time.Now().Add(72 * time.Hour)
	return a
}
