package app_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	netmail "net/mail"
	"net/netip"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/mail"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/domain/share"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// Sending a file by email (PLAN AT.8, AT.9, ADR-0051).

// pngMark is a PNG as small as mail.Brand takes.
var pngMark = append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 32)...)

// testBrand is the brand of the test messages.
var testBrand = mail.Brand{Product: "CactusFS", Version: "0.13.0-test", LogoPNG: pngMark}

// The passwords of the test users, as the fake sessions judge them.
const (
	alicePassword = "alice-password-MARKED-7d1c"
	carolPassword = "carol-password-MARKED-0b9e"
)

// fakeSessions judges the password typed into a console session: the
// session of a token belongs to a user, whose password is fixed. Locked,
// when set, is returned instead, as an address that must wait.
type fakeSessions struct {
	mu        sync.Mutex
	users     map[string]string // token -> user
	passwords map[string]string // user -> password
	Fail      error
	asked     int
}

func (s *fakeSessions) Confirm(_ context.Context, token, password string, _ iam.Session) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked++
	if s.Fail != nil {
		return "", s.Fail
	}
	user, ok := s.users[token]
	if !ok {
		return "", fmt.Errorf("%w: no session", domain.ErrCredentialNotFound)
	}
	if s.passwords[user] != password {
		return "", fmt.Errorf("%w: wrong password", domain.ErrAccessDenied)
	}
	return user, nil
}

// fakeSealer seals a body as "SEALED|<entry>|<password>|<body>": the
// test reads it back to tell what was sealed under which password.
type fakeSealer struct{ Fail error }

func (s fakeSealer) Seal(_ context.Context, w io.Writer, entry ports.ArchiveEntry, password string, body io.Reader) (ports.SealedInfo, error) {
	if s.Fail != nil {
		return ports.SealedInfo{}, s.Fail
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return ports.SealedInfo{}, err
	}
	out := []byte("SEALED|" + entry.Name + "|" + password + "|" + string(data))
	if _, err := w.Write(out); err != nil {
		return ports.SealedInfo{}, err
	}
	return ports.SealedInfo{Size: int64(len(data)), ArchiveSize: int64(len(out))}, nil
}

// shareFixture wires sending and receiving over the object fixture: alice
// may send (bucket-admin), carol may send, dave may only read.
type shareFixture struct {
	*fixture
	users *porttest.MemIAM
	// principals are the fixture's users as their sessions began.
	principals map[string]iam.Principal
	shares     *porttest.MemEmailShares
	mailer     *porttest.Mailer
	sessions   *fakeSessions
	hasher     *porttest.Hasher
	auditor    *app.Auditor
	mail       *app.MailSettingsService
	svc        *app.EmailShareService
	receive    *app.ReceiveService
	sweeper    *app.ShareSweeper
	settings   *app.SharingSettingsService
	leader     bool
	logs       *syncBuffer
}

var recipientAddr = netip.MustParseAddr("198.51.100.23")

func newShareFixture(ctx context.Context, t *testing.T) *shareFixture {
	t.Helper()
	f := &shareFixture{
		fixture: newFixture(t), users: porttest.NewMemIAM(), mailer: &porttest.Mailer{}, leader: true, logs: &syncBuffer{},
		hasher: &porttest.Hasher{},
		sessions: &fakeSessions{
			users:     map[string]string{"alice-token": "alice", "carol-token": "carol", "dave-token": "dave", "gail-token": "gail"},
			passwords: map[string]string{"alice": alicePassword, "carol": carolPassword, "dave": "dave-password", "gail": "gail-password"},
		},
	}
	f.users.Now = f.clock.Now
	f.shares = porttest.NewMemEmailShares(f.clock)
	logger := slog.New(slog.NewJSONHandler(f.logs, nil))
	f.auditor = app.NewAuditor(f.users, f.clock, logger)
	kms, err := porttest.NewKMS("test:1")
	if err != nil {
		t.Fatal(err)
	}
	f.mail = app.NewMailSettingsService(app.MailSettingsServiceConfig{
		Store: f.users, KMS: kms, Authz: f.authz, Auditor: f.auditor, Mailer: f.mailer, Clock: f.clock,
	})
	if _, err := f.mail.Put(ctx, porttest.Root(), app.MailSettingsInput{Settings: relay}); err != nil {
		t.Fatal(err)
	}
	for _, u := range []iam.User{
		// Readers and writers, who may send what they may read (open
		// question 107) and see only what they sent (open question 108).
		{Name: "alice", Roles: []string{iam.RoleReadWrite}, Email: "alice@example.com", PasswordHash: "x", CreatedAt: testNow},
		{Name: "carol", Roles: []string{iam.RoleReadWrite}, Email: "carol@example.com", PasswordHash: "x", CreatedAt: testNow},
		{Name: "dave", Roles: []string{iam.RoleReadOnly}, Email: "dave@example.com", PasswordHash: "x", CreatedAt: testNow},
		{Name: "erin", Roles: []string{iam.RoleBucketAdmin}, PasswordHash: "x", CreatedAt: testNow},
		{Name: "frank", Roles: []string{iam.RoleBucketAdmin}, Email: "frank@example.com", CreatedAt: testNow},
		// Gail may read no object, so she may send none.
		{Name: "gail", Roles: []string{iam.RoleAuditor}, Email: "gail@example.com", PasswordHash: "x", CreatedAt: testNow},
	} {
		if err := f.users.PutUser(ctx, u, true, audit.Record{}); err != nil {
			t.Fatal(err)
		}
	}
	f.principals = map[string]iam.Principal{}
	for _, name := range []string{"alice", "carol", "dave", "erin", "frank", "gail"} {
		f.principals[name] = f.resolve(ctx, t, name)
	}
	if err := f.meta.CreateBucket(ctx, bucket.Bucket{Name: "photos", CreatedAt: testNow}); err != nil {
		t.Fatal(err)
	}
	report := []byte("the report of the year")
	if _, err := f.objects.Put(ctx, porttest.Root(), app.PutInput{
		Bucket: "photos", Key: "2026/report.pdf", Body: bytes.NewReader(report), Size: int64(len(report)),
	}); err != nil {
		t.Fatal(err)
	}
	f.svc, err = app.NewEmailShareService(app.EmailShareServiceConfig{
		Shares: f.shares, Settings: f.shares, Objects: f.objects, Users: f.users, Sessions: f.sessions, Hasher: f.hasher,
		Mail: f.mail, Mailer: f.mailer, Sealer: fakeSealer{}, Authz: f.authz, Auditor: f.auditor, Clock: f.clock,
		Entropy: rand.Reader, Logger: logger, Brand: testBrand, Lifetime: t.Context(),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.receive, err = app.NewReceiveService(app.ReceiveServiceConfig{
		Shares: f.shares, Objects: f.objects, Users: f.users, Hasher: &porttest.Hasher{}, Authz: f.authz, Auditor: f.auditor,
		Clock: f.clock, Entropy: rand.Reader, Logger: logger, RenewEvery: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.sweeper = app.NewShareSweeper(app.ShareSweeperConfig{
		Shares: f.shares, Objects: f.objects, Auditor: f.auditor, Logger: logger, Active: func() bool { return f.leader }, Clock: f.clock,
	})
	f.settings = app.NewSharingSettingsService(f.shares, f.authz, f.auditor)
	return f
}

// principal is a console user of the fixture, as a session
// authenticates them: their policies as the fixture began, and the address
// they came from.
func (f *shareFixture) principal(t *testing.T, name string) iam.Principal {
	t.Helper()
	p, ok := f.principals[name]
	if !ok {
		t.Fatalf("no user %s in the fixture", name)
	}
	return p
}

// resolve is a console user of the fixture as their record stands now.
func (f *shareFixture) resolve(ctx context.Context, t *testing.T, name string) iam.Principal {
	t.Helper()
	identity, err := f.users.ResolveUser(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	return iam.Principal{
		User: name, UserCreatedAt: identity.User.CreatedAt, Policies: identity.Policies, PolicyNames: identity.PolicyNames,
		Session: iam.Session{SourceIP: netip.MustParseAddr("192.0.2.10"), SecureTransport: true, RequestID: "REQ-" + name},
	}
}

// visitor is the session of the recipient's browser.
func visitor() iam.Session {
	return iam.Session{SourceIP: recipientAddr, SecureTransport: true, RequestID: "REQ-RECIPIENT"}
}

// textOf returns the text part of a message, decoded.
func textOf(t *testing.T, m mail.Message) string {
	t.Helper()
	msg, err := netmail.ReadMessage(bytes.NewReader(m.Data))
	if err != nil {
		t.Fatal(err)
	}
	var walk func(r io.Reader, contentType, encoding string) string
	walk = func(r io.Reader, contentType, encoding string) string {
		media, params, err := mime.ParseMediaType(contentType)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(media, "multipart/") {
			parts := multipart.NewReader(r, params["boundary"])
			for {
				part, err := parts.NextRawPart()
				if err != nil {
					return ""
				}
				if text := walk(part, part.Header.Get("Content-Type"), part.Header.Get("Content-Transfer-Encoding")); text != "" {
					return text
				}
			}
		}
		if media != "text/plain" {
			return ""
		}
		if strings.EqualFold(encoding, "quoted-printable") {
			r = quotedprintable.NewReader(r)
		}
		data, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	return walk(msg.Body, msg.Header.Get("Content-Type"), msg.Header.Get("Content-Transfer-Encoding"))
}

var (
	codePattern  = regexp.MustCompile(`\b[0-9]{8}\b`)
	tokenPattern = regexp.MustCompile(`receive\?token=([0-9a-f]{64})`)
	otpPattern   = regexp.MustCompile(`\b[0-9A-Z]{5}-[0-9A-Z]{5}-[0-9A-Z]{5}-[0-9A-Z]{5}\b`)
)

// codeMailed returns the security code of the last message to an address.
func (f *shareFixture) codeMailed(t *testing.T, to string) string {
	t.Helper()
	f.svc.Wait()
	sent := f.mailer.Sent()
	for i := len(sent) - 1; i >= 0; i-- {
		if sent[i].To == to {
			if code := codePattern.FindString(textOf(t, sent[i])); code != "" {
				return code
			}
		}
	}
	t.Fatalf("no security code was mailed to %s", to)
	return ""
}

// requestCode asks for a code as alice, for the report.
func (f *shareFixture) requestCode(ctx context.Context, t *testing.T, user string) (app.ShareCodeIssued, string) {
	t.Helper()
	issued, err := f.svc.RequestCode(ctx, f.principal(t, user), user+"-token", app.ShareCodeInput{Bucket: "photos", Key: "2026/report.pdf"})
	if err != nil {
		t.Fatalf("RequestCode: %v", err)
	}
	return issued, f.codeMailed(t, user+"@example.com")
}

// sent is a share of the report from user to bob, built and mailed, with
// the secrets mailed to bob.
type sentShare struct {
	share share.Share
	token string
	otp   string
}

func (f *shareFixture) send(ctx context.Context, t *testing.T, user string) sentShare {
	t.Helper()
	issued, code := f.requestCode(ctx, t, user)
	password := map[string]string{"alice": alicePassword, "carol": carolPassword}[user]
	made, err := f.svc.Send(ctx, f.principal(t, user), user+"-token",
		app.SendInput{RequestID: issued.RequestID, Destination: "bob@example.org", Password: password, Code: code})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	f.svc.Wait()
	got, err := f.shares.GetShare(ctx, made.ID)
	if err != nil || got.Status != share.StatusSent {
		t.Fatalf("the share after its build: %s, %v", got.Status, err)
	}
	out := sentShare{share: got}
	for _, m := range f.mailer.Sent() {
		if m.To != "bob@example.org" {
			continue
		}
		text := textOf(t, m)
		if match := tokenPattern.FindStringSubmatch(text); match != nil {
			out.token = match[1]
		}
		if otp := otpPattern.FindString(text); otp != "" {
			out.otp = otp
		}
	}
	if out.token == "" || out.otp == "" {
		t.Fatalf("bob was not mailed a link and a password: %q, %q", out.token, out.otp)
	}
	return out
}

func TestRequestShareCode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	report := app.ShareCodeInput{Bucket: "photos", Key: "2026/report.pdf"}
	cases := []struct {
		name  string
		setup func(t *testing.T, f *shareFixture) (iam.Principal, string, app.ShareCodeInput)
		want  error
	}{
		{"a console user who may", func(t *testing.T, f *shareFixture) (iam.Principal, string, app.ShareCodeInput) {
			return f.principal(t, "alice"), "alice-token", report
		}, nil},
		{"a version named", func(t *testing.T, f *shareFixture) (iam.Principal, string, app.ShareCodeInput) {
			v, err := f.meta.GetObject(ctx, "photos", "2026/report.pdf")
			if err != nil {
				t.Fatal(err)
			}
			in := report
			in.VersionID = v.Ref().String()
			return f.principal(t, "alice"), "alice-token", in
		}, nil},
		{"an API key", func(t *testing.T, f *shareFixture) (iam.Principal, string, app.ShareCodeInput) {
			p := f.principal(t, "alice")
			p.AccessKeyID = "AKIAALICE"
			return p, "", report
		}, domain.ErrAccessDenied},
		{"a presigned request", func(t *testing.T, f *shareFixture) (iam.Principal, string, app.ShareCodeInput) {
			p := f.principal(t, "alice")
			p.Session.Presigned = true
			return p, "alice-token", report
		}, domain.ErrAccessDenied},
		{"root", func(*testing.T, *shareFixture) (iam.Principal, string, app.ShareCodeInput) {
			return porttest.Root(), "root-token", report
		}, domain.ErrAccessDenied},
		{"a user who may read no object", func(t *testing.T, f *shareFixture) (iam.Principal, string, app.ShareCodeInput) {
			return f.principal(t, "gail"), "gail-token", report
		}, domain.ErrAccessDenied},
		{"no email address", func(t *testing.T, f *shareFixture) (iam.Principal, string, app.ShareCodeInput) {
			return f.principal(t, "erin"), "erin-token", report
		}, domain.ErrInvalidArgument},
		{"no password", func(t *testing.T, f *shareFixture) (iam.Principal, string, app.ShareCodeInput) {
			return f.principal(t, "frank"), "frank-token", report
		}, domain.ErrInvalidArgument},
		{"disabled", func(t *testing.T, f *shareFixture) (iam.Principal, string, app.ShareCodeInput) {
			p := f.principal(t, "alice")
			u, _ := f.users.GetUser(ctx, "alice")
			u.Disabled = true
			if err := f.users.PutUser(ctx, u, false, audit.Record{}); err != nil {
				t.Fatal(err)
			}
			return p, "alice-token", report
		}, domain.ErrAccessDenied},
		{"an object under SSE-C", func(t *testing.T, f *shareFixture) (iam.Principal, string, app.ShareCodeInput) {
			if _, err := f.objects.Put(ctx, porttest.Root(), app.PutInput{
				Bucket: "photos", Key: "sealed", Body: strings.NewReader("x"), Size: 1,
				SSE: object.SSE{Mode: object.SSEC, CustomerKey: customerKey(3)},
			}); err != nil {
				t.Fatal(err)
			}
			return f.principal(t, "alice"), "alice-token", app.ShareCodeInput{Bucket: "photos", Key: "sealed"}
		}, domain.ErrInvalidArgument},
		{"too large", func(t *testing.T, f *shareFixture) (iam.Principal, string, app.ShareCodeInput) {
			settings := share.DefaultSettings()
			settings.MaxObjectBytes = 5
			if _, err := f.settings.Put(ctx, porttest.Root(), settings); err != nil {
				t.Fatal(err)
			}
			return f.principal(t, "alice"), "alice-token", report
		}, domain.ErrEntityTooLarge},
		{"sharing off", func(t *testing.T, f *shareFixture) (iam.Principal, string, app.ShareCodeInput) {
			settings := share.DefaultSettings()
			settings.Enabled = false
			if _, err := f.settings.Put(ctx, porttest.Root(), settings); err != nil {
				t.Fatal(err)
			}
			return f.principal(t, "alice"), "alice-token", report
		}, domain.ErrUnavailable},
		{"no mail", func(t *testing.T, f *shareFixture) (iam.Principal, string, app.ShareCodeInput) {
			if err := f.mail.Delete(ctx, porttest.Root()); err != nil {
				t.Fatal(err)
			}
			return f.principal(t, "alice"), "alice-token", report
		}, domain.ErrUnavailable},
		{"below level 16", func(t *testing.T, f *shareFixture) (iam.Principal, string, app.ShareCodeInput) {
			f.shares.Level = ports.Level15
			return f.principal(t, "alice"), "alice-token", report
		}, domain.ErrUnavailable},
		{"no such object", func(t *testing.T, f *shareFixture) (iam.Principal, string, app.ShareCodeInput) {
			return f.principal(t, "alice"), "alice-token", app.ShareCodeInput{Bucket: "photos", Key: "missing"}
		}, domain.ErrObjectNotFound},
		{"a fourth code in fifteen minutes", func(t *testing.T, f *shareFixture) (iam.Principal, string, app.ShareCodeInput) {
			for range share.CodesPerWindow {
				if _, err := f.svc.RequestCode(ctx, f.principal(t, "alice"), "alice-token", report); err != nil {
					t.Fatal(err)
				}
			}
			return f.principal(t, "alice"), "alice-token", report
		}, domain.ErrTooManyAttempts},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newShareFixture(ctx, t)
			p, token, in := c.setup(t, f)
			issued, err := f.svc.RequestCode(ctx, p, token, in)
			if c.want != nil {
				if !errors.Is(err, c.want) {
					t.Fatalf("RequestCode = %+v, %v; want %v", issued, err, c.want)
				}
				return
			}
			if err != nil || issued.SentTo != "a***@example.com" || !issued.ExpiresAt.Equal(testNow.Add(share.CodeLife)) {
				t.Fatalf("RequestCode = %+v, %v", issued, err)
			}
			code := f.codeMailed(t, "alice@example.com")
			stored, err := f.shares.GetShareCode(ctx, issued.RequestID)
			if err != nil || stored.CodeHash != "test-hash:"+code || stored.Object.VersionID == "" || stored.User != "alice" {
				t.Errorf("the stored request = %+v, %v", stored, err)
			}
		})
	}
}

func TestSendShare(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	type sent struct {
		p     iam.Principal
		token string
		in    app.SendInput
	}
	cases := []struct {
		name string
		// setup returns the send, from a code request of alice's whose
		// code is right.
		setup      func(t *testing.T, f *shareFixture, ok sent) sent
		want       error
		codeFailed int
	}{
		{"everything right", func(_ *testing.T, _ *shareFixture, ok sent) sent { return ok }, nil, 0},
		{"a wrong password", func(_ *testing.T, _ *shareFixture, ok sent) sent {
			ok.in.Password = "not it"
			return ok
		}, domain.ErrAccessDenied, 0},
		{"a wrong code", func(_ *testing.T, _ *shareFixture, ok sent) sent {
			ok.in.Code = "00000000"
			return ok
		}, domain.ErrAccessDenied, 1},
		{"both wrong", func(_ *testing.T, _ *shareFixture, ok sent) sent {
			ok.in.Password, ok.in.Code = "not it", "00000000"
			return ok
		}, domain.ErrAccessDenied, 1},
		{"a code that is no code", func(_ *testing.T, _ *shareFixture, ok sent) sent {
			ok.in.Code = "12ab"
			return ok
		}, domain.ErrAccessDenied, 1},
		{"an expired code", func(_ *testing.T, f *shareFixture, ok sent) sent {
			f.clock.Advance(share.CodeLife)
			return ok
		}, domain.ErrCodeSpent, 0},
		{"a code used before", func(t *testing.T, f *shareFixture, ok sent) sent {
			if _, err := f.svc.Send(ctx, ok.p, ok.token, ok.in); err != nil {
				t.Fatal(err)
			}
			f.svc.Wait()
			return ok
		}, domain.ErrCodeSpent, 0},
		{"after five wrong codes", func(t *testing.T, f *shareFixture, ok sent) sent {
			wrong := ok
			wrong.in.Code = "00000000"
			for range share.MaxCodeFailures {
				if _, err := f.svc.Send(ctx, wrong.p, wrong.token, wrong.in); !errors.Is(err, domain.ErrAccessDenied) {
					t.Fatalf("a wrong code = %v", err)
				}
			}
			return ok
		}, domain.ErrCodeSpent, share.MaxCodeFailures},
		{"another user's request", func(t *testing.T, f *shareFixture, ok sent) sent {
			ok.p, ok.token, ok.in.Password = f.principal(t, "carol"), "carol-token", carolPassword
			return ok
		}, domain.ErrAccessDenied, 0},
		{"a request that is not there", func(_ *testing.T, _ *shareFixture, ok sent) sent {
			ok.in.RequestID = "0123456789abcdef0123456789abcdef"
			return ok
		}, domain.ErrAccessDenied, 0},
		{"a destination that is no address", func(_ *testing.T, _ *shareFixture, ok sent) sent {
			ok.in.Destination = "bob at example"
			return ok
		}, domain.ErrInvalidArgument, 0},
		{"an API key", func(_ *testing.T, _ *shareFixture, ok sent) sent {
			ok.p.AccessKeyID, ok.token = "AKIAALICE", ""
			return ok
		}, domain.ErrAccessDenied, 0},
		{"an address that must wait", func(_ *testing.T, f *shareFixture, ok sent) sent {
			f.sessions.Fail = fmt.Errorf("%w: wait", domain.ErrTooManyAttempts)
			return ok
		}, domain.ErrTooManyAttempts, 0},
		{"the day's limit", func(t *testing.T, f *shareFixture, ok sent) sent {
			settings := share.DefaultSettings()
			settings.MaxSharesPerDay = 1
			if _, err := f.settings.Put(ctx, porttest.Root(), settings); err != nil {
				t.Fatal(err)
			}
			if _, err := f.svc.Send(ctx, ok.p, ok.token, ok.in); err != nil {
				t.Fatal(err)
			}
			f.svc.Wait()
			f.clock.Advance(share.CodeWindow)
			issued, code := f.requestCode(ctx, t, "alice")
			ok.in.RequestID, ok.in.Code = issued.RequestID, code
			return ok
		}, domain.ErrTooManyAttempts, 0},
		{"the sender lost the right", func(t *testing.T, f *shareFixture, ok sent) sent {
			ok.p = f.principal(t, "gail")
			ok.p.User = "alice"
			return ok
		}, domain.ErrAccessDenied, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newShareFixture(ctx, t)
			issued, code := f.requestCode(ctx, t, "alice")
			ok := sent{
				p: f.principal(t, "alice"), token: "alice-token",
				in: app.SendInput{RequestID: issued.RequestID, Destination: "bob@example.org", Password: alicePassword, Code: code},
			}
			s := c.setup(t, f, ok)
			made, err := f.svc.Send(ctx, s.p, s.token, s.in)
			f.svc.Wait()
			if c.want == nil {
				if err != nil || made.Status != share.StatusPreparing || made.SenderUser != "alice" || made.DestinationEmail != "bob@example.org" {
					t.Fatalf("Send = %+v, %v", made, err)
				}
			} else if !errors.Is(err, c.want) {
				t.Fatalf("Send = %v, want %v", err, c.want)
			}
			if errors.Is(c.want, domain.ErrAccessDenied) && !strings.Contains(err.Error(), "password or the security code") && s.token != "" &&
				s.p.User == "alice" && s.p.Policies != nil && c.name != "the sender lost the right" {
				t.Errorf("a refusal of a secret says more than the one answer: %v", err)
			}
			if got, err := f.shares.GetShareCode(ctx, issued.RequestID); err == nil && got.Failures != c.codeFailed {
				t.Errorf("the code request counts %d wrong codes, want %d", got.Failures, c.codeFailed)
			}
		})
	}
}

// TestSendBuildsAndMails: a share is packed, stored, committed and mailed
// - the link, then the password - and the recipient downloads it once with
// the token and the password, which opens the package.
func TestSendBuildsAndMails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newShareFixture(ctx, t)
	s := f.send(ctx, t, "alice")
	sent := f.mailer.Sent()
	if len(sent) != 3 || sent[0].To != "alice@example.com" || sent[1].To != "bob@example.org" || sent[2].To != "bob@example.org" {
		t.Fatalf("the messages went to %v", sent)
	}
	if tokenPattern.MatchString(textOf(t, sent[2])) || otpPattern.MatchString(textOf(t, sent[1])) {
		t.Error("a message to the recipient carries both secrets")
	}
	if !f.shares.IsDataReferenced(s.share.Extent.DataID) || s.share.ArchiveSize == 0 || s.share.SentAt.IsZero() {
		t.Fatalf("the package of the share: %+v", s.share)
	}
	facts, err := f.receive.Inspect(ctx, s.token, visitor())
	if err != nil || facts.ID != s.share.ID || facts.Status != share.StatusSent {
		t.Fatalf("Inspect = %+v, %v", facts, err)
	}
	// Any case, no dashes.
	typed := strings.ToLower(strings.ReplaceAll(s.otp, "-", ""))
	ticket, err := f.receive.Claim(ctx, s.token, typed, visitor())
	if err != nil || !ticket.ExpiresAt.Equal(f.clock.Now().Add(share.ClaimLease)) {
		t.Fatalf("Claim = %+v, %v", ticket, err)
	}
	d, err := f.receive.Download(ctx, ticket.Value, visitor())
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	data, err := io.ReadAll(d)
	if err != nil {
		t.Fatal(err)
	}
	if want := "SEALED|report.pdf|" + s.otp + "|the report of the year"; string(data) != want {
		t.Errorf("the package is %q, want %q", data, want)
	}
	if d.Name != "report.pdf.zip" || d.Size != int64(len(data)) {
		t.Errorf("the download is named %q of %d bytes", d.Name, d.Size)
	}
	if err := d.Complete(ctx); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	done, err := f.shares.GetShare(ctx, s.share.ID)
	if err != nil || done.Status != share.StatusDownloaded || done.RecipientIP != recipientAddr || done.DownloadedAt.IsZero() {
		t.Fatalf("the share after the download = %+v, %v", done, err)
	}
	if f.shares.IsDataReferenced(done.Extent.DataID) {
		t.Error("the package is still referenced")
	}
	if _, err := f.receive.Claim(ctx, s.token, s.otp, visitor()); !errors.Is(err, domain.ErrShareGone) {
		t.Errorf("a second claim = %v", err)
	}
}

// TestSendMailsTheSendersMessage: what the sender writes is mailed with the
// link alone; the audit trail says how long it was and never what it said;
// one that is not plain text is refused before the code is looked at, which
// still works after.
func TestSendMailsTheSendersMessage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newShareFixture(ctx, t)
	issued, code := f.requestCode(ctx, t, "alice")
	in := app.SendInput{RequestID: issued.RequestID, Destination: "bob@example.org", Password: alicePassword, Code: code}
	for _, refused := range []string{strings.Repeat("x", share.MaxMessageCharacters+1), "a\x00b"} {
		in.Message = refused
		if _, err := f.svc.Send(ctx, f.principal(t, "alice"), "alice-token", in); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Fatalf("a message of %d bytes = %v", len(refused), err)
		}
	}
	in.Message = "  Dear Bob,\r\nthe MARKED-e1 figures.  "
	if _, err := f.svc.Send(ctx, f.principal(t, "alice"), "alice-token", in); err != nil {
		t.Fatalf("Send: %v", err)
	}
	f.svc.Wait()
	sent := f.mailer.Sent()
	if len(sent) != 3 {
		t.Fatalf("%d messages", len(sent))
	}
	link := strings.ReplaceAll(textOf(t, sent[1]), "\r\n", "\n")
	if !strings.Contains(link, "Message from alice:\n\n> Dear Bob,\n> the MARKED-e1 figures.\n") {
		t.Errorf("the link's message does not carry what alice wrote:\n%s", link)
	}
	if strings.Contains(textOf(t, sent[2]), "MARKED-e1") {
		t.Error("the one-time password's message carries what alice wrote")
	}
	records, err := f.shares.ListAudit(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	counted := false
	for _, r := range records {
		counted = counted || r.Details["message_characters"] == "32"
		for key, value := range r.Details {
			if strings.Contains(value, "MARKED-e1") {
				t.Errorf("the audit trail holds what alice wrote, as %s", key)
			}
		}
	}
	if !counted {
		t.Error("the audit trail does not say that a message was sent along")
	}
}

// TestAFailedBuildFailsTheShare: a package that cannot be sealed, or emails
// that cannot be sent, leave the share failed and no package referenced.
func TestAFailedBuildFailsTheShare(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, breakIt := range map[string]func(t *testing.T, f *shareFixture){
		"the relay refuses": func(_ *testing.T, f *shareFixture) { f.mailer.FailWith(errors.New("relay down")) },
		"the sealer fails": func(t *testing.T, f *shareFixture) {
			f.svc = mustEmailShares(t, f, func(cfg *app.EmailShareServiceConfig) { cfg.Sealer = fakeSealer{Fail: errors.New("disk full")} })
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newShareFixture(ctx, t)
			issued, code := f.requestCode(ctx, t, "alice")
			breakIt(t, f)
			made, err := f.svc.Send(ctx, f.principal(t, "alice"), "alice-token",
				app.SendInput{RequestID: issued.RequestID, Destination: "bob@example.org", Password: alicePassword, Code: code})
			if err != nil {
				t.Fatal(err)
			}
			f.svc.Wait()
			got, err := f.shares.GetShare(ctx, made.ID)
			if err != nil || got.Status != share.StatusFailed {
				t.Fatalf("the share = %s, %v", got.Status, err)
			}
			if !got.Extent.DataID.IsZero() && f.shares.IsDataReferenced(got.Extent.DataID) {
				t.Error("a failed share references its package")
			}
		})
	}
}

// mustEmailShares builds the fixture's EmailShareService again with what
// change makes different.
func mustEmailShares(t *testing.T, f *shareFixture, change func(cfg *app.EmailShareServiceConfig)) *app.EmailShareService {
	t.Helper()
	cfg := app.EmailShareServiceConfig{
		Shares: f.shares, Settings: f.shares, Objects: f.objects, Users: f.users, Sessions: f.sessions, Hasher: &porttest.Hasher{},
		Mail: f.mail, Mailer: f.mailer, Sealer: fakeSealer{}, Authz: f.authz, Auditor: f.auditor, Clock: f.clock,
		Entropy: rand.Reader, Logger: slog.New(slog.NewJSONHandler(f.logs, nil)), Brand: testBrand, Lifetime: context.Background(),
	}
	change(&cfg)
	svc, err := app.NewEmailShareService(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func TestClaim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cases := []struct {
		name string
		// setup returns the token and password to claim with.
		setup func(t *testing.T, f *shareFixture, s sentShare) (string, string)
		want  error
		// status is what the share is after the claim.
		status share.Status
	}{
		{"right", func(_ *testing.T, _ *shareFixture, s sentShare) (string, string) { return s.token, s.otp }, nil, share.StatusSent},
		{"a token of no share", func(_ *testing.T, _ *shareFixture, s sentShare) (string, string) {
			return strings.Repeat("ab", 32), s.otp
		}, domain.ErrEntityNotFound, share.StatusSent},
		{"a token that is no token", func(_ *testing.T, _ *shareFixture, s sentShare) (string, string) {
			return "../../etc", s.otp
		}, domain.ErrEntityNotFound, share.StatusSent},
		{"a wrong password", func(_ *testing.T, _ *shareFixture, s sentShare) (string, string) {
			return s.token, "AAAAA-AAAAA-AAAAA-AAAAA"
		}, domain.ErrAccessDenied, share.StatusSent},
		{"a password that is no password", func(_ *testing.T, _ *shareFixture, s sentShare) (string, string) {
			return s.token, "!"
		}, domain.ErrAccessDenied, share.StatusSent},
		{"the fifth wrong password", func(t *testing.T, f *shareFixture, s sentShare) (string, string) {
			for range share.MaxOTPFailures - 1 {
				if _, err := f.receive.Claim(ctx, s.token, "AAAAA-AAAAA-AAAAA-AAAAA", visitor()); !errors.Is(err, domain.ErrAccessDenied) {
					t.Fatal(err)
				}
			}
			return s.token, "AAAAA-AAAAA-AAAAA-AAAAA"
		}, domain.ErrShareGone, share.StatusVoided},
		{"expired", func(_ *testing.T, f *shareFixture, s sentShare) (string, string) {
			f.clock.Advance(share.DefaultLinkTTL)
			return s.token, s.otp
		}, domain.ErrShareGone, share.StatusSent},
		{"revoked", func(t *testing.T, f *shareFixture, s sentShare) (string, string) {
			if _, err := f.svc.Revoke(ctx, f.principal(t, "alice"), s.share.ID); err != nil {
				t.Fatal(err)
			}
			return s.token, s.otp
		}, domain.ErrShareGone, share.StatusRevoked},
		{"claimed by another", func(t *testing.T, f *shareFixture, s sentShare) (string, string) {
			if _, err := f.receive.Claim(ctx, s.token, s.otp, visitor()); err != nil {
				t.Fatal(err)
			}
			return s.token, s.otp
		}, domain.ErrShareClaimed, share.StatusSent},
		{"the sender disabled", func(t *testing.T, f *shareFixture, s sentShare) (string, string) {
			u, _ := f.users.GetUser(ctx, "alice")
			u.Disabled = true
			if err := f.users.PutUser(ctx, u, false, audit.Record{}); err != nil {
				t.Fatal(err)
			}
			return s.token, s.otp
		}, domain.ErrShareGone, share.StatusVoided},
		{"the sender lost the right", func(t *testing.T, f *shareFixture, s sentShare) (string, string) {
			u, _ := f.users.GetUser(ctx, "alice")
			u.Roles = []string{iam.RoleAuditor}
			if err := f.users.PutUser(ctx, u, false, audit.Record{}); err != nil {
				t.Fatal(err)
			}
			return s.token, s.otp
		}, domain.ErrShareGone, share.StatusVoided},
		{"the sender deleted", func(t *testing.T, f *shareFixture, s sentShare) (string, string) {
			if err := f.users.DeleteUser(ctx, "alice", audit.Record{}); err != nil {
				t.Fatal(err)
			}
			return s.token, s.otp
		}, domain.ErrShareGone, share.StatusVoided},
		// Deleting the file sent voids its link (Albie, 2026-12-21, open
		// question 115); a newer version in its place does not.
		{"the file deleted", func(t *testing.T, f *shareFixture, s sentShare) (string, string) {
			if _, err := f.objects.Delete(ctx, porttest.Root(), app.DeleteInput{Bucket: "photos", Key: "2026/report.pdf"}); err != nil {
				t.Fatal(err)
			}
			return s.token, s.otp
		}, domain.ErrShareGone, share.StatusVoided},
		{"the file deleted with its bucket", func(t *testing.T, f *shareFixture, s sentShare) (string, string) {
			if _, err := f.objects.Delete(ctx, porttest.Root(), app.DeleteInput{Bucket: "photos", Key: "2026/report.pdf"}); err != nil {
				t.Fatal(err)
			}
			if err := f.meta.DeleteBucket(ctx, "photos"); err != nil {
				t.Fatal(err)
			}
			return s.token, s.otp
		}, domain.ErrShareGone, share.StatusVoided},
		// In a bucket that keeps no versions the version sent is "null",
		// which every write replaces: overwritten, or deleted and stored
		// again, the file sent is gone.
		{"the file overwritten", func(t *testing.T, f *shareFixture, s sentShare) (string, string) {
			f.clock.Advance(time.Second)
			f.putReport(ctx, t, "the report, corrected")
			return s.token, s.otp
		}, domain.ErrShareGone, share.StatusVoided},
		{"the file deleted and stored again", func(t *testing.T, f *shareFixture, s sentShare) (string, string) {
			if _, err := f.objects.Delete(ctx, porttest.Root(), app.DeleteInput{Bucket: "photos", Key: "2026/report.pdf"}); err != nil {
				t.Fatal(err)
			}
			f.clock.Advance(time.Second)
			f.putReport(ctx, t, "the right report")
			return s.token, s.otp
		}, domain.ErrShareGone, share.StatusVoided},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newShareFixture(ctx, t)
			s := f.send(ctx, t, "alice")
			token, otp := c.setup(t, f, s)
			ticket, err := f.receive.Claim(ctx, token, otp, visitor())
			if c.want == nil {
				if err != nil || !strings.HasPrefix(ticket.Value, s.share.ID+".") {
					t.Fatalf("Claim = %+v, %v", ticket, err)
				}
			} else if !errors.Is(err, c.want) {
				t.Fatalf("Claim = %v, want %v", err, c.want)
			}
			got, _ := f.shares.GetShare(ctx, s.share.ID)
			if got.Status != c.status {
				t.Errorf("the share is %s, want %s", got.Status, c.status)
			}
			if got.Status.Final() && f.shares.IsDataReferenced(got.Extent.DataID) {
				t.Error("an ended share references its package")
			}
			if strings.HasPrefix(c.name, "the file ") && got.VoidReason != share.VoidSourceDeleted {
				t.Errorf("the share is voided for %q, want %q", got.VoidReason, share.VoidSourceDeleted)
			}
		})
	}
}

// TestADeletedSourceInAVersionedBucket: in a bucket that keeps versions the
// share is of one version (Albie, 2026-12-21, open question 115): a delete
// marker over its key, or that version removed, voids the link; a newer
// version beside it does not.
func TestADeletedSourceInAVersionedBucket(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cases := []struct {
		name   string
		change func(t *testing.T, f *shareFixture, sent object.VersionRef)
		want   error
		status share.Status
	}{
		{"a newer version beside it", func(t *testing.T, f *shareFixture, _ object.VersionRef) {
			f.clock.Advance(time.Second)
			f.putReport(ctx, t, "the report, corrected")
		}, nil, share.StatusSent},
		{"a delete marker over its key", func(t *testing.T, f *shareFixture, _ object.VersionRef) {
			out, err := f.objects.Delete(ctx, porttest.Root(), app.DeleteInput{Bucket: "photos", Key: "2026/report.pdf"})
			if err != nil || out.Marker == nil {
				t.Fatalf("Delete = %+v, %v; want a delete marker", out, err)
			}
		}, domain.ErrShareGone, share.StatusVoided},
		{"the version removed, a newer one kept", func(t *testing.T, f *shareFixture, sent object.VersionRef) {
			f.clock.Advance(time.Second)
			f.putReport(ctx, t, "the report, corrected")
			if _, err := f.objects.Delete(ctx, porttest.Root(), app.DeleteInput{Bucket: "photos", Key: "2026/report.pdf", Version: &sent}); err != nil {
				t.Fatal(err)
			}
		}, domain.ErrShareGone, share.StatusVoided},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newShareFixture(ctx, t)
			if err := f.meta.SetBucketVersioning(ctx, "photos", bucket.VersioningEnabled); err != nil {
				t.Fatal(err)
			}
			f.putReport(ctx, t, "the report of the year, kept")
			s := f.send(ctx, t, "alice")
			sent, err := object.ParseVersionRef(s.share.Object.VersionID)
			if err != nil || sent.Null {
				t.Fatalf("the share is of version %q, want one with an ID", s.share.Object.VersionID)
			}
			c.change(t, f, sent)
			_, err = f.receive.Claim(ctx, s.token, s.otp, visitor())
			if (c.want == nil && err != nil) || (c.want != nil && !errors.Is(err, c.want)) {
				t.Fatalf("Claim = %v, want %v", err, c.want)
			}
			got, _ := f.shares.GetShare(ctx, s.share.ID)
			if got.Status != c.status || (c.status == share.StatusVoided && got.VoidReason != share.VoidSourceDeleted) {
				t.Errorf("the share is %s (%q), want %s", got.Status, got.VoidReason, c.status)
			}
		})
	}
}

// TestAVoidThatFailsIsStillAudited: when the link of a deleted file cannot
// be voided, the refused claim is audited all the same - its record went
// with the entry that was not made - and the link stays as it was.
func TestAVoidThatFailsIsStillAudited(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newShareFixture(ctx, t)
	s := f.send(ctx, t, "alice")
	if _, err := f.objects.Delete(ctx, porttest.Root(), app.DeleteInput{Bucket: "photos", Key: "2026/report.pdf"}); err != nil {
		t.Fatal(err)
	}
	f.shares.FailWrites = domain.ErrUnavailable
	if _, err := f.receive.Claim(ctx, s.token, s.otp, visitor()); !errors.Is(err, domain.ErrShareGone) {
		t.Fatalf("Claim = %v, want %v", err, domain.ErrShareGone)
	}
	f.shares.FailWrites = nil
	if got, _ := f.shares.GetShare(ctx, s.share.ID); got.Status != share.StatusSent {
		t.Errorf("the share is %s, want it left sent", got.Status)
	}
	f.auditor.Flush(ctx)
	records, err := f.users.ListAudit(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range records {
		found = found || (r.Outcome == audit.Failed && strings.HasPrefix(r.Details["reason"], "the file sent was deleted; the link could not be voided"))
	}
	if !found {
		t.Error("the refused claim is not in the audit trail")
	}
}

// putReport stores the report anew, with content.
func (f *shareFixture) putReport(ctx context.Context, t *testing.T, content string) {
	t.Helper()
	if _, err := f.objects.Put(ctx, porttest.Root(), app.PutInput{
		Bucket: "photos", Key: "2026/report.pdf", Body: strings.NewReader(content), Size: int64(len(content)),
	}); err != nil {
		t.Fatal(err)
	}
}

// TestABrokenDownloadCanBeRetried: a download closed before its end does
// not end the link; once its claim lapses the link is claimed again and
// downloaded once. A ticket that does not hold the download opens nothing.
func TestABrokenDownloadCanBeRetried(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newShareFixture(ctx, t)
	s := f.send(ctx, t, "alice")
	ticket, err := f.receive.Claim(ctx, s.token, s.otp, visitor())
	if err != nil {
		t.Fatal(err)
	}
	d, err := f.receive.Download(ctx, ticket.Value, visitor())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(d, make([]byte, 5)); err != nil {
		t.Fatal(err)
	}
	if err := d.Complete(ctx); !errors.Is(err, domain.ErrShareClaimed) {
		t.Errorf("Complete of a part = %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.shares.GetShare(ctx, s.share.ID); got.Status != share.StatusSent {
		t.Fatalf("a broken download left the share %s", got.Status)
	}
	for name, bad := range map[string]string{
		"no ticket":      "",
		"another secret": s.share.ID + "." + strings.Repeat("0", 64),
		"another share":  "ffffffffffffffffffffffffffffffff." + strings.Repeat("0", 64),
		"no separator":   strings.Repeat("0", 64),
	} {
		if _, err := f.receive.Download(ctx, bad, visitor()); !errors.Is(err, domain.ErrShareClaimed) {
			t.Errorf("a download with %s = %v", name, err)
		}
	}
	f.clock.Advance(share.RenewLease)
	again, err := f.receive.Claim(ctx, s.token, s.otp, visitor())
	if err != nil {
		t.Fatalf("a claim once the first lapsed = %v", err)
	}
	if _, err := f.receive.Download(ctx, ticket.Value, visitor()); !errors.Is(err, domain.ErrShareClaimed) {
		t.Errorf("the lapsed ticket = %v", err)
	}
	d, err = f.receive.Download(ctx, again.Value, visitor())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, d); err != nil {
		t.Fatal(err)
	}
	if err := d.Complete(ctx); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	if got, _ := f.shares.GetShare(ctx, s.share.ID); got.Status != share.StatusDownloaded {
		t.Errorf("the retried download left the share %s", got.Status)
	}
}

// TestARevokedShareStopsItsDownload: a download whose renewal is refused
// fails its next read.
func TestARevokedShareStopsItsDownload(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newShareFixture(ctx, t)
	f.receive = f.fastReceive(t)
	s := f.send(ctx, t, "alice")
	ticket, err := f.receive.Claim(ctx, s.token, s.otp, visitor())
	if err != nil {
		t.Fatal(err)
	}
	d, err := f.receive.Download(ctx, ticket.Value, visitor())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if _, err := f.svc.Revoke(ctx, f.principal(t, "alice"), s.share.ID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := d.Read(make([]byte, 1)); errors.Is(err, domain.ErrShareClaimed) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the download of a revoked share goes on")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := d.Complete(ctx); err == nil {
		t.Error("a revoked download completed")
	}
}

func TestListSharesByOwnershipAndRight(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newShareFixture(ctx, t)
	mine := f.send(ctx, t, "alice")
	f.clock.Advance(time.Minute)
	theirs := f.send(ctx, t, "carol")
	auditor := iam.Principal{User: "ivan", Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleAuditor]}}
	admin := iam.Principal{User: "root-like", Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleClusterAdmin]}}
	// A bucket-admin sees every share too (Albie, 2026-12-21, open
	// question 108), and revokes only its own.
	bucketAdmin := iam.Principal{User: "hank", Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleBucketAdmin]}}
	ids := func(list []share.Share) string {
		var out []string
		for _, s := range list {
			out = append(out, s.SenderUser)
		}
		return strings.Join(out, ",")
	}
	for name, c := range map[string]struct {
		p      iam.Principal
		filter ports.ShareFilter
		want   string
	}{
		"alice sees her own":              {f.principal(t, "alice"), ports.ShareFilter{}, "alice"},
		"alice asks for carol's":          {f.principal(t, "alice"), ports.ShareFilter{Sender: "carol"}, "alice"},
		"the auditor sees every share":    {auditor, ports.ShareFilter{}, "carol,alice"},
		"the auditor filters by a sender": {auditor, ports.ShareFilter{Sender: "carol"}, "carol"},
		"a bucket-admin sees every share": {bucketAdmin, ports.ShareFilter{}, "carol,alice"},
		"an administrator sees every one": {admin, ports.ShareFilter{}, "carol,alice"},
	} {
		got, _, err := f.svc.List(ctx, c.p, c.filter)
		if err != nil || ids(got) != c.want {
			t.Errorf("%s: %q, %v; want %q", name, ids(got), err, c.want)
		}
	}
	if _, _, err := f.svc.List(ctx, iam.Principal{AccessKeyID: "AKIDSERVICE"}, ports.ShareFilter{}); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("a caller of no user who may not list = %v", err)
	}
	for name, c := range map[string]struct {
		p    iam.Principal
		id   string
		want error
	}{
		"alice reads her own":          {f.principal(t, "alice"), mine.share.ID, nil},
		"alice reads carol's":          {f.principal(t, "alice"), theirs.share.ID, domain.ErrEntityNotFound},
		"the auditor reads carol's":    {auditor, theirs.share.ID, nil},
		"a bucket-admin reads carol's": {bucketAdmin, theirs.share.ID, nil},
		"a share that is not there":    {auditor, "nothing", domain.ErrEntityNotFound},
	} {
		if _, err := f.svc.Get(ctx, c.p, c.id); !errors.Is(err, c.want) && (c.want != nil || err != nil) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	for _, c := range []struct {
		name string
		p    iam.Principal
		id   string
		want error
	}{
		{"alice revokes carol's", f.principal(t, "alice"), theirs.share.ID, domain.ErrEntityNotFound},
		{"the auditor revokes carol's", auditor, theirs.share.ID, domain.ErrEntityNotFound},
		{"a bucket-admin revokes carol's", bucketAdmin, theirs.share.ID, domain.ErrEntityNotFound},
		{"alice revokes her own", f.principal(t, "alice"), mine.share.ID, nil},
		{"alice revokes her own again", f.principal(t, "alice"), mine.share.ID, domain.ErrShareGone},
		{"an administrator revokes any", admin, theirs.share.ID, nil},
		{"a revocation of nothing there", admin, "nothing", domain.ErrEntityNotFound},
	} {
		got, err := f.svc.Revoke(ctx, c.p, c.id)
		if c.want == nil && (err != nil || got.Status != share.StatusRevoked || f.shares.IsDataReferenced(got.Extent.DataID)) {
			t.Errorf("%s: %s, %v", c.name, got.Status, err)
		} else if c.want != nil && !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
}

func TestSweeperExpiresAndPurges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newShareFixture(ctx, t)
	s := f.send(ctx, t, "alice")
	f.clock.Advance(share.DefaultLinkTTL)
	f.leader = false
	f.sweeper.Sweep(ctx)
	if got, _ := f.shares.GetShare(ctx, s.share.ID); got.Status != share.StatusSent {
		t.Fatalf("a node that does not lead swept: %s", got.Status)
	}
	f.leader = true
	f.sweeper.Sweep(ctx)
	got, err := f.shares.GetShare(ctx, s.share.ID)
	if err != nil || got.Status != share.StatusExpired || f.shares.IsDataReferenced(got.Extent.DataID) {
		t.Fatalf("after the sweep: %+v, %v", got, err)
	}
	f.clock.Advance(share.Schema16RecordRetention)
	f.sweeper.Sweep(ctx)
	if _, err := f.shares.GetShare(ctx, s.share.ID); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("the record after its retention = %v", err)
	}
	// Below level 16 there is nothing to sweep, and nothing is said.
	f.shares.Level = ports.Level15
	f.sweeper.Sweep(ctx)
	if strings.Contains(f.logs.String(), "could not be") {
		t.Errorf("a sweep below level 16 complained: %s", f.logs.String())
	}
	// Run stops with its context.
	stop, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		app.NewShareSweeper(app.ShareSweeperConfig{Shares: f.shares, Every: time.Millisecond, Active: func() bool { return false }}).Run(stop)
		close(done)
	}()
	cancel()
	<-done
}

// TestEveryAttemptIsAudited: inspecting, a wrong password, a claim and the
// completed download are written to the audit trail with the recipient's
// address, as the share principal.
func TestEveryAttemptIsAudited(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newShareFixture(ctx, t)
	s := f.send(ctx, t, "alice")
	if _, err := f.receive.Inspect(ctx, s.token, visitor()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.receive.Inspect(ctx, strings.Repeat("cd", 32), visitor()); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Fatal(err)
	}
	if _, err := f.receive.Claim(ctx, s.token, "AAAAA-AAAAA-AAAAA-AAAAA", visitor()); !errors.Is(err, domain.ErrAccessDenied) {
		t.Fatal(err)
	}
	ticket, err := f.receive.Claim(ctx, s.token, s.otp, visitor())
	if err != nil {
		t.Fatal(err)
	}
	d, err := f.receive.Download(ctx, ticket.Value, visitor())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, d); err != nil {
		t.Fatal(err)
	}
	if err := d.Complete(ctx); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	f.auditor.Flush(ctx)
	var trail []audit.Record
	for _, log := range []ports.AuditLog{f.users, f.shares} {
		records, err := log.ListAudit(ctx, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		trail = append(trail, records...)
	}
	seen := map[string]bool{}
	for _, r := range trail {
		if r.SourceIP == recipientAddr.String() {
			seen[r.Action+" "+string(r.Outcome)+" "+r.Details["step"]+r.Details["reason"]] = true
		}
	}
	for _, want := range []string{
		"share:Inspect success ",
		"share:Inspect failed a link that names no file",
		"share:Claim failed a wrong one-time password",
		"share:Claim success download claimed",
		"share:Receive success download begun",
		"share:Receive success download completed",
	} {
		if !seen[want] {
			t.Errorf("the trail has no %q from the recipient's address; it has %v", want, seen)
		}
	}
}

// TestNothingSecretIsLoggedOrAudited: the password, the code, the
// one-time password, the token and the ticket are in no log and no record.
func TestNothingSecretIsLoggedOrAudited(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newShareFixture(ctx, t)
	issued, code := f.requestCode(ctx, t, "alice")
	if _, err := f.svc.Send(ctx, f.principal(t, "alice"), "alice-token",
		app.SendInput{RequestID: issued.RequestID, Destination: "bob@example.org", Password: "wrong-" + alicePassword, Code: "00000000"}); err == nil {
		t.Fatal("a wrong send was taken")
	}
	s := f.send(ctx, t, "alice")
	ticket, err := f.receive.Claim(ctx, s.token, s.otp, visitor())
	if err != nil {
		t.Fatal(err)
	}
	f.mailer.FailWith(errors.New("relay down"))
	if _, err := f.svc.RequestCode(ctx, f.principal(t, "alice"), "alice-token", app.ShareCodeInput{Bucket: "photos", Key: "2026/report.pdf"}); err == nil {
		f.svc.Wait()
	}
	f.auditor.Flush(ctx)
	var everything strings.Builder
	everything.WriteString(f.logs.String())
	for _, log := range []ports.AuditLog{f.users, f.shares} {
		records, err := log.ListAudit(ctx, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range records {
			fmt.Fprintf(&everything, "%+v\n", r)
		}
	}
	secrets := []string{alicePassword, code, s.otp, strings.ReplaceAll(s.otp, "-", ""), s.token, ticket.Value, strings.Split(ticket.Value, ".")[1]}
	for _, secret := range secrets {
		if strings.Contains(everything.String(), secret) {
			t.Errorf("a secret %q is logged or audited", secret[:4]+"...")
		}
	}
}

// TestReceiveIsRateLimited: an address that keeps trying is told to wait;
// another is not.
func TestReceiveIsRateLimited(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newShareFixture(ctx, t)
	token := strings.Repeat("ef", 32)
	var err error
	for range 20 {
		if _, err = f.receive.Inspect(ctx, token, visitor()); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Fatal(err)
		}
	}
	if _, err := f.receive.Claim(ctx, token, "x", visitor()); !errors.Is(err, domain.ErrTooManyAttempts) {
		t.Errorf("the 21st attempt = %v", err)
	}
	// The same /64 is the same client.
	near := visitor()
	near.SourceIP = netip.MustParseAddr("2001:db8::1")
	far := near
	far.SourceIP = netip.MustParseAddr("2001:db8:0:1::1")
	for range 20 {
		_, _ = f.receive.Inspect(ctx, token, near)
	}
	next := near
	next.SourceIP = netip.MustParseAddr("2001:db8::ffff")
	if _, err := f.receive.Inspect(ctx, token, next); !errors.Is(err, domain.ErrTooManyAttempts) {
		t.Errorf("another address of the same /64 = %v", err)
	}
	if _, err := f.receive.Inspect(ctx, token, far); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("another /64 = %v", err)
	}
	f.clock.Advance(15 * time.Minute)
	if _, err := f.receive.Inspect(ctx, token, visitor()); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("after the window = %v", err)
	}
}

func TestSharingSettingsService(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newShareFixture(ctx, t)
	auditor := iam.Principal{User: "ivan", Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleAuditor]}}
	if got, err := f.settings.Get(ctx, auditor); err != nil || got != share.Schema16Settings() {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	changed := share.DefaultSettings()
	changed.LinkTTL = 24 * time.Hour
	for name, c := range map[string]struct {
		p        iam.Principal
		settings share.Settings
		want     error
	}{
		"the auditor":         {auditor, changed, domain.ErrAccessDenied},
		"a link of 25 hours":  {porttest.Root(), share.Settings{LinkTTL: 25 * time.Hour, MaxObjectBytes: 1, MaxSharesPerDay: 1, RecordRetention: 24 * time.Hour}, domain.ErrInvalidArgument},
		"root":                {porttest.Root(), changed, nil},
		"a user who may read": {f.principal(t, "dave"), changed, domain.ErrAccessDenied},
	} {
		if _, err := f.settings.Put(ctx, c.p, c.settings); !errors.Is(err, c.want) && (c.want != nil || err != nil) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	if got, err := f.settings.Get(ctx, porttest.Root()); err != nil || got != changed {
		t.Errorf("after the change: %+v, %v", got, err)
	}
	if _, err := f.settings.Get(ctx, f.principal(t, "dave")); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("Get by a user who may only read = %v", err)
	}
	f.shares.Level = ports.Level15
	if _, err := f.settings.Get(ctx, porttest.Root()); !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("Get below level 16 = %v", err)
	}
	if _, err := f.settings.Put(ctx, porttest.Root(), changed); !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("Put below level 16 = %v", err)
	}
	if _, err := app.NewSharingSettingsService(f.shares, f.authz, nil).Put(ctx, porttest.Root(), changed); !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("Put without an auditor = %v", err)
	}
}

func TestEmailSharingAvailability(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		setup  func(t *testing.T, f *shareFixture)
		reason string
	}{
		{"everything there", func(*testing.T, *shareFixture) {}, ""},
		{"sharing off", func(t *testing.T, f *shareFixture) {
			off := share.DefaultSettings()
			off.Enabled = false
			if _, err := f.settings.Put(ctx, porttest.Root(), off); err != nil {
				t.Fatal(err)
			}
		}, app.AvailabilitySharingOff},
		{"no mail", func(t *testing.T, f *shareFixture) {
			if err := f.mail.Delete(ctx, porttest.Root()); err != nil {
				t.Fatal(err)
			}
		}, app.AvailabilityNoMail},
		{"below level 16", func(_ *testing.T, f *shareFixture) { f.shares.Level = ports.Level15 }, app.AvailabilityBelowLevel},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newShareFixture(ctx, t)
			c.setup(t, f)
			got, err := f.svc.Availability(ctx, f.principal(t, "alice"))
			if err != nil || got.Reason != c.reason || got.Enabled != (c.reason == "") || got.SenderEmailMasked != "a***@example.com" {
				t.Errorf("Availability = %+v, %v", got, err)
			}
			if got, err := f.svc.Availability(ctx, f.principal(t, "erin")); err != nil || got.SenderEmailMasked != "" {
				t.Errorf("Availability of a user without an address = %+v, %v", got, err)
			}
		})
	}
}

func TestNewEmailShareServiceNeedsItsDependencies(t *testing.T) {
	t.Parallel()
	if _, err := app.NewEmailShareService(app.EmailShareServiceConfig{}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("NewEmailShareService of nothing = %v", err)
	}
	if _, err := app.NewReceiveService(app.ReceiveServiceConfig{}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("NewReceiveService of nothing = %v", err)
	}
	f := newShareFixture(t.Context(), t)
	if _, err := app.NewReceiveService(app.ReceiveServiceConfig{
		Shares: f.shares, Objects: f.objects, Users: f.users, Hasher: &porttest.Hasher{}, Authz: f.authz, Auditor: f.auditor,
		Clock: f.clock, Entropy: rand.Reader, Logger: slog.New(slog.DiscardHandler), RenewEvery: share.RenewLease,
	}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("a renewal as long as the lease = %v", err)
	}
	cfg := app.EmailShareServiceConfig{
		Shares: f.shares, Settings: f.shares, Objects: f.objects, Users: f.users, Sessions: f.sessions, Hasher: &porttest.Hasher{},
		Mail: f.mail, Mailer: f.mailer, Sealer: fakeSealer{}, Authz: f.authz, Auditor: f.auditor, Clock: f.clock,
		Entropy: rand.Reader, Logger: slog.New(slog.DiscardHandler), Lifetime: context.Background(), Builders: -1,
	}
	if _, err := app.NewEmailShareService(cfg); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("-1 builders = %v", err)
	}
}

// fastReceive is the fixture's ReceiveService renewing every 5 ms.
func (f *shareFixture) fastReceive(t *testing.T) *app.ReceiveService {
	t.Helper()
	r, err := app.NewReceiveService(app.ReceiveServiceConfig{
		Shares: f.shares, Objects: f.objects, Users: f.users, Hasher: &porttest.Hasher{}, Authz: f.authz, Auditor: f.auditor,
		Clock: f.clock, Entropy: rand.Reader, Logger: slog.New(slog.NewJSONHandler(f.logs, nil)), RenewEvery: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestAStalledDownloadLosesItsClaim: a download that takes no byte for a
// whole renewal period is not renewed: its next read fails, it cannot be
// completed, and once its lease lapses the link is claimed again.
func TestAStalledDownloadLosesItsClaim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newShareFixture(ctx, t)
	f.receive = f.fastReceive(t)
	s := f.send(ctx, t, "alice")
	ticket, err := f.receive.Claim(ctx, s.token, s.otp, visitor())
	if err != nil {
		t.Fatal(err)
	}
	d, err := f.receive.Download(ctx, ticket.Value, visitor())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	renewals := func() int {
		n := 0
		for _, line := range strings.Split(f.logs.String(), "\n") {
			if strings.Contains(line, "lost its claim") {
				n++
			}
		}
		return n
	}
	deadline := time.Now().Add(5 * time.Second)
	for renewals() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("a stalled download kept its claim")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := d.Read(make([]byte, 1)); !errors.Is(err, domain.ErrShareClaimed) {
		t.Errorf("a read of a stalled download = %v", err)
	}
	if err := d.Complete(ctx); err == nil {
		t.Error("a stalled download completed")
	}
	f.clock.Advance(share.RenewLease)
	if _, err := f.receive.Claim(ctx, s.token, s.otp, visitor()); err != nil {
		t.Errorf("a claim once the stalled one lapsed = %v", err)
	}
}

// TestATicketOpensOneDownload: a second download with the ticket that
// opened one is refused while the claim holds.
func TestATicketOpensOneDownload(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newShareFixture(ctx, t)
	s := f.send(ctx, t, "alice")
	ticket, err := f.receive.Claim(ctx, s.token, s.otp, visitor())
	if err != nil {
		t.Fatal(err)
	}
	d, err := f.receive.Download(ctx, ticket.Value, visitor())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if _, err := f.receive.Download(ctx, ticket.Value, visitor()); !errors.Is(err, domain.ErrShareClaimed) {
		t.Errorf("a second download of one ticket = %v", err)
	}
}

// TestOwnershipIsTheAuthorizers: the sender's own shares are theirs by
// the authorizer's word - an API key whose own policy allows only reading
// objects may neither list, read nor revoke them - and a user made again
// under the sender's name owns none of them.
func TestOwnershipIsTheAuthorizers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newShareFixture(ctx, t)
	mine := f.send(ctx, t, "alice")
	scope := iam.Document{Version: iam.PolicyVersion, Statements: []iam.Statement{{
		Effect: iam.Allow, Actions: []string{"s3:GetObject"}, Resources: []string{"arn:aws:s3:::photos/*"},
	}}}
	key := f.principal(t, "alice")
	key.AccessKeyID, key.Boundary = "AKIAALICESCOPED", &scope
	if _, err := f.svc.Get(ctx, key, mine.share.ID); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("a scoped key reads the share = %v", err)
	}
	if _, _, err := f.svc.List(ctx, key, ports.ShareFilter{}); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("a scoped key lists the shares = %v", err)
	}
	if _, err := f.svc.Revoke(ctx, key, mine.share.ID); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("a scoped key revokes the share = %v", err)
	}
	// The same key, unscoped, is alice's own.
	key.Boundary = nil
	if _, err := f.svc.Get(ctx, key, mine.share.ID); err != nil {
		t.Errorf("alice's key reads her share = %v", err)
	}
	// alice deleted and made again.
	if err := f.users.DeleteUser(ctx, "alice", audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := f.users.PutUser(ctx, iam.User{
		Name: "alice", Roles: []string{iam.RoleReadWrite}, Email: "alice@example.com", PasswordHash: "x", CreatedAt: testNow.Add(time.Hour),
	}, true, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	again := f.resolve(ctx, t, "alice")
	if _, err := f.svc.Get(ctx, again, mine.share.ID); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("a new alice reads the old alice's share = %v", err)
	}
	if list, _, err := f.svc.List(ctx, again, ports.ShareFilter{}); err != nil || len(list) != 0 {
		t.Errorf("a new alice lists %d shares, %v", len(list), err)
	}
	if _, err := f.svc.Revoke(ctx, again, mine.share.ID); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("a new alice revokes the old alice's share = %v", err)
	}
	// And the link of the old alice's share is voided at its claim.
	if _, err := f.receive.Claim(ctx, mine.token, mine.otp, visitor()); !errors.Is(err, domain.ErrShareGone) {
		t.Errorf("a claim of the old alice's share = %v", err)
	}
}

// TestAWrongCodeOnASpentRequestIsTheOneAnswer: a wrong code on a request
// that is expired is answered as any wrong code, and audited, though no
// entry counts it.
func TestAWrongCodeOnASpentRequestIsTheOneAnswer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newShareFixture(ctx, t)
	issued, _ := f.requestCode(ctx, t, "alice")
	f.clock.Advance(share.CodeLife)
	_, err := f.svc.Send(ctx, f.principal(t, "alice"), "alice-token",
		app.SendInput{RequestID: issued.RequestID, Destination: "bob@example.org", Password: alicePassword, Code: "00000000"})
	if !errors.Is(err, domain.ErrAccessDenied) || !strings.Contains(err.Error(), "password or the security code") {
		t.Fatalf("a wrong code on an expired request = %v", err)
	}
	f.auditor.Flush(ctx)
	records, err := f.users.ListAudit(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range records {
		found = found || r.Outcome == audit.Denied && strings.Contains(r.Details["reason"], "used, expired or void")
	}
	if !found {
		t.Errorf("the wrong code is not audited: %+v", records)
	}
}

// TestTheRefusalsOfACodeAreToldApart: the three reasons a code cannot be
// issued are each a ShareCodeRefusal of its own, and invalid arguments all.
func TestTheRefusalsOfACodeAreToldApart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newShareFixture(ctx, t)
	if _, err := f.objects.Put(ctx, porttest.Root(), app.PutInput{
		Bucket: "photos", Key: "sealed", Body: strings.NewReader("x"), Size: 1, SSE: object.SSE{Mode: object.SSEC, CustomerKey: customerKey(3)},
	}); err != nil {
		t.Fatal(err)
	}
	for user, c := range map[string]struct {
		key, reason string
	}{
		"alice": {"sealed", app.RefusedSSEC},
		"erin":  {"2026/report.pdf", app.RefusedNoEmail},
		"frank": {"2026/report.pdf", app.RefusedNoPassword},
	} {
		_, err := f.svc.RequestCode(ctx, f.principal(t, user), user+"-token", app.ShareCodeInput{Bucket: "photos", Key: c.key})
		var refused *app.ShareCodeRefusal
		if !errors.As(err, &refused) || refused.Reason != c.reason || !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("%s: %v, want the refusal %s", user, err, c.reason)
		}
	}
}

// TestADownloadReadToItsEndHoldsItsClaim: once every byte was read, the
// claim is still renewed until the download is completed - a slow last
// write or flush does not let it lapse - and the download then completes.
func TestADownloadReadToItsEndHoldsItsClaim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newShareFixture(ctx, t)
	f.receive = f.fastReceive(t)
	s := f.send(ctx, t, "alice")
	ticket, err := f.receive.Claim(ctx, s.token, s.otp, visitor())
	if err != nil {
		t.Fatal(err)
	}
	d, err := f.receive.Download(ctx, ticket.Value, visitor())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if _, err := io.Copy(io.Discard, d); err != nil {
		t.Fatal(err)
	}
	// Twice the claim's lease goes by, a minute at a time, while the
	// last writes are under way.
	for range 2 * int(share.ClaimLease/time.Minute) {
		f.clock.Advance(time.Minute)
		renewedBy := f.clock.Now().Add(share.RenewLease)
		deadline := time.Now().Add(5 * time.Second)
		for {
			got, err := f.shares.GetShare(ctx, s.share.ID)
			if err == nil && got.Lease.Until.Equal(renewedBy) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the claim of a download read to its end was not renewed: %+v, %v", got.Lease, err)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if err := d.Complete(ctx); err != nil {
		t.Fatalf("Complete after the lease's first span = %v", err)
	}
}

// TestARequestNotTheCallersIsTheOneAnswer: a send that names a code
// request that is not there, or is another user's, is refused as a wrong
// code is, and each is audited as a denial.
func TestARequestNotTheCallersIsTheOneAnswer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newShareFixture(ctx, t)
	issued, code := f.requestCode(ctx, t, "alice")
	for _, c := range []struct {
		user, password, request, reason string
	}{
		{"alice", alicePassword, "0123456789abcdef0123456789abcdef", "not there"},
		{"carol", carolPassword, issued.RequestID, "of another user"},
		// Gail may not send the object at all: the one answer all the
		// same, not the authorizer's, which would say she may not.
		{"gail", "gail-password", issued.RequestID, "of another user who may not send its object"},
	} {
		before := f.hasher.Verifications()
		_, err := f.svc.Send(ctx, f.principal(t, c.user), c.user+"-token",
			app.SendInput{RequestID: c.request, Destination: "bob@example.org", Password: c.password, Code: code})
		if !errors.Is(err, domain.ErrAccessDenied) || !strings.Contains(err.Error(), "password or the security code") {
			t.Errorf("a request %s = %v", c.reason, err)
		}
		// The password and the code are hashed against the decoy, as a
		// wrong code would be.
		if got := f.hasher.Verifications() - before; got != 2 {
			t.Errorf("a request %s verified %d hashes, want 2 (the password and the code against the decoy)", c.reason, got)
		}
	}
	// A locked session is told that it is locked, whoever's request it
	// names, before the request is looked at (ADR-0027).
	locked := f.principal(t, "carol")
	locked.LockedSession = true
	before := f.hasher.Verifications()
	if _, err := f.svc.Send(ctx, locked, "carol-token",
		app.SendInput{RequestID: issued.RequestID, Destination: "bob@example.org", Password: carolPassword, Code: code}); !errors.Is(err, domain.ErrSessionLocked) {
		t.Errorf("another user's request by a locked session = %v, want ErrSessionLocked", err)
	}
	if got := f.hasher.Verifications() - before; got != 0 {
		t.Errorf("a locked session's send verified %d hashes, want 0", got)
	}
	// Carol's attempt counted no wrong code against alice's request: it
	// still sends, with alice's password and code.
	if got, err := f.shares.GetShareCode(ctx, issued.RequestID); err != nil || got.Failures != 0 {
		t.Errorf("alice's request after carol's attempt: %d failures, %v; want 0", got.Failures, err)
	}
	if _, err := f.svc.Send(ctx, f.principal(t, "alice"), "alice-token",
		app.SendInput{RequestID: issued.RequestID, Destination: "bob@example.org", Password: alicePassword, Code: code}); err != nil {
		t.Errorf("alice's request after carol's attempt = %v, want it sent", err)
	}
	f.auditor.Flush(ctx)
	records, err := f.users.ListAudit(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	denied := 0
	for _, r := range records {
		if r.Outcome == audit.Denied && strings.Contains(r.Details["reason"], "security code request") {
			denied++
		}
	}
	if denied != 3 {
		t.Errorf("%d denials of a request not the caller's are audited, want 3", denied)
	}
}
