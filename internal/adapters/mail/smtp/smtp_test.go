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

func newRelay(ctx context.Context, t *testing.T, starttls, implicit bool) *relay {
	t.Helper()
	cert, caPEM := certificate(t)
	var listen net.ListenConfig
	listener, err := listen.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &relay{ctx: ctx, listener: listener, cert: cert, caPEM: caPEM, starttls: starttls, implicit: implicit}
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
			say("235 ok")
		case "MAIL", "RCPT":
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
