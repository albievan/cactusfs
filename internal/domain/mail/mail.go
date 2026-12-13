// Package mail is what the deployment sends by email (PLAN Goal W,
// ADR-0036): the settings of the relay it sends through, and the message
// that carries a link to reset a password. It is written from the public
// RFCs alone (5321, 5322, 3207, 4954, 8314). It sends nothing: the SMTP
// adapter does.
package mail

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/iam"
)

// TLSMode is how the connection to the relay is protected.
type TLSMode string

const (
	// TLSStartTLS is a plain connection upgraded with STARTTLS (RFC 3207),
	// which must be offered; a relay that does not offer it is not sent to.
	TLSStartTLS TLSMode = "starttls"
	// TLSImplicit is TLS from the first byte (RFC 8314), usually port 465.
	TLSImplicit TLSMode = "implicit"
	// TLSNone is no TLS, only to a relay on this machine (a loopback address
	// written as an IP literal).
	TLSNone TLSMode = "none"
)

// Settings are the deployment's settings of email. Password is the relay's
// password in the clear, as it is given and as the sender needs it; it is
// sealed through the KMS where it is stored and never returned, logged or
// put in an audit record.
type Settings struct {
	Host     string
	Port     int
	TLS      TLSMode
	Username string
	Password string
	// From is the address messages are sent from.
	From string
	// ConsoleURL is the address of the console every link points into: the
	// base of a reset link, never taken from a request.
	ConsoleURL string
	// CAPEM, when set, is the certificate the relay's is verified against
	// in place of the system's roots.
	CAPEM string
}

// Validate reports whether the settings can be used.
func (s Settings) Validate() error {
	if s.Host == "" || len(s.Host) > 253 || strings.ContainsAny(s.Host, " \r\n/") {
		return fmt.Errorf("%w: the mail relay is a host name or an address", domain.ErrInvalidArgument)
	}
	if s.Port < 1 || s.Port > 65535 {
		return fmt.Errorf("%w: the port of the mail relay is 1 to 65535", domain.ErrInvalidArgument)
	}
	switch s.TLS {
	case TLSStartTLS, TLSImplicit:
	case TLSNone:
		addr, err := netip.ParseAddr(s.Host)
		if err != nil || !addr.IsLoopback() {
			return fmt.Errorf("%w: mail is sent without TLS only to a relay on this machine, named by a loopback address (127.0.0.1 or ::1)", domain.ErrInvalidArgument)
		}
	default:
		return fmt.Errorf("%w: TLS is starttls, implicit or none", domain.ErrInvalidArgument)
	}
	if len(s.Username) > 256 || strings.ContainsAny(s.Username, "\r\n") {
		return fmt.Errorf("%w: the user name of the mail relay is at most 256 characters on one line", domain.ErrInvalidArgument)
	}
	if len(s.Password) > 1024 {
		return fmt.Errorf("%w: the password of the mail relay is at most 1024 bytes", domain.ErrInvalidArgument)
	}
	if err := iam.ValidateEmail(s.From); err != nil {
		return fmt.Errorf("the address mail is sent from: %w", err)
	}
	if err := validateConsoleURL(s.ConsoleURL); err != nil {
		return err
	}
	if len(s.CAPEM) > 64*1024 {
		return fmt.Errorf("%w: the CA of the mail relay is at most 64 KiB", domain.ErrInvalidArgument)
	}
	return nil
}

// validateConsoleURL: https, or http to this machine only; no user, query
// or fragment - a link is made of it, and a token is put after it.
func validateConsoleURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(raw, " \r\n") {
		return fmt.Errorf("%w: the console's address is a URL such as https://console.example.com, without a query or a fragment", domain.ErrInvalidArgument)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if addr, err := netip.ParseAddr(host); (err == nil && addr.IsLoopback()) || host == "localhost" {
			return nil
		}
	}
	return fmt.Errorf("%w: the console's address is https - http only on this machine - so that a reset link is not sent in the clear", domain.ErrInvalidArgument)
}

// Address is where the relay is dialled.
func (s Settings) Address() string {
	return net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
}

// ResetLife is how long a link to reset a password works.
const ResetLife = 30 * time.Minute

// Message is a message to send: its envelope and its bytes.
type Message struct {
	From string
	To   string
	// Data is the message as RFC 5322 says it is written, lines ending in
	// CRLF.
	Data []byte
}

// ResetMessage is the message that carries a link to reset a user's
// password. Every part of it that is not fixed is validated first - the
// addresses (iam.ValidateEmail), the user's name (iam.ValidateName), the
// token (hexadecimal) - so that nothing given can add a header or a line.
func ResetMessage(s Settings, user, to, token, messageID string, now time.Time) (Message, error) {
	if err := iam.ValidateName(user); err != nil {
		return Message{}, err
	}
	if err := iam.ValidateEmail(to); err != nil {
		return Message{}, err
	}
	if err := iam.ValidateEmail(s.From); err != nil {
		return Message{}, err
	}
	if !isHex(token) || !isHex(messageID) {
		return Message{}, fmt.Errorf("%w: a token and a message ID are hexadecimal", domain.ErrInvalidArgument)
	}
	if err := validateConsoleURL(s.ConsoleURL); err != nil {
		return Message{}, err
	}
	_, host, _ := strings.Cut(s.From, "@")
	link := strings.TrimRight(s.ConsoleURL, "/") + "/#/reset-password?token=" + token
	lines := []string{
		"From: CactusFS <" + s.From + ">",
		"To: <" + to + ">",
		"Subject: Reset your CactusFS password",
		"Date: " + now.UTC().Format(time.RFC1123Z),
		"Message-ID: <" + messageID + "@" + host + ">",
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=us-ascii",
		"Content-Transfer-Encoding: 7bit",
		"",
		"Someone asked to reset the password of the CactusFS user " + user + ".",
		"",
		"To choose a new password, open this link within " + strconv.Itoa(int(ResetLife.Minutes())) + " minutes:",
		"",
		link,
		"",
		"The link works once. If you did not ask for this, do nothing: your",
		"password stays as it is.",
		"",
	}
	return Message{From: s.From, To: to, Data: []byte(strings.Join(lines, "\r\n"))}, nil
}

// TestMessage is the message "Send a test" sends, to check the settings.
func TestMessage(s Settings, to, messageID string, now time.Time) (Message, error) {
	if err := iam.ValidateEmail(to); err != nil {
		return Message{}, err
	}
	if err := iam.ValidateEmail(s.From); err != nil {
		return Message{}, err
	}
	if !isHex(messageID) {
		return Message{}, fmt.Errorf("%w: a message ID is hexadecimal", domain.ErrInvalidArgument)
	}
	_, host, _ := strings.Cut(s.From, "@")
	lines := []string{
		"From: CactusFS <" + s.From + ">",
		"To: <" + to + ">",
		"Subject: CactusFS can send email",
		"Date: " + now.UTC().Format(time.RFC1123Z),
		"Message-ID: <" + messageID + "@" + host + ">",
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=us-ascii",
		"Content-Transfer-Encoding: 7bit",
		"",
		"This message was sent to check the email settings of a CactusFS deployment.",
		"",
	}
	return Message{From: s.From, To: to, Data: []byte(strings.Join(lines, "\r\n"))}, nil
}

func isHex(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Failure is why a relay did not take a message, as far as the sender can
// tell. It names a kind, never the relay's own words: those may echo an
// address, and are for the log.
type Failure int

const (
	// FailureOther is any failure not named below.
	FailureOther Failure = iota
	// FailureUnreachable means no connection could be made to the relay - a
	// wrong host or port, or a network that does not let this node out.
	FailureUnreachable
	// FailureTLS means TLS with the relay failed, or the relay did not offer
	// STARTTLS when the settings require it.
	FailureTLS
	// FailureAuthentication means the relay refused the user name and password.
	FailureAuthentication
	// FailureNotAllowed means this node's own rules of where it may connect
	// (--egress-allow) do not admit the relay's address.
	FailureNotAllowed
	// FailureRefused means the relay refused the sender, the recipient or the
	// message.
	FailureRefused
)

// SendError is a message a relay did not take, and why.
type SendError struct {
	// Failure is the kind of failure.
	Failure Failure
	// Err is what failed, for the log.
	Err error
}

// Error implements error.
func (e *SendError) Error() string { return e.Err.Error() }

// Unwrap returns what failed.
func (e *SendError) Unwrap() error { return e.Err }

// FailureOf is the kind of failure an error from sending holds, or
// FailureOther when it holds none.
func FailureOf(err error) Failure {
	var sent *SendError
	if errors.As(err, &sent) {
		return sent.Failure
	}
	return FailureOther
}
