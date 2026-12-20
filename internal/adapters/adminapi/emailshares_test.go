package adminapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/http"
	netmail "net/mail"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/api/openapi"
	"github.com/albievan/cactusfs/internal/adapters/adminapi"
	"github.com/albievan/cactusfs/internal/adapters/httpsession"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/mail"
	"github.com/albievan/cactusfs/internal/ports"
)

// Sending a file by email over HTTP (PLAN AT.10, ADR-0051).

// testBrand is the brand of the fixture's messages.
var testBrand = mail.Brand{Product: "CactusFS", Version: "0.13.0-test", LogoPNG: append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 32)...)}

// plainSealer "seals" a file as "SEALED|<password>|<body>": what a test can
// read back.
type plainSealer struct{}

func (plainSealer) Seal(_ context.Context, w io.Writer, _ ports.ArchiveEntry, password string, body io.Reader) (ports.SealedInfo, error) {
	data, err := io.ReadAll(body)
	if err != nil {
		return ports.SealedInfo{}, err
	}
	out := []byte("SEALED|" + password + "|" + string(data))
	_, err = w.Write(out)
	return ports.SealedInfo{Size: int64(len(data)), ArchiveSize: int64(len(out))}, err
}

// mailText returns the text part of a message, decoded.
func mailText(t *testing.T, m mail.Message) string {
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

// findInMail returns the first match of pattern in a message to to, its
// first group when it has one.
func findInMail(t *testing.T, f *fixture, to string, pattern *regexp.Regexp) string {
	t.Helper()
	f.emailShares.Wait()
	for _, m := range f.mailer.Sent() {
		if m.To != to {
			continue
		}
		if match := pattern.FindStringSubmatch(mailText(t, m)); match != nil {
			return match[len(match)-1]
		}
	}
	t.Fatalf("no message to %s holds %s", to, pattern)
	return ""
}

// sharingScene is a deployment with mail, the object some-bucket/k and the
// user carol, who may send it, signed in.
type sharingScene struct {
	f      *fixture
	client *http.Client
	csrf   string
}

func newSharingScene(t *testing.T) sharingScene {
	t.Helper()
	return newSharingSceneWith(t, nil, []byte("the report"))
}

// newSharingSceneWith is newSharingScene over a handler tune changes, with
// docs/report.pdf holding content.
func newSharingSceneWith(t *testing.T, tune func(*adminapi.Config), content []byte) sharingScene {
	t.Helper()
	f := newFixtureWith(t, tune)
	const password = "carol-password-MARKED-41ad"
	f.must(http.StatusOK, call{method: "PUT", path: "/mail/settings", body: map[string]any{
		"host": "smtp.example.com", "port": 587, "tls": "starttls", "from": "cactusfs@example.com", "console_url": "https://console.example.com",
	}})
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "some-bucket"}})
	f.must(http.StatusOK, call{method: "PUT", path: "/buckets/some-bucket/object?key=docs/report.pdf", raw: content})
	f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{
		"name": "carol", "roles": []string{iam.RoleBucketAdmin}, "password": password, "email": "carol@example.com",
	}})
	client, csrf, r := signIn(t, f, "carol", password)
	if r.status != http.StatusOK {
		t.Fatalf("sign-in = %d %s", r.status, r.body)
	}
	return sharingScene{f: f, client: client, csrf: csrf}
}

// asCarol is a call of carol's console session.
func (s sharingScene) asCarol(c call) call {
	c.client = s.client
	c.headers = map[string]string{httpsession.CSRFHeader: s.csrf}
	return c
}

var (
	codeInMail  = regexp.MustCompile(`\b([0-9]{8})\b`)
	tokenInMail = regexp.MustCompile(`receive\?token=([0-9a-f]{64})`)
	otpInMail   = regexp.MustCompile(`\b([0-9A-Z]{5}-[0-9A-Z]{5}-[0-9A-Z]{5}-[0-9A-Z]{5})\b`)
)

// TestEmailSharesOverHTTP: the whole flow - a code, a send, the two
// messages, inspect, claim and download as a stranger without a session -
// and the table row it leaves.
func TestEmailSharesOverHTTP(t *testing.T) {
	t.Parallel()
	s := newSharingScene(t)
	f := s.f
	var available struct {
		Enabled bool   `json:"enabled"`
		Masked  string `json:"sender_email_masked"`
	}
	f.must(http.StatusOK, s.asCarol(call{method: "GET", path: "/email-shares/availability"})).decode(t, &available)
	if !available.Enabled || available.Masked != "c***@example.com" {
		t.Fatalf("the availability = %+v", available)
	}
	// Who cannot be sent a code is told why, by a code of its own.
	f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{
		"name": "dora", "roles": []string{iam.RoleBucketAdmin}, "password": "dora-password-MARKED-77aa",
	}})
	dora, doraCSRF, _ := signIn(t, f, "dora", "dora-password-MARKED-77aa")
	refused := f.do(call{
		method: "POST", path: "/email-shares/codes", client: dora, headers: map[string]string{httpsession.CSRFHeader: doraCSRF},
		body: map[string]any{"bucket": "some-bucket", "key": "docs/report.pdf"},
	})
	if refused.status != http.StatusBadRequest || refused.problem(t)["code"] != "NoEmailAddress" {
		t.Errorf("a code for a user without an address = %d %s", refused.status, refused.body)
	}
	var none map[string]any
	f.must(http.StatusOK, call{method: "GET", path: "/email-shares/availability", client: dora}).decode(t, &none)
	if _, ok := none["sender_email_masked"]; ok {
		t.Errorf("the availability of a user without an address = %v", none)
	}
	var issued struct {
		RequestID string `json:"request_id"`
		SentTo    string `json:"sent_to"`
	}
	r := f.do(s.asCarol(call{method: "POST", path: "/email-shares/codes", body: map[string]any{"bucket": "some-bucket", "key": "docs/report.pdf"}}))
	if r.status != http.StatusAccepted {
		t.Fatalf("a code = %d %s", r.status, r.body)
	}
	r.decode(t, &issued)
	if issued.SentTo != "c***@example.com" {
		t.Errorf("sent to %q", issued.SentTo)
	}
	code := findInMail(t, f, "carol@example.com", codeInMail)
	// An API key may not ask for one.
	if r := f.do(call{method: "POST", path: "/email-shares/codes", bearer: f.root, body: map[string]any{"bucket": "some-bucket", "key": "docs/report.pdf"}}); r.status != http.StatusForbidden {
		t.Errorf("a code for an API key = %d %s", r.status, r.body)
	}
	// A wrong code: the one answer.
	wrong := f.do(s.asCarol(call{method: "POST", path: "/email-shares", body: map[string]any{
		"request_id": issued.RequestID, "destination_email": "bob@example.org", "password": "carol-password-MARKED-41ad", "code": "00000000",
	}}))
	if wrong.status != http.StatusForbidden || wrong.problem(t)["code"] != "AccessDenied" {
		t.Errorf("a wrong code = %d %s", wrong.status, wrong.body)
	}
	var made struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	r = f.do(s.asCarol(call{method: "POST", path: "/email-shares", body: map[string]any{
		"request_id": issued.RequestID, "destination_email": "bob@example.org", "password": "carol-password-MARKED-41ad", "code": code,
		"message": "Dear Bob,\nhere it is.",
	}}))
	if r.status != http.StatusAccepted {
		t.Fatalf("a send = %d %s", r.status, r.body)
	}
	r.decode(t, &made)
	token := findInMail(t, f, "bob@example.org", tokenInMail)
	otp := findInMail(t, f, "bob@example.org", otpInMail)
	findInMail(t, f, "bob@example.org", regexp.MustCompile(`(> here it is\.)`))

	stranger := f.Client()
	inspect := f.do(call{method: "POST", path: "/email-shares/receive", client: stranger, body: map[string]any{"token": token}})
	if inspect.status != http.StatusOK || inspect.header.Get("Referrer-Policy") != "no-referrer" || inspect.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("inspect = %d %v %s", inspect.status, inspect.header, inspect.body)
	}
	var facts struct {
		FileName string `json:"file_name"`
		Sender   string `json:"sender"`
		Status   string `json:"status"`
	}
	inspect.decode(t, &facts)
	if facts.FileName != "report.pdf" || facts.Sender != "carol" || facts.Status != "sent" {
		t.Errorf("the facts = %+v", facts)
	}
	var ticket struct {
		Ticket string `json:"ticket"`
	}
	claim := f.do(call{method: "POST", path: "/email-shares/receive/claim", client: stranger, body: map[string]any{"token": token, "otp": otp}})
	if claim.status != http.StatusOK {
		t.Fatalf("claim = %d %s", claim.status, claim.body)
	}
	claim.decode(t, &ticket)
	// A form, and nothing else.
	if r := f.do(call{method: "POST", path: "/email-shares/receive/download", client: stranger, body: map[string]any{"ticket": ticket.Ticket}}); r.status != http.StatusUnsupportedMediaType {
		t.Errorf("a download sent as JSON = %d %s", r.status, r.body)
	}
	form := url.Values{"ticket": {ticket.Ticket}}.Encode()
	download := f.do(call{
		method: "POST", path: "/email-shares/receive/download", client: stranger, raw: []byte(form),
		headers: map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Range": "bytes=0-3"},
	})
	if download.status != http.StatusOK || download.header.Get("Content-Type") != "application/zip" {
		t.Fatalf("download = %d %v %s", download.status, download.header, download.body)
	}
	if want := "SEALED|" + otp + "|the report"; string(download.body) != want {
		t.Errorf("the package is %q, want %q (a range is not served)", download.body, want)
	}
	if disposition := download.header.Get("Content-Disposition"); !strings.HasPrefix(disposition, "attachment") || !strings.Contains(disposition, "report.pdf.zip") {
		t.Errorf("Content-Disposition = %q", disposition)
	}
	if download.header.Get("Referrer-Policy") != "no-referrer" || download.header.Get("Content-Length") != strconv.Itoa(len(download.body)) {
		t.Errorf("the download's headers = %v", download.header)
	}
	var row map[string]any
	f.must(http.StatusOK, s.asCarol(call{method: "GET", path: "/email-shares/" + made.ID})).decode(t, &row)
	if row["status"] != "downloaded" || row["recipient_ip"] != "127.0.0.1" || row["downloaded_at"] == nil || row["destination_email"] != "bob@example.org" ||
		row["sender"] != "carol" || row["key"] != "docs/report.pdf" || row["code_requested_at"] == nil {
		t.Errorf("the table row = %v", row)
	}
	for _, secret := range []string{"otp_hash", "token_hash", "lease", "extent", "encryption"} {
		if _, ok := row[secret]; ok {
			t.Errorf("the row gives %s", secret)
		}
	}
	again := f.do(call{method: "POST", path: "/email-shares/receive/claim", client: stranger, body: map[string]any{"token": token, "otp": otp}})
	if again.status != http.StatusGone || again.problem(t)["code"] != "ShareGone" {
		t.Errorf("a second claim = %d %s", again.status, again.body)
	}
	var list struct {
		Shares []map[string]any `json:"shares"`
	}
	f.must(http.StatusOK, s.asCarol(call{method: "GET", path: "/email-shares?status=downloaded"})).decode(t, &list)
	if len(list.Shares) != 1 {
		t.Errorf("carol's shares = %v", list.Shares)
	}
	// Nothing secret in the logs or the trail.
	for _, secret := range []string{code, token, otp, ticket.Ticket, "carol-password-MARKED-41ad", "here it is."} {
		if strings.Contains(f.logs.String(), secret) {
			t.Errorf("the log holds a secret %.4s...", secret)
		}
		raw, _ := json.Marshal(f.trail())
		if bytes.Contains(raw, []byte(secret)) {
			t.Errorf("the trail holds a secret %.4s...", secret)
		}
	}
}

// TestReceiveEndpointsTakeNoSession: the recipient's operations read no
// cookie and ask no CSRF token: a session, a broken cookie or none, they
// answer the same.
func TestReceiveEndpointsTakeNoSession(t *testing.T) {
	t.Parallel()
	s := newSharingScene(t)
	token := strings.Repeat("ab", 32)
	for name, c := range map[string]call{
		"no session":      {client: s.f.Client()},
		"carol's session": {client: s.client},
		"a broken cookie": {client: s.f.Client(), headers: map[string]string{"Cookie": httpsession.CookieName + "=garbage"}},
		"an API key":      {bearer: s.f.root},
	} {
		c.method, c.path, c.body = "POST", "/email-shares/receive", map[string]any{"token": token}
		if r := s.f.do(c); r.status != http.StatusNotFound || r.problem(t)["code"] != "NoSuchEntity" {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
}

// TestReceiveIsRateLimited: an address that keeps trying is answered 429
// with Retry-After.
func TestReceiveIsRateLimited(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := call{method: "POST", path: "/email-shares/receive", body: map[string]any{"token": strings.Repeat("cd", 32)}}
	for range 20 {
		f.do(c)
	}
	r := f.do(c)
	if r.status != http.StatusTooManyRequests || r.header.Get("Retry-After") == "" {
		t.Errorf("the 21st attempt = %d %v", r.status, r.header)
	}
}

// TestEmailShareOperationsAreDeclared: every operation of sharing is in the
// served contract, the recipient's as public, the others with their action.
func TestEmailShareOperationsAreDeclared(t *testing.T) {
	t.Parallel()
	var doc struct {
		Paths map[string]map[string]struct {
			OperationID string            `json:"operationId"`
			Action      string            `json:"x-cactusfs-action"`
			Security    *[]map[string]any `json:"security"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(openapi.AdminJSON(), &doc); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]map[string]string{
		"/email-shares/availability":     {"get": ""},
		"/email-shares/codes":            {"post": "s3:ShareByEmail"},
		"/email-shares":                  {"get": "admin:ListEmailShares", "post": "s3:ShareByEmail"},
		"/email-shares/{id}":             {"get": "admin:GetEmailShare"},
		"/email-shares/{id}/revoke":      {"post": "admin:RevokeEmailShare"},
		"/settings/sharing":              {"get": "admin:GetSharingSettings", "put": "admin:PutSharingSettings"},
		"/email-shares/receive":          {"post": "public"},
		"/email-shares/receive/claim":    {"post": "public"},
		"/email-shares/receive/download": {"post": "public"},
	} {
		for method, action := range want {
			op, ok := doc.Paths[path][method]
			if !ok {
				t.Errorf("%s %s is not in the contract", method, path)
				continue
			}
			public := op.Security != nil && len(*op.Security) == 0
			if (action == "public") != public || action != "public" && op.Action != action {
				t.Errorf("%s %s: action %q, public %v; want %q", method, path, op.Action, public, action)
			}
		}
	}
}

// ticket sends docs/report.pdf to bob as carol and claims it as bob.
func (s sharingScene) ticket(t *testing.T) string {
	t.Helper()
	f := s.f
	r := f.do(s.asCarol(call{method: "POST", path: "/email-shares/codes", body: map[string]any{"bucket": "some-bucket", "key": "docs/report.pdf"}}))
	var issued struct {
		RequestID string `json:"request_id"`
	}
	r.decode(t, &issued)
	code := findInMail(t, f, "carol@example.com", codeInMail)
	if r := f.do(s.asCarol(call{method: "POST", path: "/email-shares", body: map[string]any{
		"request_id": issued.RequestID, "destination_email": "bob@example.org", "password": "carol-password-MARKED-41ad", "code": code,
	}})); r.status != http.StatusAccepted {
		t.Fatalf("a send = %d %s", r.status, r.body)
	}
	token := findInMail(t, f, "bob@example.org", tokenInMail)
	otp := findInMail(t, f, "bob@example.org", otpInMail)
	var ticket struct {
		Ticket string `json:"ticket"`
	}
	f.must(http.StatusOK, call{method: "POST", path: "/email-shares/receive/claim", body: map[string]any{"token": token, "otp": otp}}).decode(t, &ticket)
	return ticket.Ticket
}

// TestAStalledDownloadEndsItsTransfer: a recipient who stops taking the
// bytes of a package does not hold the download for ever: the transfer
// ends once a write has waited for the stall, as a preview's does, and the
// link is not ended by it.
func TestAStalledDownloadEndsItsTransfer(t *testing.T) {
	t.Parallel()
	const stall = time.Second
	// Far more than the buffers of a connection hold.
	s := newSharingSceneWith(t, func(c *adminapi.Config) { c.PreviewStall = stall }, bytes.Repeat([]byte("0123456789abcdef"), 24<<20/16))
	ticket := s.ticket(t)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.f.URL+adminapi.BasePath+"/email-shares/receive/download",
		strings.NewReader(url.Values{"ticket": {ticket}}.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.f.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	// The body is not read, and not closed until the end.
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	deadline := time.Now().Add(stall + 10*time.Second)
	for !strings.Contains(s.f.logs.String(), "a download of a file sent by email was cut") {
		if time.Now().After(deadline) {
			t.Fatal("the stalled download goes on")
		}
		time.Sleep(50 * time.Millisecond)
	}
	var row map[string]any
	s.f.must(http.StatusOK, s.asCarol(call{method: "GET", path: "/email-shares/" + strings.Split(ticket, ".")[0]})).decode(t, &row)
	if row["status"] != "sent" {
		t.Errorf("after the stalled download the share is %v", row["status"])
	}
}
