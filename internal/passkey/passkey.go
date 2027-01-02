// Package passkey holds the WebAuthn rules. The relying party and the origin
// come from the installation's configured public address, never from a request.
package passkey

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/google/uuid"
)

// Lifetime is how long a challenge can be answered.
const Lifetime = 5 * time.Minute

// Reasons passkeys cannot be used.
const (
	ReasonNoAddress        = "public_address_missing"
	ReasonNotHTTPS         = "https_required"
	ReasonIPAddress        = "ip_address"
	ReasonDifferentAddress = "different_address"
)

var (
	// ErrMalformed means the browser's answer could not be read.
	ErrMalformed = errors.New("malformed passkey response")
	// ErrRefused means a check of the answer failed.
	ErrRefused = errors.New("passkey response refused")
	// ErrCounter means the signature counter did not increase, so a copy of the
	// passkey may be in use.
	ErrCounter = errors.New("passkey signature counter did not increase")
)

// Person is who a passkey belongs to. ID is their user ID, a random UUID that
// says nothing about them.
type Person struct{ ID, Username, DisplayName string }

// Credential is a registered passkey. It never includes a private key.
type Credential struct {
	ID, PublicKey  []byte
	SignCount      uint32
	Transports     []string
	BackupEligible bool
	BackedUp       bool
}

// Site is the address passkeys are registered for.
type Site struct {
	host, origin string
	web          *webauthn.WebAuthn
}

// NewSite returns the site for a public address, or the reason passkeys cannot
// be used there.
func NewSite(publicOrigin string) (*Site, string) {
	u, err := url.Parse(publicOrigin)
	if publicOrigin == "" || err != nil || u.Hostname() == "" {
		return nil, ReasonNoAddress
	}
	if u.Scheme != "https" {
		return nil, ReasonNotHTTPS
	}
	if net.ParseIP(u.Hostname()) != nil {
		return nil, ReasonIPAddress
	}
	web, err := webauthn.New(&webauthn.Config{
		RPID: u.Hostname(), RPDisplayName: "Consize", RPOrigins: []string{publicOrigin},
		AttestationPreference: protocol.PreferNoAttestation,
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey: protocol.ResidentKeyRequirementPreferred, UserVerification: protocol.VerificationRequired,
		},
		Timeouts: webauthn.TimeoutsConfig{
			Login:        webauthn.TimeoutConfig{Timeout: Lifetime, TimeoutUVD: Lifetime},
			Registration: webauthn.TimeoutConfig{Timeout: Lifetime, TimeoutUVD: Lifetime},
		},
		// Consize asks for no extensions and reads none. Some password managers
		// answer with one anyway, which changes nothing.
		ExtensionsUnsolicitedOutputPolicy: protocol.UnsolicitedOutputPolicyIgnore,
	})
	if err != nil {
		return nil, ReasonNoAddress
	}
	return &Site{host: u.Hostname(), origin: publicOrigin, web: web}, ""
}

// Host is the relying-party ID.
func (s *Site) Host() string {
	if s == nil {
		return ""
	}
	return s.host
}

// Origin is the only page address whose answers are accepted.
func (s *Site) Origin() string { return s.origin }

// StartRegistration returns the options for the browser and the challenge to
// keep. The passkeys the person already has are excluded.
func (s *Site) StartRegistration(p Person, existing []Credential) (any, string, error) {
	u, err := newUser(p, existing)
	if err != nil {
		return nil, "", err
	}
	creation, session, err := s.web.BeginRegistration(u, webauthn.WithExclusions(webauthn.Credentials(u.credentials).CredentialDescriptors()))
	if err != nil {
		return nil, "", err
	}
	return creation.Response, session.Challenge, nil
}

// FinishRegistration checks the browser's answer and returns the new passkey.
func (s *Site) FinishRegistration(p Person, challenge string, answer json.RawMessage) (Credential, error) {
	u, err := newUser(p, nil)
	if err != nil {
		return Credential{}, err
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(answer)
	if err != nil {
		return Credential{}, fault(ErrMalformed, err)
	}
	session := s.session(u, challenge)
	session.CredParams = webauthn.CredentialParametersDefault()
	made, err := s.web.CreateCredential(u, session, parsed)
	if err != nil {
		return Credential{}, fault(ErrRefused, err)
	}
	out := Credential{ID: made.ID, PublicKey: made.PublicKey, SignCount: made.Authenticator.SignCount,
		BackupEligible: made.Flags.BackupEligible, BackedUp: made.Flags.BackupState}
	// The browser reports transports unsigned. They are only a hint for the next
	// prompt, so unknown ones are dropped.
	for _, transport := range made.Transport {
		if knownTransports[transport] && len(out.Transports) < len(knownTransports) {
			out.Transports = append(out.Transports, string(transport))
		}
	}
	return out, nil
}

var knownTransports = map[protocol.AuthenticatorTransport]bool{
	protocol.USB: true, protocol.NFC: true, protocol.BLE: true, protocol.SmartCard: true, protocol.Hybrid: true, protocol.Internal: true,
}

// StartUse returns the options that ask for one of the person's passkeys, and
// the challenge to keep.
func (s *Site) StartUse(p Person, registered []Credential) (any, string, error) {
	u, err := newUser(p, registered)
	if err != nil {
		return nil, "", err
	}
	assertion, session, err := s.web.BeginLogin(u)
	if err != nil {
		return nil, "", err
	}
	return assertion.Response, session.Challenge, nil
}

// FinishUse checks a signature against the person's own passkeys. It returns
// the passkey with its new counter and backup state.
func (s *Site) FinishUse(p Person, registered []Credential, challenge string, answer json.RawMessage) (Credential, error) {
	u, err := newUser(p, registered)
	if err != nil {
		return Credential{}, err
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(answer)
	if err != nil {
		return Credential{}, fault(ErrMalformed, err)
	}
	used, err := s.web.ValidateLogin(u, s.session(u, challenge), parsed)
	if err != nil {
		return Credential{}, fault(ErrRefused, err)
	}
	if used.Authenticator.CloneWarning {
		return Credential{}, ErrCounter
	}
	return Credential{ID: used.ID, PublicKey: used.PublicKey, SignCount: used.Authenticator.SignCount,
		BackupEligible: used.Flags.BackupEligible, BackedUp: used.Flags.BackupState}, nil
}

// session rebuilds what the library compares an answer with. When a challenge
// expires is decided by whoever keeps it.
func (s *Site) session(u *user, challenge string) webauthn.SessionData {
	return webauthn.SessionData{Challenge: challenge, RelyingPartyID: s.host, UserID: u.id, UserVerification: protocol.VerificationRequired}
}

// fault keeps the library's explanation for the log.
func fault(kind, err error) error {
	var detail *protocol.Error
	if errors.As(err, &detail) {
		return fmt.Errorf("%w: %s %s", kind, detail.Details, detail.DevInfo)
	}
	return fmt.Errorf("%w: %s", kind, err)
}

type user struct {
	Person
	id          []byte
	credentials []webauthn.Credential
}

func newUser(p Person, registered []Credential) (*user, error) {
	id, err := uuid.Parse(p.ID)
	if err != nil {
		return nil, errors.New("a passkey needs a user id")
	}
	u := &user{Person: p, id: id[:]}
	for _, c := range registered {
		next := webauthn.Credential{ID: c.ID, PublicKey: c.PublicKey, Authenticator: webauthn.Authenticator{SignCount: c.SignCount},
			Flags: webauthn.CredentialFlags{UserPresent: true, UserVerified: true, BackupEligible: c.BackupEligible, BackupState: c.BackedUp}}
		for _, transport := range c.Transports {
			next.Transport = append(next.Transport, protocol.AuthenticatorTransport(transport))
		}
		u.credentials = append(u.credentials, next)
	}
	return u, nil
}

func (u *user) WebAuthnID() []byte                         { return u.id }
func (u *user) WebAuthnName() string                       { return u.Username }
func (u *user) WebAuthnDisplayName() string                { return u.DisplayName }
func (u *user) WebAuthnCredentials() []webauthn.Credential { return u.credentials }
