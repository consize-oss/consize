package api

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/consize-oss/consize/internal/email"
	"github.com/consize-oss/consize/internal/store"
	"github.com/google/uuid"
)

var (
	refuseNoEmail      = &refusal{http.StatusConflict, "feature_not_configured", "email is not configured"}
	refuseManagedEmail = &refusal{http.StatusConflict, "managed_by_deployment", "email is set in the deployment configuration, so it cannot be changed here"}
	refuseNoEmailKey   = &refusal{http.StatusConflict, "feature_not_configured", "saving a password needs the encryption key; set auth.encryption_keys and restart"}
)

// deliveryProblems explain a refused test without repeating the server's reply.
var deliveryProblems = map[string]string{
	email.ReasonConnection:     "could not connect to the mail server",
	email.ReasonTimeout:        "the mail server did not answer in time",
	email.ReasonCertificate:    "the mail server's certificate is not trusted",
	email.ReasonEncryption:     "the mail server does not support the chosen encryption",
	email.ReasonAuthentication: "the mail server refused the username or password",
	email.ReasonRejected:       "the mail server refused the sender, the recipient or the message",
	email.ReasonTemporary:      "the mail server asked to try again later",
	email.ReasonSettings:       "the saved settings cannot be used; check the encryption key",
}

type emailSettingsView struct {
	Configured          bool            `json:"configured"`
	ManagedBy           string          `json:"managed_by"`
	Host                string          `json:"host,omitempty"`
	Port                int             `json:"port,omitempty"`
	Encryption          string          `json:"encryption,omitempty"`
	Username            string          `json:"username,omitempty"`
	CredentialStored    bool            `json:"smtp_credential_stored"`
	SenderName          string          `json:"sender_name,omitempty"`
	SenderAddress       string          `json:"sender_address,omitempty"`
	CACertificate       string          `json:"ca_certificate,omitempty"`
	TimeoutSeconds      int             `json:"timeout_seconds,omitempty"`
	Problems            []string        `json:"problems"`
	UnavailableFeatures []string        `json:"unavailable_features"`
	Queued              int             `json:"queued"`
	LastAcceptedAt      *time.Time      `json:"last_accepted_at,omitempty"`
	LastFailure         *emailLastError `json:"last_failure,omitempty"`
}

type emailLastError struct {
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
}

func (s *Server) writeEmailSettings(w http.ResponseWriter, r *http.Request) {
	fail := func(err error) {
		slog.Error("email settings unavailable", "error", err)
		refuseUnavailable.write(w)
	}
	current, stored, err := s.mailer.Settings(r.Context())
	if err != nil && !errors.Is(err, email.ErrNotConfigured) {
		fail(err)
		return
	}
	view := emailSettingsView{Configured: err == nil, ManagedBy: "settings", Problems: []string{}, UnavailableFeatures: []string{}}
	if s.mailer.Managed() {
		view.ManagedBy = "deployment"
	}
	if view.Configured {
		view.Host, view.Port, view.Encryption, view.Username, view.CredentialStored = current.Host, current.Port, current.Encryption, current.Username, stored
		view.SenderName, view.SenderAddress, view.CACertificate, view.TimeoutSeconds = current.SenderName, current.SenderAddress, current.CACertificate, int(current.Timeout/time.Second)
	}
	queue, err := s.mailer.CanQueue(r.Context())
	if err != nil {
		fail(err)
		return
	}
	if view.Configured && !queue {
		view.Problems = append(view.Problems, "encryption_key_missing")
	}
	if !s.mailer.CanLink() {
		view.Problems = append(view.Problems, "public_address_missing")
	}
	if !queue || !s.mailer.CanLink() {
		view.UnavailableFeatures = append(view.UnavailableFeatures, email.PurposeVerification, email.PurposeInvitation, email.PurposeReset)
	}
	if !queue {
		view.UnavailableFeatures = append(view.UnavailableFeatures, email.PurposeNotice)
	}
	status, err := s.mailer.Status(r.Context())
	if err != nil {
		fail(err)
		return
	}
	view.Queued, view.LastAcceptedAt = status.Queued, status.LastAccepted
	if status.LastFailure != nil {
		view.LastFailure = &emailLastError{*status.LastFailure, status.FailureReason}
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleEmailSettings(w http.ResponseWriter, r *http.Request) {
	if s.mailer == nil {
		refuseUnavailable.write(w)
		return
	}
	if r.Method == http.MethodGet {
		s.writeEmailSettings(w, r)
		return
	}
	var in struct {
		Host           string  `json:"host"`
		Port           int     `json:"port"`
		Encryption     string  `json:"encryption"`
		Username       string  `json:"username"`
		Password       *string `json:"password"`
		SenderName     string  `json:"sender_name"`
		SenderAddress  string  `json:"sender_address"`
		CACertificate  string  `json:"ca_certificate"`
		TimeoutSeconds *int    `json:"timeout_seconds"`
	}
	if !decodeAccess(w, r, &in) {
		return
	}
	if s.mailer.Managed() {
		refuseManagedEmail.write(w)
		return
	}
	next := email.Settings{Host: in.Host, Port: in.Port, Encryption: in.Encryption, Username: in.Username,
		SenderName: in.SenderName, SenderAddress: in.SenderAddress, CACertificate: in.CACertificate, Timeout: email.DefaultTimeout}
	if in.TimeoutSeconds != nil {
		// Out of range either way; this keeps a huge value from wrapping round.
		next.Timeout = time.Duration(min(max(*in.TimeoutSeconds, 0), 3600)) * time.Second
	}
	var problems []violation
	for _, problem := range next.Validate() {
		problems = append(problems, violation{Field: problem.Field, Message: problem.Message})
	}
	if in.Password != nil {
		switch {
		case in.Username == "":
			problems = append(problems, violation{Field: "username", Message: "enter the username for this password"})
		case *in.Password == "" || len(*in.Password) > 1024 || strings.ContainsAny(*in.Password, "\x00\r\n"):
			problems = append(problems, violation{Field: "password", Message: "enter a password of up to 1024 characters"})
		}
	}
	if len(problems) > 0 {
		writeViolations(w, problems...)
		return
	}
	switch err := s.mailer.Save(r.Context(), next, in.Password); {
	case errors.Is(err, email.ErrCredentialNeeded):
		writeViolations(w, violation{Field: "password", Message: "enter the password for this server and username"})
	case errors.Is(err, store.ErrKeyMissing):
		refuseNoEmailKey.write(w)
	case err != nil:
		slog.Error("email settings not saved", "error", err)
		refuseUnavailable.write(w)
	default:
		s.writeEmailSettings(w, r)
	}
}

// handleTestEmail sends only to the administrator's own address, so it cannot
// be used to send mail to anyone else.
func (s *Server) handleTestEmail(w http.ResponseWriter, r *http.Request) {
	// The route guarantees a session.
	c, refused := s.identify(r)
	if refused != nil || c.session == nil {
		refuseNotSignedIn.write(w)
		return
	}
	if s.mailer == nil {
		refuseNoEmail.write(w)
		return
	}
	if r.ContentLength != 0 {
		var in struct {
			Recipient *string `json:"recipient"`
		}
		if !decodeAccess(w, r, &in) {
			return
		}
		if in.Recipient != nil && !strings.EqualFold(*in.Recipient, c.session.User.Email) {
			writeViolations(w, violation{Field: "recipient", Message: "a test goes only to your own address"})
			return
		}
	}
	try, ok := s.beginAttempt(w, r, s.limits.ConnectionTest(c.session.User.ID))
	if !ok {
		return
	}
	err := s.mailer.SendTest(r.Context(), uuid.NewString(), c.session.User.Email)
	var failed *email.SendError
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, email.ErrNotConfigured):
		// Nothing was contacted, so it does not count.
		try.dropped()
		refuseNoEmail.write(w)
	case errors.As(err, &failed):
		writeConflict(w, http.StatusBadGateway, "delivery_failed", deliveryProblems[failed.Reason])
	default:
		slog.Error("test email failed", "error", err)
		refuseUnavailable.write(w)
	}
}
