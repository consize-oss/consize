// Package passkeytest is a passkey device for tests. Its fields can be changed
// to make the answers a real device would never give.
package passkeytest

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"testing"

	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
	"github.com/go-webauthn/webauthn/protocol/webauthncose"
)

// Authenticator flags, from the WebAuthn specification.
const (
	Present        byte = 0x01
	Verified       byte = 0x04
	BackupEligible byte = 0x08
	BackedUp       byte = 0x10
	attested       byte = 0x40
)

// Device holds one passkey.
type Device struct {
	t   testing.TB
	key *ecdsa.PrivateKey
	// ID is the credential ID.
	ID []byte
	// Origin is the page the browser reports, and RPID the host the device signs for.
	Origin, RPID string
	Flags        byte
	// Count is the signature counter in the next answer. Step is added after each
	// one; synced passkeys leave both at zero.
	Count, Step uint32
	// Challenge replaces the one that was asked, when set.
	Challenge string
	// BadSignature spoils the signature.
	BadSignature bool
	// UserHandle is returned with a signature, when set.
	UserHandle []byte
	Transports []string
}

// New returns a device whose answers are correct for the address.
func New(t testing.TB, origin, rpID string) *Device {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 32)
	if _, err := rand.Read(id); err != nil {
		t.Fatal(err)
	}
	return &Device{t: t, key: key, ID: id, Origin: origin, RPID: rpID, Flags: Present | Verified, Count: 1, Step: 1, Transports: []string{"internal", "hybrid"}}
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (d *Device) clientData(kind string, options json.RawMessage) []byte {
	d.t.Helper()
	var asked struct {
		Challenge string `json:"challenge"`
	}
	if err := json.Unmarshal(options, &asked); err != nil || asked.Challenge == "" {
		d.t.Fatalf("no challenge in the options: %v", err)
	}
	if d.Challenge != "" {
		asked.Challenge = d.Challenge
	}
	out, err := json.Marshal(map[string]any{"type": kind, "challenge": asked.Challenge, "origin": d.Origin, "crossOrigin": false})
	if err != nil {
		d.t.Fatal(err)
	}
	return out
}

func (d *Device) authData(flags byte) []byte {
	host := sha256.Sum256([]byte(d.RPID))
	return binary.BigEndian.AppendUint32(append(host[:], flags), d.Count)
}

func (d *Device) encode(response map[string]any) json.RawMessage {
	d.t.Helper()
	out, err := json.Marshal(map[string]any{"id": b64(d.ID), "rawId": b64(d.ID), "type": "public-key",
		"authenticatorAttachment": "platform", "clientExtensionResults": map[string]any{}, "response": response})
	if err != nil {
		d.t.Fatal(err)
	}
	return out
}

// Create answers registration options as PublicKeyCredential.toJSON() does.
func (d *Device) Create(options json.RawMessage) json.RawMessage {
	d.t.Helper()
	point, err := d.key.PublicKey.ECDH()
	if err != nil {
		d.t.Fatal(err)
	}
	raw := point.Bytes()
	public, err := webauthncbor.Marshal(webauthncose.EC2PublicKeyData{
		PublicKeyData: webauthncose.PublicKeyData{KeyType: int64(webauthncose.EllipticKey), Algorithm: int64(webauthncose.AlgES256)},
		Curve:         int64(webauthncose.P256), XCoord: raw[1:33], YCoord: raw[33:],
	})
	if err != nil {
		d.t.Fatal(err)
	}
	data := append(d.authData(d.Flags|attested), make([]byte, 16)...)
	d.Count += d.Step
	data = binary.BigEndian.AppendUint16(data, uint16(len(d.ID)))
	data = append(append(data, d.ID...), public...)
	object, err := webauthncbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": data})
	if err != nil {
		d.t.Fatal(err)
	}
	return d.encode(map[string]any{"clientDataJSON": b64(d.clientData("webauthn.create", options)), "attestationObject": b64(object), "transports": d.Transports})
}

// Sign answers sign-in options.
func (d *Device) Sign(options json.RawMessage) json.RawMessage {
	d.t.Helper()
	client, data := d.clientData("webauthn.get", options), d.authData(d.Flags)
	hash := sha256.Sum256(client)
	digest := sha256.Sum256(append(bytes.Clone(data), hash[:]...))
	signature, err := ecdsa.SignASN1(rand.Reader, d.key, digest[:])
	if err != nil {
		d.t.Fatal(err)
	}
	if d.BadSignature {
		signature[len(signature)-1] ^= 1
	}
	d.Count += d.Step
	response := map[string]any{"clientDataJSON": b64(client), "authenticatorData": b64(data), "signature": b64(signature)}
	if d.UserHandle != nil {
		response["userHandle"] = b64(d.UserHandle)
	}
	return d.encode(response)
}
