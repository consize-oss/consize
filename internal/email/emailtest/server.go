// Package emailtest is a small SMTP server for tests.
package emailtest

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"
)

// Options decide how the server behaves. The zero value accepts everything
// over STARTTLS without a sign-in.
type Options struct {
	// TLS starts encrypted. Plain never offers encryption.
	TLS, Plain bool
	// Username and Password are required when set. Login offers only AUTH LOGIN.
	Username, Password string
	Login              bool
	// Replies replace the answer to a command, such as "RCPT" or "DATA".
	// "." answers a complete message.
	Replies map[string]string
	// Silent accepts connections and never answers.
	Silent bool
}

// Received is one accepted message.
type Received struct{ From, To, Data string }

// Server is a running test server.
type Server struct {
	Port int
	// CA is the PEM certificate that signed the server's own.
	CA string

	mu          sync.Mutex
	opts        Options
	received    []Received
	signIns     []string
	connections int
}

// Start runs a server on 127.0.0.1 until the test ends.
func Start(t testing.TB, opts Options) *Server {
	t.Helper()
	certificate, ca := selfSigned(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Port: listener.Addr().(*net.TCPAddr).Port, CA: ca, opts: opts}
	done := make(chan struct{})
	t.Cleanup(func() { close(done); _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				go func() { <-done; _ = conn.Close() }()
				s.serve(conn, certificate, done)
			}()
		}
	}()
	return s
}

// Set changes how the server behaves from the next command on.
func (s *Server) Set(change func(*Options)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&s.opts)
}

// Received returns the accepted messages.
func (s *Server) Received() []Received {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Received(nil), s.received...)
}

// SignIns returns every "username:password" the server was given.
func (s *Server) SignIns() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.signIns...)
}

// Connections counts connections so far.
func (s *Server) Connections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connections
}

func (s *Server) options() Options {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opts
}

func (s *Server) serve(conn net.Conn, certificate tls.Certificate, done <-chan struct{}) {
	s.mu.Lock()
	s.connections++
	opts := s.opts
	s.mu.Unlock()
	if opts.Silent {
		<-done
		return
	}
	secure, config := opts.TLS, &tls.Config{Certificates: []tls.Certificate{certificate}}
	if secure {
		conn = tls.Server(conn, config)
	}
	in := textproto.NewReader(bufio.NewReader(conn))
	say := func(line string) { fmt.Fprintf(conn, "%s\r\n", line) }
	prompt := func(text string) string {
		say("334 " + base64.StdEncoding.EncodeToString([]byte(text)))
		line, _ := in.ReadLine()
		answer, _ := base64.StdEncoding.DecodeString(line)
		return string(answer)
	}
	say("220 test")
	var mail Received
	signedIn := false
	for {
		line, err := in.ReadLine()
		if err != nil {
			return
		}
		opts := s.options()
		verb, rest, _ := strings.Cut(line, " ")
		verb = strings.ToUpper(verb)
		if reply := opts.Replies[verb]; reply != "" {
			say(reply)
			continue
		}
		switch verb {
		case "EHLO":
			say("250-test")
			if !secure && !opts.Plain {
				say("250-STARTTLS")
			}
			if opts.Username != "" && opts.Login {
				say("250-AUTH LOGIN")
			} else if opts.Username != "" {
				say("250-AUTH PLAIN LOGIN")
			}
			say("250 8BITMIME")
		case "STARTTLS":
			say("220 go")
			conn, secure = tls.Server(conn, config), true
			in = textproto.NewReader(bufio.NewReader(conn))
		case "AUTH":
			method, initial, _ := strings.Cut(rest, " ")
			var given string
			if method == "LOGIN" {
				given = prompt("Username:") + ":" + prompt("Password:")
			} else {
				raw, _ := base64.StdEncoding.DecodeString(initial)
				given = strings.ReplaceAll(strings.TrimPrefix(string(raw), "\x00"), "\x00", ":")
			}
			s.mu.Lock()
			s.signIns = append(s.signIns, given)
			s.mu.Unlock()
			if signedIn = given == opts.Username+":"+opts.Password; signedIn {
				say("235 ok")
			} else {
				say("535 wrong credentials for " + given)
			}
		case "MAIL":
			if opts.Username != "" && !signedIn {
				say("530 sign in first")
				continue
			}
			mail = Received{From: rest}
			say("250 ok")
		case "RCPT":
			mail.To = rest
			say("250 ok")
		case "DATA":
			say("354 go on")
			lines, err := in.ReadDotLines()
			if err != nil {
				return
			}
			mail.Data = strings.Join(lines, "\n")
			if reply := s.options().Replies["."]; reply != "" {
				say(reply)
				continue
			}
			s.mu.Lock()
			s.received = append(s.received, mail)
			s.mu.Unlock()
			say("250 queued")
		case "QUIT":
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

func selfSigned(t testing.TB) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "test mail server"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}
