package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/consize-oss/consize/internal/limit"
	"golang.org/x/net/idna"
	"golang.org/x/text/unicode/norm"
)

// Identity storage holds human accounts: users, credentials, sessions and the
// one-time tokens that create them. It needs the PostgreSQL store. The memory
// and file-backed stores do not implement IdentityStore, and RequireIdentityStore
// reports that clearly.
//
// The interface never accepts a plaintext password, token or recovery code.
// Callers pass hashes, and the store refuses input that is not shaped like one.
// TOTP secrets are the one secret the verifier needs in the clear, so the store
// seals them with a key supplied from outside the database.

const (
	RoleViewer   = "viewer"
	RoleOperator = "operator"
	RoleAdmin    = "admin"

	UserActive   = "active"
	UserDisabled = "disabled"

	PurposeSetup             = "setup"
	PurposeInvitation        = "invitation"
	PurposeEmailVerification = "email_verification"
	PurposeReset             = "password_reset"

	FactorTOTP    = "totp"
	FactorPasskey = "passkey"

	AuthLocal = "password"
	AuthOIDC  = "oidc"

	MFANotRequired = "not_required"
	MFAPending     = "pending"
	MFAVerified    = "verified"
	// MFARecovered is a session that signed in with a recovery code. It can
	// manage its own factors and nothing else until a new factor is set up.
	MFARecovered = "recovered"

	InvitationPending  = "pending"
	InvitationAccepted = "accepted"
	InvitationRevoked  = "revoked"
)

// identityFault is the type of every error this file returns on purpose. Its
// text is fixed, so an error can be logged or shown without leaking a
// credential, a token or a connection string.
type identityFault struct{ message string }

func (e *identityFault) Error() string { return e.message }

var (
	ErrIdentityUnsupported    = &identityFault{"human accounts need the postgres store; the memory and file-backed stores do not hold identity records"}
	ErrIdentityNotFound       = &identityFault{"identity record not found"}
	ErrIdentifierTaken        = &identityFault{"username or email address is already in use"}
	ErrInvalidIdentifier      = &identityFault{"invalid username or email address"}
	ErrInvalidCredential      = &identityFault{"credential material is not in the expected hashed form"}
	ErrInvalidIdentityInput   = &identityFault{"invalid identity input"}
	ErrLastAdministrator      = &identityFault{"the last active administrator cannot be disabled, demoted or removed"}
	ErrSetupCompleted         = &identityFault{"first-administrator setup is already complete"}
	ErrSingleUseInvalid       = &identityFault{"token is invalid, expired or already used"}
	ErrExternalIdentityLinked = &identityFault{"external identity is already linked"}
	ErrRecoveryCodeUsed       = &identityFault{"recovery code is already used or revoked"}
	ErrCredentialChanged      = &identityFault{"the password changed while it was being checked"}
	ErrSessionInactive        = &identityFault{"session is revoked or expired"}
	ErrSignInGuard            = &identityFault{"local sign-in can be disabled only after a successful SSO administrator sign-in"}
	ErrInvitationUnavailable  = &identityFault{"invitation is not pending"}
	ErrInvitationPending      = &identityFault{"that address already has a pending invitation"}
	ErrInvitationExpired      = &identityFault{"invitation has expired"}
	ErrInvitationUsed         = &identityFault{"invitation was already accepted"}
	ErrInvitationCancelled    = &identityFault{"invitation was cancelled or replaced"}
	ErrInvitationIdentity     = &identityFault{"the identity does not match the invited address"}
	ErrInviterNotAuthorized   = &identityFault{"the inviter may not grant this access"}
	ErrPasskeyRegistered      = &identityFault{"passkey credential is already registered"}
	ErrPasskeyCounter         = &identityFault{"passkey signature counter did not increase; the authenticator may be cloned"}
	ErrKeyMissing             = &identityFault{"the identity secret key is not configured"}
	ErrKeyUnknown             = &identityFault{"the key that sealed this secret is not in the configured keyring"}
	ErrKeyWrong               = &identityFault{"the configured identity secret key cannot decrypt this secret; check the key"}
	ErrCodeRejected           = &identityFault{"the code was not accepted"}
	ErrLastFactor             = &identityFault{"the last factor of a person who must use MFA cannot be removed"}
	ErrTooManyFactors         = &identityFault{"the person already has the most factors allowed"}
)

// IdentityError reports a database failure without the database's own message,
// which can carry values. Code is the PostgreSQL SQLSTATE.
type IdentityError struct {
	Op   string
	Code string
}

func (e *IdentityError) Error() string {
	if e.Code == "" {
		return "identity store: " + e.Op + " failed"
	}
	return "identity store: " + e.Op + " failed (database error " + e.Code + ")"
}

type User struct {
	ID                 string     `json:"id"`
	Username           string     `json:"username"`
	UsernameNormalized string     `json:"username_normalized"`
	Email              string     `json:"email"`
	EmailNormalized    string     `json:"email_normalized"`
	EmailVerifiedAt    *time.Time `json:"email_verified_at,omitempty"`
	DisplayName        string     `json:"display_name"`
	Role               string     `json:"role"`
	CanApprove         bool       `json:"can_approve"`
	Status             string     `json:"status"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
	DisabledAt         *time.Time `json:"disabled_at,omitempty"`
	// MustEnrolMFA is set after an administrator resets the person's factors.
	MustEnrolMFA bool `json:"-"`
}

type NewUser struct {
	Username      string
	Email         string
	DisplayName   string
	Role          string
	CanApprove    bool
	EmailVerified bool
}

type PasswordCredential struct {
	UserID    string    `json:"user_id"`
	Hash      string    `json:"-"`
	ChangedAt time.Time `json:"changed_at"`
}

type MFAFactor struct {
	ID           string     `json:"id"`
	UserID       string     `json:"user_id"`
	Type         string     `json:"type"`
	Label        string     `json:"label"`
	CredentialID []byte     `json:"-"`
	PublicKey    []byte     `json:"-"`
	SignCount    uint32     `json:"sign_count"`
	ConfirmedAt  *time.Time `json:"confirmed_at,omitempty"`
	LastUsedAt   *time.Time `json:"last_used_at,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	// The rest describes a passkey. RelyingParty is the host name it works on.
	RelyingParty   string   `json:"relying_party,omitempty"`
	Transports     []string `json:"transports,omitempty"`
	BackupEligible bool     `json:"backup_eligible,omitempty"`
	BackedUp       bool     `json:"backed_up,omitempty"`
}

// RecoveryCodeHash is one recovery code as the caller hashed it. The store
// keeps the salt and the 32-byte hash and never sees the code.
type RecoveryCodeHash struct {
	Salt []byte
	Hash []byte
}

type RecoveryCode struct {
	ID        string
	UserID    string
	SetID     string
	Salt      []byte
	Hash      []byte
	CreatedAt time.Time
}

type Session struct {
	ID                string     `json:"id"`
	UserID            string     `json:"user_id"`
	AuthMethod        string     `json:"auth_method"`
	MFAState          string     `json:"mfa_state"`
	CreatedAt         time.Time  `json:"created_at"`
	LastSeenAt        time.Time  `json:"last_seen_at"`
	IdleExpiresAt     time.Time  `json:"idle_expires_at"`
	AbsoluteExpiresAt time.Time  `json:"absolute_expires_at"`
	LastStrongAuthAt  *time.Time `json:"last_strong_auth_at,omitempty"`
	RevokedAt         *time.Time `json:"revoked_at,omitempty"`
	RevokedReason     string     `json:"revoked_reason,omitempty"`
}

type NewSession struct {
	TokenHash         []byte
	UserID            string
	AuthMethod        string
	MFAState          string
	IdleExpiresAt     time.Time
	AbsoluteExpiresAt time.Time
	StrongAuth        bool
	// CredentialChangedAt is set for a password sign-in. The session starts only
	// if the password has not changed since it was checked.
	CredentialChangedAt *time.Time
}

type ExternalIdentity struct {
	Issuer   string    `json:"issuer"`
	Subject  string    `json:"subject"`
	UserID   string    `json:"user_id"`
	LinkedAt time.Time `json:"linked_at"`
}

type OneTimeToken struct {
	ID        string     `json:"id"`
	Purpose   string     `json:"purpose"`
	UserID    string     `json:"user_id,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	UsedAt    *time.Time `json:"used_at,omitempty"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

// SetupLifetime is how long a setup token works, set in ADR 0005.
const SetupLifetime = time.Hour

type NewOneTimeToken struct {
	Purpose   string
	Hash      []byte
	UserID    string // required for email verification and password reset
	ExpiresAt time.Time
}

// How the current link of an invitation reached the person. Only a link that
// Consize queued by email can mark the address verified.
const (
	DeliveryNotConfigured = "not_configured"
	DeliveryEmail         = "email"
	DeliveryFailed        = "failed"
)

type Invitation struct {
	ID             string     `json:"id"`
	Email          string     `json:"email"`
	Role           string     `json:"role"`
	CanApprove     bool       `json:"can_approve"`
	InvitedBy      string     `json:"invited_by"`
	Status         string     `json:"status"`
	TokenID        string     `json:"token_id,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	ResentAt       *time.Time `json:"resent_at,omitempty"`
	AcceptedAt     *time.Time `json:"accepted_at,omitempty"`
	AcceptedUserID string     `json:"accepted_user_id,omitempty"`
	RevokedAt      *time.Time `json:"revoked_at,omitempty"`
	// Delivery is one of the Delivery constants. MessageFailed is true when the
	// queued message ended without being accepted by the mail server.
	Delivery      string `json:"delivery"`
	MessageFailed bool   `json:"message_failed,omitempty"`
}

// Live reports whether the link can still be used at the given time.
func (i Invitation) Live(now time.Time) bool {
	return i.Status == InvitationPending && i.ExpiresAt.After(now)
}

type NewInvitation struct {
	Email      string
	Role       string
	CanApprove bool
	InvitedBy  string
	TokenHash  []byte
	ExpiresAt  time.Time
	Delivery   string
}

// ResendInvitation gives a pending invitation a new link. The old one stops
// working and the lifetime starts again.
type ResendInvitation struct {
	ID        string
	TokenHash []byte
	ExpiresAt time.Time
	Delivery  string
}

// InvitationQuery pages through invitations, newest first. Status is empty for
// all of them, or pending, accepted, expired or cancelled.
type InvitationQuery struct {
	Status string
	Limit  int
	After  *InvitationCursor
}

type InvitationCursor struct {
	CreatedAt time.Time
	ID        string
}

type InvitationPage struct {
	Invitations []Invitation
	HasMore     bool
}

// AcceptInvitationInput creates the invited account. PasswordHash is empty for
// an account that will sign in through SSO; External then links that identity
// in the same transaction. With a password, the address is marked verified only
// if Consize queued the link by email, because a link delivered by hand does not
// prove control of the mailbox. With SSO the provider must return the invited
// address as verified, which also verifies it here.
type AcceptInvitationInput struct {
	TokenHash    []byte
	Username     string
	DisplayName  string
	PasswordHash string
	External     *ExternalIdentityInput
}

// ExternalIdentityInput is what a provider's verified ID token says.
type ExternalIdentityInput struct {
	Issuer        string
	Subject       string
	Email         string
	EmailVerified bool
}

type FirstAdministrator struct {
	SetupTokenHash []byte
	Username       string
	Email          string
	DisplayName    string
	PasswordHash   string
}

type IdentityInstance struct {
	SetupCompletedAt   *time.Time      `json:"setup_completed_at,omitempty"`
	LocalSignInEnabled bool            `json:"local_sign_in_enabled"`
	SSOVerifiedAt      *time.Time      `json:"sso_verified_at,omitempty"`
	SignInSettings     json.RawMessage `json:"sign_in_settings"`
	UpdatedAt          time.Time       `json:"updated_at"`
}

type IdentityPurge struct {
	OneTime    int `json:"one_time"`
	Sessions   int `json:"sessions"`
	Limits     int `json:"limits"`
	Enrolments int `json:"enrolments"`
}

type IdentityStore interface {
	CreateUser(ctx context.Context, user NewUser) (User, error)
	GetUser(ctx context.Context, id string) (User, error)
	// FindUser looks a person up by username or email address in any case or
	// Unicode form that normalizes to the same identifier.
	FindUser(ctx context.Context, identifier string) (User, error)
	UpdateUserAccess(ctx context.Context, id, role string, canApprove bool) (User, error)
	// DisableUser disables the account and revokes its sessions.
	DisableUser(ctx context.Context, id string) (User, error)
	MarkEmailVerified(ctx context.Context, id string) (User, error)

	SetPasswordHash(ctx context.Context, userID, hash string) error
	GetPasswordCredential(ctx context.Context, userID string) (PasswordCredential, error)
	// UpgradePasswordHash replaces the hash of an unchanged password. It does
	// nothing if the stored hash is no longer old.
	UpgradePasswordHash(ctx context.Context, userID, old, hash string) error

	AddTOTPFactor(ctx context.Context, userID, label string, secret []byte) (MFAFactor, error)
	AddPasskeyFactor(ctx context.Context, userID, label string, credentialID, publicKey []byte, signCount uint32) (MFAFactor, error)
	ListMFAFactors(ctx context.Context, userID string) ([]MFAFactor, error)
	ConfirmMFAFactor(ctx context.Context, id string) (MFAFactor, error)
	RecordMFAFactorUse(ctx context.Context, id string, signCount *uint32) (MFAFactor, error)
	OpenTOTPSecret(ctx context.Context, factorID string) ([]byte, error)
	// RotateSecretKey re-seals every TOTP secret, the email password and waiting
	// messages under the keyring's primary key.
	RotateSecretKey(ctx context.Context) (int, error)

	// StartTOTPEnrolment stores a new unconfirmed TOTP factor and discards the
	// person's earlier unconfirmed ones.
	StartTOTPEnrolment(ctx context.Context, userID string, secret []byte) (MFAFactor, error)
	// ConfirmTOTPEnrolment checks a code against an unconfirmed factor, activates
	// it and, for a person's first factor, stores their recovery codes, all in
	// one transaction. The bool reports whether the recovery codes were stored.
	ConfirmTOTPEnrolment(ctx context.Context, request ConfirmTOTP) (MFAFactor, bool, error)
	// UseTOTP checks a code against the person's confirmed TOTP factors. Of any
	// number of simultaneous uses of one code, at most one is accepted.
	UseTOTP(ctx context.Context, userID string, verify TOTPVerify) (MFAFactor, error)
	// RemoveMFAFactor deletes a factor. It refuses to remove the last confirmed
	// factor of a person who must use MFA, and ends the person's other sessions.
	RemoveMFAFactor(ctx context.Context, userID, factorID, keepSessionID string) error
	RenameMFAFactor(ctx context.Context, userID, factorID, label string) (MFAFactor, error)

	// StartPasskeyChallenge stores a challenge in place of the session's earlier
	// one for the same purpose, and returns its ID.
	StartPasskeyChallenge(ctx context.Context, challenge PasskeyChallenge) (string, error)
	// TakePasskeyChallenge uses up a session's challenge, whatever the answer.
	TakePasskeyChallenge(ctx context.Context, sessionID, purpose, id string) (PasskeyChallenge, error)
	// RegisterPasskey stores a verified passkey and, for a person's first factor,
	// their recovery codes. The bool reports whether the codes were stored.
	RegisterPasskey(ctx context.Context, passkey NewPasskey) (MFAFactor, bool, error)
	UsePasskey(ctx context.Context, use PasskeyUse) (MFAFactor, error)
	// PasskeysElsewhere counts passkeys that do not work on the given host name.
	PasskeysElsewhere(ctx context.Context, host string) (PasskeysElsewhere, error)

	ReplaceRecoveryCodes(ctx context.Context, userID string, codes []RecoveryCodeHash) (setID string, err error)
	ListUnusedRecoveryCodes(ctx context.Context, userID string) ([]RecoveryCode, error)
	UseRecoveryCode(ctx context.Context, id string) error

	CreateSession(ctx context.Context, session NewSession) (Session, error)
	GetSessionByTokenHash(ctx context.Context, hash []byte) (Session, error)
	TouchSession(ctx context.Context, id string, idleExpiresAt time.Time) (Session, error)
	UpdateSessionAuth(ctx context.Context, id, mfaState string, strongAuth bool) (Session, error)
	RevokeSession(ctx context.Context, id, reason string) error
	RevokeUserSessions(ctx context.Context, userID, reason string) (int, error)

	LinkExternalIdentity(ctx context.Context, issuer, subject, userID string) (ExternalIdentity, error)
	FindExternalIdentity(ctx context.Context, issuer, subject string) (ExternalIdentity, error)

	CreateOneTimeToken(ctx context.Context, token NewOneTimeToken) (OneTimeToken, error)
	// GetOneTimeToken returns a token in any state, without using it.
	GetOneTimeToken(ctx context.Context, purpose string, hash []byte) (OneTimeToken, error)
	// ConsumeOneTimeToken marks a token used. Of any number of simultaneous
	// calls with the same token, exactly one succeeds.
	ConsumeOneTimeToken(ctx context.Context, purpose string, hash []byte) (OneTimeToken, error)

	// CreateInvitation refuses an address that has an account
	// (ErrIdentifierTaken) or a live invitation (ErrInvitationPending), and an
	// inviter who is not an active administrator (ErrInviterNotAuthorized).
	CreateInvitation(ctx context.Context, invitation NewInvitation) (Invitation, error)
	GetInvitation(ctx context.Context, id string) (Invitation, error)
	ListInvitations(ctx context.Context, query InvitationQuery) (InvitationPage, error)
	// RevokeInvitation and ResendInvitation return ErrInvitationUnavailable for
	// an invitation that is no longer pending.
	RevokeInvitation(ctx context.Context, id string) (Invitation, error)
	ResendInvitation(ctx context.Context, input ResendInvitation) (Invitation, error)
	// MarkInvitationDeliveryFailed records that the message for the invitation's
	// current link could not be queued.
	MarkInvitationDeliveryFailed(ctx context.Context, id, tokenID string) error
	// InspectInvitation reads the invitation a link belongs to without using it.
	// It returns ErrSingleUseInvalid for an unknown link, and
	// ErrInvitationExpired, ErrInvitationUsed or ErrInvitationCancelled.
	InspectInvitation(ctx context.Context, tokenHash []byte) (Invitation, error)
	// AcceptInvitation checks the inviter again, creates the account, links the
	// identity and consumes the link in one transaction. Whatever fails leaves
	// no account and the invitation usable.
	AcceptInvitation(ctx context.Context, input AcceptInvitationInput) (User, error)

	GetIdentityInstance(ctx context.Context) (IdentityInstance, error)
	// CreateFirstAdministrator consumes the setup token, creates the account and
	// records that setup is complete in one transaction.
	CreateFirstAdministrator(ctx context.Context, input FirstAdministrator) (User, error)
	UpdateSignInSettings(ctx context.Context, localSignInEnabled bool, settings json.RawMessage) (IdentityInstance, error)
	RecordSSOVerified(ctx context.Context) (IdentityInstance, error)

	// ReserveAttempt counts an attempt before its result is known, or refuses
	// it. SettleAttempt takes it back if it was not a wrong guess.
	ReserveAttempt(ctx context.Context, rules []limit.Rule) (limit.Decision, error)
	SettleAttempt(ctx context.Context, counted []limit.Rule, succeeded bool) error
	// ClearAttempts removes the limits on a username, email or address, and
	// returns how many counters it reset.
	ClearAttempts(ctx context.Context, target string) (int, error)

	// RecoverAdministrator restores one account for the operator of the
	// installation. See docs/engineering/administrator-recovery.md.
	RecoverAdministrator(ctx context.Context, request RecoveryRequest) (RecoveryResult, error)
	// CompletePasswordReset spends a reset value, sets the password and ends
	// the person's sessions.
	CompletePasswordReset(ctx context.Context, tokenHash []byte, passwordHash string) (User, error)
	// LocalSignInAllowed reports whether a person may sign in locally while
	// local sign-in is off for everyone else. LocalSignInExceptionsActive
	// reports whether anyone may.
	LocalSignInAllowed(ctx context.Context, userID string) (bool, error)
	LocalSignInExceptionsActive(ctx context.Context) (bool, error)
	ListAdministratorNotices(ctx context.Context, userID string) ([]AdministratorNotice, error)
	DismissAdministratorNotice(ctx context.Context, userID, noticeID string) error

	// PurgeExpiredIdentity removes tokens and sessions that expired, were used
	// or were revoked before the cutoff. It never touches audit events.
	PurgeExpiredIdentity(ctx context.Context, before time.Time) (IdentityPurge, error)
}

// RequireIdentityStore returns the identity store behind a runtime store, or
// ErrIdentityUnsupported when it is the memory or file-backed store. Startup
// code that enables human accounts calls it and stops on the error.
func RequireIdentityStore(st any) (IdentityStore, error) {
	if identity, ok := st.(IdentityStore); ok {
		return identity, nil
	}
	return nil, ErrIdentityUnsupported
}

const (
	// IdentityPurgeInterval is how often expired tokens and sessions are removed.
	IdentityPurgeInterval = time.Hour
	// IdentityPurgeRetention is how long an expired, used or revoked token or
	// session is kept before it is removed, so that a person who reports a
	// link that "just stopped working" can still be diagnosed.
	IdentityPurgeRetention = 24 * time.Hour
)

// RunIdentityPurge removes expired identity records once at start and then every
// interval until ctx ends. report receives each result; its error is safe to log.
func RunIdentityPurge(ctx context.Context, st IdentityStore, interval, retention time.Duration, report func(IdentityPurge, error)) {
	run := func() {
		purged, err := st.PurgeExpiredIdentity(ctx, time.Now().Add(-retention))
		if report != nil && ctx.Err() == nil {
			report(purged, err)
		}
	}
	run()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

var (
	usernamePattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{2,63}$`)
	emailLocalPattern  = regexp.MustCompile("^[a-z0-9!#$%&'*+/=?^_`{|}~-]+(\\.[a-z0-9!#$%&'*+/=?^_`{|}~-]+)*$")
	domainLabelPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	passwordHashForm   = regexp.MustCompile(`^\$[a-z0-9-]+(\$[^$\s]+){2,}$`)
)

// NormalizeUsername returns the display form and the normalized form of a
// username. Normalization applies Unicode NFKC and lower case, so full-width
// and compatibility forms fold onto the plain letters. Only ASCII letters,
// digits, dot, underscore and hyphen are accepted afterwards, which refuses
// look-alike letters from other scripts instead of guessing at them.
func NormalizeUsername(username string) (display, normalized string, err error) {
	display = strings.TrimSpace(username)
	normalized = strings.ToLower(norm.NFKC.String(display))
	if !usernamePattern.MatchString(normalized) {
		return "", "", fmt.Errorf("%w: a username is 3 to 64 characters from a-z, 0-9, '.', '_' and '-'", ErrInvalidIdentifier)
	}
	return display, normalized, nil
}

// AttemptIdentifier is the form in which a typed username or email is counted.
// It accepts anything, because wrong guesses are often not valid names.
func AttemptIdentifier(value string) string {
	normalize := NormalizeUsername
	if strings.Contains(value, "@") {
		normalize = NormalizeEmail
	}
	if _, normalized, err := normalize(value); err == nil {
		return normalized
	}
	return strings.ToLower(strings.TrimSpace(value))
}

// NormalizeEmail returns the display form and the normalized form of an email
// address. The domain is converted to its ASCII (punycode) form, so a domain
// that only looks like another one stays distinct. The local part must be
// ASCII, so it cannot contain look-alike letters.
func NormalizeEmail(email string) (display, normalized string, err error) {
	display = strings.TrimSpace(email)
	folded := strings.ToLower(norm.NFKC.String(display))
	at := strings.LastIndex(folded, "@")
	if at < 1 || at == len(folded)-1 {
		return "", "", fmt.Errorf("%w: an email address needs a local part and a domain", ErrInvalidIdentifier)
	}
	local, domain := folded[:at], folded[at+1:]
	if len(local) > 64 || !emailLocalPattern.MatchString(local) {
		return "", "", fmt.Errorf("%w: the part before @ must be ASCII and at most 64 characters", ErrInvalidIdentifier)
	}
	ascii, convertErr := idna.Lookup.ToASCII(domain)
	if convertErr != nil || ascii == "" || len(ascii) > 253 {
		return "", "", fmt.Errorf("%w: the domain is not valid", ErrInvalidIdentifier)
	}
	for _, label := range strings.Split(ascii, ".") {
		if !domainLabelPattern.MatchString(label) {
			return "", "", fmt.Errorf("%w: the domain is not valid", ErrInvalidIdentifier)
		}
	}
	return display, local + "@" + ascii, nil
}

func validatePasswordHash(hash string) error {
	if len(hash) > 512 || !passwordHashForm.MatchString(hash) {
		return ErrInvalidCredential
	}
	return nil
}

func validateTokenHash(hash []byte) error {
	if len(hash) != sha256.Size {
		return ErrInvalidCredential
	}
	return nil
}

func validateRole(role string) error {
	switch role {
	case RoleViewer, RoleOperator, RoleAdmin:
		return nil
	}
	return fmt.Errorf("%w: role must be viewer, operator or admin", ErrInvalidIdentityInput)
}

// NewOneTimeSecret returns a random 256-bit secret for a link or a session
// cookie, and the SHA-256 hash the store keeps. The secret itself is shown to
// the person once and never stored.
func NewOneTimeSecret() (value string, hash []byte, err error) {
	raw := make([]byte, 32)
	if _, err = rand.Read(raw); err != nil {
		return "", nil, err
	}
	value = base64.RawURLEncoding.EncodeToString(raw)
	return value, HashOneTimeSecret(value), nil
}

// HashOneTimeSecret is the hash the store expects for a secret from
// NewOneTimeSecret. A fast hash is right here because the input is 256 random
// bits, not a person's password.
func HashOneTimeSecret(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}
