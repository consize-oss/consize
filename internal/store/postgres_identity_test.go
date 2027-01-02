package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

const fixturePasswordHash = "$argon2id$v=19$example$c29tZXNhbHRzb21l$aGFzaGhhc2hoYXNoaGFzaGhhc2g"

func fixtureHash(fill byte) []byte { return bytes.Repeat([]byte{fill}, 32) }

func identityTestKey(id string, fill byte) SecretKey {
	return SecretKey{ID: id, Key: bytes.Repeat([]byte{fill}, 32)}
}

func identityTestStore(t *testing.T) *Postgres {
	t.Helper()
	st, err := OpenPostgres(context.Background(), postgresTestURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ring, err := NewKeyring(identityTestKey("k1", 1))
	if err != nil {
		t.Fatal(err)
	}
	st.SetIdentityKeyring(ring)
	return st
}

func identityTestUser(t *testing.T, st *Postgres, name, role string) User {
	t.Helper()
	user, err := st.CreateUser(context.Background(), NewUser{Username: name, Email: name + "@example.com", Role: role, CanApprove: role == RoleAdmin})
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	return user
}

func identityTestToken(t *testing.T, st *Postgres, purpose, userID string, ttl time.Duration) ([]byte, string) {
	t.Helper()
	secret, hash, err := NewOneTimeSecret()
	if err != nil {
		t.Fatal(err)
	}
	token, err := st.CreateOneTimeToken(context.Background(), NewOneTimeToken{Purpose: purpose, Hash: hash, UserID: userID, ExpiresAt: st.now().Add(ttl)})
	if err != nil {
		t.Fatalf("create %s token: %v", purpose, err)
	}
	return hash, secret + ":" + token.ID
}

// runTogether starts n goroutines at the same moment and returns their errors.
func runTogether(n int, fn func(i int) error) []error {
	start := make(chan struct{})
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = fn(i)
		}(i)
	}
	close(start)
	wg.Wait()
	return errs
}

func countErrors(errs []error) (ok int, byError map[error]int) {
	byError = map[error]int{}
	for _, err := range errs {
		if err == nil {
			ok++
			continue
		}
		var fault *identityFault
		if errors.As(err, &fault) {
			byError[fault]++
		} else {
			byError[errors.New(err.Error())]++
		}
	}
	return ok, byError
}

func TestPostgresIdentityMigrationFreshAndUpgradeFromCurrentSchema(t *testing.T) {
	ctx := context.Background()
	databaseURL := postgresTestURL(t)
	migrations, err := loadPostgresMigrations()
	if err != nil {
		t.Fatal(err)
	}
	identityIndex := -1
	for i, m := range migrations {
		if m.Name == "011_identity.sql" {
			identityIndex = i
		}
	}
	if identityIndex < 1 {
		t.Fatalf("identity migration not found: index %d of %d", identityIndex, len(migrations))
	}
	// Build the schema exactly as it was before the identity migration, with data in it.
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `CREATE TABLE schema_migrations(version integer PRIMARY KEY,name text NOT NULL,checksum text NOT NULL,applied_at timestamptz NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:identityIndex] {
		if _, err := conn.Exec(ctx, m.SQL, pgx.QueryExecModeSimpleProtocol); err != nil {
			t.Fatalf("apply %s: %v", m.Name, err)
		}
		if _, err := conn.Exec(ctx, `INSERT INTO schema_migrations VALUES($1,$2,$3,now())`, m.Version, m.Name, m.Checksum); err != nil {
			t.Fatal(err)
		}
	}
	res, err := completeResource("identity-upgrade-resource").Normalize(time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(res)
	if _, err := conn.Exec(ctx, `INSERT INTO resources(id,provider,account_id,region,provider_resource_id,payload,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$7)`, res.ID, res.Provider, res.Account, res.Region, res.ProviderResourceID, payload, res.CreatedAt); err != nil {
		t.Fatal(err)
	}
	conn.Close(ctx)
	st, err := OpenPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.GetResource(ctx, res.ID); err != nil {
		t.Fatalf("resource lost during the identity migration: %v", err)
	}
	if st.diagnostics.MigrationStatus != MigrationApplied || len(st.diagnostics.Migrations) != len(migrations)-identityIndex || st.diagnostics.Migrations[0].Name != "011_identity.sql" {
		t.Fatalf("diagnostics = %+v", st.diagnostics)
	}
	instance, err := st.GetIdentityInstance(ctx)
	if err != nil || instance.SetupCompletedAt != nil || !instance.LocalSignInEnabled {
		t.Fatalf("a migrated database must start with setup open and local sign-in on: %+v %v", instance, err)
	}
	counts := st.StorageDiagnostics(ctx).EntityCounts
	for _, name := range []string{"users", "sessions", "mfa_factors", "invitations"} {
		if value, ok := counts[name]; !ok || value != 0 {
			t.Fatalf("storage status omits %s: %v", name, counts)
		}
	}
	if counts["resources"] != 1 {
		t.Fatalf("existing data changed: %v", counts)
	}
}

func TestPostgresIdentityUsernameAndEmailAreUniqueAfterNormalization(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	first, err := st.CreateUser(ctx, NewUser{Username: "Alice", Email: "Alice@Example.com", Role: RoleViewer})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, username, email string }{
		{"same username, different case", "ALICE", "other@example.com"},
		{"full-width username", "ａｌｉｃｅ", "other@example.com"},
		{"same email, different case", "bob", "ALICE@EXAMPLE.COM"},
		{"full-width email", "bob", "ａｌｉｃｅ@ｅｘａｍｐｌｅ．ｃｏｍ"},
	} {
		_, err := st.CreateUser(ctx, NewUser{Username: tc.username, Email: tc.email, Role: RoleViewer})
		if !errors.Is(err, ErrIdentifierTaken) {
			t.Errorf("%s: error = %v, want ErrIdentifierTaken", tc.name, err)
		}
	}
	if _, err := st.CreateUser(ctx, NewUser{Username: "alice@example.com", Email: "x@example.com", Role: RoleViewer}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("a username shaped like an email was accepted: %v", err)
	}
	if _, err := st.CreateUser(ctx, NewUser{Username: "аlice", Email: "y@example.com", Role: RoleViewer}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("a Cyrillic look-alike username was accepted: %v", err)
	}
	// The same rules hold for code that bypasses the store: the database refuses it.
	if _, err := st.pool.Exec(ctx, `INSERT INTO users (username, username_normalized, email, email_normalized, role, created_at, updated_at) VALUES ('Mallory','alice','m@example.com','m@example.com','viewer',now(),now())`); err == nil {
		t.Fatal("the database accepted a duplicate normalized username")
	}
	if _, err := st.pool.Exec(ctx, `INSERT INTO users (username, username_normalized, email, email_normalized, role, created_at, updated_at) VALUES ('alice@example.com','alice@example.com','m@example.com','m@example.com','viewer',now(),now())`); err == nil {
		t.Fatal("the database accepted a username shaped like an email address")
	}
	if _, err := st.pool.Exec(ctx, `INSERT INTO users (username, username_normalized, email, email_normalized, role, created_at, updated_at) VALUES ('mallory','mallory','alice@example.com','alice@example.com','viewer',now(),now())`); err == nil {
		t.Fatal("the database accepted a duplicate normalized email")
	}
	found, err := st.FindUser(ctx, "ＡＬＩＣＥ@EXAMPLE.com")
	if err != nil || found.ID != first.ID {
		t.Fatalf("lookup by a differently written email: %v %v", found.ID, err)
	}
	if found, err = st.FindUser(ctx, "  alice "); err != nil || found.ID != first.ID {
		t.Fatalf("lookup by username: %v", err)
	}
	if _, err := st.FindUser(ctx, "nobody"); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatalf("lookup of an unknown person: %v", err)
	}
	// Users are disabled, never deleted.
	if _, err := st.pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, first.ID); err == nil {
		t.Fatal("a user row was deleted")
	}
}

func TestPostgresIdentityExternalIdentityIsKeyedByIssuerAndSubject(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	a, b := identityTestUser(t, st, "alice", RoleViewer), identityTestUser(t, st, "bobby", RoleViewer)
	if _, err := st.LinkExternalIdentity(ctx, "https://idp.example.com", "sub-1", a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.LinkExternalIdentity(ctx, "https://idp.example.com", "sub-1", b.ID); !errors.Is(err, ErrExternalIdentityLinked) {
		t.Fatalf("one subject was linked to two people: %v", err)
	}
	if _, err := st.LinkExternalIdentity(ctx, "https://other.example.com", "sub-1", b.ID); err != nil {
		t.Fatalf("the same subject under another issuer is a different identity: %v", err)
	}
	got, err := st.FindExternalIdentity(ctx, "https://idp.example.com", "sub-1")
	if err != nil || got.UserID != a.ID {
		t.Fatalf("find: %+v %v", got, err)
	}
	// The email address is not a key: a matching address finds nothing.
	if _, err := st.FindExternalIdentity(ctx, "https://idp.example.com", "alice@example.com"); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatalf("an external identity was found by email: %v", err)
	}
	if _, err := st.LinkExternalIdentity(ctx, "", "sub", a.ID); !errors.Is(err, ErrInvalidIdentityInput) {
		t.Fatalf("an empty issuer was accepted: %v", err)
	}
}

func TestPostgresIdentityOneTimeTokenIsConsumedExactlyOnce(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	user := identityTestUser(t, st, "alice", RoleAdmin)
	hash, _ := identityTestToken(t, st, PurposeReset, user.ID, time.Hour)
	results := runTogether(24, func(int) error {
		_, err := st.ConsumeOneTimeToken(ctx, PurposeReset, hash)
		return err
	})
	ok, failures := countErrors(results)
	if ok != 1 || failures[ErrSingleUseInvalid] != 23 {
		t.Fatalf("24 simultaneous uses gave %d successes and %v", ok, failures)
	}
	// Wrong purpose, unknown, malformed, expired and revoked tokens all fail the same way.
	other, _ := identityTestToken(t, st, PurposeEmailVerification, user.ID, time.Hour)
	if _, err := st.ConsumeOneTimeToken(ctx, PurposeReset, other); !errors.Is(err, ErrSingleUseInvalid) {
		t.Fatalf("a token was accepted for the wrong purpose: %v", err)
	}
	if _, err := st.ConsumeOneTimeToken(ctx, PurposeEmailVerification, []byte("short")); !errors.Is(err, ErrSingleUseInvalid) {
		t.Fatalf("a malformed token was accepted: %v", err)
	}
	expiring, _ := identityTestToken(t, st, PurposeEmailVerification, user.ID, time.Minute)
	st.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if _, err := st.ConsumeOneTimeToken(ctx, PurposeEmailVerification, expiring); !errors.Is(err, ErrSingleUseInvalid) {
		t.Fatalf("an expired token was accepted: %v", err)
	}
	st.now = time.Now
	if _, err := st.ConsumeOneTimeToken(ctx, PurposeEmailVerification, other); err != nil {
		t.Fatalf("a valid token was refused: %v", err)
	}
	if _, err := st.CreateOneTimeToken(ctx, NewOneTimeToken{Purpose: PurposeReset, Hash: other, ExpiresAt: time.Now().Add(time.Hour)}); !errors.Is(err, ErrInvalidIdentityInput) {
		t.Fatalf("a reset token without a user was accepted: %v", err)
	}
	if _, err := st.CreateOneTimeToken(ctx, NewOneTimeToken{Purpose: PurposeSetup, Hash: []byte("plaintext token"), ExpiresAt: time.Now().Add(time.Hour)}); !errors.Is(err, ErrInvalidCredential) {
		t.Fatalf("a plaintext token was stored: %v", err)
	}
}

func TestPostgresIdentityFirstAdministratorIsAtomicWithTheSetupToken(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	fixtureSetupHash, _ := identityTestToken(t, st, PurposeSetup, "", time.Hour)
	// A failure after the token is consumed must put the token back: the
	// username collides with an existing account.
	identityTestUser(t, st, "taken", RoleViewer)
	_, err := st.CreateFirstAdministrator(ctx, FirstAdministrator{SetupTokenHash: fixtureSetupHash, Username: "taken", Email: "root@example.com", PasswordHash: fixturePasswordHash})
	if !errors.Is(err, ErrIdentifierTaken) {
		t.Fatalf("collision: %v", err)
	}
	instance, _ := st.GetIdentityInstance(ctx)
	if instance.SetupCompletedAt != nil {
		t.Fatal("setup was marked complete by a failed attempt")
	}
	// Eight people race with the same token: exactly one becomes the administrator.
	results := runTogether(8, func(i int) error {
		_, err := st.CreateFirstAdministrator(ctx, FirstAdministrator{SetupTokenHash: fixtureSetupHash, Username: "root" + string(rune('a'+i)), Email: "root" + string(rune('a'+i)) + "@example.com", PasswordHash: fixturePasswordHash})
		return err
	})
	ok, failures := countErrors(results)
	if ok != 1 {
		t.Fatalf("%d first administrators were created: %v", ok, failures)
	}
	for err := range failures {
		if !errors.Is(err, ErrSetupCompleted) && !errors.Is(err, ErrSingleUseInvalid) {
			t.Fatalf("unexpected loser error: %v", err)
		}
	}
	var admins int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE role = 'admin'`).Scan(&admins); err != nil || admins != 1 {
		t.Fatalf("administrators = %d, %v", admins, err)
	}
	var hasPassword bool
	if err := st.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM password_credentials p JOIN users u ON u.id = p.user_id WHERE u.role = 'admin')`).Scan(&hasPassword); err != nil || !hasPassword {
		t.Fatal("the first administrator has no password credential")
	}
	instance, _ = st.GetIdentityInstance(ctx)
	if instance.SetupCompletedAt == nil {
		t.Fatal("setup was not marked complete")
	}
	// Setup can never be reopened, with a new token or by editing the row.
	if _, err := st.CreateOneTimeToken(ctx, NewOneTimeToken{Purpose: PurposeSetup, Hash: fixtureSetupHash, ExpiresAt: time.Now().Add(time.Hour)}); !errors.Is(err, ErrSetupCompleted) {
		t.Fatalf("a setup token was issued after setup: %v", err)
	}
	if _, err := st.pool.Exec(ctx, `UPDATE identity_instance SET setup_completed_at = NULL`); err == nil {
		t.Fatal("setup was reopened by editing the instance row")
	}
}

func TestPostgresIdentityLiveSetupTokenIsUnique(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	first, _ := identityTestToken(t, st, PurposeSetup, "", time.Hour)
	second, _ := identityTestToken(t, st, PurposeSetup, "", time.Hour)
	if _, err := st.CreateFirstAdministrator(ctx, FirstAdministrator{SetupTokenHash: first, Username: "rootone", Email: "r@example.com", PasswordHash: fixturePasswordHash}); !errors.Is(err, ErrSingleUseInvalid) {
		t.Fatalf("a replaced setup token still works: %v", err)
	}
	if _, err := st.CreateFirstAdministrator(ctx, FirstAdministrator{SetupTokenHash: second, Username: "rootone", Email: "r@example.com", PasswordHash: fixturePasswordHash}); err != nil {
		t.Fatalf("the current setup token was refused: %v", err)
	}
}

func TestPostgresIdentityLastActiveAdministratorSurvivesConcurrentChanges(t *testing.T) {
	ctx := context.Background()
	for round, demote := range []func(st *Postgres, id string) error{
		func(st *Postgres, id string) error {
			_, err := st.UpdateUserAccess(ctx, id, RoleViewer, false)
			return err
		},
		func(st *Postgres, id string) error { _, err := st.DisableUser(ctx, id); return err },
		func(st *Postgres, id string) error {
			_, err := st.pool.Exec(ctx, `UPDATE users SET role = 'operator' WHERE id = $1`, id)
			return identityFailure("test", err)
		},
	} {
		for attempt := 0; attempt < 6; attempt++ {
			st := identityTestStore(t)
			a, b := identityTestUser(t, st, "admina", RoleAdmin), identityTestUser(t, st, "adminb", RoleAdmin)
			ids := []string{a.ID, b.ID}
			results := runTogether(2, func(i int) error { return demote(st, ids[i]) })
			ok, failures := countErrors(results)
			if ok != 1 || failures[ErrLastAdministrator] != 1 {
				t.Fatalf("round %d attempt %d: %d succeeded, failures %v", round, attempt, ok, failures)
			}
			var active int
			if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE role = 'admin' AND status = 'active'`).Scan(&active); err != nil || active != 1 {
				t.Fatalf("round %d attempt %d: %d active administrators remain, %v", round, attempt, active, err)
			}
		}
	}
	st := identityTestStore(t)
	sole := identityTestUser(t, st, "sole", RoleAdmin)
	if _, err := st.DisableUser(ctx, sole.ID); !errors.Is(err, ErrLastAdministrator) {
		t.Fatalf("the only administrator was disabled: %v", err)
	}
	if _, err := st.UpdateUserAccess(ctx, sole.ID, RoleOperator, false); !errors.Is(err, ErrLastAdministrator) {
		t.Fatalf("the only administrator was demoted: %v", err)
	}
	// One statement that touches every administrator is judged on its result.
	second := identityTestUser(t, st, "second", RoleAdmin)
	if _, err := st.pool.Exec(ctx, `UPDATE users SET status = 'disabled', disabled_at = now() WHERE role = 'admin'`); err == nil {
		t.Fatal("a single statement disabled every administrator")
	}
	// An administrator who is already disabled does not count as a replacement.
	if _, err := st.DisableUser(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DisableUser(ctx, sole.ID); !errors.Is(err, ErrLastAdministrator) {
		t.Fatalf("a disabled administrator counted as a replacement: %v", err)
	}
	// Promotion is never blocked, and a demoted account can be demoted again once another exists.
	viewer := identityTestUser(t, st, "viewer", RoleViewer)
	if _, err := st.UpdateUserAccess(ctx, viewer.ID, RoleAdmin, true); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DisableUser(ctx, sole.ID); err != nil {
		t.Fatalf("an administrator could not be disabled although another is active: %v", err)
	}
}

func TestPostgresIdentityTOTPSecretIsSealedAndKeyFailuresAreClear(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	user := identityTestUser(t, st, "alice", RoleAdmin)
	secret := []byte("JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP")
	factor, err := st.AddTOTPFactor(ctx, user.ID, "phone", secret)
	if err != nil {
		t.Fatal(err)
	}
	var stored []byte
	var keyID string
	if err := st.pool.QueryRow(ctx, `SELECT sealed_secret, secret_key_id FROM mfa_factors WHERE id = $1`, factor.ID).Scan(&stored, &keyID); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stored, secret) || keyID != "k1" {
		t.Fatalf("the TOTP secret is stored in the clear or the key id is %q", keyID)
	}
	if got, err := st.OpenTOTPSecret(ctx, factor.ID); err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("open: %v", err)
	}
	// A secret copied onto another account's factor does not open.
	other := identityTestUser(t, st, "bobby", RoleViewer)
	thief, err := st.AddTOTPFactor(ctx, other.ID, "phone", []byte("another secret value"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `UPDATE mfa_factors SET sealed_secret = $2 WHERE id = $1`, thief.ID, stored); err != nil {
		t.Fatal(err)
	}
	if _, err := st.OpenTOTPSecret(ctx, thief.ID); !errors.Is(err, ErrKeyWrong) {
		t.Fatalf("a moved secret opened: %v", err)
	}
	// The database refuses a TOTP factor that is not sealed.
	if _, err := st.pool.Exec(ctx, `INSERT INTO mfa_factors (id, user_id, type, sealed_secret, secret_key_id, created_at) VALUES (gen_random_uuid(), $1, 'totp', 'JBSWY3DPEHPK3PXP', 'k1', now())`, user.ID); err == nil {
		t.Fatal("the database accepted an unsealed-looking TOTP secret")
	}
	wrong, _ := NewKeyring(identityTestKey("k1", 9))
	st.SetIdentityKeyring(wrong)
	if _, err := st.OpenTOTPSecret(ctx, factor.ID); !errors.Is(err, ErrKeyWrong) {
		t.Fatalf("wrong key: %v", err)
	}
	unknown, _ := NewKeyring(identityTestKey("k2", 1))
	st.SetIdentityKeyring(unknown)
	if _, err := st.OpenTOTPSecret(ctx, factor.ID); !errors.Is(err, ErrKeyUnknown) {
		t.Fatalf("unknown key id: %v", err)
	}
	st.SetIdentityKeyring(nil)
	if _, err := st.OpenTOTPSecret(ctx, factor.ID); !errors.Is(err, ErrKeyMissing) {
		t.Fatalf("missing key: %v", err)
	}
	if _, err := st.AddTOTPFactor(ctx, user.ID, "phone", secret); !errors.Is(err, ErrKeyMissing) {
		t.Fatalf("a secret was stored without a key: %v", err)
	}
}

func TestPostgresIdentitySecretKeyRotation(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	user := identityTestUser(t, st, "alice", RoleAdmin)
	secrets := [][]byte{[]byte("first secret value"), []byte("second secret value")}
	var ids []string
	for _, s := range secrets {
		factor, err := st.AddTOTPFactor(ctx, user.ID, "phone", s)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, factor.ID)
	}
	// Rotation needs the old key to read and the new key to write.
	onlyNew, _ := NewKeyring(identityTestKey("k2", 2))
	st.SetIdentityKeyring(onlyNew)
	if _, err := st.RotateSecretKey(ctx); !errors.Is(err, ErrKeyUnknown) {
		t.Fatalf("rotation without the old key: %v", err)
	}
	var stillOld int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM mfa_factors WHERE secret_key_id = 'k1'`).Scan(&stillOld); err != nil || stillOld != 2 {
		t.Fatalf("a failed rotation changed rows: %d %v", stillOld, err)
	}
	both, _ := NewKeyring(identityTestKey("k2", 2), identityTestKey("k1", 1))
	st.SetIdentityKeyring(both)
	n, err := st.RotateSecretKey(ctx)
	if err != nil || n != 2 {
		t.Fatalf("rotation: %d %v", n, err)
	}
	if n, err = st.RotateSecretKey(ctx); err != nil || n != 0 {
		t.Fatalf("a second rotation should find nothing to do: %d %v", n, err)
	}
	// With the old key removed, every secret still opens.
	st.SetIdentityKeyring(onlyNew)
	for i, id := range ids {
		if got, err := st.OpenTOTPSecret(ctx, id); err != nil || !bytes.Equal(got, secrets[i]) {
			t.Fatalf("secret %d after rotation: %v", i, err)
		}
	}
}

func TestPostgresIdentityRefusesPlaintextCredentials(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	user := identityTestUser(t, st, "alice", RoleAdmin)
	for _, plain := range []string{"hunter2", "correct horse battery staple", ""} {
		if err := st.SetPasswordHash(ctx, user.ID, plain); !errors.Is(err, ErrInvalidCredential) {
			t.Errorf("password %q: %v", plain, err)
		}
	}
	if err := st.SetPasswordHash(ctx, user.ID, fixturePasswordHash); err != nil {
		t.Fatal(err)
	}
	// The same refusal comes from the database for code that skips the store.
	if _, err := st.pool.Exec(ctx, `UPDATE password_credentials SET hash = 'hunter2' WHERE user_id = $1`, user.ID); err == nil {
		t.Fatal("the database accepted a plaintext password")
	}
	if _, err := st.pool.Exec(ctx, `INSERT INTO auth_sessions (token_hash, user_id, auth_method, mfa_state, created_at, last_seen_at, idle_expires_at, absolute_expires_at) VALUES ('\x6162', $1, 'password', 'verified', now(), now(), now() + interval '1 hour', now() + interval '2 hours')`, user.ID); err == nil {
		t.Fatal("the database accepted a session token that is not a 32-byte hash")
	}
	if _, err := st.ReplaceRecoveryCodes(ctx, user.ID, []RecoveryCodeHash{{Salt: []byte("short"), Hash: bytes.Repeat([]byte{1}, 32)}}); !errors.Is(err, ErrInvalidCredential) {
		t.Fatalf("an unsalted recovery code was accepted: %v", err)
	}
	if _, err := st.ReplaceRecoveryCodes(ctx, user.ID, []RecoveryCodeHash{{Salt: bytes.Repeat([]byte{1}, 16), Hash: []byte("ABCD-EFGH-IJKL")}}); !errors.Is(err, ErrInvalidCredential) {
		t.Fatalf("a plaintext recovery code was accepted: %v", err)
	}
	cred, err := st.GetPasswordCredential(ctx, user.ID)
	if err != nil || cred.Hash != fixturePasswordHash {
		t.Fatalf("credential: %v", err)
	}
	encoded, _ := json.Marshal(cred)
	if strings.Contains(string(encoded), "argon2id") {
		t.Fatalf("a password hash is serialized: %s", encoded)
	}
}

func TestPostgresIdentityRecoveryCodesAreSingleUseAndReplaceable(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	user := identityTestUser(t, st, "alice", RoleAdmin)
	makeSet := func(n int, fill byte) []RecoveryCodeHash {
		var set []RecoveryCodeHash
		for i := 0; i < n; i++ {
			set = append(set, RecoveryCodeHash{Salt: bytes.Repeat([]byte{fill}, 16), Hash: bytes.Repeat([]byte{fill + byte(i)}, 32)})
		}
		return set
	}
	first, err := st.ReplaceRecoveryCodes(ctx, user.ID, makeSet(10, 1))
	if err != nil {
		t.Fatal(err)
	}
	codes, err := st.ListUnusedRecoveryCodes(ctx, user.ID)
	if err != nil || len(codes) != 10 || codes[0].SetID != first {
		t.Fatalf("codes: %d %v", len(codes), err)
	}
	results := runTogether(12, func(int) error { return st.UseRecoveryCode(ctx, codes[0].ID) })
	ok, failures := countErrors(results)
	if ok != 1 || failures[ErrRecoveryCodeUsed] != 11 {
		t.Fatalf("12 simultaneous uses of one code gave %d successes and %v", ok, failures)
	}
	second, err := st.ReplaceRecoveryCodes(ctx, user.ID, makeSet(10, 50))
	if err != nil || second == first {
		t.Fatalf("replace: %v", err)
	}
	codes, _ = st.ListUnusedRecoveryCodes(ctx, user.ID)
	if len(codes) != 10 {
		t.Fatalf("after replacing, %d codes are usable", len(codes))
	}
	for _, code := range codes {
		if code.SetID != second {
			t.Fatal("a code from the replaced set is still usable")
		}
	}
}

func TestPostgresIdentityPasskeyCounterMustIncrease(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	user := identityTestUser(t, st, "alice", RoleAdmin)
	factor, err := st.AddPasskeyFactor(ctx, user.ID, "laptop", []byte("credential-id"), []byte("public-key"), 5)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddPasskeyFactor(ctx, user.ID, "again", []byte("credential-id"), []byte("public-key"), 0); !errors.Is(err, ErrPasskeyRegistered) {
		t.Fatalf("a credential id was registered twice: %v", err)
	}
	up, down := uint32(9), uint32(9)
	if _, err := st.RecordMFAFactorUse(ctx, factor.ID, &up); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordMFAFactorUse(ctx, factor.ID, &down); !errors.Is(err, ErrPasskeyCounter) {
		t.Fatalf("a repeated counter was accepted: %v", err)
	}
	confirmed, err := st.ConfirmMFAFactor(ctx, factor.ID)
	if err != nil || confirmed.ConfirmedAt == nil || confirmed.SignCount != 9 {
		t.Fatalf("confirm: %+v %v", confirmed, err)
	}
}

func TestPostgresIdentitySessionsExpireAndRevoke(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	user := identityTestUser(t, st, "alice", RoleAdmin)
	identityTestUser(t, st, "backup", RoleAdmin)
	base := time.Now()
	st.now = func() time.Time { return base }
	_, hash, _ := NewOneTimeSecret()
	session, err := st.CreateSession(ctx, NewSession{TokenHash: hash, UserID: user.ID, AuthMethod: AuthLocal, MFAState: MFAPending, IdleExpiresAt: base.Add(time.Hour), AbsoluteExpiresAt: base.Add(12 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	got, err := st.GetSessionByTokenHash(ctx, hash)
	if err != nil || got.ID != session.ID || got.LastStrongAuthAt != nil {
		t.Fatalf("get: %+v %v", got, err)
	}
	upgraded, err := st.UpdateSessionAuth(ctx, session.ID, MFAVerified, true)
	if err != nil || upgraded.MFAState != MFAVerified || upgraded.LastStrongAuthAt == nil {
		t.Fatalf("mfa upgrade: %+v %v", upgraded, err)
	}
	// Activity extends the idle expiry but never past the absolute limit.
	st.now = func() time.Time { return base.Add(50 * time.Minute) }
	touched, err := st.TouchSession(ctx, session.ID, base.Add(11*time.Hour+50*time.Minute+30*time.Minute))
	if err != nil || !touched.IdleExpiresAt.Equal(session.AbsoluteExpiresAt) {
		t.Fatalf("touch: %+v %v", touched, err)
	}
	st.now = func() time.Time { return base.Add(13 * time.Hour) }
	if _, err := st.GetSessionByTokenHash(ctx, hash); !errors.Is(err, ErrSessionInactive) {
		t.Fatalf("an expired session was returned: %v", err)
	}
	if _, err := st.TouchSession(ctx, session.ID, base.Add(14*time.Hour)); !errors.Is(err, ErrSessionInactive) {
		t.Fatalf("an expired session was extended: %v", err)
	}
	st.now = func() time.Time { return base }
	if _, err := st.GetSessionByTokenHash(ctx, []byte("short")); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatalf("malformed token: %v", err)
	}
	if err := st.RevokeSession(ctx, session.ID, "sign_out"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetSessionByTokenHash(ctx, hash); !errors.Is(err, ErrSessionInactive) {
		t.Fatalf("a revoked session was returned: %v", err)
	}
	// Disabling a person revokes their sessions and stops new ones.
	other := identityTestUser(t, st, "bobby", RoleOperator)
	_, fixtureOtherHash, _ := NewOneTimeSecret()
	if _, err := st.CreateSession(ctx, NewSession{TokenHash: fixtureOtherHash, UserID: other.ID, AuthMethod: AuthOIDC, MFAState: MFANotRequired, IdleExpiresAt: base.Add(time.Hour), AbsoluteExpiresAt: base.Add(2 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DisableUser(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetSessionByTokenHash(ctx, fixtureOtherHash); !errors.Is(err, ErrSessionInactive) {
		t.Fatalf("a disabled person's session survived: %v", err)
	}
	_, fixtureFreshHash, _ := NewOneTimeSecret()
	if _, err := st.CreateSession(ctx, NewSession{TokenHash: fixtureFreshHash, UserID: other.ID, AuthMethod: AuthLocal, MFAState: MFANotRequired, IdleExpiresAt: base.Add(time.Hour), AbsoluteExpiresAt: base.Add(2 * time.Hour)}); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatalf("a disabled person started a session: %v", err)
	}
	if _, err := st.CreateSession(ctx, NewSession{TokenHash: fixtureFreshHash, UserID: user.ID, AuthMethod: AuthLocal, MFAState: MFANotRequired, IdleExpiresAt: base.Add(3 * time.Hour), AbsoluteExpiresAt: base.Add(2 * time.Hour)}); !errors.Is(err, ErrInvalidIdentityInput) {
		t.Fatalf("an idle expiry after the absolute expiry was accepted: %v", err)
	}
}

func TestPostgresIdentityInvitationsKeepTheAddressUnverified(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	admin := identityTestUser(t, st, "admin1", RoleAdmin)
	_, hash, _ := NewOneTimeSecret()
	invitation, err := st.CreateInvitation(ctx, NewInvitation{Email: "New.Person@Example.com", Role: RoleOperator, InvitedBy: admin.ID, TokenHash: hash, ExpiresAt: time.Now().Add(24 * time.Hour)})
	if err != nil || invitation.Status != InvitationPending {
		t.Fatalf("create: %+v %v", invitation, err)
	}
	if _, err := st.CreateInvitation(ctx, NewInvitation{Email: "admin1@example.com", Role: RoleViewer, InvitedBy: admin.ID, TokenHash: fixtureHash(7), ExpiresAt: time.Now().Add(time.Hour)}); !errors.Is(err, ErrIdentifierTaken) {
		t.Fatalf("an existing person was invited: %v", err)
	}
	// Eight people race to accept one link: one account is created.
	results := runTogether(8, func(i int) error {
		_, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: hash, Username: "newbie" + string(rune('a'+i)), PasswordHash: fixturePasswordHash})
		return err
	})
	ok, failures := countErrors(results)
	if ok != 1 || failures[ErrInvitationUsed] != 7 {
		t.Fatalf("accepting gave %d successes and %v", ok, failures)
	}
	user, err := st.FindUser(ctx, "new.person@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if user.Role != RoleOperator || user.EmailVerifiedAt != nil {
		t.Fatalf("a link delivered by hand verified the address or changed the role: %+v", user)
	}
	accepted, err := st.GetInvitation(ctx, invitation.ID)
	if err != nil || accepted.Status != InvitationAccepted || accepted.AcceptedUserID != user.ID {
		t.Fatalf("invitation after accept: %+v %v", accepted, err)
	}
	if _, err := st.GetPasswordCredential(ctx, user.ID); err != nil {
		t.Fatalf("the invited account has no password: %v", err)
	}
	// A second invitation for a live one is refused; sending it again replaces the link.
	_, h1, _ := NewOneTimeSecret()
	_, h2, _ := NewOneTimeSecret()
	first, err := st.CreateInvitation(ctx, NewInvitation{Email: "later@example.com", Role: RoleViewer, InvitedBy: admin.ID, TokenHash: h1, ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateInvitation(ctx, NewInvitation{Email: "LATER@example.com", Role: RoleViewer, InvitedBy: admin.ID, TokenHash: fixtureHash(8), ExpiresAt: time.Now().Add(time.Hour)}); !errors.Is(err, ErrInvitationPending) {
		t.Fatalf("a second live invitation for one address: %v", err)
	}
	if _, err := st.ResendInvitation(ctx, ResendInvitation{ID: first.ID, TokenHash: h2, ExpiresAt: time.Now().Add(time.Hour), Delivery: DeliveryNotConfigured}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: h1, Username: "later1", PasswordHash: fixturePasswordHash}); !errors.Is(err, ErrInvitationCancelled) {
		t.Fatalf("a superseded invitation link still works: %v", err)
	}
	// An SSO invitation links the external identity in the same step.
	sso, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: h2, Username: "later2", External: &ExternalIdentityInput{Issuer: "https://idp.example.com", Subject: "sub-77", Email: "later@example.com", EmailVerified: true}})
	if err != nil {
		t.Fatal(err)
	}
	if linked, err := st.FindExternalIdentity(ctx, "https://idp.example.com", "sub-77"); err != nil || linked.UserID != sso.ID {
		t.Fatalf("external identity: %+v %v", linked, err)
	}
	if _, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: h2, Username: "later3", PasswordHash: fixturePasswordHash, External: &ExternalIdentityInput{Issuer: "i", Subject: "s"}}); !errors.Is(err, ErrInvalidIdentityInput) {
		t.Fatalf("a password and an external identity together were accepted: %v", err)
	}
	// A revoked invitation cannot be accepted, and a failed accept does not burn the link.
	_, h3, _ := NewOneTimeSecret()
	pending, err := st.CreateInvitation(ctx, NewInvitation{Email: "third@example.com", Role: RoleViewer, InvitedBy: admin.ID, TokenHash: h3, ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: h3, Username: "admin1", PasswordHash: fixturePasswordHash}); !errors.Is(err, ErrIdentifierTaken) {
		t.Fatalf("a taken username: %v", err)
	}
	if _, err := st.RevokeInvitation(ctx, pending.ID); err != nil {
		t.Fatalf("the link was burned by the failed accept, so revoking found nothing: %v", err)
	}
	if _, err := st.AcceptInvitation(ctx, AcceptInvitationInput{TokenHash: h3, Username: "third1", PasswordHash: fixturePasswordHash}); !errors.Is(err, ErrInvitationCancelled) {
		t.Fatalf("a revoked invitation was accepted: %v", err)
	}
	if _, err := st.RevokeInvitation(ctx, first.ID); !errors.Is(err, ErrInvitationUnavailable) {
		t.Fatalf("an accepted invitation was revoked: %v", err)
	}
}

func TestPostgresIdentityLocalSignInCanBeDisabledOnlyAfterSSOIsVerified(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	if _, err := st.UpdateSignInSettings(ctx, false, nil); !errors.Is(err, ErrSignInGuard) {
		t.Fatalf("local sign-in was disabled before SSO was verified: %v", err)
	}
	if _, err := st.pool.Exec(ctx, `UPDATE identity_instance SET local_sign_in_enabled = false`); err == nil {
		t.Fatal("the database let local sign-in be disabled before SSO was verified")
	}
	if _, err := st.UpdateSignInSettings(ctx, true, json.RawMessage(`[1,2]`)); !errors.Is(err, ErrInvalidIdentityInput) {
		t.Fatalf("settings that are not an object were accepted: %v", err)
	}
	if _, err := st.RecordSSOVerified(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := st.UpdateSignInSettings(ctx, false, json.RawMessage(`{"sso_only":true}`))
	if err != nil || got.LocalSignInEnabled || !strings.Contains(string(got.SignInSettings), "sso_only") {
		t.Fatalf("after verification: %+v %v", got, err)
	}
}

func TestPostgresIdentityPurgeRemovesExpiredRecordsButNotAuditEvents(t *testing.T) {
	ctx := context.Background()
	st := identityTestStore(t)
	user := identityTestUser(t, st, "alice", RoleAdmin)
	identityTestUser(t, st, "backup", RoleAdmin)
	base := time.Now()
	if _, err := st.AppendAuditEvent(ctx, auditEvent("identity-purge-1", "identity-purge-1", "flow", base)); err != nil {
		t.Fatal(err)
	}
	// Records created in the past so that they are already expired.
	past := base.Add(-48 * time.Hour)
	st.now = func() time.Time { return past }
	identityTestToken(t, st, PurposeEmailVerification, user.ID, time.Hour)
	identityTestToken(t, st, PurposeReset, user.ID, time.Hour)
	_, h1, _ := NewOneTimeSecret()
	if _, err := st.CreateSession(ctx, NewSession{TokenHash: h1, UserID: user.ID, AuthMethod: AuthLocal, MFAState: MFAVerified, IdleExpiresAt: past.Add(time.Hour), AbsoluteExpiresAt: past.Add(2 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	st.now = time.Now
	liveHash, _ := identityTestToken(t, st, PurposeEmailVerification, user.ID, time.Hour)
	_, h2, _ := NewOneTimeSecret()
	live, err := st.CreateSession(ctx, NewSession{TokenHash: h2, UserID: user.ID, AuthMethod: AuthLocal, MFAState: MFAVerified, IdleExpiresAt: base.Add(time.Hour), AbsoluteExpiresAt: base.Add(2 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	purged, err := st.PurgeExpiredIdentity(ctx, base.Add(-time.Hour))
	if err != nil || purged.OneTime != 2 || purged.Sessions != 1 {
		t.Fatalf("purge removed %+v, %v", purged, err)
	}
	if _, err := st.ConsumeOneTimeToken(ctx, PurposeEmailVerification, liveHash); err != nil {
		t.Fatalf("a live token was purged: %v", err)
	}
	if _, err := st.GetSessionByTokenHash(ctx, h2); err != nil {
		t.Fatalf("live session %s was purged: %v", live.ID, err)
	}
	var events int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM audit_events`).Scan(&events); err != nil || events != 1 {
		t.Fatalf("purge touched audit events: %d %v", events, err)
	}
	if again, err := st.PurgeExpiredIdentity(ctx, base.Add(-time.Hour)); err != nil || again != (IdentityPurge{}) {
		t.Fatalf("a second purge should find nothing: %+v %v", again, err)
	}
}

func TestPostgresIdentityErrorsCarryNeitherCredentialsNorConnectionSecrets(t *testing.T) {
	ctx := context.Background()
	databaseURL := postgresTestURL(t)
	st, err := OpenPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	user := identityTestUser(t, st, "alice", RoleViewer)
	_, duplicate := st.CreateUser(ctx, NewUser{Username: "alice", Email: "alice@example.com", Role: RoleViewer})
	st.Close() // every later call now fails inside the driver
	failures := []error{duplicate}
	_, err = st.GetUser(ctx, user.ID)
	failures = append(failures, err)
	failures = append(failures, st.SetPasswordHash(ctx, user.ID, fixturePasswordHash))
	_, err = st.FindUser(ctx, "alice")
	failures = append(failures, err)
	_, err = st.CreateFirstAdministrator(ctx, FirstAdministrator{SetupTokenHash: fixtureHash(1), Username: "alice", Email: "alice@example.com", PasswordHash: fixturePasswordHash})
	failures = append(failures, err)
	for _, err := range failures {
		if err == nil {
			t.Fatal("an operation succeeded on a closed store")
		}
		for _, secret := range []string{"consize-test-only", "postgres://", "127.0.0.1", fixturePasswordHash, "alice@example.com", "password="} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error %q contains %q", err, secret)
			}
		}
	}
	if _, err := RequireIdentityStore(st); err != nil {
		t.Fatalf("the postgres store must satisfy IdentityStore: %v", err)
	}
}

// Whichever write fails, the token stays usable and no part of the account is
// kept.
func TestPostgresIdentityFailedSetupChangesNothing(t *testing.T) {
	ctx, st := context.Background(), identityTestStore(t)
	hash, _ := identityTestToken(t, st, PurposeSetup, "", time.Hour)
	input := FirstAdministrator{SetupTokenHash: hash, Username: "root", Email: "root@example.com", PasswordHash: fixturePasswordHash}
	if _, err := st.pool.Exec(ctx, `CREATE FUNCTION fail_write() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected'; END $$`); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"one_time_tokens", "users", "password_credentials", "identity_instance", "audit_events"} {
		if _, err := st.pool.Exec(ctx, `CREATE TRIGGER fail_write BEFORE INSERT OR UPDATE ON `+table+` FOR EACH ROW EXECUTE FUNCTION fail_write()`); err != nil {
			t.Fatal(err)
		}
		if _, err := st.CreateFirstAdministrator(ctx, input); err == nil || errors.Is(err, ErrSetupCompleted) || errors.Is(err, ErrSingleUseInvalid) {
			t.Errorf("%s failed, but setup returned %v", table, err)
		}
		if _, err := st.pool.Exec(ctx, `DROP TRIGGER fail_write ON `+table); err != nil {
			t.Fatal(err)
		}
		token, err := st.GetOneTimeToken(ctx, PurposeSetup, hash)
		if err != nil || token.UsedAt != nil || token.RevokedAt != nil {
			t.Errorf("after %s failed the token is %+v, %v", table, token, err)
		}
		var users, completions int
		if err := st.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM users), (SELECT count(*) FROM audit_events WHERE event_type IN ('setup.token_consumed', 'setup.first_administrator_created'))`).Scan(&users, &completions); err != nil || users != 0 || completions != 0 {
			t.Errorf("after %s failed: %d users, %d events, %v", table, users, completions, err)
		}
		if instance, err := st.GetIdentityInstance(ctx); err != nil || instance.SetupCompletedAt != nil {
			t.Errorf("after %s failed: %+v %v", table, instance, err)
		}
	}
	if _, err := st.CreateFirstAdministrator(ctx, input); err != nil {
		t.Fatalf("the token no longer works: %v", err)
	}
}

func TestPostgresIdentitySetupTokenExpiresByTheStoreClock(t *testing.T) {
	ctx, st := context.Background(), identityTestStore(t)
	start := time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)
	st.now = func() time.Time { return start }
	hash, _ := identityTestToken(t, st, PurposeSetup, "", SetupLifetime)
	input := FirstAdministrator{SetupTokenHash: hash, Username: "root", Email: "root@example.com", PasswordHash: fixturePasswordHash}
	if _, err := st.GetOneTimeToken(ctx, PurposeInvitation, hash); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatalf("a setup token was found as an invitation: %v", err)
	}
	st.now = func() time.Time { return start.Add(SetupLifetime) }
	if _, err := st.CreateFirstAdministrator(ctx, input); !errors.Is(err, ErrSingleUseInvalid) {
		t.Fatalf("an expired token was accepted: %v", err)
	}
	st.now = func() time.Time { return start.Add(SetupLifetime - time.Second) }
	if _, err := st.CreateFirstAdministrator(ctx, input); err != nil {
		t.Fatalf("a live token was refused: %v", err)
	}
}

// Tokens issued at the same moment replace each other, so one is left.
func TestPostgresIdentityConcurrentSetupTokensLeaveOne(t *testing.T) {
	ctx, st := context.Background(), identityTestStore(t)
	errs := runTogether(8, func(i int) error {
		_, err := st.CreateOneTimeToken(ctx, NewOneTimeToken{Purpose: PurposeSetup, Hash: fixtureHash(byte(i + 1)), ExpiresAt: st.now().Add(time.Hour)})
		return err
	})
	if ok, failures := countErrors(errs); ok != 8 {
		t.Fatalf("%d issued: %v", ok, failures)
	}
	var live, events int
	if err := st.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM one_time_tokens WHERE revoked_at IS NULL), (SELECT count(*) FROM audit_events WHERE event_type = 'setup.token_issued')`).Scan(&live, &events); err != nil || live != 1 || events != 8 {
		t.Fatalf("%d live tokens, %d events, %v", live, events, err)
	}
}
