package store

import (
	"context"
	"time"
)

// Why a link cannot be used.
var (
	ErrLinkInvalid error = &identityFault{"this link is not valid"}
	ErrLinkExpired error = &identityFault{"this link has expired"}
	ErrLinkUsed    error = &identityFault{"this link has already been used"}
)

// EmailLinkStore holds the links that are sent to a person's address. Each is
// single use and bound to the account and the address it was sent to. Only
// PostgreSQL implements it.
type EmailLinkStore interface {
	// IssueEmailLink replaces any earlier link of the purpose and returns the
	// person to send it to. A reset link needs an active account with a
	// password and a verified address; a verification link needs an active
	// account with an unverified address. Anyone else is ErrIdentityNotFound.
	IssueEmailLink(ctx context.Context, purpose, userID string, hash []byte, lifetime time.Duration) (User, OneTimeToken, error)
	// CheckEmailLink returns who a link still works for, without using it.
	CheckEmailLink(ctx context.Context, purpose string, hash []byte) (User, error)
	// VerifyEmailWithLink uses a verification link and marks the address it
	// was sent to as verified.
	VerifyEmailWithLink(ctx context.Context, hash []byte) error
	// VerifyEmailFromProvider marks the account's address verified, if it is
	// the one a validated sign-in token says its provider verified.
	VerifyEmailFromProvider(ctx context.Context, userID, address string) error
	// SendAccountMail passes the oldest message an account change owes to
	// send, and reports whether there may be more.
	SendAccountMail(ctx context.Context, send func(context.Context, AccountMail) error) (bool, error)
}
