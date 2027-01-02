package api

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/email"
	"github.com/consize-oss/consize/internal/store"
)

const accountMailInterval = 2 * time.Second

// notices says what happened for each kind. No notice holds a secret or a link
// that changes anything.
var notices = map[string]struct{ subject, happened string }{
	audit.EventPassChanged:         {"Your password was changed", "The password of your Consize account was changed."},
	audit.EventPassResetDone:       {"Your password was reset", "The password of your Consize account was reset, and you were signed out everywhere."},
	audit.EventMFAFactorAdded:      {"A sign-in method was added", "A multi-factor sign-in method was added to your Consize account."},
	audit.EventMFAFactorRemoved:    {"A sign-in method was removed", "A multi-factor sign-in method was removed from your Consize account."},
	audit.EventMFARecoveryUsed:     {"A recovery code was used", "A recovery code of your Consize account was used to sign in."},
	audit.EventMFACodesReplaced:    {"Your recovery codes were replaced", "The recovery codes of your Consize account were replaced. The old ones no longer work."},
	audit.EventUserRoleChanged:     {"Your role changed", "The role of your Consize account was changed."},
	audit.EventUserApprovalChanged: {"Your approval permission changed", "The permission of your Consize account to approve changes was changed."},
	audit.EventUserDisabled:        {"Your account was disabled", "Your Consize account was disabled, and you were signed out everywhere."},
	audit.EventRecoveryCompleted:   {"An operator recovered your account", "An operator of this Consize installation used local recovery on your account."},
	store.AccountMailEmailChanged:  {"Your email address changed", "The email address of your Consize account was changed."},
}

// runAccountMail queues the messages that account changes owe.
func (s *Server) runAccountMail(ctx context.Context) error {
	tick := time.NewTicker(accountMailInterval)
	defer tick.Stop()
	for {
		for ctx.Err() == nil {
			more, err := s.emailLinks.SendAccountMail(ctx, s.queueAccountMail)
			if err != nil && ctx.Err() == nil {
				slog.Error("account email not queued", "error", err)
			}
			if !more || err != nil {
				break
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// queueAccountMail hands one message to the mail queue. With email off it is
// dropped: nothing is sent later to someone who was not told it would be.
func (s *Server) queueAccountMail(ctx context.Context, m store.AccountMail) error {
	ready, err := s.mailer.CanQueue(ctx)
	if err != nil || !ready {
		return err
	}
	if m.Kind == store.AccountMailVerification {
		if !s.mailer.CanLink() {
			return nil
		}
		err = s.sendLink(ctx, store.PurposeEmailVerification, m.UserID)
	} else {
		notice, known := notices[m.Kind]
		if !known {
			slog.Error("unknown account email dropped", "kind", m.Kind)
			return nil
		}
		err = s.mailer.Queue(ctx, "notice-"+m.ID, email.PurposeNotice, m.Recipient, email.Content{
			Subject:    notice.subject,
			Lines:      []string{notice.happened, "When: " + m.CreatedAt.UTC().Format("2 January 2006, 15:04 MST") + "."},
			Unexpected: "If you did not expect this, contact your Consize administrator now.",
		})
	}
	// The account stopped needing it, or email was turned off meanwhile.
	if errors.Is(err, store.ErrIdentityNotFound) || errors.Is(err, email.ErrNotConfigured) {
		return nil
	}
	return err
}
