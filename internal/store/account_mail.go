package store

import (
	"time"

	"github.com/consize-oss/consize/internal/audit"
)

// AccountMailVerification asks an address to verify itself. Every other kind
// is a security notice named after what happened.
const (
	AccountMailVerification = "verification"
	AccountMailEmailChanged = "email.changed"
)

// AccountMail is one message owed to a person for a change to their account.
type AccountMail struct {
	ID, UserID, Kind, Recipient string
	CreatedAt                   time.Time
}

// noticeEvents are the account changes a person is told about (CON-105).
var noticeEvents = map[string]bool{
	audit.EventPassChanged:         true,
	audit.EventPassResetDone:       true,
	audit.EventMFAFactorAdded:      true,
	audit.EventMFAFactorRemoved:    true,
	audit.EventMFARecoveryUsed:     true,
	audit.EventMFACodesReplaced:    true,
	audit.EventUserRoleChanged:     true,
	audit.EventUserApprovalChanged: true,
	audit.EventUserDisabled:        true,
	audit.EventRecoveryCompleted:   true,
}
