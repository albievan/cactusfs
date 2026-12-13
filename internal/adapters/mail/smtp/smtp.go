// Package smtp sends the deployment's email through the relay its settings
// name (PLAN Goal W, ADR-0036): over the outbound connections of egress,
// with TLS 1.2 or newer always verified - STARTTLS required when it is the
// mode, or TLS from the first byte - and without TLS only to a relay on this
// machine. The relay's password never appears in an error or a log.
package smtp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/netip"
	netsmtp "net/smtp"
	"net/textproto"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/egress"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/mail"
	"github.com/albievan/cactusfs/internal/ports"
)

// Bounds of a send.
const (
	dialTimeout = 10 * time.Second
	sendTimeout = 30 * time.Second
)

// Sender sends messages under an outbound policy.
type Sender struct {
	base egress.Policy
}

var _ ports.Mailer = (*Sender)(nil)

// New returns a Sender whose connections are judged by base: the
// deployment's egress-allow and resolver. Loopback is added only for a relay
// the settings name without TLS, which they allow only on this machine.
func New(base egress.Policy) *Sender {
	return &Sender{base: base}
}

// errNoSTARTTLS: the relay does not offer what the mode requires.
var errNoSTARTTLS = errors.New("the mail relay does not offer STARTTLS, which the settings require")

// Send implements ports.Mailer.
func (s *Sender) Send(ctx context.Context, settings mail.Settings, message mail.Message) error {
	if err := settings.Validate(); err != nil {
		return fmt.Errorf("smtp.Send: %w", err)
	}
	policy := s.base
	if settings.TLS == mail.TLSNone {
		policy.Allow = append(append([]netip.Prefix(nil), policy.Allow...),
			netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128"))
	}
	if settings.CAPEM != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(settings.CAPEM)) {
			return fmt.Errorf("smtp.Send: %w: the CA of the mail relay is no PEM certificate", domain.ErrInvalidArgument)
		}
		policy.RootCAs = pool
	}
	_, dial, err := egress.NewClient(policy)
	if err != nil {
		return fmt.Errorf("smtp.Send: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	dialCtx, cancelDial := context.WithTimeout(ctx, dialTimeout)
	conn, err := dial(dialCtx, "tcp", settings.Address())
	cancelDial()
	if err != nil {
		why := mail.FailureUnreachable
		if errors.Is(err, egress.ErrRefused) {
			why = mail.FailureNotAllowed
		}
		return fmt.Errorf("smtp.Send: %w", failed(why, fmt.Errorf("%w: the mail relay cannot be reached: %w", domain.ErrUnavailable, err)))
	}
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		_ = conn.Close()
		return fmt.Errorf("smtp.Send: %w", err)
	}
	config := policy.TLSConfig()
	config.ServerName = settings.Host
	if settings.TLS == mail.TLSImplicit {
		secured := tls.Client(conn, config)
		if err := secured.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return fmt.Errorf("smtp.Send: %w", failed(mail.FailureTLS, fmt.Errorf("%w: TLS with the mail relay: %w", domain.ErrUnavailable, err)))
		}
		conn = secured
	}
	if err := converse(conn, settings, config, message); err != nil {
		return fmt.Errorf("smtp.Send: %w", failed(mail.FailureOf(err), fmt.Errorf("%w: %w", domain.ErrUnavailable, err)))
	}
	return nil
}

// failed marks err with why the relay did not take the message.
func failed(why mail.Failure, err error) error {
	return &mail.SendError{Failure: why, Err: err}
}

// helloName is the address literal of the local end of conn: "[192.0.2.1]"
// or "[IPv6:2001:db8::1]".
func helloName(conn net.Conn) string {
	addr, err := netip.ParseAddrPort(conn.LocalAddr().String())
	if err != nil {
		return "[127.0.0.1]"
	}
	ip := addr.Addr().Unmap()
	if ip.Is6() {
		return "[IPv6:" + ip.WithZone("").String() + "]"
	}
	return "[" + ip.String() + "]"
}

// converse speaks SMTP on a connection: STARTTLS when it is the mode, AUTH
// PLAIN when there is a user name, then the message.
func converse(conn net.Conn, settings mail.Settings, config *tls.Config, message mail.Message) error {
	c, err := netsmtp.NewClient(conn, settings.Host)
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer func() { _ = c.Close() }()
	// RFC 5321 4.1.1.1: a domain or an address literal; a relay that
	// requires one refuses a bare name. This end's address is one.
	if err := c.Hello(helloName(conn)); err != nil {
		return err
	}
	if settings.TLS == mail.TLSStartTLS {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return failed(mail.FailureTLS, errNoSTARTTLS)
		}
		if err := c.StartTLS(config); err != nil {
			return failed(mail.FailureTLS, fmt.Errorf("STARTTLS with the mail relay: %w", err))
		}
	}
	if settings.Username != "" {
		if ok, _ := c.Extension("AUTH"); !ok {
			return errors.New("the mail relay offers no authentication, and the settings name a user")
		}
		// net/smtp sends PLAIN only over TLS or to this machine.
		if err := c.Auth(netsmtp.PlainAuth("", settings.Username, settings.Password, settings.Host)); err != nil {
			// Only a lasting refusal (RFC 4954 6: 535, 534, 530) judged the
			// password; a temporary reply or a lost connection did not.
			// The reply is not kept: it may echo the user name.
			if permanent(err) {
				return failed(mail.FailureAuthentication, errors.New("the mail relay refused the user name and password"))
			}
			return errors.New("authenticating with the mail relay failed, but not for the password")
		}
	}
	if err := c.Mail(message.From); err != nil {
		return refused(err)
	}
	if err := c.Rcpt(message.To); err != nil {
		return refused(err)
	}
	w, err := c.Data()
	if err != nil {
		return refused(err)
	}
	if _, err := w.Write(message.Data); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return refused(err)
	}
	return c.Quit()
}

// refused marks a reply of the relay that refuses the sender, a recipient
// or the message for good (RFC 5321 4.2.1: a 5yz reply); a temporary 4yz -
// greylisting, a full queue - or a lost connection is left as it is.
func refused(err error) error {
	if permanent(err) {
		return failed(mail.FailureRefused, err)
	}
	return err
}

// permanent: err is a reply of the relay that refuses for good (5yz).
func permanent(err error) bool {
	var reply *textproto.Error
	return errors.As(err, &reply) && reply.Code >= 500 && reply.Code < 600
}
