package adminapi_test

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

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
	if r := f.do(confirm); r.status != http.StatusNoContent {
		t.Fatalf("confirm = %d %s", r.status, r.body)
	}
	again := f.do(confirm)
	if again.status != http.StatusBadRequest || again.problem(t)["code"] != "InvalidResetToken" {
		t.Errorf("a link used twice = %d %s", again.status, again.body)
	}
	// The new password signs in.
	f.must(http.StatusOK, call{method: "POST", path: "/session", client: f.Client(), body: map[string]any{
		"username": "carol", "password": "a brand new password",
	}})
	f.must(http.StatusNoContent, call{method: "DELETE", path: "/mail/settings"})
}
