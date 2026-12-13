package mail

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
)

var settings = Settings{
	Host: "smtp.example.com", Port: 587, TLS: TLSStartTLS, Username: "relay", Password: "secret",
	From: "cactusfs@example.com", ConsoleURL: "https://console.example.com",
}

func TestSettingsValidate(t *testing.T) {
	t.Parallel()
	if err := settings.Validate(); err != nil {
		t.Fatalf("Validate = %v", err)
	}
	change := func(f func(*Settings)) Settings {
		s := settings
		f(&s)
		return s
	}
	for name, s := range map[string]Settings{
		"loopback without TLS":      change(func(s *Settings) { s.Host, s.TLS = "127.0.0.1", TLSNone }),
		"loopback IPv6 without TLS": change(func(s *Settings) { s.Host, s.TLS = "::1", TLSNone }),
		"implicit TLS":              change(func(s *Settings) { s.Port, s.TLS = 465, TLSImplicit }),
		"a console on this machine": change(func(s *Settings) { s.ConsoleURL = "http://127.0.0.1:9001" }),
		"a console path":            change(func(s *Settings) { s.ConsoleURL = "https://example.com/cactusfs/" }),
		"no user name or password":  change(func(s *Settings) { s.Username, s.Password = "", "" }),
	} {
		if err := s.Validate(); err != nil {
			t.Errorf("%s: Validate = %v", name, err)
		}
	}
	for name, s := range map[string]Settings{
		"no TLS to another machine":   change(func(s *Settings) { s.TLS = TLSNone }),
		"no TLS to localhost by name": change(func(s *Settings) { s.Host, s.TLS = "localhost", TLSNone }),
		"an unknown TLS mode":         change(func(s *Settings) { s.TLS = "opportunistic" }),
		"no host":                     change(func(s *Settings) { s.Host = "" }),
		"port 0":                      change(func(s *Settings) { s.Port = 0 }),
		"a bad from address":          change(func(s *Settings) { s.From = "not an address" }),
		"a console in the clear":      change(func(s *Settings) { s.ConsoleURL = "http://console.example.com" }),
		"a console with a fragment":   change(func(s *Settings) { s.ConsoleURL = "https://console.example.com/#x" }),
		"a console with a query":      change(func(s *Settings) { s.ConsoleURL = "https://console.example.com/?a=b" }),
		"a console with a user":       change(func(s *Settings) { s.ConsoleURL = "https://u@console.example.com" }),
		"a user name with a newline":  change(func(s *Settings) { s.Username = "a\r\nb" }),
	} {
		if err := s.Validate(); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("%s: Validate = %v, want invalid", name, err)
		}
	}
}

func TestResetMessage(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	m, err := ResetMessage(settings, "auser", "auser@example.com", "0123abcd", "feed", now)
	if err != nil {
		t.Fatal(err)
	}
	text := string(m.Data)
	for _, want := range []string{
		"From: CactusFS <cactusfs@example.com>\r\n", "To: <auser@example.com>\r\n", "Subject: Reset your CactusFS password\r\n",
		"Message-ID: <feed@example.com>\r\n", "https://console.example.com/#/reset-password?token=0123abcd\r\n", "user auser.",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the message lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(strings.ReplaceAll(text, "\r\n", ""), "\n") || strings.Contains(strings.ReplaceAll(text, "\r\n", ""), "\r") {
		t.Error("a line of the message does not end in CRLF")
	}
	for name, call := range map[string]func() error{
		"a name that is no name": func() error { _, err := ResetMessage(settings, "a\r\nBcc: x", "a@b.co", "ab", "ab", now); return err },
		"an address with a header": func() error {
			_, err := ResetMessage(settings, "a", "a@b.co\r\nBcc: x@y.z", "ab", "ab", now)
			return err
		},
		"a token that is not hexadecimal": func() error { _, err := ResetMessage(settings, "a", "a@b.co", "ab\r\nX", "ab", now); return err },
	} {
		if call() == nil {
			t.Errorf("%s: taken", name)
		}
	}
}

// FuzzResetMessage: whatever is given, a message that is made has exactly
// its fixed headers, and every line ends in CRLF.
func FuzzResetMessage(f *testing.F) {
	f.Add("auser", "a@b.co", "abcd", "ef")
	f.Add("a\r\nb", "a@b.co\r\nBcc: c@d.e", "ab\nX", "ef")
	f.Fuzz(func(t *testing.T, user, to, token, id string) {
		m, err := ResetMessage(settings, user, to, token, id, time.Unix(0, 0))
		if err != nil {
			return
		}
		head, _, found := strings.Cut(string(m.Data), "\r\n\r\n")
		if !found {
			t.Fatal("no body")
		}
		headers := strings.Split(head, "\r\n")
		if len(headers) != 8 {
			t.Fatalf("%d headers: %q", len(headers), headers)
		}
		for _, h := range headers {
			if strings.ContainsAny(h, "\r\n") {
				t.Fatalf("a header holds a line break: %q", h)
			}
		}
	})
}

// TestFailureOf (PLAN Goal AF): the kind of a failure is found through any
// wrapping, and an error that names none is FailureOther.
func TestFailureOf(t *testing.T) {
	t.Parallel()
	cause := errors.New("535 not accepted")
	sent := &SendError{Failure: FailureAuthentication, Err: cause}
	for _, c := range []struct {
		name string
		err  error
		want Failure
	}{
		{"as it is", sent, FailureAuthentication},
		{"wrapped", fmt.Errorf("smtp.Send: %w", sent), FailureAuthentication},
		{"none", errors.New("EOF"), FailureOther},
		{"nil", nil, FailureOther},
	} {
		if got := FailureOf(c.err); got != c.want {
			t.Errorf("%s: FailureOf = %d, want %d", c.name, got, c.want)
		}
	}
	if sent.Error() != cause.Error() || !errors.Is(sent, cause) {
		t.Errorf("a SendError reads %q and unwraps to %v", sent.Error(), errors.Unwrap(sent))
	}
}
