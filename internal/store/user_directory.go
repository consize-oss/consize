package store

import (
	"context"
	"time"
)

// The user directory is what an administrator reads and changes, and what a
// person reads about their own sessions. Like IdentityStore it needs the
// PostgreSQL store, which writes each change and its audit event together.

const (
	// ResetLinkLifetime is how long a password-reset link works (ADR 0005).
	ResetLinkLifetime = 30 * time.Minute
	// ResetApprovalCooldown is how long an account whose password an
	// administrator reset cannot approve that administrator's requests.
	ResetApprovalCooldown = 24 * time.Hour
)

var (
	ErrVersionConflict  = &identityFault{"the account changed since it was read"}
	ErrUserDisabled     = &identityFault{"the account is disabled"}
	ErrNoLocalSignIn    = &identityFault{"the account does not sign in with a password"}
	ErrLinkExpired      = &identityFault{"the link has expired"}
	ErrLinkUsed         = &identityFault{"the link was already used"}
	ErrApprovalCooldown = &identityFault{"the requester reset this account's password in the last 24 hours, so another approver must decide"}
)

// DirectoryUser is one account with what an administrator may see about it. It
// holds no hash, secret or token.
type DirectoryUser struct {
	User
	SignInMethods  []string
	MFAEnrolled    bool
	LastSignInAt   *time.Time
	Version        int64
	ActiveSessions int
}

// UserQuery filters the directory. Users come in username order, and After is
// the normalized username of the last user already seen, so accounts added or
// changed between pages never shift the rest.
type UserQuery struct {
	Search       string
	Role         string
	Status       string
	SignInMethod string
	MFAEnrolled  *bool
	After        string
	Limit        int
}

// AccessChange changes the fields that are set, if the account is still at
// Version.
type AccessChange struct {
	Role       *string
	CanApprove *bool
	Version    int64
}

// OwnSession is a live session that has finished signing in.
type OwnSession struct {
	ID         string
	AuthMethod string
	Browser    string
	CreatedAt  time.Time
	LastSeenAt time.Time
}

// SessionCursor is the last session of a page. Sessions come newest first.
type SessionCursor struct {
	CreatedAt time.Time
	ID        string
}

// ResetLink is the stored half of a password-reset link.
// MFAReset is an administrator's removal of someone's second factors.
type MFAReset struct {
	UserID  string
	ResetBy string
	Reason  string
}

type ResetLink struct {
	UserID    string
	CreatedBy string
	Reason    string
	Hash      []byte
}

type UserDirectory interface {
	ListDirectory(ctx context.Context, query UserQuery) (users []DirectoryUser, more bool, err error)
	GetDirectoryUser(ctx context.Context, id string) (DirectoryUser, error)
	// ChangeUserAccess withdraws what the person issued or approved when it
	// removes access. Their next request is checked against the new access.
	ChangeUserAccess(ctx context.Context, id string, change AccessChange) error
	DisableUser(ctx context.Context, id string) (User, error)
	// EnableUser restores sign-in. Earlier sessions stay revoked.
	EnableUser(ctx context.Context, id string) error
	SetDisplayName(ctx context.Context, id, name string) error

	ListUserSessions(ctx context.Context, userID string, after *SessionCursor, limit int) (sessions []OwnSession, more bool, err error)
	// RevokeUserSession revokes a session only if it belongs to the user.
	RevokeUserSession(ctx context.Context, userID, sessionID, reason string) error
	RevokeOtherSessions(ctx context.Context, userID, keepID, reason string) (int, error)
	RevokeUserSessions(ctx context.Context, userID, reason string) (int, error)

	// ResetMFA removes a person's factors and recovery codes, ends their
	// sessions and makes them enrol again at their next sign-in.
	ResetMFA(ctx context.Context, reset MFAReset) error

	// CreateResetLink cancels earlier unused links and returns when this one
	// expires. It changes neither the password nor any session.
	CreateResetLink(ctx context.Context, link ResetLink) (expiresAt time.Time, err error)
	CancelResetLinks(ctx context.Context, userID string) error
	// CheckResetToken returns the account a usable link is for.
	CheckResetToken(ctx context.Context, tokenHash []byte) (User, error)
	// CompletePasswordReset uses the link, sets the password and revokes every
	// session, or does none of it. It starts no session.
	CompletePasswordReset(ctx context.Context, tokenHash []byte, passwordHash string) error
}
