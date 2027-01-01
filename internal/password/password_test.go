package password

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/argon2"
)

var cheap = Params{MemoryKiB: 64, Time: 1, Threads: 1}

func hasher(t *testing.T, p Params, slots int, wait time.Duration) *Hasher {
	t.Helper()
	h, err := NewHasher(p, slots, wait)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestCheck(t *testing.T) {
	for name, tc := range map[string]struct{ value, want string }{
		"14 characters":          {"kestrel orbit ", "at least 15"},
		"15 characters":          {"kestrel orbit 7", ""},
		"lowercase only":         {"kestrelorbitlantern", ""},
		"spaces kept":            {"  kestrel  orbit lantern  ", ""},
		"other scripts":          {"каштан ліхтар орбіта", ""},
		"emoji":                  {"🦅🪐🏮🦅🪐🏮🦅🪐🏮🦅🪐🏮🦅🪐🏮", ""},
		"128 characters":         {strings.Repeat("kestrel7", 16), ""},
		"1024 characters":        {strings.Repeat("kestrel7", 128), ""},
		"1025 characters":        {strings.Repeat("kestrel7", 128) + "x", "at most 1024"},
		"one wide ligature":      {"\ufdfa", "at least 15"},
		"common":                 {"passwordpassword", "common"},
		"common, other case":     {"PasswordPassword", "common"},
		"blank":                  {strings.Repeat(" ", 20), "common"},
		"line break":             {"kestrel orbit\nlantern", "cannot be typed"},
		"invalid text":           {"kestrel orbit lantern\xff", "cannot be typed"},
		"username":               {"Samantha.Example", "not your username"},
		"email, padded":          {" sam@long.example.com ", "not your username"},
		"contains the username":  {"samantha.example keeps bees", ""},
		"wide form of the email": {"ｓam@long.example.com", "not your username"},
	} {
		got := Check(tc.value, "samantha.example", "sam@long.example.com")
		if (got == "") != (tc.want == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func TestCommonListIsLoaded(t *testing.T) {
	if n := len(commonKeys()); n < 15000 {
		t.Fatalf("only %d entries", n)
	}
	for key := range commonKeys() {
		if len(key) != 16 {
			t.Fatalf("malformed entry %q", key)
		}
	}
}

func TestHashAndVerify(t *testing.T) {
	ctx := context.Background()
	h := hasher(t, cheap, 2, time.Second)
	value := "kestrel orbit lantern é"
	first, err := h.Hash(ctx, value)
	if err != nil {
		t.Fatal(err)
	}
	second, _ := h.Hash(ctx, value)
	if first == second || !strings.HasPrefix(first, "$argon2id$v=19$m=64,t=1,p=1$") || strings.Contains(first, "kestrel") {
		t.Fatalf("%s\n%s", first, second)
	}
	for candidate, want := range map[string]bool{
		value: true, "kestrel orbit lantern e\u0301": true, // the same text typed on another system
		value + " ": false, "Kestrel orbit lantern é": false, "": false,
	} {
		if ok, err := h.Verify(ctx, first, candidate); err != nil || ok != want {
			t.Errorf("%q: %v %v", candidate, ok, err)
		}
	}
	// A long password is not cut short, as bcrypt would.
	long := strings.Repeat("a", 200)
	stored, _ := h.Hash(ctx, long)
	if ok, _ := h.Verify(ctx, stored, long[:199]+"b"); ok {
		t.Error("the end of a long password was ignored")
	}
}

func TestVerifyWithoutAnAccountDoesTheSameWork(t *testing.T) {
	h := hasher(t, cheap, 1, time.Second)
	var calls []string
	h.derive = func(p, salt []byte, params Params, n uint32) []byte {
		calls = append(calls, fmt.Sprint(params, len(salt), n))
		return argon(p, salt, params, n)
	}
	stored, _ := h.Hash(context.Background(), "kestrel orbit lantern")
	calls = nil
	for _, hash := range []string{stored, ""} {
		if ok, err := h.Verify(context.Background(), hash, "something else entirely"); ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	if len(calls) != 2 || calls[0] != calls[1] {
		t.Fatalf("different work: %v", calls)
	}
}

func TestOutdated(t *testing.T) {
	old := hasher(t, cheap, 1, time.Second)
	stored, _ := old.Hash(context.Background(), "kestrel orbit lantern")
	raised := hasher(t, Params{MemoryKiB: 128, Time: 1, Threads: 1}, 1, time.Second)
	if old.Outdated(stored) || !raised.Outdated(stored) {
		t.Fatal("wrong upgrade decision")
	}
	// The old hash still works under the new settings.
	if ok, err := raised.Verify(context.Background(), stored, "kestrel orbit lantern"); !ok || err != nil {
		t.Fatal(ok, err)
	}
}

func TestUnreadableHashesAreRefused(t *testing.T) {
	h := hasher(t, cheap, 1, time.Second)
	good, _ := h.Hash(context.Background(), "kestrel orbit lantern")
	for _, stored := range []string{
		"plain text", strings.Replace(good, "argon2id", "argon2i", 1), strings.Replace(good, "v=19", "v=16", 1),
		strings.Replace(good, "m=64", "m=4294967295", 1), strings.Replace(good, "t=1", "t=0", 1), strings.Replace(good, "p=1", "p=900", 1), strings.Replace(good, "p=1", "p=17", 1),
		strings.Replace(good, "m=64", "m=262145", 1), strings.Replace(good, "t=1", "t=17", 1), strings.Replace(good, "m=64", "x=64", 1),
		strings.Replace(good, "t=1,", "", 1), good[:len(good)-30], good + "$x",
	} {
		if ok, err := h.Verify(context.Background(), stored, "kestrel orbit lantern"); ok || !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: %v %v", stored, ok, err)
		}
	}
}

func TestConcurrentHashingIsBounded(t *testing.T) {
	h := hasher(t, cheap, 3, time.Minute)
	var running, peak atomic.Int32
	h.derive = func(p, salt []byte, params Params, n uint32) []byte {
		now := running.Add(1)
		for old := peak.Load(); now > old && !peak.CompareAndSwap(old, now); old = peak.Load() {
		}
		time.Sleep(time.Millisecond)
		defer running.Add(-1)
		return make([]byte, n)
	}
	var wg sync.WaitGroup
	for range 60 {
		wg.Go(func() {
			if _, err := h.Verify(context.Background(), "", "x"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if peak.Load() != 3 {
		t.Fatalf("%d ran at once", peak.Load())
	}
}

func TestWaitingForATurnEnds(t *testing.T) {
	h := hasher(t, cheap, 1, 20*time.Millisecond)
	h.slots <- struct{}{}
	if _, err := h.Hash(context.Background(), "x"); !errors.Is(err, ErrBusy) {
		t.Fatalf("busy: %v", err)
	}
	h.wait = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.Hash(ctx, "x"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
	<-h.slots
	if _, err := h.Hash(context.Background(), "x"); err != nil {
		t.Fatalf("after release: %v", err)
	}
}

// The default must not fall below the OWASP minimum for Argon2id.
func TestDefaultParameters(t *testing.T) {
	if Default.MemoryKiB < 19*1024 || Default.Time < 2 || Default.Threads < 1 {
		t.Fatalf("%+v", Default)
	}
}

func BenchmarkArgon2id(b *testing.B) {
	salt := make([]byte, saltLength)
	for _, p := range []Params{{19 * 1024, 2, 1}, {46 * 1024, 1, 1}, {64 * 1024, 3, 1}} {
		b.Run(fmt.Sprintf("m=%dMiB,t=%d,p=%d", p.MemoryKiB/1024, p.Time, p.Threads), func(b *testing.B) {
			for b.Loop() {
				argon2.IDKey([]byte("kestrel orbit lantern"), salt, p.Time, p.MemoryKiB, p.Threads, keyLength)
			}
		})
	}
}
