// Package mfa holds the second-factor rules that do not touch storage: time-based
// one-time codes (RFC 6238) and single-use recovery codes. Everything here is
// a pure function of its inputs, so the rules can be tested against published
// vectors and the attack cases that matter.
package mfa

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6238 authenticator apps all use HMAC-SHA1
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// The format every authenticator app supports. Changing any of these breaks
// enrolled apps, so they are constants and not settings.
const (
	Digits      = 6
	Period      = 30 * time.Second
	SecretBytes = 20
	// Skew is how many steps either side of the current one are accepted, to
	// cover a clock that is a little off.
	Skew = 1
)

// NewSecret returns a random shared key of 160 bits, the size RFC 4226
// recommends.
func NewSecret() ([]byte, error) {
	secret := make([]byte, SecretBytes)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	return secret, nil
}

var keyEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// EncodeSecret is the form a person types into an authenticator app.
func EncodeSecret(secret []byte) string { return keyEncoding.EncodeToString(secret) }

// ProvisioningURI is the value of the QR code an authenticator app scans. The
// page draws the code itself from this text. It is never sent to another
// service.
func ProvisioningURI(issuer, account string, secret []byte) string {
	label := url.PathEscape(issuer) + ":" + url.PathEscape(account)
	query := url.Values{}
	query.Set("secret", EncodeSecret(secret))
	query.Set("issuer", issuer)
	query.Set("algorithm", "SHA1")
	query.Set("digits", fmt.Sprint(Digits))
	query.Set("period", fmt.Sprint(int(Period.Seconds())))
	return "otpauth://totp/" + label + "?" + query.Encode()
}

// Step is the time step a moment falls in.
func Step(t time.Time) int64 { return t.Unix() / int64(Period.Seconds()) }

// HOTP is the RFC 4226 code for a counter.
func HOTP(secret []byte, counter uint64, digits int) string {
	mac := hmac.New(sha1.New, secret)
	var block [8]byte
	binary.BigEndian.PutUint64(block[:], counter)
	mac.Write(block[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	value := binary.BigEndian.Uint32(sum[offset:offset+4]) & 0x7fffffff
	modulus := uint32(1)
	for i := 0; i < digits; i++ {
		modulus *= 10
	}
	return fmt.Sprintf("%0*d", digits, value%modulus)
}

// Code is the code an authenticator app shows for a time step.
func Code(secret []byte, step int64) string { return HOTP(secret, uint64(step), Digits) }

// ValidFormat reports whether a submitted code is the right kind of text: six
// to eight ASCII digits. It is checked before anything is counted, so text that
// cannot be a code is refused as a bad request.
func ValidFormat(code string) bool {
	if len(code) < Digits || len(code) > 8 {
		return false
	}
	for i := 0; i < len(code); i++ {
		if code[i] < '0' || code[i] > '9' {
			return false
		}
	}
	return true
}

// Verify checks a code against the steps around now. It accepts only a step
// later than after, the last step already used, so a code cannot be used twice
// and an older code cannot be used once a newer one has. It returns the step
// the code belongs to; the caller must record it atomically.
//
// Every candidate step is always compared, and comparisons do not stop at the
// first difference, so timing does not say which digits were right.
func Verify(secret []byte, code string, now time.Time, after int64) (step int64, ok bool) {
	if len(code) != Digits || !ValidFormat(code) {
		return 0, false
	}
	current := Step(now)
	step = -1
	for candidate := current - Skew; candidate <= current+Skew; candidate++ {
		if candidate < 0 {
			continue
		}
		match := subtle.ConstantTimeCompare([]byte(Code(secret, candidate)), []byte(code)) == 1
		if match && candidate > after && candidate > step {
			step = candidate
		}
	}
	return step, step >= 0
}

// Account names a person in an authenticator app.
func Account(username string) string { return strings.TrimSpace(username) }
