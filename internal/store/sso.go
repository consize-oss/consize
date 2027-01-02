package store

import (
	"context"
	"errors"
	"time"
)

// SSOProvider is the configured OIDC provider. At most one of SealedCredential and
// CredentialEnv is set.
type SSOProvider struct {
	DisplayName      string
	IssuerURL        string
	ClientID         string
	CredentialKeyID  string
	SealedCredential []byte
	CredentialEnv    string
	Scopes           []string
	GroupClaim       string
	CACertificate    string
	UninvitedAccess  string
	DefaultRole      string
	Enabled          bool
	// Revision changes with any setting that affects the connection.
	Revision       int64
	TestedRevision int64
	TestedAt       *time.Time
	TestedCallback string
	// TestedCredential is a digest of an environment secret as tested.
	TestedCredential []byte
	// EnabledCallback is the address it was enabled for.
	EnabledCallback string
	// EnabledAt is when it was last turned on.
	EnabledAt *time.Time
	UpdatedAt time.Time
}

// SSOTestAttempt is one test sign-in that has been sent to the provider.
type SSOTestAttempt struct {
	StateHash    []byte
	SessionID    string
	Nonce        string
	CodeVerifier string
	Revision     int64
	CallbackURL  string
	ExpiresAt    time.Time
}

// SSOSignInAttempt is one person's sign-in that has been sent to the provider.
type SSOSignInAttempt struct {
	StateHash    []byte
	BindingHash  []byte
	Nonce        string
	CodeVerifier string
	Revision     int64
	CallbackURL  string
	ReturnTo     string
	ExpiresAt    time.Time
	// LinkSessionID is set when a signed-in person is connecting their account.
	// Only that session can finish the attempt.
	LinkSessionID string
}

// MaxSSOSignInAttempts bounds how many sign-ins can be unfinished at once.
const MaxSSOSignInAttempts = 10000

// ErrSSOAttemptLimit means too many sign-ins are unfinished.
var ErrSSOAttemptLimit = errors.New("too many unfinished single sign-on attempts")

// ErrSSORequired means the change would leave nobody able to sign in, because
// local sign-in is disabled.
var ErrSSORequired = errors.New("single sign-on is required while local sign-in is disabled")

// SSOStore holds the provider settings. Only PostgreSQL implements it.
type SSOStore interface {
	SSOAccessStore

	// GetSSOProvider returns ErrNotFound until one is saved.
	GetSSOProvider(ctx context.Context) (SSOProvider, error)
	// UpdateSSOProvider locks the row and saves what change leaves in it.
	// change sees nil when nothing is saved yet. An error from change is
	// returned as it is and nothing is written. A new revision clears the
	// record of a verified SSO sign-in. While local sign-in is disabled,
	// disabling the provider or changing the revision is ErrSSORequired.
	// Disabling it or changing the issuer is ErrLastAdministrator when no active
	// administrator would be left with a way to sign in. Turning it off, or
	// changing the issuer or client ID, ends every session it gave. Another
	// issuer also removes the group mappings and what they granted.
	UpdateSSOProvider(ctx context.Context, change func(current *SSOProvider) (SSOProvider, error)) (SSOProvider, error)
	CreateSSOTestAttempt(ctx context.Context, attempt SSOTestAttempt) error
	// TakeSSOTestAttempt removes and returns an unexpired attempt of the
	// session. Of simultaneous calls, one succeeds.
	TakeSSOTestAttempt(ctx context.Context, stateHash []byte, sessionID string) (SSOTestAttempt, error)
	// CreateSSOSignInAttempt returns ErrSSOAttemptLimit when too many are
	// unfinished.
	CreateSSOSignInAttempt(ctx context.Context, attempt SSOSignInAttempt) error
	// TakeSSOSignInAttempt removes and returns an unexpired attempt of the
	// browser. Of simultaneous calls, one succeeds.
	TakeSSOSignInAttempt(ctx context.Context, stateHash, bindingHash []byte) (SSOSignInAttempt, error)
	// CountSSOOnlyUsers counts active people who sign in through a provider
	// and have no password.
	CountSSOOnlyUsers(ctx context.Context) (int, error)
}
