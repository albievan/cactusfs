package app_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/mail"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// The settings of email and resetting a password by email (PLAN Goal W,
// ADR-0036).

type mailFixture struct {
	store    *porttest.MemIAM
	clock    *porttest.Clock
	mailer   *porttest.Mailer
	auditor  *app.Auditor
	iam      *app.IAMService
	settings *app.MailSettingsService
	resets   *app.PasswordResetService
	logs     *bytes.Buffer
}

var relay = mail.Settings{
	Host: "smtp.example.com", Port: 587, TLS: mail.TLSStartTLS, Username: "relay",
	From: "cactusfs@example.com", ConsoleURL: "https://console.example.com",
}

func newMailFixture(t *testing.T) *mailFixture {
	t.Helper()
	kms, err := porttest.NewKMS("test:1")
	if err != nil {
		t.Fatal(err)
	}
	f := &mailFixture{store: porttest.NewMemIAM(), clock: porttest.NewClock(testNow), mailer: &porttest.Mailer{}, logs: &bytes.Buffer{}}
	f.store.Now = f.clock.Now
	logger := slog.New(slog.NewJSONHandler(f.logs, nil))
	f.auditor = app.NewAuditor(f.store, f.clock, logger)
	authz := app.NewAuthorizer(logger, f.clock, f.auditor)
	hasher := &porttest.Hasher{}
	f.iam = app.NewIAMService(app.IAMServiceConfig{
		Store: f.store, Trail: f.store, Authz: authz, Auditor: f.auditor, KMS: kms, Hasher: hasher, Clock: f.clock,
		Entropy: rand.Reader, Sessions: f.store,
	})
	f.settings = app.NewMailSettingsService(app.MailSettingsServiceConfig{
		Store: f.store, KMS: kms, Authz: authz, Auditor: f.auditor, Mailer: f.mailer, Clock: f.clock,
	})
	f.resets = app.NewPasswordResetService(app.PasswordResetServiceConfig{
		Users: f.store, Authz: authz, Resets: f.store, Settings: f.settings, Mailer: f.mailer, Hasher: hasher, Auditor: f.auditor,
		Clock: f.clock, Entropy: rand.Reader, Logger: logger,
	})
	return f
}

func (f *mailFixture) trail(ctx context.Context, t *testing.T) []audit.Record {
	t.Helper()
	f.auditor.Flush(ctx)
	records, err := f.store.ListAudit(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return records
}

func TestMailSettings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newMailFixture(t)
	root := porttest.Root()

	if _, err := f.settings.Get(ctx, root); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Fatalf("Get of none = %v", err)
	}
	shown, err := f.settings.Put(ctx, root, app.MailSettingsInput{Settings: relay, Password: ptr("relay-secret-1")})
	if err != nil || !shown.PasswordSet || shown.Settings.Password != "" {
		t.Fatalf("Put = %+v, %v", shown, err)
	}
	stored, err := f.store.GetMailSettings(ctx)
	if err != nil || bytes.Contains(stored.Password.Ciphertext, []byte("relay-secret-1")) || len(stored.Password.WrappedKey) == 0 {
		t.Errorf("the password is not sealed: %+v, %v", stored.Password, err)
	}
	// Changed without a password: the sealed one is kept; with "": removed.
	changed := relay
	changed.From = "storage@example.com"
	if shown, err := f.settings.Put(ctx, root, app.MailSettingsInput{Settings: changed}); err != nil || !shown.PasswordSet {
		t.Errorf("Put without a password = %+v, %v", shown, err)
	}
	if opened, err := f.settings.Opened(ctx); err != nil || opened.Password != "relay-secret-1" || opened.From != "storage@example.com" {
		t.Errorf("Opened = %+v, %v", opened, err)
	}
	// Another relay without the password again: refused, so that the kept
	// password never goes to a relay it was not given for.
	for _, other := range []func(*mail.Settings){
		func(s *mail.Settings) { s.Host = "smtp.attacker.example" },
		func(s *mail.Settings) { s.TLS = mail.TLSImplicit },
		func(s *mail.Settings) { s.Username = "someone" },
		func(s *mail.Settings) { s.CAPEM = "-----BEGIN CERTIFICATE-----" },
	} {
		moved := changed
		other(&moved)
		if _, err := f.settings.Put(ctx, root, app.MailSettingsInput{Settings: moved}); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("Put of %+v without the password = %v", moved, err)
		}
	}
	if opened, _ := f.settings.Opened(ctx); opened.Host != relay.Host {
		t.Errorf("a refused Put changed the relay to %q", opened.Host)
	}
	if shown, err := f.settings.Put(ctx, root, app.MailSettingsInput{Settings: changed, Password: ptr("")}); err != nil || shown.PasswordSet {
		t.Errorf("Put that removes the password = %+v, %v", shown, err)
	}
	// Never the password in the trail, nor in the logs.
	for _, r := range f.trail(ctx, t) {
		for _, v := range r.Details {
			if strings.Contains(v, "relay-secret") {
				t.Fatalf("the relay's password is in the audit trail: %+v", r)
			}
		}
	}
	if strings.Contains(f.logs.String(), "relay-secret") {
		t.Fatal("the relay's password is in the logs")
	}
	// Refused: settings that are not settings, and who may not.
	bad := relay
	bad.TLS = mail.TLSNone
	if _, err := f.settings.Put(ctx, root, app.MailSettingsInput{Settings: bad}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("Put without TLS to another machine = %v", err)
	}
	reader := iam.Principal{AccessKeyID: "Kr", User: "reader", Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleReadOnly]}}
	if _, err := f.settings.Put(ctx, reader, app.MailSettingsInput{Settings: relay}); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("Put by a read-only user = %v", err)
	}
	auditor := iam.Principal{AccessKeyID: "Ka", User: "aud", Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleAuditor]}}
	if _, err := f.settings.Get(ctx, auditor); err != nil {
		t.Errorf("Get by an auditor = %v", err)
	}

	// A test message, at most five a minute.
	for i := range app.MostTestsAMinute {
		if err := f.settings.SendTest(ctx, root, "albie@example.com"); err != nil {
			t.Fatalf("SendTest %d: %v", i, err)
		}
	}
	if err := f.settings.SendTest(ctx, root, "albie@example.com"); !errors.Is(err, domain.ErrTooManyRequests) {
		t.Errorf("a sixth test in a minute = %v", err)
	}
	// A test the relay did not take says why (PLAN Goal AF), a minute later.
	f.clock.Advance(time.Minute)
	for _, c := range []struct {
		fail error
		want mail.Failure
	}{
		{&mail.SendError{Failure: mail.FailureAuthentication, Err: errors.New("535")}, mail.FailureAuthentication},
		{errors.New("EOF"), mail.FailureOther},
	} {
		f.mailer.FailWith(c.fail)
		err := f.settings.SendTest(ctx, root, "albie@example.com")
		var failed *app.MailTestError
		if !errors.As(err, &failed) || failed.Failure != c.want || !errors.Is(err, domain.ErrUnavailable) {
			t.Errorf("a test the relay did not take (%v) = %v", c.fail, err)
		}
	}
	f.mailer.FailWith(nil)
	if sent := f.mailer.Sent(); len(sent) != app.MostTestsAMinute || sent[0].To != "albie@example.com" {
		t.Errorf("sent = %+v", sent)
	}
	if err := f.settings.Delete(ctx, root); err != nil {
		t.Fatal(err)
	}
	if err := f.settings.Delete(ctx, root); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("Delete of none = %v", err)
	}
}

var linkToken = regexp.MustCompile(`token=([0-9a-f]{64})`)

// tokenOf returns the token of the last link sent.
func tokenOf(t *testing.T, f *mailFixture) string {
	t.Helper()
	sent := f.mailer.Sent()
	if len(sent) == 0 {
		t.Fatal("no message was sent")
	}
	m := linkToken.FindSubmatch(sent[len(sent)-1].Data)
	if m == nil {
		t.Fatalf("no link in %s", sent[len(sent)-1].Data)
	}
	return string(m[1])
}

func TestResettingAPasswordByEmail(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	from := iam.Session{RequestID: "R1"}

	setUp := func(t *testing.T) *mailFixture {
		t.Helper()
		f := newMailFixture(t)
		if _, err := f.settings.Put(ctx, porttest.Root(), app.MailSettingsInput{Settings: relay}); err != nil {
			t.Fatal(err)
		}
		for _, u := range []app.UserInput{
			{Name: "auser", Password: "the first password", Email: ptr("auser@example.com")},
			{Name: "noemail", Password: "the first password"},
			{Name: "nopassword", Email: ptr("nopw@example.com")},
			{Name: "gone", Password: "the first password", Email: ptr("gone@example.com"), Disabled: true},
		} {
			if _, err := f.iam.CreateUser(ctx, porttest.Root(), u); err != nil {
				t.Fatal(err)
			}
		}
		return f
	}

	t.Run("by name and by address, redeemed once, the sessions ended", func(t *testing.T) {
		t.Parallel()
		f := setUp(t)
		if !f.resets.Enabled(ctx) {
			t.Fatal("not enabled with mail settings")
		}
		if err := f.resets.Request(ctx, "auser", from); err != nil {
			t.Fatal(err)
		}
		f.resets.Drain(ctx)
		if sent := f.mailer.Sent(); len(sent) != 1 || sent[0].To != "auser@example.com" || !strings.Contains(string(sent[0].Data), "https://console.example.com/#/reset-password?token=") {
			t.Fatalf("sent = %+v", sent)
		}
		token := tokenOf(t, f)
		if err := f.resets.Confirm(ctx, token, "a brand new password", from); err != nil {
			t.Fatalf("Confirm: %v", err)
		}
		if u, _ := f.store.GetUser(ctx, "auser"); u.PasswordHash != "test-hash:a brand new password" {
			t.Errorf("the password after a reset = %q", u.PasswordHash)
		}
		if err := f.resets.Confirm(ctx, token, "yet another password", from); !errors.Is(err, domain.ErrInvalidResetToken) {
			t.Errorf("a token used twice = %v", err)
		}
		// By address, in any case.
		if err := f.resets.Request(ctx, "AUser@Example.COM", from); err != nil {
			t.Fatal(err)
		}
		f.resets.Drain(ctx)
		if sent := f.mailer.Sent(); len(sent) != 2 {
			t.Errorf("a request by address sent %d messages in all, want 2", len(sent))
		}
		// The token is never in the trail or the logs.
		for _, r := range f.trail(ctx, t) {
			for _, v := range r.Details {
				if strings.Contains(v, token) {
					t.Fatal("a token is in the audit trail")
				}
			}
		}
		if strings.Contains(f.logs.String(), token) {
			t.Fatal("a token is in the logs")
		}
	})

	t.Run("an unknown login, and users who cannot have a link, are answered the same and sent nothing", func(t *testing.T) {
		t.Parallel()
		f := setUp(t)
		for i, login := range []string{"nobody", "nobody@example.com", "noemail", "nopassword", "gone", strings.Repeat("x", 300)} {
			// Each from an address of its own: the limit of an address is another test's.
			if err := f.resets.Request(ctx, login, session(fmt.Sprintf("10.0.1.%d", i+1))); err != nil {
				t.Errorf("Request(%q) = %v", login, err)
			}
		}
		f.resets.Drain(ctx)
		if sent := f.mailer.Sent(); len(sent) != 0 {
			t.Errorf("sent %+v", sent)
		}
	})

	t.Run("an expired link, and a link that is no link", func(t *testing.T) {
		t.Parallel()
		f := setUp(t)
		if err := f.resets.Request(ctx, "auser", from); err != nil {
			t.Fatal(err)
		}
		f.resets.Drain(ctx)
		token := tokenOf(t, f)
		f.clock.Advance(mail.ResetLife + time.Second)
		if err := f.resets.Confirm(ctx, token, "a brand new password", from); !errors.Is(err, domain.ErrInvalidResetToken) {
			t.Errorf("an expired token = %v", err)
		}
		for _, bad := range []string{"", "zz", strings.Repeat("a", 64)} {
			if err := f.resets.Confirm(ctx, bad, "a brand new password", iam.Session{RequestID: "R2"}); !errors.Is(err, domain.ErrInvalidResetToken) {
				t.Errorf("Confirm(%q) = %v", bad, err)
			}
		}
		if err := f.resets.Confirm(ctx, token, "short", from); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("a short password = %v", err)
		}
	})

	t.Run("too many requests from an address are told; too many for a user are dropped", func(t *testing.T) {
		t.Parallel()
		f := setUp(t)
		other := iam.Session{RequestID: "R9"}
		for range 5 {
			if err := f.resets.Request(ctx, "auser", other); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.resets.Request(ctx, "auser", other); !errors.Is(err, domain.ErrTooManyRequests) {
			t.Errorf("a sixth request from an address = %v", err)
		}
		f.resets.Drain(ctx)
		if sent := f.mailer.Sent(); len(sent) != 3 {
			t.Errorf("five requests for one user sent %d links, want 3 an hour", len(sent))
		}
	})

	t.Run("an API key with a policy of its own sets no email address", func(t *testing.T) {
		t.Parallel()
		f := setUp(t)
		bounded := iam.BuiltInPolicies()[iam.RoleClusterAdmin]
		key := iam.Principal{AccessKeyID: "KB", User: "auser", Policies: []iam.Document{bounded}, Boundary: &bounded}
		in := app.UserInput{Name: "auser", Email: ptr("attacker@example.com")}
		if _, err := f.iam.UpdateUser(ctx, key, in); !errors.Is(err, domain.ErrAccessDenied) {
			t.Errorf("UpdateUser with an email by a bounded key = %v", err)
		}
		in.Name = "newcomer"
		if _, err := f.iam.CreateUser(ctx, key, in); !errors.Is(err, domain.ErrAccessDenied) {
			t.Errorf("CreateUser with an email by a bounded key = %v", err)
		}
		// Removing an address takes nothing: allowed.
		if _, err := f.iam.UpdateUser(ctx, key, app.UserInput{Name: "auser", Email: ptr("")}); err != nil {
			t.Errorf("removing an email by a bounded key = %v", err)
		}
	})

	t.Run("a new email address makes the link mailed to the old one go", func(t *testing.T) {
		t.Parallel()
		f := setUp(t)
		if err := f.resets.Request(ctx, "auser", from); err != nil {
			t.Fatal(err)
		}
		f.resets.Drain(ctx)
		token := tokenOf(t, f)
		if _, err := f.iam.UpdateUser(ctx, porttest.Root(), app.UserInput{Name: "auser", Email: ptr("new@example.com")}); err != nil {
			t.Fatal(err)
		}
		if err := f.resets.Confirm(ctx, token, "a brand new password", from); !errors.Is(err, domain.ErrInvalidResetToken) {
			t.Errorf("a link mailed to the old address = %v", err)
		}
	})

	t.Run("an IPv6 /64 is one source, allowed again after the window", func(t *testing.T) {
		t.Parallel()
		f := setUp(t)
		for i := range 5 {
			if err := f.resets.Request(ctx, "nobody", session(fmt.Sprintf("2001:db8::%x", i+1))); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.resets.Request(ctx, "nobody", session("2001:db8::ff")); !errors.Is(err, domain.ErrTooManyRequests) {
			t.Errorf("a sixth request from one /64 = %v", err)
		}
		if f.resets.Sources() != 1 {
			t.Errorf("%d sources remembered, want 1", f.resets.Sources())
		}
		f.clock.Advance(16 * time.Minute)
		if err := f.resets.Request(ctx, "nobody", session("10.0.0.9")); err != nil {
			t.Fatal(err)
		}
		f.resets.Drain(ctx)
		if err := f.resets.Request(ctx, "nobody", session("2001:db8::1")); err != nil {
			t.Errorf("the /64 after the window = %v", err)
		}
	})

	t.Run("a cluster-admin is sent no link, and a link of one is refused", func(t *testing.T) {
		t.Parallel()
		f := setUp(t)
		root := porttest.Root()
		mustNil := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		// Cluster-admin by name, through a group, and in all but name: a
		// policy that lets its holder change any user, or only themselves,
		// or a role they hold.
		mustNil(f.iam.PutGroup(ctx, root, iam.Group{Name: "admins", Roles: []string{iam.RoleClusterAdmin}}, true))
		mustNil(f.iam.PutPolicy(ctx, root, "everything", []byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["admin:*","s3:*"],"Resource":"*"}]}`), true))
		mustNil(f.iam.PutPolicy(ctx, root, "self-edit", []byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"admin:PutUser","Resource":"arn:cactusfs:admin:::user/selfish"}]}`), true))
		mustNil(f.iam.PutPolicy(ctx, root, "role-edit", []byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"admin:PutRole","Resource":"arn:cactusfs:admin:::role/mine"}]}`), true))
		mustNil(f.iam.PutRole(ctx, root, iam.Role{Name: "mine", Policies: []string{"role-edit"}}, true))
		admins := []app.UserInput{
			{Name: "boss", Roles: []string{iam.RoleClusterAdmin}},
			{Name: "direct", Policies: &[]string{iam.RoleClusterAdmin}},
			{Name: "grouped", Groups: []string{"admins"}},
			{Name: "custom", Policies: &[]string{"everything"}},
			{Name: "selfish", Policies: &[]string{"self-edit"}},
			{Name: "roler", Roles: []string{"mine"}},
		}
		for _, u := range admins {
			u.Password, u.Email = "the first password", ptr(u.Name+"@example.com")
			if _, err := f.iam.CreateUser(ctx, root, u); err != nil {
				t.Fatal(err)
			}
		}
		for i, u := range admins {
			login := u.Name
			if i%2 == 1 {
				login = u.Name + "@example.com"
			}
			if err := f.resets.Request(ctx, login, session(fmt.Sprintf("10.0.3.%d", i+1))); err != nil {
				t.Fatal(err)
			}
		}
		f.resets.Drain(ctx)
		if sent := f.mailer.Sent(); len(sent) != 0 {
			t.Fatalf("whoever is or may make themselves cluster-admin was sent %+v", sent)
		}
		// A link sent before the user became cluster-admin is refused.
		if err := f.resets.Request(ctx, "auser", from); err != nil {
			t.Fatal(err)
		}
		f.resets.Drain(ctx)
		token := tokenOf(t, f)
		if _, err := f.iam.UpdateUser(ctx, porttest.Root(), app.UserInput{Name: "auser", Roles: []string{iam.RoleClusterAdmin}}); err != nil {
			t.Fatal(err)
		}
		if err := f.resets.Confirm(ctx, token, "a brand new password", from); !errors.Is(err, domain.ErrInvalidResetToken) {
			t.Errorf("the link of a user made cluster-admin since = %v", err)
		}
		if u, _ := f.store.GetUser(ctx, "auser"); u.PasswordHash != "test-hash:the first password" {
			t.Errorf("the password was changed: %q", u.PasswordHash)
		}
	})

	t.Run("without mail settings nothing is sent, and reset is off", func(t *testing.T) {
		t.Parallel()
		f := newMailFixture(t)
		if f.resets.Enabled(ctx) {
			t.Error("enabled without settings")
		}
		if err := f.resets.Request(ctx, "anyone", from); err != nil {
			t.Fatal(err)
		}
		f.resets.Drain(ctx)
		if len(f.mailer.Sent()) != 0 {
			t.Error("sent without settings")
		}
	})
}
