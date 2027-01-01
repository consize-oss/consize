package store

import (
	"context"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/consize-oss/consize/internal/auth"
)

const (
	// MaxServiceCredentialLifetime is the furthest ahead an expiry may be set.
	MaxServiceCredentialLifetime = 365 * 24 * time.Hour
	// DefaultRotationOverlap is how long a replaced value keeps working when a
	// rotation does not say. MaxRotationOverlap bounds what it may ask for.
	DefaultRotationOverlap = time.Hour
	MaxRotationOverlap     = 24 * time.Hour
	// LastUsedResolution limits how often last use is written.
	LastUsedResolution = 5 * time.Minute
)

var (
	// ErrCredentialRejected covers every reason a presented value does not work,
	// so a caller learns nothing about which applies.
	ErrCredentialRejected = &identityFault{"the service credential is not valid"}
	ErrNotAdministrator   = &identityFault{"only an active administrator manages service credentials"}
)

// ServiceCredential lets a script or integration call the API. It is its own
// kind of identity: it holds named permissions, no role, and cannot sign in.
type ServiceCredential struct {
	ID            string
	Name          string
	Purpose       string
	Permissions   []auth.Permission
	CreatedBy     string // the owner
	CreatedAt     time.Time
	ExpiresAt     time.Time
	RotatedBy     string
	RotatedAt     *time.Time
	LastUsedAt    *time.Time
	RevokedAt     *time.Time
	RevokedReason string
}

// NewServiceCredential carries the digest of the value, never the value.
type NewServiceCredential struct {
	Name        string
	Purpose     string
	Permissions []auth.Permission
	CreatedBy   string
	ExpiresAt   time.Time
	Digest      []byte
}

type ServiceCredentialRotation struct {
	RotatedBy string
	Digest    []byte
	// ExpiresAt replaces the expiry. Nil keeps it.
	ExpiresAt *time.Time
	Overlap   time.Duration
}

type ServiceCredentialStore interface {
	CreateServiceCredential(ctx context.Context, input NewServiceCredential) (ServiceCredential, error)
	// ListServiceCredentials returns every credential, newest first.
	ListServiceCredentials(ctx context.Context) ([]ServiceCredential, error)
	RotateServiceCredential(ctx context.Context, id string, input ServiceCredentialRotation) (ServiceCredential, error)
	// RevokeServiceCredential takes effect on the next request. Revoking a
	// revoked credential does nothing.
	RevokeServiceCredential(ctx context.Context, id string) error
	// UseServiceCredential returns the credential a presented digest belongs to,
	// if it may be used now, and records that it was.
	UseServiceCredential(ctx context.Context, digest []byte) (ServiceCredential, error)
	// ServiceCredentialActive reports whether a credential is neither revoked
	// nor expired, for work it queued earlier.
	ServiceCredentialActive(ctx context.Context, id string) (bool, error)
	// RecordExpiredServiceCredentials audits each expiry once.
	RecordExpiredServiceCredentials(ctx context.Context) error
}

// ValidCredentialText reports whether value fits a name or purpose: within the
// limit, and with no control or invisible formatting characters.
func ValidCredentialText(value string, limit int) bool {
	if !utf8.ValidString(value) || utf8.RuneCountInString(value) > limit {
		return false
	}
	for _, r := range value {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}
