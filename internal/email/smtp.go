package email

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/smtp"
	"net/textproto"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Reasons a message was not accepted. They are all anyone is told: a server's
// own reply can hold addresses or credentials.
const (
	ReasonConnection     = "connection"
	ReasonTimeout        = "timeout"
	ReasonCertificate    = "certificate"
	ReasonEncryption     = "encryption"
	ReasonAuthentication = "authentication"
	ReasonRejected       = "rejected"
	ReasonTemporary      = "temporary"
	// ReasonSettings means the settings cannot be used, for example because
	// the encryption key is missing.
	ReasonSettings = "settings"
	// ReasonExpired means its time ran out before it could be sent.
	ReasonExpired = "expired"
)

// SendError is a failure by its reason.
type SendError struct {
	Reason string
	// Permanent means trying the same message again will not help.
	Permanent bool
}

func (e *SendError) Error() string { return "email not accepted: " + e.Reason }

func failure(reason string, err error) error {
	var reply *textproto.Error
	var timeout net.Error
	var untrusted *tls.CertificateVerificationError
	switch {
	case errors.As(err, &reply) && reply.Code >= 500:
		return &SendError{Reason: reason, Permanent: reason == ReasonRejected}
	case errors.As(err, &reply):
		return &SendError{Reason: ReasonTemporary}
	case errors.As(err, &untrusted):
		return &SendError{Reason: ReasonCertificate}
	case errors.Is(err, os.ErrDeadlineExceeded), errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return &SendError{Reason: ReasonTimeout}
	case reason == ReasonRejected:
		return &SendError{Reason: ReasonConnection}
	}
	return &SendError{Reason: reason}
}

// Send returns nil once the server has accepted the message. That does not
// mean it reached an inbox.
func Send(ctx context.Context, s Settings, m Message) error {
	recipient, err := address(m.To)
	if err != nil {
		return &SendError{Reason: ReasonRejected, Permanent: true}
	}
	sender, err := address(s.SenderAddress)
	if err != nil {
		return &SendError{Reason: ReasonSettings}
	}
	body, err := m.encode(s, sender, recipient, time.Now())
	if err != nil {
		return &SendError{Reason: ReasonRejected, Permanent: true}
	}
	return withServer(ctx, s, sender, func(client *smtp.Client) error {
		if err := client.Mail(sender); err != nil {
			return failure(ReasonRejected, err)
		}
		if err := client.Rcpt(recipient); err != nil {
			return failure(ReasonRejected, err)
		}
		w, err := client.Data()
		if err != nil {
			return failure(ReasonRejected, err)
		}
		if _, err := w.Write(body); err != nil {
			return failure(ReasonRejected, err)
		}
		if err := w.Close(); err != nil {
			return failure(ReasonRejected, err)
		}
		return nil
	})
}

// Check connects, encrypts and signs in, and sends no message.
func Check(ctx context.Context, s Settings) error {
	sender, err := address(s.SenderAddress)
	if err != nil {
		return &SendError{Reason: ReasonSettings}
	}
	return withServer(ctx, s, sender, func(*smtp.Client) error { return nil })
}

// withServer gives use a connection that is encrypted and signed in.
func withServer(ctx context.Context, s Settings, sender string, use func(*smtp.Client) error) error {
	secure := &tls.Config{ServerName: strings.TrimSuffix(s.Host, "."), MinVersion: tls.VersionTLS12}
	if s.CACertificate != "" {
		var err error
		if secure.RootCAs, err = x509.SystemCertPool(); err != nil {
			secure.RootCAs = x509.NewCertPool()
		}
		if !secure.RootCAs.AppendCertsFromPEM([]byte(s.CACertificate)) {
			return &SendError{Reason: ReasonSettings}
		}
	}
	// One deadline covers the whole exchange, so a slow server cannot stretch it.
	ctx, cancel := context.WithTimeout(ctx, s.Timeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(s.Host, strconv.Itoa(s.Port)))
	if err != nil {
		return failure(ReasonConnection, err)
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return failure(ReasonConnection, err)
	}
	if s.Encryption == TLS {
		wrapped := tls.Client(conn, secure)
		if err := wrapped.HandshakeContext(ctx); err != nil {
			return failure(ReasonEncryption, err)
		}
		conn = wrapped
	}
	client, err := smtp.NewClient(conn, s.Host)
	if err != nil {
		return failure(ReasonConnection, err)
	}
	if err := client.Hello(sender[strings.LastIndex(sender, "@")+1:]); err != nil {
		return failure(ReasonConnection, err)
	}
	switch s.Encryption {
	case StartTLS:
		if offered, _ := client.Extension("STARTTLS"); !offered {
			return &SendError{Reason: ReasonEncryption}
		}
		if err := client.StartTLS(secure); err != nil {
			return failure(ReasonEncryption, err)
		}
	case TLS:
	case None:
		if !loopback(s.Host) {
			return &SendError{Reason: ReasonEncryption}
		}
	default:
		return &SendError{Reason: ReasonSettings}
	}
	if s.Username != "" {
		_, methods := client.Extension("AUTH")
		offered := strings.Fields(strings.ToUpper(methods))
		var method smtp.Auth = smtp.PlainAuth("", s.Username, s.Password, s.Host)
		if !slices.Contains(offered, "PLAIN") {
			if !slices.Contains(offered, "LOGIN") {
				return &SendError{Reason: ReasonAuthentication}
			}
			method = &loginAuth{s.Username, s.Password, 0}
		}
		if err := client.Auth(method); err != nil {
			return failure(ReasonAuthentication, err)
		}
	}
	if err := use(client); err != nil {
		return err
	}
	// The work is done; how the connection ends does not change that.
	_ = client.Quit()
	return nil
}

// loginAuth is the older LOGIN method, which some providers still need. The
// connection is already encrypted, or is on this machine.
type loginAuth struct {
	username, password string
	step               int
}

func (a *loginAuth) Start(*smtp.ServerInfo) (string, []byte, error) { return "LOGIN", nil, nil }

func (a *loginAuth) Next(_ []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	a.step++
	switch a.step {
	case 1:
		return []byte(a.username), nil
	case 2:
		return []byte(a.password), nil
	}
	return nil, errors.New("unexpected sign-in step")
}
