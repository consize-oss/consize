package email

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"
)

// Purposes of a queued message. Each matches one feature that needs email.
const (
	PurposeVerification = "email_verification"
	PurposeInvitation   = "invitation"
	PurposeReset        = "password_reset"
	PurposeNotice       = "security_notice"
)

const (
	// Lease is how long one attempt owns a message. It outlasts the longest
	// timeout, so a second attempt starts only if the first one died.
	Lease = 2 * time.Minute
	// MaxAttempts and the delays between them cover about 45 minutes.
	MaxAttempts = 5
	// NoticeLifetime is how long a message without a link is worth sending.
	NoticeLifetime = 24 * time.Hour

	pollInterval  = 5 * time.Second
	cleanInterval = time.Minute
)

var (
	// ErrNotConfigured means there is no mail server, so nothing was queued.
	ErrNotConfigured = errors.New("email is not configured")
	// ErrNoPublicAddress means a link has no trusted address to point at.
	ErrNoPublicAddress = errors.New("links in email need auth.public_url with https")
	// ErrCredentialNeeded means the stored password may not be used with the new settings.
	ErrCredentialNeeded = errors.New("the password is needed again")
)

// Status is what is known about delivery. Accepted means the mail server took
// a message, not that it reached an inbox.
type Status struct {
	Queued        int
	LastAccepted  *time.Time
	LastFailure   *time.Time
	FailureReason string
}

// Queued is a message that an attempt has claimed.
type Queued struct {
	ID      string
	Attempt int
	Expires time.Time
	Message Message
}

// Store keeps settings and the queue. Only PostgreSQL implements it. The
// password and every queued message are encrypted in the database.
type Store interface {
	// CanSealEmail is false without an encryption key. Then nothing can be
	// queued and no password can be saved.
	CanSealEmail() bool
	// GetEmailSettings returns settings without the password, and whether one
	// is stored. It returns ErrNotConfigured until some are saved.
	GetEmailSettings(ctx context.Context) (Settings, bool, error)
	// OpenEmailSettings includes the password.
	OpenEmailSettings(ctx context.Context) (Settings, error)
	// SaveEmailSettings keeps the stored password when password is nil, or
	// returns ErrCredentialNeeded if that is not allowed.
	SaveEmailSettings(ctx context.Context, next Settings, password *string) error
	EnqueueEmail(ctx context.Context, purpose string, m Message, expires time.Time) error
	// ClaimEmail returns nil when nothing is due.
	ClaimEmail(ctx context.Context) (*Queued, error)
	// FinishEmail records a result: accepted if failed is nil, otherwise
	// another attempt at retry, or none if retry is zero.
	FinishEmail(ctx context.Context, q Queued, failed *SendError, retry time.Time) error
	// CleanEmails ends expired messages and removes old records.
	CleanEmails(ctx context.Context) error
	EmailStatus(ctx context.Context) (Status, error)
	// RecordEmailResult updates the status after a test. An empty reason is a success.
	RecordEmailResult(ctx context.Context, reason string) error
}

// Mailer is the one way the rest of Consize sends email.
type Mailer struct {
	store      Store
	deployment *Settings
	origin     string
	send       func(context.Context, Settings, Message) error
	now        func() time.Time
	wake       chan struct{}
}

// New uses the deployment's settings if there are any, otherwise the saved
// ones. origin is the configured public address, or empty.
func New(store Store, deployment *Settings, origin string) *Mailer {
	return &Mailer{store: store, deployment: deployment, origin: origin, send: Send, now: time.Now, wake: make(chan struct{}, 1)}
}

// WithClock replaces the clock in tests.
func (m *Mailer) WithClock(now func() time.Time) *Mailer { m.now = now; return m }

// Managed reports whether the deployment sets email.
func (m *Mailer) Managed() bool { return m.deployment != nil }

// Settings returns what is in use, without the password, and whether there is one.
func (m *Mailer) Settings(ctx context.Context) (Settings, bool, error) {
	if m.deployment != nil {
		s := *m.deployment
		s.Password = ""
		return s, m.deployment.Password != "", nil
	}
	return m.store.GetEmailSettings(ctx)
}

// Save stores new settings. Check Managed first.
func (m *Mailer) Save(ctx context.Context, next Settings, password *string) error {
	return m.store.SaveEmailSettings(ctx, next, password)
}

// Status is what is known about delivery.
func (m *Mailer) Status(ctx context.Context) (Status, error) { return m.store.EmailStatus(ctx) }

func (m *Mailer) open(ctx context.Context) (Settings, error) {
	if m.deployment != nil {
		return *m.deployment, nil
	}
	return m.store.OpenEmailSettings(ctx)
}

// CanQueue reports whether messages can be queued.
func (m *Mailer) CanQueue(ctx context.Context) (bool, error) {
	_, _, err := m.Settings(ctx)
	if errors.Is(err, ErrNotConfigured) {
		return false, nil
	}
	return err == nil && m.store.CanSealEmail(), err
}

// CanLink reports whether messages may contain a link.
func (m *Mailer) CanLink() bool { return strings.HasPrefix(m.origin, "https://") }

// Link builds an address from the configured public address only, never from
// the Host header of a request. Put a secret in fragment: browsers do not send
// it to servers.
func (m *Mailer) Link(path, fragment string) (string, error) {
	if !m.CanLink() {
		return "", ErrNoPublicAddress
	}
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || strings.ContainsAny(path+fragment, "#\\ \r\n") {
		return "", errors.New("invalid link path")
	}
	if fragment != "" {
		path += "#" + fragment
	}
	return m.origin + path, nil
}

// Queue stores a message to be sent by the worker, so the caller takes the
// same time whether or not a mail server answers. It returns ErrNotConfigured
// if the message cannot be sent at all. id names the message: queueing the
// same id twice sends it once.
func (m *Mailer) Queue(ctx context.Context, id, purpose, to string, c Content) error {
	ready, err := m.CanQueue(ctx)
	if err != nil {
		return err
	}
	if !ready {
		return ErrNotConfigured
	}
	if c.Link != "" && (!m.CanLink() || !strings.HasPrefix(c.Link, m.origin+"/")) {
		return ErrNoPublicAddress
	}
	message, err := render(id, to, m.origin, c)
	if err != nil {
		return err
	}
	expires := c.Expires
	if expires.IsZero() {
		expires = m.now().Add(NoticeLifetime)
	}
	if err := m.store.EnqueueEmail(ctx, purpose, message, expires); err != nil {
		return err
	}
	select {
	case m.wake <- struct{}{}:
	default:
	}
	return nil
}

// SendTest sends one message now, with the settings in use.
func (m *Mailer) SendTest(ctx context.Context, id, to string) error {
	settings, err := m.open(ctx)
	if errors.Is(err, ErrNotConfigured) {
		return err
	}
	if err == nil {
		var message Message
		if message, err = render(id, to, m.origin, Content{Subject: "Consize test message",
			Lines:      []string{"Your mail server accepted this message from Consize."},
			Unexpected: "An administrator asked for this test. If you did not expect it, you can ignore it."}); err != nil {
			return err
		}
		err = m.send(ctx, settings, message)
	} else {
		slog.Error("email settings cannot be used", "error", err)
		err = &SendError{Reason: ReasonSettings}
	}
	reason := ""
	var failed *SendError
	if errors.As(err, &failed) {
		reason = failed.Reason
	}
	if recordErr := m.store.RecordEmailResult(context.WithoutCancel(ctx), reason); recordErr != nil {
		slog.Error("email status not recorded", "error", recordErr)
	}
	return err
}

// Run sends queued messages until ctx ends. A message under way is finished
// first. Several servers can run it at once.
func (m *Mailer) Run(ctx context.Context) error {
	poll := time.NewTicker(pollInterval)
	defer poll.Stop()
	var cleaned time.Time
	for {
		if now := time.Now(); now.Sub(cleaned) >= cleanInterval {
			cleaned = now
			if err := m.store.CleanEmails(ctx); err != nil && ctx.Err() == nil {
				slog.Error("email queue not cleaned", "error", err)
			}
		}
		for ctx.Err() == nil {
			more, err := m.step(ctx)
			if err != nil && ctx.Err() == nil {
				slog.Error("email queue stopped for now", "error", err)
			}
			if !more || err != nil {
				break
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-poll.C:
		case <-m.wake:
		}
	}
}

// step sends one message. It reports whether to go straight on to the next.
func (m *Mailer) step(ctx context.Context) (bool, error) {
	ready, err := m.CanQueue(ctx)
	if err != nil || !ready {
		return false, err
	}
	q, err := m.store.ClaimEmail(ctx)
	if err != nil || q == nil {
		return false, err
	}
	// Once claimed it is finished, even during shutdown, so that a restart
	// does not send it again.
	ctx = context.WithoutCancel(ctx)
	var failed *SendError
	settings, err := m.open(ctx)
	if err != nil {
		slog.Error("email settings cannot be used", "error", err)
		failed = &SendError{Reason: ReasonSettings}
	} else if err := m.send(ctx, settings, q.Message); err != nil && !errors.As(err, &failed) {
		failed = &SendError{Reason: ReasonConnection}
	}
	var retry time.Time
	if failed != nil && !failed.Permanent && q.Attempt < MaxAttempts {
		if next := m.now().Add(backoff(q.Attempt)); next.Before(q.Expires) {
			retry = next
		}
	}
	if err := m.store.FinishEmail(ctx, *q, failed, retry); err != nil {
		return false, err
	}
	// After a failure that concerns the server and not this message, the next
	// message would fail too.
	return failed == nil || failed.Permanent, nil
}

// backoff is 30s, 2m, 8m and 32m.
func backoff(attempt int) time.Duration {
	return 30 * time.Second << (2 * (attempt - 1))
}
