package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
)

const secretKeySize = 32

var secretKeyIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// SecretKey is one AES-256 key. The ID is stored beside each sealed secret so
// the right key can be found again after a rotation. The key itself never
// reaches the database.
type SecretKey struct {
	ID  string
	Key []byte
}

// SecretKeyFromBase64 builds a key from the base64 form an operator provides.
func SecretKeyFromBase64(id, encoded string) (SecretKey, error) {
	key, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return SecretKey{}, errors.New("identity secret key is not valid base64")
	}
	return SecretKey{ID: id, Key: key}, nil
}

// Keyring seals with its primary key and opens with the primary key or any
// previous key it was given. Keeping the previous key is what makes a rotation
// possible: secrets sealed under it stay readable until they are re-sealed.
type Keyring struct {
	primary SecretKey
	keys    map[string][]byte
}

func NewKeyring(primary SecretKey, previous ...SecretKey) (*Keyring, error) {
	ring := &Keyring{primary: primary, keys: map[string][]byte{}}
	for _, key := range append([]SecretKey{primary}, previous...) {
		if !secretKeyIDPattern.MatchString(key.ID) {
			return nil, errors.New("identity secret key id must be 1 to 32 characters from a-z, 0-9, '.', '_' and '-'")
		}
		if len(key.Key) != secretKeySize {
			return nil, fmt.Errorf("identity secret key %q must be %d bytes", key.ID, secretKeySize)
		}
		if _, duplicate := ring.keys[key.ID]; duplicate {
			return nil, fmt.Errorf("identity secret key id %q is used twice", key.ID)
		}
		ring.keys[key.ID] = append([]byte(nil), key.Key...)
	}
	return ring, nil
}

// PrimaryID is the id of the key new secrets are sealed with.
func (k *Keyring) PrimaryID() string {
	if k == nil {
		return ""
	}
	return k.primary.ID
}

// Seal encrypts plaintext with AES-256-GCM under the primary key. The
// additional data binds the ciphertext to its owner, so a sealed secret copied
// onto another row fails to open.
func (k *Keyring) Seal(plaintext, additional []byte) (keyID string, sealed []byte, err error) {
	if k == nil {
		return "", nil, ErrSecretKeyMissing
	}
	aead, err := newAEAD(k.keys[k.primary.ID])
	if err != nil {
		return "", nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", nil, err
	}
	return k.primary.ID, aead.Seal(nonce, nonce, plaintext, additional), nil
}

// Open decrypts a sealed secret. A key id that is not in the keyring and a key
// that fails authentication are reported separately, because the fixes differ:
// add the old key back, or correct the key that is configured.
func (k *Keyring) Open(keyID string, sealed, additional []byte) ([]byte, error) {
	if k == nil {
		return nil, ErrSecretKeyMissing
	}
	key, ok := k.keys[keyID]
	if !ok {
		return nil, ErrSecretKeyUnknown
	}
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	if len(sealed) < aead.NonceSize()+aead.Overhead() {
		return nil, ErrSecretKeyWrong
	}
	nonce, body := sealed[:aead.NonceSize()], sealed[aead.NonceSize():]
	plaintext, err := aead.Open(nil, nonce, body, additional)
	if err != nil {
		return nil, ErrSecretKeyWrong
	}
	return plaintext, nil
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errors.New("identity secret key is not usable")
	}
	return cipher.NewGCM(block)
}

// factorAdditionalData binds a sealed TOTP secret to the factor and user that
// own it.
func factorAdditionalData(factorID, userID string) []byte {
	return []byte("consize/identity/totp/v1:" + factorID + ":" + userID)
}
