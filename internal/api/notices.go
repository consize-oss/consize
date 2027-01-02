package api

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/consize-oss/consize/internal/email"
)

// notify queues a security notice to a person's verified address. It never
// fails the request: the change it reports has already happened. A notice holds
// no link, so one that reaches the wrong reader gives nothing away.
func (s *Server) notify(ctx context.Context, userID, subject string, lines ...string) {
	if s.mailer == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	user, err := s.identities.GetUser(ctx, userID)
	if err != nil {
		slog.Error("security notice not queued", "user_id", userID, "error", err)
		return
	}
	if user.Email == "" || user.EmailVerifiedAt == nil {
		return
	}
	err = s.mailer.Queue(ctx, "notice-"+uuid.NewString(), email.PurposeNotice, user.Email, email.Content{
		Subject: subject, Lines: lines,
		Unexpected: "If you did not expect this, contact your Consize administrator now.",
	})
	if err != nil && !errors.Is(err, email.ErrNotConfigured) {
		slog.Error("security notice not queued", "user_id", userID, "error", err)
	}
}
