package setup

import (
	"fmt"
	"strings"

	"github.com/consize-oss/consize/internal/store"
)

// Environment variables that supply the key sealing TOTP secrets. The key stays
// out of the database and out of the configuration file.
const (
	IdentityKeyEnv         = "CONSIZE_IDENTITY_SECRET_KEY"
	IdentityKeyIDEnv       = "CONSIZE_IDENTITY_SECRET_KEY_ID"
	IdentityPreviousKeyEnv = "CONSIZE_IDENTITY_PREVIOUS_SECRET_KEYS"
	DefaultIdentityKeyID   = "primary"
)

// IdentityKeyring builds the keyring from the environment. It returns nil and
// no error when no key is set: TOTP setup then refuses with a clear log line,
// and nothing else is affected. A key that is set but wrong is an error, so a
// typo cannot quietly turn two-factor sign-in off or lock everyone out.
//
// CONSIZE_IDENTITY_PREVIOUS_SECRET_KEYS lists older keys as id=base64 pairs
// separated by commas, for the rotation steps in docs/engineering/durable-storage.md.
func IdentityKeyring(lookup func(string) string) (*store.Keyring, error) {
	encoded := strings.TrimSpace(lookup(IdentityKeyEnv))
	if encoded == "" {
		if strings.TrimSpace(lookup(IdentityPreviousKeyEnv)) != "" {
			return nil, fmt.Errorf("%s is set without %s", IdentityPreviousKeyEnv, IdentityKeyEnv)
		}
		return nil, nil
	}
	id := strings.TrimSpace(lookup(IdentityKeyIDEnv))
	if id == "" {
		id = DefaultIdentityKeyID
	}
	primary, err := store.SecretKeyFromBase64(id, encoded)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", IdentityKeyEnv, err)
	}
	var previous []store.SecretKey
	if list := strings.TrimSpace(lookup(IdentityPreviousKeyEnv)); list != "" {
		for _, item := range strings.Split(list, ",") {
			keyID, value, ok := strings.Cut(strings.TrimSpace(item), "=")
			if !ok || keyID == "" || value == "" {
				return nil, fmt.Errorf("%s must be id=base64 pairs separated by commas", IdentityPreviousKeyEnv)
			}
			key, err := store.SecretKeyFromBase64(keyID, value)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", IdentityPreviousKeyEnv, err)
			}
			previous = append(previous, key)
		}
	}
	ring, err := store.NewKeyring(primary, previous...)
	if err != nil {
		// The message names the variable and the rule, never the key.
		return nil, fmt.Errorf("%s: %w", IdentityKeyEnv, err)
	}
	return ring, nil
}
