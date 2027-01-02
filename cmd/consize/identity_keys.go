package main

import (
	"fmt"
	"strings"

	"github.com/consize-oss/consize/internal/store"
)

// Environment variables that supply the key sealing TOTP secrets. The key stays
// out of the database and out of the configuration file.
const (
	identityKeyEnv         = "CONSIZE_IDENTITY_SECRET_KEY"
	identityKeyIDEnv       = "CONSIZE_IDENTITY_SECRET_KEY_ID"
	identityPreviousKeyEnv = "CONSIZE_IDENTITY_PREVIOUS_SECRET_KEYS"
	defaultIdentityKeyID   = "primary"
)

// identityKeyring builds the keyring from the environment. It returns nil and
// no error when no key is set: TOTP setup then refuses with a clear log line,
// and nothing else is affected. A key that is set but wrong is an error, so a
// typo cannot quietly turn two-factor sign-in off or lock everyone out.
//
// CONSIZE_IDENTITY_PREVIOUS_SECRET_KEYS lists older keys as id=base64 pairs
// separated by commas, for the rotation steps in docs/engineering/durable-storage.md.
func identityKeyring(lookup func(string) string) (*store.Keyring, error) {
	encoded := strings.TrimSpace(lookup(identityKeyEnv))
	if encoded == "" {
		if strings.TrimSpace(lookup(identityPreviousKeyEnv)) != "" {
			return nil, fmt.Errorf("%s is set without %s", identityPreviousKeyEnv, identityKeyEnv)
		}
		return nil, nil
	}
	id := strings.TrimSpace(lookup(identityKeyIDEnv))
	if id == "" {
		id = defaultIdentityKeyID
	}
	primary, err := store.SecretKeyFromBase64(id, encoded)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", identityKeyEnv, err)
	}
	var previous []store.SecretKey
	if list := strings.TrimSpace(lookup(identityPreviousKeyEnv)); list != "" {
		for _, item := range strings.Split(list, ",") {
			keyID, value, ok := strings.Cut(strings.TrimSpace(item), "=")
			if !ok || keyID == "" || value == "" {
				return nil, fmt.Errorf("%s must be id=base64 pairs separated by commas", identityPreviousKeyEnv)
			}
			key, err := store.SecretKeyFromBase64(keyID, value)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", identityPreviousKeyEnv, err)
			}
			previous = append(previous, key)
		}
	}
	ring, err := store.NewKeyring(primary, previous...)
	if err != nil {
		// The message names the variable and the rule, never the key.
		return nil, fmt.Errorf("%s: %w", identityKeyEnv, err)
	}
	return ring, nil
}
