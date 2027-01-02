package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/auth"
)

func serviceDigest(value string) []byte {
	sum := sha256.Sum256([]byte(value))
	return sum[:]
}

func TestPostgresServiceCredentialLifecycle(t *testing.T) {
	st := identityTestStore(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	st.now = func() time.Time { return now }
	admin := identityTestUser(t, st, "owner", RoleAdmin)
	other := identityTestUser(t, st, "second", RoleAdmin)
	viewer := identityTestUser(t, st, "reader", RoleViewer)
	ctx := identityAuditContext(admin.ID)

	create := func(by, value string) (ServiceCredential, error) {
		return st.CreateServiceCredential(ctx, NewServiceCredential{Name: "ci", Purpose: "pipeline", CreatedBy: by, ExpiresAt: now.Add(48 * time.Hour),
			Permissions: []auth.Permission{auth.PermissionRead, auth.PermissionRead}, Digest: serviceDigest(value)})
	}
	if _, err := create(viewer.ID, "x"); !errors.Is(err, ErrNotAdministrator) {
		t.Fatalf("a viewer created a credential: %v", err)
	}
	for _, permission := range []auth.Permission{auth.PermissionManageAccess, auth.PermissionApproveChanges} {
		if _, err := st.CreateServiceCredential(ctx, NewServiceCredential{Name: "x", CreatedBy: admin.ID, ExpiresAt: now.Add(time.Hour),
			Permissions: []auth.Permission{permission}, Digest: serviceDigest("y")}); !errors.Is(err, ErrInvalidIdentityInput) {
			t.Fatalf("%s was granted: %v", permission, err)
		}
	}
	// The database refuses it too.
	if _, err := st.pool.Exec(ctx, `INSERT INTO service_credentials (id, name, permissions, current_hash, created_by, created_at, expires_at)
		VALUES ('svc_00000000000000000000000000000000', 'x', ARRAY['access.manage'], $1, $2, now(), now() + interval '1 hour')`, serviceDigest("z"), admin.ID); err == nil {
		t.Fatal("the table accepted access.manage")
	}

	made, err := create(admin.ID, "first")
	if err != nil || len(made.Permissions) != 1 || made.CreatedBy != admin.ID {
		t.Fatalf("%+v %v", made, err)
	}
	use := func(value string) error {
		_, err := st.UseServiceCredential(context.Background(), serviceDigest(value))
		return err
	}
	lastUsed := func() time.Time {
		list, err := st.ListServiceCredentials(ctx)
		if err != nil || len(list) != 1 || list[0].LastUsedAt == nil {
			t.Fatalf("%+v %v", list, err)
		}
		return *list[0].LastUsedAt
	}
	if err := use("first"); err != nil {
		t.Fatal(err)
	}
	started := now
	now = now.Add(time.Minute)
	if err := use("first"); err != nil || !lastUsed().Equal(started) {
		t.Fatalf("last use was rewritten within the resolution: %v %s", err, lastUsed())
	}
	now = now.Add(LastUsedResolution)
	if err := use("first"); err != nil || !lastUsed().Equal(now) {
		t.Fatalf("last use was not updated: %v %s", err, lastUsed())
	}
	first := onlyEvent(t, st, audit.EventServiceCredFirstUsed)
	if first.Actor.Type != audit.ActorServiceCredential || first.Actor.ID != made.ID || first.Actor.Display != "ci (owner: owner)" {
		t.Fatalf("actor: %+v", first.Actor)
	}
	if created := onlyEvent(t, st, audit.EventServiceCredCreated); created.Actor.ID != admin.ID || created.Actor.Type != audit.ActorPerson || created.Details["target"] != made.ID {
		t.Fatalf("%+v", created)
	}

	// Rotation overlaps, and only the latest replaced value survives.
	rotate := func(by, value string, overlap time.Duration) {
		t.Helper()
		if _, err := st.RotateServiceCredential(ctx, made.ID, ServiceCredentialRotation{RotatedBy: by, Digest: serviceDigest(value), Overlap: overlap}); err != nil {
			t.Fatal(err)
		}
	}
	rotate(other.ID, "second", time.Hour)
	if use("first") != nil || use("second") != nil {
		t.Fatal("both values should work during the overlap")
	}
	rotate(other.ID, "third", time.Hour)
	if !errors.Is(use("first"), ErrCredentialRejected) || use("second") != nil {
		t.Fatal("only the latest replaced value should survive")
	}
	now = now.Add(time.Hour)
	if !errors.Is(use("second"), ErrCredentialRejected) || use("third") != nil {
		t.Fatal("the overlap did not end")
	}

	// Disabling whoever rotated it revokes it, even though they are not the owner.
	if _, err := st.DisableUser(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(use("third"), ErrCredentialRejected) {
		t.Fatal("a disabled person's credential still works")
	}
	revoked := onlyEvent(t, st, audit.EventServiceCredRevoked)
	if revoked.ReasonCode != "owner_disabled" || revoked.Details["target"] != made.ID {
		t.Fatalf("%+v", revoked)
	}
	if _, err := st.RotateServiceCredential(ctx, made.ID, ServiceCredentialRotation{RotatedBy: admin.ID, Digest: serviceDigest("fourth")}); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatalf("a revoked credential was rotated: %v", err)
	}
}

func TestPostgresServiceCredentialEndsWithItsOwnerAndItsExpiry(t *testing.T) {
	st := identityTestStore(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	st.now = func() time.Time { return now }
	admin := identityTestUser(t, st, "owner", RoleAdmin)
	identityTestUser(t, st, "second", RoleAdmin)
	ctx := identityAuditContext(admin.ID)
	create := func(value string, ttl time.Duration) ServiceCredential {
		t.Helper()
		c, err := st.CreateServiceCredential(ctx, NewServiceCredential{Name: value, CreatedBy: admin.ID, ExpiresAt: now.Add(ttl),
			Permissions: []auth.Permission{auth.PermissionRead}, Digest: serviceDigest(value)})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	short := create("short", time.Hour)
	create("long", 48*time.Hour)
	now = now.Add(time.Hour)
	for range 2 {
		if _, err := st.UseServiceCredential(ctx, serviceDigest("short")); !errors.Is(err, ErrCredentialRejected) {
			t.Fatalf("expired: %v", err)
		}
		if err := st.RecordExpiredServiceCredentials(ctx); err != nil {
			t.Fatal(err)
		}
	}
	expired := onlyEvent(t, st, audit.EventServiceCredExpired)
	if expired.Details["target"] != short.ID || expired.Actor.ID != "consize" {
		t.Fatalf("%+v", expired)
	}

	if _, err := st.UpdateUserAccess(ctx, admin.ID, RoleOperator, false); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UseServiceCredential(ctx, serviceDigest("long")); !errors.Is(err, ErrCredentialRejected) {
		t.Fatalf("a demoted owner's credential works: %v", err)
	}
	list, err := st.ListServiceCredentials(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range list {
		if c.RevokedAt == nil || c.RevokedReason != "owner_lost_access" {
			t.Fatalf("%s not revoked: %+v", c.ID, c)
		}
	}
	// Getting the role back does not bring the credential back.
	if _, err := st.UpdateUserAccess(ctx, admin.ID, RoleAdmin, false); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UseServiceCredential(ctx, serviceDigest("long")); !errors.Is(err, ErrCredentialRejected) {
		t.Fatalf("a revoked credential came back: %v", err)
	}
}

// A value replaced two rotations ago is still held by whoever was given it.
func TestPostgresServiceCredentialReplacedValueEndsWithItsHolder(t *testing.T) {
	st := identityTestStore(t)
	owner := identityTestUser(t, st, "owner", RoleAdmin)
	holder := identityTestUser(t, st, "holder", RoleAdmin)
	last := identityTestUser(t, st, "last", RoleAdmin)
	ctx := identityAuditContext(owner.ID)
	made, err := st.CreateServiceCredential(ctx, NewServiceCredential{Name: "ci", CreatedBy: owner.ID, ExpiresAt: time.Now().Add(48 * time.Hour),
		Permissions: []auth.Permission{auth.PermissionRead}, Digest: serviceDigest("zero")})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ by, value string }{{holder.ID, "held"}, {last.ID, "newest"}} {
		if _, err := st.RotateServiceCredential(ctx, made.ID, ServiceCredentialRotation{RotatedBy: step.by, Digest: serviceDigest(step.value), Overlap: MaxRotationOverlap}); err != nil {
			t.Fatal(err)
		}
	}
	if active, err := st.ServiceCredentialActive(ctx, made.ID); err != nil || !active {
		t.Fatalf("%t %v", active, err)
	}
	if _, err := st.DisableUser(ctx, holder.ID); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"held", "newest"} {
		if _, err := st.UseServiceCredential(ctx, serviceDigest(value)); !errors.Is(err, ErrCredentialRejected) {
			t.Errorf("%s: %v", value, err)
		}
	}
	if active, err := st.ServiceCredentialActive(ctx, made.ID); err != nil || active {
		t.Fatalf("%t %v", active, err)
	}
}

// What a credential does is attributed to it, even where the producer only has
// its ID and assumes a person.
func TestPostgresServiceCredentialEventsAreNotAttributedToAPerson(t *testing.T) {
	st := identityTestStore(t)
	owner := identityTestUser(t, st, "owner", RoleAdmin)
	made, err := st.CreateServiceCredential(identityAuditContext(owner.ID), NewServiceCredential{Name: "ci", CreatedBy: owner.ID, ExpiresAt: time.Now().Add(time.Hour),
		Permissions: []auth.Permission{auth.PermissionRead}, Digest: serviceDigest("v")})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := audit.NewWriter(st).Append(context.Background(), audit.Input{
		Type: "action.completed", Family: audit.FamilyAction, Kind: audit.KindOutcome, Actor: audit.Actor{Type: "user", ID: made.ID},
		Source: "api", CorrelationID: "c", Result: audit.ResultSucceeded, Severity: audit.SeverityInfo,
		Visibility: audit.VisibilitySummary, ReasonCode: "action_complete", Summary: "done",
	})
	if err != nil || stored.Actor.Type != audit.ActorServiceCredential || stored.Actor.Display != "ci (owner: owner)" {
		t.Fatalf("%+v %v", stored.Actor, err)
	}
}

// exerciseServiceCredentialEvents writes each event the guide says the identity
// store emits for service credentials.
func exerciseServiceCredentialEvents(t *testing.T, st *Postgres) {
	t.Helper()
	owner := identityTestUser(t, st, "credowner", RoleAdmin)
	ctx := identityAuditContext(owner.ID)
	create := func(value string) ServiceCredential {
		t.Helper()
		c, err := st.CreateServiceCredential(ctx, NewServiceCredential{Name: value, CreatedBy: owner.ID, ExpiresAt: time.Now().Add(time.Hour),
			Permissions: []auth.Permission{auth.PermissionRead}, Digest: serviceDigest(value)})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	made := create("events")
	if _, err := st.UseServiceCredential(ctx, serviceDigest("events")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RotateServiceCredential(ctx, made.ID, ServiceCredentialRotation{RotatedBy: owner.ID, Digest: serviceDigest("events2")}); err != nil {
		t.Fatal(err)
	}
	if err := st.RevokeServiceCredential(ctx, made.ID); err != nil {
		t.Fatal(err)
	}
	create("lapsing")
	clock := st.now
	st.now = func() time.Time { return clock().Add(2 * time.Hour) }
	defer func() { st.now = clock }()
	if err := st.RecordExpiredServiceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
}
