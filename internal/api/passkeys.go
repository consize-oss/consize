package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/consize-oss/consize/internal/passkey"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/store"
)

// A passkey that fails any check gets one answer, so the reply never says which
// check it was. The reason is in the log.
var refusePasskey = &refusal{http.StatusUnauthorized, "mfa_code_invalid", "the passkey was not accepted"}

var passkeyReasons = map[string]string{
	passkey.ReasonNoAddress:        "passkeys need auth.public_url, the address people open",
	passkey.ReasonNotHTTPS:         "passkeys need an HTTPS address in auth.public_url",
	passkey.ReasonIPAddress:        "passkeys need a host name in auth.public_url, not an IP address",
	passkey.ReasonDifferentAddress: "passkeys work only at the installation's own HTTPS address",
}

// configurePasskeys decides once, from the configuration, where passkeys work.
func (s *Server) configurePasskeys(st store.Store) {
	s.passkeys, s.passkeyReason = passkey.NewSite(s.transport.PublicOrigin())
	if factors, ok := st.(interface{ SetPasskeyHost(string) }); ok {
		factors.SetPasskeyHost(s.passkeys.Host())
	}
	if s.identities == nil || !s.auth.Enabled() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stale, err := s.identities.PasskeysElsewhere(ctx, s.passkeys.Host())
	if err != nil {
		slog.Warn("passkeys for another address could not be counted", "error", err)
	} else if stale.Passkeys > 0 {
		slog.Warn("some passkeys were registered for another address and do not work here", "passkeys", stale.Passkeys, "people", stale.People,
			"people_without_another_factor", stale.WithoutAnother, "registered_for", stale.Hosts, "address", s.passkeys.Host())
	}
}

// passkeySite returns where passkeys work if this request came through that
// address, and otherwise why they cannot be used.
func (s *Server) passkeySite(r *http.Request) (*passkey.Site, string) {
	if s.passkeys == nil {
		return nil, s.passkeyReason
	}
	connection := s.transport.Describe(r)
	if !connection.Secure || "https://"+strings.TrimSuffix(strings.ToLower(connection.Host), ":443") != s.passkeys.Origin() {
		return nil, passkey.ReasonDifferentAddress
	}
	return s.passkeys, ""
}

func (s *Server) needPasskeySite(w http.ResponseWriter, r *http.Request) (*passkey.Site, bool) {
	site, reason := s.passkeySite(r)
	if site == nil {
		writeConflict(w, http.StatusConflict, "passkey_unavailable", passkeyReasons[reason])
	}
	return site, site != nil
}

func passkeyPerson(user store.User) passkey.Person {
	name := user.DisplayName
	if name == "" {
		name = user.Username
	}
	return passkey.Person{ID: user.ID, Username: user.Username, DisplayName: name}
}

// workingPasskeys are a person's own passkeys for this address.
func (s *Server) workingPasskeys(ctx context.Context, site *passkey.Site, userID string) ([]passkey.Credential, map[string]string, error) {
	factors, err := s.identities.ListMFAFactors(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	var out []passkey.Credential
	ids := map[string]string{}
	for _, f := range factors {
		if f.Type == store.FactorPasskey && f.Works(site.Host()) {
			out = append(out, passkey.Credential{ID: f.CredentialID, PublicKey: f.PublicKey, SignCount: f.SignCount,
				Transports: f.Transports, BackupEligible: f.BackupEligible, BackedUp: f.BackedUp})
			ids[string(f.CredentialID)] = f.ID
		}
	}
	return out, ids, nil
}

type passkeyOptions struct {
	EnrolmentID string `json:"enrolment_id,omitempty"`
	PublicKey   any    `json:"public_key"`
}

// keepChallenge stores what the browser was asked, and when that lapses.
func (s *Server) keepChallenge(ctx context.Context, c caller, site *passkey.Site, purpose, challenge string) (string, error) {
	return s.identities.StartPasskeyChallenge(ctx, store.PasskeyChallenge{SessionID: c.session.Session.ID, Purpose: purpose, Challenge: challenge,
		RelyingParty: site.Host(), ExpiresAt: s.sessions.Now().Add(passkey.Lifetime)})
}

func (s *Server) handleStartPasskey(w http.ResponseWriter, r *http.Request, c caller) {
	site, ok := s.needPasskeySite(w, r)
	if !ok {
		return
	}
	ctx, user := r.Context(), c.session.User
	factors, err := s.identities.ListMFAFactors(ctx, user.ID)
	if err != nil {
		unavailable(w, "factors unavailable", err)
		return
	}
	if len(confirmedFactors(factors)) >= store.MaxConfirmedFactors {
		writeValidation(w, "factors", "this account already has the most factors allowed, remove one first")
		return
	}
	existing, _, err := s.workingPasskeys(ctx, site, user.ID)
	if err != nil {
		unavailable(w, "factors unavailable", err)
		return
	}
	options, challenge, err := site.StartRegistration(passkeyPerson(user), existing)
	if err != nil {
		unavailable(w, "passkey registration not started", err)
		return
	}
	id, err := s.keepChallenge(ctx, c, site, store.PasskeyRegister, challenge)
	if err != nil {
		unavailable(w, "passkey registration not started", err)
		return
	}
	writeJSON(w, http.StatusOK, passkeyOptions{EnrolmentID: id, PublicKey: options})
}

func (s *Server) handleRegisterPasskey(w http.ResponseWriter, r *http.Request, c caller) {
	var in struct {
		EnrolmentID string          `json:"enrolment_id"`
		Label       string          `json:"label"`
		Credential  json.RawMessage `json:"credential"`
	}
	if !decodeAccess(w, r, &in) {
		return
	}
	if in.EnrolmentID == "" || len(in.EnrolmentID) > 64 || !present(in.Credential) {
		refuseInvalidRequest.write(w)
		return
	}
	if n := utf8.RuneCountInString(in.Label); n < 1 || n > maxFactorLabel {
		writeValidation(w, "label", "give the factor a name of 1 to 128 characters")
		return
	}
	site, ok := s.needPasskeySite(w, r)
	if !ok {
		return
	}
	ctx, user := r.Context(), c.session.User
	connection := s.transport.Describe(r)
	held, err := session.Token(r, connection)
	if err != nil {
		refuseInsecure.write(w)
		return
	}
	// The challenge is used up before the answer is looked at.
	asked, err := s.identities.TakePasskeyChallenge(ctx, c.session.Session.ID, store.PasskeyRegister, in.EnrolmentID)
	if errors.Is(err, store.ErrIdentityNotFound) || err == nil && asked.RelyingParty != site.Host() {
		writeValidation(w, "enrolment_id", "this setup was not found or has expired, start again")
		return
	}
	if err != nil {
		unavailable(w, "passkey challenge unavailable", err)
		return
	}
	made, err := site.FinishRegistration(passkeyPerson(user), asked.Challenge, in.Credential)
	if errors.Is(err, passkey.ErrMalformed) {
		refuseInvalidRequest.write(w)
		return
	}
	if err != nil {
		slog.Warn("passkey registration refused", "error", err)
		writeValidation(w, "credential", "the passkey could not be verified, start again")
		return
	}
	codes, hashes, err := newRecoverySet()
	if err != nil {
		unavailable(w, "no random source for recovery codes", err)
		return
	}
	factor, first, err := s.identities.RegisterPasskey(ctx, store.NewPasskey{UserID: user.ID, Label: in.Label, CredentialID: made.ID, PublicKey: made.PublicKey,
		SignCount: made.SignCount, Transports: made.Transports, BackupEligible: made.BackupEligible, BackedUp: made.BackedUp, RelyingParty: site.Host(),
		RecoveryCodes: hashes, KeepSessionID: c.session.Session.ID})
	switch {
	case errors.Is(err, store.ErrPasskeyRegistered):
		writeValidation(w, "credential", "this passkey is already registered")
	case errors.Is(err, store.ErrTooManyFactors):
		writeValidation(w, "factors", "this account already has the most factors allowed, remove one first")
	case errors.Is(err, store.ErrInvalidIdentityInput):
		writeValidation(w, "label", "the name cannot be used")
	case err != nil:
		unavailable(w, "passkey not registered", err)
	default:
		if !first {
			codes = nil
		}
		s.finishEnrolment(w, r, connection, held, http.StatusCreated, factor, codes)
	}
}

// startPasskeyUse asks for one of the person's passkeys.
func (s *Server) startPasskeyUse(purpose string) func(http.ResponseWriter, *http.Request, caller) {
	return func(w http.ResponseWriter, r *http.Request, c caller) {
		site, ok := s.needPasskeySite(w, r)
		if !ok {
			return
		}
		ctx, user := r.Context(), c.session.User
		registered, _, err := s.workingPasskeys(ctx, site, user.ID)
		if err != nil {
			unavailable(w, "factors unavailable", err)
			return
		}
		if len(registered) == 0 {
			writeConflict(w, http.StatusConflict, "passkey_unavailable", "you have no passkey for this address")
			return
		}
		options, challenge, err := site.StartUse(passkeyPerson(user), registered)
		if err == nil {
			_, err = s.keepChallenge(ctx, c, site, purpose, challenge)
		}
		if err != nil {
			unavailable(w, "passkey challenge not started", err)
			return
		}
		writeJSON(w, http.StatusOK, passkeyOptions{PublicKey: options})
	}
}

// checkPasskey checks an answer to the session's challenge. The attempt has
// been counted. If it returns false the request has been answered.
func (s *Server) checkPasskey(w http.ResponseWriter, r *http.Request, c caller, site *passkey.Site, purpose string, answer json.RawMessage, try *attempt) bool {
	ctx, user := r.Context(), c.session.User
	reject := func(reason string, err error) bool {
		slog.Warn("passkey refused", "reason", reason, "error", err)
		s.rejectCode(w, r, c, "passkey", reason, try)
		return false
	}
	fail := func(what string, err error) bool {
		try.dropped()
		unavailable(w, what, err)
		return false
	}
	asked, err := s.identities.TakePasskeyChallenge(ctx, c.session.Session.ID, purpose, "")
	if errors.Is(err, store.ErrIdentityNotFound) || err == nil && asked.RelyingParty != site.Host() {
		return reject("no_challenge", err)
	}
	if err != nil {
		return fail("passkey challenge unavailable", err)
	}
	registered, ids, err := s.workingPasskeys(ctx, site, user.ID)
	if err != nil {
		return fail("factors unavailable", err)
	}
	used, err := site.FinishUse(passkeyPerson(user), registered, asked.Challenge, answer)
	switch {
	case errors.Is(err, passkey.ErrCounter):
		return reject("counter", err)
	case err != nil:
		return reject("not_verified", err)
	}
	_, err = s.identities.UsePasskey(ctx, store.PasskeyUse{UserID: user.ID, FactorID: ids[string(used.ID)], RelyingParty: site.Host(), SignCount: used.SignCount, BackedUp: used.BackedUp})
	if errors.Is(err, store.ErrPasskeyCounter) {
		return reject("counter", err)
	}
	if err != nil {
		return fail("passkey use not recorded", err)
	}
	return true
}

// present reports whether a JSON value was sent and is not null.
func present(value json.RawMessage) bool { return len(value) > 0 && string(value) != "null" }

// reauthenticateWithPasskey confirms an identity without the password: the
// passkey checks the person with a fingerprint, face or PIN.
func (s *Server) reauthenticateWithPasskey(w http.ResponseWriter, r *http.Request, c caller, answer json.RawMessage) {
	site, ok := s.needPasskeySite(w, r)
	if !ok {
		return
	}
	connection := s.transport.Describe(r)
	held, err := session.Token(r, connection)
	if err != nil {
		refuseInsecure.write(w)
		return
	}
	try, ok := s.beginCodeAttempt(w, r, c)
	if !ok || !s.checkPasskey(w, r, c, site, store.PasskeyConfirm, answer, try) {
		return
	}
	try.succeeded()
	s.finishReauthentication(w, r, connection, held, "passkey")
}
