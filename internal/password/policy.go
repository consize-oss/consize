// Package password holds the one password rule and the one way passwords are
// hashed. Setup, invitation, reset, change and sign-in all use it.
package password

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

//go:generate go run ./commongen

const (
	// MinLength and MaxLength count characters, not bytes. ADR 0005 sets the
	// minimum and requires at least 128 to be accepted.
	MinLength = 15
	MaxLength = 1024
)

// common holds truncated hashes of breached passwords that pass the length
// rule. Hashes keep the personal data and abuse in such lists out of the
// repository. Source: SecLists (MIT); see commongen.
//
//go:embed common.txt
var common string

var commonKeys = sync.OnceValue(func() map[string]struct{} {
	keys := map[string]struct{}{}
	for key := range strings.Lines(common) {
		keys[strings.TrimSpace(key)] = struct{}{}
	}
	return keys
})

// normalize makes the same password typed on different systems the same bytes.
func normalize(value string) string { return norm.NFKC.String(value) }

// Length is the number of characters the length rule counts. Some single
// characters normalize to many, and they still count as one.
func Length(value string) int {
	return min(utf8.RuneCountInString(value), utf8.RuneCountInString(normalize(value)))
}

// CommonKey is how a password appears in the list of common passwords. Case is
// ignored.
func CommonKey(value string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(normalize(value))))
	return hex.EncodeToString(sum[:8])
}

// Check returns why a new password is refused, in words for the person, or "".
// It needs no character classes and accepts spaces and any printable text.
func Check(value, username, email string) string {
	length := Length(value)
	switch {
	case length < MinLength:
		return "use at least 15 characters"
	case length > MaxLength:
		return "use at most 1024 characters"
	case !utf8.ValidString(value) || strings.ContainsFunc(value, unicode.IsControl):
		return "remove characters that cannot be typed, such as tabs and line breaks"
	}
	folded := strings.ToLower(normalize(strings.TrimSpace(value)))
	for _, identifier := range []string{username, email} {
		if identifier != "" && folded == strings.ToLower(normalize(strings.TrimSpace(identifier))) {
			return "choose a password that is not your username or email address"
		}
	}
	if _, found := commonKeys()[CommonKey(value)]; found || strings.TrimSpace(value) == "" {
		return "this password is common or has appeared in a breach, choose another"
	}
	return ""
}
