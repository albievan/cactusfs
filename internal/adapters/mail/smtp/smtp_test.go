package smtp

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/egress"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/mail"
)

// A relay in the test: just enough SMTP to take a message - EHLO, STARTTLS,
// AUTH PLAIN, MAIL, RCPT, DATA, QUIT - over TLS from the first byte or not.

type relay struct {
	ctx      context.Context
	listener net.Listener
	cert     tls.Certificate
	caPEM    string
	starttls bool
	implicit bool
	// authReply and fromReply, when set, are the relay's answer to AUTH and
	// to MAIL: Gmail refuses a wrong password with 535, a sender it does
	// not send for with 553; 454 and 451 are for now only.
	authReply string
	fromReply string

	mu       sync.Mutex
	messages []string
	auth     string
}

func certificate(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "relay"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func newRelay(ctx context.Context, t *testing.T, starttls, implicit bool, options ...func(*relay)) *relay {
	t.Helper()
	cert, caPEM := certificate(t)
	var listen net.ListenConfig
	listener, err := listen.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &relay{ctx: ctx, listener: listener, cert: cert, caPEM: caPEM, starttls: starttls, implicit: implicit}
	for _, option := range options {
		option(r)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go r.serve()
	return r
}

func (r *relay) port() int {
	addr, ok := r.listener.Addr().(*net.TCPAddr)
	if !ok {
		return 0
	}
	return addr.Port
}

func (r *relay) serve() {
	for {
		conn, err := r.listener.Accept()
		if err != nil {
			return
		}
		go r.session(conn)
	}
}

func (r *relay) session(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	if r.implicit {
		conn = tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{r.cert}, MinVersion: tls.VersionTLS12})
	}
	rd, w := bufio.NewReader(conn), conn
	say := func(line string) { _, _ = w.Write([]byte(line + "\r\n")) }
	say("220 relay ready")
	secured := r.implicit
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb := strings.ToUpper(strings.SplitN(line, " ", 2)[0])
		switch verb {
		case "EHLO", "HELO":
			say("250-relay")
			if r.starttls && !secured {
				say("250-STARTTLS")
			}
			say("250 AUTH PLAIN")
		case "STARTTLS":
			say("220 go ahead")
			upgraded := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{r.cert}, MinVersion: tls.VersionTLS12})
			if upgraded.HandshakeContext(r.ctx) != nil {
				return
			}
			conn, rd, w, secured = upgraded, bufio.NewReader(upgraded), upgraded, true
		case "AUTH":
			fields := strings.Fields(line)
			if len(fields) == 3 {
				decoded, _ := base64.StdEncoding.DecodeString(fields[2])
				r.mu.Lock()
				r.auth = string(decoded)
				r.mu.Unlock()
			}
			if r.authReply != "" {
				say(r.authReply)
				continue
			}
			say("235 ok")
		case "MAIL":
			if r.fromReply != "" {
				say(r.fromReply)
				continue
			}
			say("250 ok")
		case "RCPT":
			say("250 ok")
		case "DATA":
			say("354 go on")
			var b strings.Builder
			for {
				l, err := rd.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(l)
			}
			r.mu.Lock()
			r.messages = append(r.messages, b.String())
			r.mu.Unlock()
			say("250 queued")
		case "QUIT":
			say("221 bye")
			return
		default:
			say("502 no")
		}
	}
}

func (r *relay) taken() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.messages...)
}

var loopback = egress.Policy{Allow: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}

func settingsFor(r *relay, mode mail.TLSMode) mail.Settings {
	return mail.Settings{
		Host: "127.0.0.1", Port: r.port(), TLS: mode, Username: "relay", Password: "relay-secret-1",
		From: "cactusfs@example.com", ConsoleURL: "https://console.example.com", CAPEM: r.caPEM,
	}
}

func message(t *testing.T, s mail.Settings) mail.Message {
	t.Helper()
	m, err := mail.TestMessage(s, "albie@example.com", "ab12", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestSendingThroughEachMode(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name     string
		mode     mail.TLSMode
		starttls bool
		implicit bool
		policy   egress.Policy
	}{
		{name: "STARTTLS", mode: mail.TLSStartTLS, starttls: true, policy: loopback},
		{name: "TLS from the first byte", mode: mail.TLSImplicit, implicit: true, policy: loopback},
		// Without TLS only to this machine: loopback is admitted for it alone.
		{name: "no TLS, on this machine", mode: mail.TLSNone, policy: egress.Policy{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newRelay(t.Context(), t, c.starttls, c.implicit)
			s := settingsFor(r, c.mode)
			if err := New(c.policy).Send(t.Context(), s, message(t, s)); err != nil {
				t.Fatalf("Send: %v", err)
			}
			taken := r.taken()
			if len(taken) != 1 || !strings.Contains(taken[0], "Subject: CactusFS can send email") {
				t.Fatalf("the relay took %q", taken)
			}
			r.mu.Lock()
			auth := r.auth
			r.mu.Unlock()
			if auth != "\x00relay\x00relay-secret-1" {
				t.Errorf("the relay was told %q", auth)
			}
		})
	}
}

// TestWhyARelayDidNotTakeIt (PLAN Goal AF): each failure is marked with its
// kind, which a test email tells its sender; the error never holds the
// password.
func TestWhyARelayDidNotTakeIt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	// A port of this machine nothing listens on.
	var listen net.ListenConfig
	closed, err := listen.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr, ok := closed.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("a listener on %v", closed.Addr())
	}
	closedPort := addr.Port
	_ = closed.Close()

	for _, c := range []struct {
		name string
		send func(t *testing.T) (*relay, error)
		want mail.Failure
	}{
		{"nothing listens", func(t *testing.T) (*relay, error) {
			s := mail.Settings{
				Host: "127.0.0.1", Port: closedPort, TLS: mail.TLSStartTLS, Username: "relay", Password: "relay-secret-1",
				From: "cactusfs@example.com", ConsoleURL: "https://console.example.com",
			}
			return nil, New(loopback).Send(ctx, s, message(t, s))
		}, mail.FailureUnreachable},
		{"no STARTTLS", func(t *testing.T) (*relay, error) {
			r := newRelay(ctx, t, false, false)
			s := settingsFor(r, mail.TLSStartTLS)
			return r, New(loopback).Send(ctx, s, message(t, s))
		}, mail.FailureTLS},
		{"an untrusted certificate, STARTTLS", func(t *testing.T) (*relay, error) {
			r := newRelay(ctx, t, true, false)
			s := settingsFor(r, mail.TLSStartTLS)
			_, s.CAPEM = certificate(t)
			return r, New(loopback).Send(ctx, s, message(t, s))
		}, mail.FailureTLS},
		{"an untrusted certificate, TLS", func(t *testing.T) (*relay, error) {
			r := newRelay(ctx, t, false, true)
			s := settingsFor(r, mail.TLSImplicit)
			_, s.CAPEM = certificate(t)
			return r, New(loopback).Send(ctx, s, message(t, s))
		}, mail.FailureTLS},
		{"a wrong password", func(t *testing.T) (*relay, error) {
			r := newRelay(ctx, t, true, false, func(r *relay) { r.authReply = "535 5.7.8 Username and Password not accepted" })
			s := settingsFor(r, mail.TLSStartTLS)
			return r, New(loopback).Send(ctx, s, message(t, s))
		}, mail.FailureAuthentication},
		// A temporary refusal did not judge the password.
		{"authentication not now", func(t *testing.T) (*relay, error) {
			r := newRelay(ctx, t, true, false, func(r *relay) { r.authReply = "454 4.7.0 Temporary authentication failure" })
			s := settingsFor(r, mail.TLSStartTLS)
			return r, New(loopback).Send(ctx, s, message(t, s))
		}, mail.FailureOther},
		{"a sender refused", func(t *testing.T) (*relay, error) {
			r := newRelay(ctx, t, true, false, func(r *relay) { r.fromReply = "553 5.7.1 sender not allowed" })
			s := settingsFor(r, mail.TLSStartTLS)
			return r, New(loopback).Send(ctx, s, message(t, s))
		}, mail.FailureRefused},
		// Greylisting is no fault of the sender.
		{"a sender greylisted", func(t *testing.T) (*relay, error) {
			r := newRelay(ctx, t, true, false, func(r *relay) { r.fromReply = "451 4.7.1 try again later" })
			s := settingsFor(r, mail.TLSStartTLS)
			return r, New(loopback).Send(ctx, s, message(t, s))
		}, mail.FailureOther},
		// This node's own rules: loopback over TLS needs --egress-allow.
		{"an address this node does not connect to", func(t *testing.T) (*relay, error) {
			r := newRelay(ctx, t, true, false)
			s := settingsFor(r, mail.TLSStartTLS)
			return r, New(egress.Policy{}).Send(ctx, s, message(t, s))
		}, mail.FailureNotAllowed},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, err := c.send(t)
			if err == nil {
				t.Fatal("Send succeeded")
			}
			if got := mail.FailureOf(err); got != c.want {
				t.Errorf("FailureOf(%v) = %d, want %d", err, got, c.want)
			}
			if !errors.Is(err, domain.ErrUnavailable) {
				t.Errorf("%v is not ErrUnavailable", err)
			}
			if strings.Contains(err.Error(), "relay-secret-1") {
				t.Error("the password is in the error")
			}
			if r != nil && len(r.taken()) != 0 {
				t.Error("the relay took a message")
			}
		})
	}
}

func TestWhatIsRefused(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("a relay that does not offer STARTTLS", func(t *testing.T) {
		t.Parallel()
		r := newRelay(ctx, t, false, false)
		s := settingsFor(r, mail.TLSStartTLS)
		err := New(loopback).Send(ctx, s, message(t, s))
		if !errors.Is(err, errNoSTARTTLS) || len(r.taken()) != 0 {
			t.Errorf("Send = %v, taken %d", err, len(r.taken()))
		}
		if err != nil && strings.Contains(err.Error(), "relay-secret-1") {
			t.Error("the password is in the error")
		}
	})

	t.Run("a certificate that is not the one trusted", func(t *testing.T) {
		t.Parallel()
		r := newRelay(ctx, t, true, false)
		s := settingsFor(r, mail.TLSStartTLS)
		_, other := certificate(t)
		s.CAPEM = other
		if err := New(loopback).Send(ctx, s, message(t, s)); err == nil || len(r.taken()) != 0 {
			t.Errorf("Send with an untrusted certificate = %v", err)
		}
	})

	t.Run("a relay elsewhere, without TLS", func(t *testing.T) {
		t.Parallel()
		s := mail.Settings{Host: "203.0.113.9", Port: 25, TLS: mail.TLSNone, From: "a@example.com", ConsoleURL: "https://c.example.com"}
		if err := New(egress.Policy{}).Send(ctx, s, mail.Message{}); err == nil {
			t.Error("Send without TLS to another machine was not refused")
		}
	})

	t.Run("loopback over TLS, without egress-allow", func(t *testing.T) {
		t.Parallel()
		r := newRelay(ctx, t, true, false)
		s := settingsFor(r, mail.TLSStartTLS)
		if err := New(egress.Policy{}).Send(ctx, s, message(t, s)); err == nil {
			t.Error("a loopback relay was reached over TLS without egress-allow")
		}
	})
}
