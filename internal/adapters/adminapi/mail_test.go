package adminapi_test

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/mail"
)

// TestATestEmailThatFailsSaysWhy (PLAN Goal AF): a test message the relay
// did not take is answered 503 with what to look at, in fixed words for each
// kind of failure - never the relay's reply, an address or the password.
func TestATestEmailThatFailsSaysWhy(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusOK, call{method: "PUT", path: "/mail/settings", body: map[string]any{
		"host": "smtp.example.com", "port": 587, "tls": "starttls", "username": "relay", "password": "relay-secret-1",
		"from": "cactusfs@example.com", "console_url": "https://console.example.com",
	}})
	test := call{method: "POST", path: "/mail/settings/test", body: map[string]any{"to": "albie@example.com"}}
	for _, c := range []struct {
		name string
		err  error
		want string
	}{
		{"cannot be reached", &mail.SendError{Failure: mail.FailureUnreachable, Err: errors.New("dial 203.0.113.9:587: connect")}, "could not be reached from this node"},
		{"not allowed here", &mail.SendError{Failure: mail.FailureNotAllowed, Err: errors.New("egress: address refused 127.0.0.1")}, "--egress-allow"},
		{"TLS", &mail.SendError{Failure: mail.FailureTLS, Err: errors.New("x509: unknown authority")}, "TLS with the mail relay failed"},
		{"the password", &mail.SendError{Failure: mail.FailureAuthentication, Err: errors.New("535 5.7.8 relay@example.com not accepted")}, "refused the user name and password"},
		{"the message", &mail.SendError{Failure: mail.FailureRefused, Err: errors.New("553 cactusfs@example.com not allowed")}, "refused the message: check Send as"},
		{"something else", errors.New("EOF"), "The node's log says why"},
	} {
		f.mailer.FailWith(fmt.Errorf("%w: %w", domain.ErrUnavailable, c.err))
		f.clock.Advance(time.Minute) // at most five tests a minute
		r := f.must(http.StatusServiceUnavailable, test)
		problem := r.problem(t)
		detail, _ := problem["detail"].(string)
		title, _ := problem["title"].(string)
		if !strings.Contains(detail, c.want) {
			t.Errorf("%s: the detail is %q, want %q in it", c.name, detail, c.want)
		}
		// Nothing of the relay's reply, no address, no password - in the
		// words of the answer (its request ID is random hex).
		for _, secret := range []string{"relay-secret-1", "203.0.113.9", "127.0.0.1", "example.com", "5.7.8", "not accepted", "not allowed", "x509"} {
			if strings.Contains(detail+title, secret) {
				t.Errorf("%s: the answer holds %q: %s %s", c.name, secret, title, detail)
			}
		}
		// What fixes it is a change of the settings, not a moment's wait.
		if retry := r.header.Get("Retry-After"); retry != "" {
			t.Errorf("%s: Retry-After %q", c.name, retry)
		}
	}
	f.mailer.FailWith(nil)
	f.must(http.StatusNoContent, call{method: "POST", path: "/mail/settings/test", body: map[string]any{"to": "albie@example.com"}})
}

// TestResettingAPasswordOverHTTP (PLAN Goal W, ADR-0036): the settings of
// email never give the relay's password back; a request to reset a
// password is answered 202 whatever it names; a link sets the password once.
func TestResettingAPasswordOverHTTP(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	var enabled struct {
		Enabled bool `json:"enabled"`
	}
	f.must(http.StatusOK, call{method: "GET", path: "/password-reset", client: f.Client()}).decode(t, &enabled)
	if enabled.Enabled {
		t.Fatal("password reset is on without mail settings")
	}
	settings := map[string]any{
		"host": "smtp.example.com", "port": 587, "tls": "starttls", "username": "relay", "password": "relay-secret-1",
		"from": "cactusfs@example.com", "console_url": "https://console.example.com",
	}
	put := f.must(http.StatusOK, call{method: "PUT", path: "/mail/settings", body: settings})
	got := f.must(http.StatusOK, call{method: "GET", path: "/mail/settings"})
	for _, r := range []reply{put, got} {
		if strings.Contains(string(r.body), "relay-secret") || !strings.Contains(string(r.body), `"password_set":true`) {
			t.Errorf("the settings as shown: %s", r.body)
		}
	}
	// Without TLS to another machine: refused.
	plain := map[string]any{}
	for k, v := range settings {
		plain[k] = v
	}
	plain["tls"] = "none"
	f.must(http.StatusBadRequest, call{method: "PUT", path: "/mail/settings", body: plain})

	f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{
		"name": "carol", "password": "the first password", "email": "carol@example.com",
	}})
	var user map[string]any
	f.must(http.StatusOK, call{method: "GET", path: "/users/carol"}).decode(t, &user)
	if user["email"] != "carol@example.com" {
		t.Errorf("the user as shown: %v", user)
	}
	f.must(http.StatusOK, call{method: "GET", path: "/password-reset", client: f.Client()}).decode(t, &enabled)
	if !enabled.Enabled {
		t.Fatal("password reset is off with mail settings")
	}
	// Answered the same whatever is named, without credentials.
	for _, login := range []string{"carol", "nobody"} {
		r := f.do(call{method: "POST", path: "/password-reset", body: map[string]any{"login": login}})
		if r.status != http.StatusAccepted || len(r.body) != 0 {
			t.Errorf("a request for %q = %d %s", login, r.status, r.body)
		}
	}
	f.resets.Drain(t.Context())
	sent := f.mailer.Sent()
	if len(sent) != 1 || sent[0].To != "carol@example.com" {
		t.Fatalf("sent %+v", sent)
	}
	token := regexp.MustCompile(`token=([0-9a-f]{64})`).FindStringSubmatch(string(sent[0].Data))
	if token == nil {
		t.Fatalf("no link in %s", sent[0].Data)
	}
	confirm := call{method: "POST", path: "/password-reset/confirm", body: map[string]any{"token": token[1], "password": "a brand new password"}}
	// The transformations carol set cannot be turned off now (ADR-0044):
	// the password is set all the same, and the answer says what was not
	// done, not that nothing was.
	cause := fmt.Errorf("%w: the metadata cannot be changed now", domain.ErrUnavailable)
	f.stopFails.Store(&cause)
	if r := f.do(confirm); r.status != http.StatusServiceUnavailable || r.problem(t)["code"] != "OwnedNotStopped" {
		t.Fatalf("confirm whose rules were not stopped = %d %s", r.status, r.body)
	}
	f.stopFails.Store(nil)
	again := f.do(confirm)
	if again.status != http.StatusBadRequest || again.problem(t)["code"] != "InvalidResetToken" {
		t.Errorf("a link used twice = %d %s", again.status, again.body)
	}
	// The new password signs in.
	f.must(http.StatusOK, call{method: "POST", path: "/session", client: f.Client(), body: map[string]any{
		"username": "carol", "password": "a brand new password",
	}})
	// A relay that refuses the password says nothing to whoever asked for
	// a link (PLAN Goal AF): the answer is the same 202.
	f.mailer.FailWith(fmt.Errorf("%w: %w", domain.ErrUnavailable, &mail.SendError{Failure: mail.FailureAuthentication, Err: errors.New("535")}))
	if r := f.do(call{method: "POST", path: "/password-reset", body: map[string]any{"login": "carol"}}); r.status != http.StatusAccepted || len(r.body) != 0 {
		t.Errorf("a request the relay did not take = %d %s", r.status, r.body)
	}
	f.resets.Drain(t.Context())
	f.mailer.FailWith(nil)
	f.must(http.StatusNoContent, call{method: "DELETE", path: "/mail/settings"})
}
