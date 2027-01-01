// Package email sends messages through the installation's own SMTP server.
// Email is optional: everything that does not need a message works without it.
package email

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

// Encryption modes. None is only for a test server on this machine.
const (
	StartTLS = "starttls"
	TLS      = "tls"
	None     = "none"
)

// The longest timeout leaves the API time to answer a test before its own
// write timeout of 30 seconds.
const (
	DefaultTimeout = 15 * time.Second
	minTimeout     = 5 * time.Second
	maxTimeout     = 25 * time.Second
)

var hostName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*\.?$`)

// Config is the deployment's email configuration. When any field is set the
// deployment manages email, and Settings in the product cannot change it.
type Config struct {
	Host       string `json:"host,omitempty"`
	Port       int    `json:"port,omitempty"`
	Encryption string `json:"encryption,omitempty"`
	Username   string `json:"username,omitempty"`
	// PasswordEnv names the environment variable holding the password.
	PasswordEnv   string `json:"password_env,omitempty"`
	SenderName    string `json:"sender_name,omitempty"`
	SenderAddress string `json:"sender_address,omitempty"`
	// CAFile is a PEM file with the authority that signed the server's certificate.
	CAFile  string `json:"ca_file,omitempty"`
	Timeout string `json:"timeout,omitempty"`
	// AllowUnencrypted permits encryption "none" to a server on this machine.
	AllowUnencrypted bool `json:"allow_unencrypted,omitempty"`
}

// Settings are complete connection settings. Password is never marshaled.
type Settings struct {
	Host          string
	Port          int
	Encryption    string
	Username      string
	Password      string `json:"-"`
	SenderName    string
	SenderAddress string
	CACertificate string
	Timeout       time.Duration
}

// Problem is one setting that needs attention, by its API field name.
type Problem struct{ Field, Message string }

// Load returns the deployment's settings, or nil if it has none.
func (c Config) Load() (*Settings, error) {
	if c == (Config{}) {
		return nil, nil
	}
	s := Settings{Host: c.Host, Port: c.Port, Encryption: c.Encryption, Username: c.Username, SenderName: c.SenderName, SenderAddress: c.SenderAddress, Timeout: DefaultTimeout}
	if s.Encryption == "" {
		s.Encryption = StartTLS
	}
	if c.Timeout != "" {
		var err error
		if s.Timeout, err = time.ParseDuration(c.Timeout); err != nil {
			return nil, errors.New("email.timeout must be a duration such as 15s")
		}
	}
	if (c.Username == "") != (c.PasswordEnv == "") {
		return nil, errors.New("email.username and email.password_env must be set together")
	}
	if c.PasswordEnv != "" {
		value := os.Getenv(c.PasswordEnv)
		if value == "" {
			return nil, fmt.Errorf("environment variable %s, named by email.password_env, is not set", c.PasswordEnv)
		}
		s.Password = value
	}
	if c.CAFile != "" {
		pem, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("email.ca_file: %w", err)
		}
		s.CACertificate = string(pem)
	}
	if s.Encryption == None && !(c.AllowUnencrypted && loopback(c.Host)) {
		return nil, errors.New(`email.encryption "none" needs email.allow_unencrypted and a server on this machine`)
	}
	for _, problem := range s.Validate() {
		if problem.Field == "encryption" && s.Encryption == None {
			continue
		}
		return nil, fmt.Errorf("email.%s: %s", problem.Field, problem.Message)
	}
	return &s, nil
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return strings.EqualFold(host, "localhost") || ip != nil && ip.IsLoopback()
}

// Validate checks everything but the password.
func (s Settings) Validate() []Problem {
	var out []Problem
	add := func(ok bool, field, message string) {
		if !ok {
			out = append(out, Problem{field, message})
		}
	}
	add(len(s.Host) <= 128 && (net.ParseIP(s.Host) != nil || hostName.MatchString(s.Host)), "host", "enter a host name or IP address, without a port")
	add(s.Port >= 1 && s.Port <= 65535, "port", "enter a port from 1 to 65535")
	add(s.Encryption == StartTLS || s.Encryption == TLS, "encryption", "choose starttls or tls")
	add(printable(s.Username, 254), "username", "the username must be up to 254 characters")
	add(strings.TrimSpace(s.SenderName) == s.SenderName && printable(s.SenderName, 128), "sender_name", "the sender name must be up to 128 characters")
	_, err := address(s.SenderAddress)
	add(err == nil, "sender_address", "enter a valid email address")
	add(s.CACertificate == "" || len(s.CACertificate) <= 32<<10 && x509.NewCertPool().AppendCertsFromPEM([]byte(s.CACertificate)), "ca_certificate", "enter PEM certificates, up to 32 KiB")
	add(s.Timeout >= minTimeout && s.Timeout <= maxTimeout, "timeout_seconds", "choose a timeout from 5 to 25 seconds")
	return out
}

// SameServer reports whether a stored password may be used with both settings.
// A new certificate authority counts as a change, because it decides which
// server is trusted to receive the password.
func (s Settings) SameServer(other Settings) bool {
	return s.Host == other.Host && s.Port == other.Port && s.Username == other.Username && s.CACertificate == other.CACertificate
}

func printable(value string, max int) bool {
	return utf8.ValidString(value) && utf8.RuneCountInString(value) <= max && !strings.ContainsFunc(value, unicode.IsControl)
}

// address checks a bare address and returns the form used in SMTP, with the
// domain in ASCII.
func address(value string) (string, error) {
	invalid := errors.New("invalid email address")
	if len(value) > 254 || !printable(value, 254) {
		return "", invalid
	}
	parsed, err := mail.ParseAddress(value)
	if err != nil || parsed.Name != "" || parsed.Address != value {
		return "", invalid
	}
	at := strings.LastIndex(value, "@")
	domain, err := idna.Lookup.ToASCII(value[at+1:])
	if err != nil || strings.ContainsFunc(value[:at], func(r rune) bool { return r > unicode.MaxASCII }) {
		return "", invalid
	}
	return value[:at] + "@" + domain, nil
}
