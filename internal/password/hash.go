package password

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
)

// Params are Argon2id settings. They are stored with every hash.
type Params struct {
	MemoryKiB uint32
	Time      uint32
	Threads   uint8
}

// Default is the OWASP profile for 19 MiB. The measurements behind it are in
// docs/engineering/password-hashing.md.
var Default = Params{MemoryKiB: 19 * 1024, Time: 2, Threads: 1}

const (
	saltLength = 16
	keyLength  = 32

	// DefaultConcurrency bounds the memory hashing can use: 4 x 19 MiB.
	DefaultConcurrency = 4
	// DefaultWait is how long a request waits for its turn.
	DefaultWait = 5 * time.Second

	// A stored hash cannot ask for more than this, so a damaged or planted row
	// cannot exhaust memory.
	maxMemoryKiB = 256 * 1024
	maxTime      = 16
	maxThreads   = 16
)

var (
	// ErrBusy means too many passwords were being checked at once.
	ErrBusy = errors.New("too many passwords are being checked, try again")
	// ErrMalformed means a stored hash cannot be read.
	ErrMalformed = errors.New("stored password hash is not readable")
)

// Hasher hashes and checks passwords, a limited number at a time.
type Hasher struct {
	params Params
	slots  chan struct{}
	wait   time.Duration
	dummy  string
	derive func(password, salt []byte, p Params, length uint32) []byte
}

func NewHasher(params Params, concurrency int, wait time.Duration) (*Hasher, error) {
	h := &Hasher{params: params, slots: make(chan struct{}, concurrency), wait: wait, derive: argon}
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return nil, err
	}
	dummy, err := h.Hash(context.Background(), string(random))
	h.dummy = dummy
	return h, err
}

func argon(password, salt []byte, p Params, length uint32) []byte {
	return argon2.IDKey(password, salt, p.Time, p.MemoryKiB, p.Threads, length)
}

// Hash returns a hash to store, with its own random salt.
func (h *Hasher) Hash(ctx context.Context, password string) (string, error) {
	salt := make([]byte, saltLength)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := h.run(ctx, password, salt, h.params, keyLength)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, h.params.MemoryKiB, h.params.Time, h.params.Threads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)), nil
}

// Verify reports whether password matches stored. An empty stored hash stands
// for an account that does not exist or has no password: it costs the same
// work and never matches.
func (h *Hasher) Verify(ctx context.Context, stored, password string) (bool, error) {
	exists := stored != ""
	if !exists {
		stored = h.dummy
	}
	params, salt, want, err := parse(stored)
	if err != nil {
		return false, err
	}
	got, err := h.run(ctx, password, salt, params, uint32(len(want)))
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(got, want) == 1 && exists, nil
}

// Outdated reports whether a stored hash is weaker than the current settings
// and should be replaced at the next successful sign-in.
func (h *Hasher) Outdated(stored string) bool {
	params, _, key, err := parse(stored)
	return err == nil && (params.MemoryKiB < h.params.MemoryKiB || params.Time < h.params.Time || len(key) < keyLength)
}

func (h *Hasher) run(ctx context.Context, password string, salt []byte, params Params, length uint32) ([]byte, error) {
	timer := time.NewTimer(h.wait)
	defer timer.Stop()
	select {
	case h.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, ErrBusy
	}
	defer func() { <-h.slots }()
	return h.derive([]byte(normalize(password)), salt, params, length), nil
}

func parse(stored string) (Params, []byte, []byte, error) {
	fail := func() (Params, []byte, []byte, error) { return Params{}, nil, nil, ErrMalformed }
	parts := strings.Split(stored, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != "v="+strconv.Itoa(argon2.Version) {
		return fail()
	}
	settings := strings.Split(parts[3], ",")
	if len(settings) != 3 {
		return fail()
	}
	memoryText, hasMemory := strings.CutPrefix(settings[0], "m=")
	timeText, hasTime := strings.CutPrefix(settings[1], "t=")
	threadsText, hasThreads := strings.CutPrefix(settings[2], "p=")
	if !hasMemory || !hasTime || !hasThreads {
		return fail()
	}
	memory, memoryErr := strconv.ParseUint(memoryText, 10, 32)
	passes, passesErr := strconv.ParseUint(timeText, 10, 32)
	threads, threadsErr := strconv.ParseUint(threadsText, 10, 8)
	if memoryErr != nil || passesErr != nil || threadsErr != nil ||
		memory == 0 || memory > maxMemoryKiB || passes == 0 || passes > maxTime || threads == 0 || threads > maxThreads {
		return fail()
	}
	salt, saltErr := base64.RawStdEncoding.DecodeString(parts[4])
	key, keyErr := base64.RawStdEncoding.DecodeString(parts[5])
	if saltErr != nil || keyErr != nil || len(salt) < 8 || len(key) < 16 || len(key) > 64 {
		return fail()
	}
	return Params{MemoryKiB: uint32(memory), Time: uint32(passes), Threads: uint8(threads)}, salt, key, nil
}
