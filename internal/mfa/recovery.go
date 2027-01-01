package mfa

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"strings"
)

// A recovery code is 80 random bits, shown as four groups of four letters and
// digits. That is far more than an attacker can guess online, and enough that a
// stolen database of salted hashes cannot be searched offline.
const (
	RecoveryCodeCount = 10
	recoveryBytes     = 10
	recoveryChars     = 16
	recoveryContext   = "consize/recovery-code/v1:"
)

// NewRecoveryCode returns a fresh code in its display form, such as
// ABCD-EFGH-JKLM-NPQR.
func NewRecoveryCode() (string, error) {
	raw := make([]byte, recoveryBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	text := keyEncoding.EncodeToString(raw)
	return text[0:4] + "-" + text[4:8] + "-" + text[8:12] + "-" + text[12:16], nil
}

// NormalizeRecoveryCode reduces what a person typed to the stored form. It
// ignores case, spaces and dashes, and reports false for anything that cannot
// be a code.
func NormalizeRecoveryCode(input string) (string, bool) {
	if len(input) > 64 {
		return "", false
	}
	// ASCII only. Case folding non-ASCII text can produce ASCII letters, such
	// as the dotless i, and two different inputs must not mean the same code.
	var out strings.Builder
	for i := 0; i < len(input); i++ {
		c := input[i]
		switch {
		case c == '-' || c == ' ':
		case c >= 'a' && c <= 'z':
			out.WriteByte(c - 'a' + 'A')
		case c >= 'A' && c <= 'Z', c >= '2' && c <= '7':
			out.WriteByte(c)
		default:
			return "", false
		}
	}
	if out.Len() != recoveryChars {
		return "", false
	}
	return out.String(), true
}

// RecoveryHash is a code as it is stored: a random salt and a keyed hash.
type RecoveryHash struct {
	Salt []byte
	Hash []byte
}

// HashRecoveryCode binds a normalized code to its salt.
func HashRecoveryCode(salt []byte, normalized string) []byte {
	mac := hmac.New(sha256.New, salt)
	mac.Write([]byte(recoveryContext + normalized))
	return mac.Sum(nil)
}

// NewRecoverySet makes a set of codes and their hashes. The codes are shown
// once and never stored.
func NewRecoverySet(n int) (codes []string, hashes []RecoveryHash, err error) {
	for i := 0; i < n; i++ {
		code, err := NewRecoveryCode()
		if err != nil {
			return nil, nil, err
		}
		salt := make([]byte, 16)
		if _, err := rand.Read(salt); err != nil {
			return nil, nil, err
		}
		normalized, _ := NormalizeRecoveryCode(code)
		codes = append(codes, code)
		hashes = append(hashes, RecoveryHash{Salt: salt, Hash: HashRecoveryCode(salt, normalized)})
	}
	return codes, hashes, nil
}

// Candidate is a stored, unused code.
type Candidate struct {
	ID   string
	Salt []byte
	Hash []byte
}

// MatchRecoveryCode finds which unused code a submission is. It hashes the
// submission against every candidate and does not stop early, so the time taken
// does not depend on which code matched. A submission that cannot be a code
// matches nothing, at the same cost.
func MatchRecoveryCode(input string, candidates []Candidate) (string, bool) {
	normalized, valid := NormalizeRecoveryCode(input)
	if !valid {
		normalized = strings.Repeat("A", recoveryChars)
	}
	found := ""
	matched := 0
	for _, candidate := range candidates {
		same := subtle.ConstantTimeCompare(HashRecoveryCode(candidate.Salt, normalized), candidate.Hash)
		if same == 1 && valid {
			found = candidate.ID
			matched = 1
		}
	}
	return found, matched == 1
}
