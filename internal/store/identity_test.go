package store

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNormalizeUsernameFoldsCompatibilityFormsAndRefusesLookalikes(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{"Alice", "alice"},
		{"  alice.b  ", "alice.b"},
		{"ＡＬＩＣＥ", "alice"}, // full-width letters fold onto the plain ones
		{"ａｌｉｃｅ", "alice"},
		{"a_b-c.d", "a_b-c.d"},
	} {
		_, got, err := NormalizeUsername(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("NormalizeUsername(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	for _, in := range []string{
		"",
		"ab",                    // too short
		"аlice",                 // Cyrillic a
		"alice\u200b",           // zero-width space
		"alice@example.com",     // a username must never look like an email address
		"-alice",                // must start with a letter or digit
		"al ice",                // whitespace inside
		strings.Repeat("a", 65), // too long
	} {
		if _, _, err := NormalizeUsername(in); !errors.Is(err, ErrInvalidIdentifier) {
			t.Errorf("NormalizeUsername(%q) error = %v, want ErrInvalidIdentifier", in, err)
		}
	}
}

func TestNormalizeEmailFoldsCaseAndKeepsLookalikeDomainsDistinct(t *testing.T) {
	_, plain, err := NormalizeEmail("Alice@Example.COM")
	if err != nil || plain != "alice@example.com" {
		t.Fatalf("plain = %q, %v", plain, err)
	}
	_, fullwidth, err := NormalizeEmail("ａｌｉｃｅ@ｅｘａｍｐｌｅ．ｃｏｍ")
	if err != nil || fullwidth != plain {
		t.Fatalf("full-width form = %q, %v; want %q", fullwidth, err, plain)
	}
	// A domain that only looks like example.com is a different domain.
	_, lookalike, err := NormalizeEmail("alice@exаmple.com") // Cyrillic a
	if err != nil {
		t.Fatal(err)
	}
	if lookalike == plain || !strings.HasPrefix(lookalike, "alice@xn--") {
		t.Fatalf("look-alike domain normalized to %q", lookalike)
	}
	for _, in := range []string{"", "alice", "@example.com", "alice@", "аlice@example.com", "a..b@example.com", ".a@example.com", "a b@example.com", "alice@-bad.example.com", strings.Repeat("a", 65) + "@example.com"} {
		if _, _, err := NormalizeEmail(in); !errors.Is(err, ErrInvalidIdentifier) {
			t.Errorf("NormalizeEmail(%q) error = %v, want ErrInvalidIdentifier", in, err)
		}
	}
}

func TestStoredCredentialsMustBeHashed(t *testing.T) {
	for _, ok := range []string{"$argon2id$v=19$m=65536,t=3,p=4$c2FsdHNhbHQ$aGFzaGhhc2g", "$2b$12$abcdefghijklmnopqrstuuABCDEFGHIJKLMNOPQRSTUVWXYZ01234"} {
		if err := validatePasswordHash(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, plain := range []string{"", "hunter2", "correct horse battery staple", "$argon2id$", "$a$b", "password with $ signs $ in it", "$argon2id$v=19$m=1$ space $x"} {
		if err := validatePasswordHash(plain); !errors.Is(err, ErrInvalidCredential) {
			t.Errorf("%q accepted as a password hash", plain)
		}
	}
	if err := validateTokenHash([]byte("a plaintext token")); !errors.Is(err, ErrInvalidCredential) {
		t.Fatal("a plaintext token was accepted as a hash")
	}
	secret, hash, err := NewOneTimeSecret()
	if err != nil || len(hash) != 32 || !bytes.Equal(hash, HashOneTimeSecret(secret)) || bytes.Contains(hash, []byte(secret)) {
		t.Fatalf("one-time secret helper: %v", err)
	}
}

func TestKeyringSealsBindsToOwnerAndNamesTheFailure(t *testing.T) {
	key := func(id string, fill byte) SecretKey { return SecretKey{ID: id, Key: bytes.Repeat([]byte{fill}, 32)} }
	ring, err := NewKeyring(key("k1", 1))
	if err != nil {
		t.Fatal(err)
	}
	secret := []byte("JBSWY3DPEHPK3PXP")
	keyID, sealed, err := ring.Seal(secret, []byte("owner-a"))
	if err != nil || keyID != "k1" {
		t.Fatalf("seal: %q %v", keyID, err)
	}
	if bytes.Contains(sealed, secret) {
		t.Fatal("sealed secret contains the plaintext")
	}
	if got, err := ring.Open(keyID, sealed, []byte("owner-a")); err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("open: %q %v", got, err)
	}
	if _, err := ring.Open(keyID, sealed, []byte("owner-b")); !errors.Is(err, ErrSecretKeyWrong) {
		t.Fatalf("a secret moved to another owner opened: %v", err)
	}
	wrong, _ := NewKeyring(key("k1", 2))
	if _, err := wrong.Open(keyID, sealed, []byte("owner-a")); !errors.Is(err, ErrSecretKeyWrong) {
		t.Fatalf("wrong key: %v", err)
	}
	other, _ := NewKeyring(key("k2", 1))
	if _, err := other.Open(keyID, sealed, []byte("owner-a")); !errors.Is(err, ErrSecretKeyUnknown) {
		t.Fatalf("unknown key id: %v", err)
	}
	var none *Keyring
	if _, _, err := none.Seal(secret, nil); !errors.Is(err, ErrSecretKeyMissing) {
		t.Fatalf("missing keyring: %v", err)
	}
	if _, err := NewKeyring(SecretKey{ID: "short", Key: []byte("too short")}); err == nil {
		t.Fatal("a short key was accepted")
	}
	if _, err := NewKeyring(key("k1", 1), key("k1", 2)); err == nil {
		t.Fatal("a duplicate key id was accepted")
	}
	for _, err := range []error{ErrSecretKeyMissing, ErrSecretKeyUnknown, ErrSecretKeyWrong} {
		if !strings.Contains(err.Error(), "key") {
			t.Errorf("%q does not say a key is the problem", err)
		}
	}
}

func TestMemoryAndFileStoresDoNotHoldIdentity(t *testing.T) {
	if _, err := RequireIdentityStore(NewMemory()); !errors.Is(err, ErrIdentityUnsupported) {
		t.Fatalf("memory store: %v", err)
	}
	durable, err := OpenDurable(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer durable.Close()
	_, err = RequireIdentityStore(durable)
	if !errors.Is(err, ErrIdentityUnsupported) || !strings.Contains(err.Error(), "postgres") {
		t.Fatalf("file-backed store: %v", err)
	}
}

func TestIdentityErrorsNeverCarryDatabaseText(t *testing.T) {
	err := identityFailure("create user", errors.New(`ERROR: duplicate key value violates unique constraint "x" (SQLSTATE 23505) Key (email_normalized)=(alice@example.com) postgres://consize:s3cret@db/consize`))
	for _, leak := range []string{"alice@example.com", "s3cret", "postgres://", "duplicate key"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("error %q leaks %q", err, leak)
		}
	}
}

type purgeRecorder struct {
	IdentityStore
	calls  atomic.Int32
	cutoff atomic.Int64
}

func (r *purgeRecorder) PurgeExpiredIdentity(_ context.Context, before time.Time) (IdentityPurge, error) {
	r.calls.Add(1)
	r.cutoff.Store(before.UnixNano())
	return IdentityPurge{}, nil
}

func TestIdentityPurgeRunsAtStartAndOnSchedule(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	recorder := &purgeRecorder{}
	done := make(chan struct{})
	start := time.Now()
	go func() {
		RunIdentityPurge(ctx, recorder, 20*time.Millisecond, time.Hour, nil)
		close(done)
	}()
	deadline := time.After(3 * time.Second)
	for recorder.calls.Load() < 3 {
		select {
		case <-deadline:
			t.Fatalf("purge ran %d times", recorder.calls.Load())
		case <-time.After(5 * time.Millisecond):
		}
	}
	if cutoff := time.Unix(0, recorder.cutoff.Load()); cutoff.After(start.Add(-time.Hour+time.Second)) || cutoff.Before(start.Add(-time.Hour-time.Minute)) {
		t.Fatalf("cutoff %v is not about an hour before the start", cutoff)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the purge loop did not stop with its context")
	}
}
