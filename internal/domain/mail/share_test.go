package mail

import (
	"bytes"
	"embed"
	"encoding/base64"
	"errors"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/share"
)

// goldenMessages are the messages as they are pinned: a change of their
// bytes shows here, and is made on purpose.
//
//go:embed testdata/*.eml
var goldenMessages embed.FS

// logo is a stand-in for the mark: the PNG signature and a few bytes. The
// messages check the signature, not the image.
var logo = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0xab, 0xcd}, 60)...)

var (
	brand   = Brand{Product: "CactusFS", Version: "0.13.0", LogoPNG: logo}
	sentAt  = time.Date(2026, 12, 19, 15, 4, 0, 0, time.UTC)
	token   = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	otp     = "7K2QD-M9X4P-HB6RT-1VZ80"
	shareOf = ShareFacts{
		Sender: "alice", SenderEmail: "alice@example.com", FileName: "Report (final) été.pdf", ArchiveName: "Report_final_t.pdf.zip",
		Size: 1468006, ArchiveSize: 1203004, ExpiresAt: sentAt.Add(time.Hour), Life: time.Hour,
	}
)

// shareMessages builds the three messages as the goldens hold them.
func shareMessages(t testing.TB) map[string]Message {
	t.Helper()
	code, err := ShareCodeMessage(settings, brand, "alice", "alice@example.com", "04718263", shareOf.FileName, "c0de", sentAt)
	if err != nil {
		t.Fatal(err)
	}
	link, err := ShareLinkMessage(settings, brand, "bob@example.org", token, shareOf, "11a7", sentAt)
	if err != nil {
		t.Fatal(err)
	}
	password, err := SharePasswordMessage(settings, brand, "bob@example.org", otp, shareOf, "0b75", sentAt)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]Message{"share-code.eml": code, "share-link.eml": link, "share-password.eml": password}
}

// parsed is a message read back with net/mail and mime/multipart.
type parsed struct {
	header     mail.Header
	subject    string
	text, html string
	image      []byte
	imageID    string
	partCount  int
}

// parse reads a message back as a client would: the headers, the
// multipart/related body, its multipart/alternative and its image.
func parse(t testing.TB, data []byte) parsed {
	t.Helper()
	if bytes.Contains(bytes.ReplaceAll(data, []byte("\r\n"), nil), []byte("\n")) || bytes.Contains(bytes.ReplaceAll(data, []byte("\r\n"), nil), []byte("\r")) {
		t.Fatal("a line of the message does not end in CRLF")
	}
	msg, err := mail.ReadMessage(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	var p parsed
	p.header = msg.Header
	if p.subject, err = new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject")); err != nil {
		t.Fatal(err)
	}
	mediaType, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/related" || params["type"] != "multipart/alternative" {
		t.Fatalf("Content-Type %q: %v", msg.Header.Get("Content-Type"), err)
	}
	related := multipart.NewReader(msg.Body, params["boundary"])
	for {
		part, err := related.NextRawPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		p.partCount++
		inner, innerParams, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
		switch inner {
		case "multipart/alternative":
			alternative := multipart.NewReader(part, innerParams["boundary"])
			for {
				body, err := alternative.NextRawPart()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				p.partCount++
				if body.Header.Get("Content-Transfer-Encoding") != "quoted-printable" {
					t.Fatalf("a body part is %q", body.Header.Get("Content-Transfer-Encoding"))
				}
				decoded, err := io.ReadAll(quotedprintable.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				switch body.Header.Get("Content-Type") {
				case "text/plain; charset=utf-8":
					p.text = string(decoded)
				case "text/html; charset=utf-8":
					p.html = string(decoded)
				default:
					t.Fatalf("a body part of type %q", body.Header.Get("Content-Type"))
				}
			}
		case "image/png":
			raw, err := io.ReadAll(part)
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range strings.Split(strings.TrimSuffix(string(raw), "\r\n"), "\r\n") {
				if len(l) > base64Line {
					t.Fatalf("a line of base64 has %d characters", len(l))
				}
			}
			decoded, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, bytes.NewReader(raw)))
			if err != nil {
				t.Fatal(err)
			}
			p.image, p.imageID = decoded, part.Header.Get("Content-Id")
			if !strings.HasPrefix(part.Header.Get("Content-Disposition"), "inline") {
				t.Fatalf("the image is %q", part.Header.Get("Content-Disposition"))
			}
		default:
			t.Fatalf("a part of type %q", inner)
		}
	}
	return p
}

// TestShareMessagesGolden: the three messages are byte for byte the
// goldens, and read back as a client reads them: one Subject, a text and
// an HTML part, the mark inline by its Content-ID, the sentences Albie
// asked for, the version in the footer.
func TestShareMessagesGolden(t *testing.T) {
	t.Parallel()
	for name, m := range shareMessages(t) {
		golden, err := goldenMessages.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(m.Data, golden) {
			t.Errorf("%s differs from testdata/%s; if the change is meant, the file is now:\n%s", name, name, m.Data)
		}
		p := parse(t, m.Data)
		if p.partCount != 4 || !bytes.Equal(p.image, logo) || p.imageID != markContentID {
			t.Errorf("%s: %d parts, image %d bytes as %q", name, p.partCount, len(p.image), p.imageID)
		}
		if !strings.Contains(p.html, `src="cid:mark@cactusfs"`) {
			t.Errorf("%s: the HTML does not show the mark by its Content-ID", name)
		}
		for _, body := range []string{p.text, p.html} {
			if !strings.Contains(body, "CactusFS 0.13.0") || !strings.Contains(body, "Secure object storage") {
				t.Errorf("%s: a part has no footer with the version", name)
			}
		}
		if len(p.header["Subject"]) != 1 {
			t.Errorf("%s: %d Subject headers", name, len(p.header["Subject"]))
		}
	}

	all := shareMessages(t)
	link, password, code := parse(t, all["share-link.eml"].Data), parse(t, all["share-password.eml"].Data), parse(t, all["share-code.eml"].Data)
	for name, p := range map[string]parsed{"link": link, "password": password} {
		for _, sentence := range []string{SamePasswordSentence, ToolsSentence, OneDownloadSentence} {
			if !strings.Contains(p.text, sentence) || !strings.Contains(strings.ReplaceAll(p.html, "&#39;", "'"), sentence) {
				t.Errorf("the %s message does not say %q in both parts", name, sentence)
			}
		}
		if !strings.Contains(p.text, "at 2026-12-19 16:04 UTC, within 60 minutes") {
			t.Errorf("the %s message does not say when the link expires", name)
		}
	}
	wantLink := "https://console.example.com/#/receive?token=" + token
	if !strings.Contains(link.text, wantLink) || !strings.Contains(link.html, `href="`+wantLink+`"`) {
		t.Error("the link message does not carry the link")
	}
	if strings.Contains(link.text, otp) || strings.Contains(link.html, otp) {
		t.Error("the link message carries the one-time password")
	}
	if !strings.Contains(password.text, "    "+otp) || !strings.Contains(password.html, otp) {
		t.Error("the password message does not carry the one-time password")
	}
	if strings.Contains(password.text, token) || strings.Contains(password.html, "href=") {
		t.Error("the password message carries a link")
	}
	if !strings.Contains(code.text, "    04718263") || !strings.Contains(code.text, "within 10 minutes") || strings.Contains(code.html, "href=") {
		t.Error("the code message does not carry the code alone")
	}
	for name, want := range map[string]string{
		"link":     "alice sent you Report (final) été.pdf with CactusFS",
		"password": "Your one-time password for Report (final) été.pdf",
		"code":     "Your CactusFS security code",
	} {
		got := map[string]parsed{"link": link, "password": password, "code": code}[name].subject
		if got != want {
			t.Errorf("the %s message's subject is %q, want %q", name, got, want)
		}
	}
	if !strings.Contains(link.text, "1.4 MiB (1,468,006 bytes)") || !strings.Contains(link.text, "1.1 MiB (1,203,004 bytes)") {
		t.Errorf("the sizes are not shown:\n%s", link.text)
	}
}

// TestTheSendersAddress: both messages to the recipient name the sender with
// their address (Albie, 2026-12-21, open question 117), in the text and
// the HTML part; without an address, by name alone.
func TestTheSendersAddress(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		email string
		want  string
	}{
		{"with the address", "alice@example.com", "alice (alice@example.com)"},
		{"without one", "", "alice sent you a file"},
		{"of characters HTML escapes", "o'brien&co@example.com", "alice (o'brien&co@example.com)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			facts := shareOf
			facts.SenderEmail = tt.email
			link, err := ShareLinkMessage(settings, brand, "bob@example.org", token, facts, "ab", sentAt)
			if err != nil {
				t.Fatal(err)
			}
			password, err := SharePasswordMessage(settings, brand, "bob@example.org", otp, facts, "ab", sentAt)
			if err != nil {
				t.Fatal(err)
			}
			for name, m := range map[string]Message{"link": link, "password": password} {
				p := parse(t, m.Data)
				if !strings.Contains(p.text, "alice") || !strings.Contains(p.html, "alice") {
					t.Errorf("the %s message does not name the sender", name)
				}
				// The HTML part escapes the address; the text part has it as it is.
				escaped := strings.NewReplacer("&", "&amp;", "'", "&#39;").Replace(tt.want)
				if tt.email != "" && (!strings.Contains(p.text, tt.want) || !strings.Contains(p.html, escaped)) {
					t.Errorf("the %s message does not say %q in its text and %q in its HTML", name, tt.want, escaped)
				}
				if tt.email == "" && (strings.Contains(p.text, "(") && strings.Contains(p.text, "@example.com)")) {
					t.Errorf("the %s message shows an address it was not given", name)
				}
			}
			if tt.email == "" && !strings.Contains(parse(t, link.Data).text, tt.want) {
				t.Errorf("the link message does not say %q", tt.want)
			}
		})
	}
}

// TestTheSendersMessage: what the sender wrote is in both parts of the
// link's message, quoted under their name, escaped and never made a link;
// the one-time password's message does not carry it, and no message has a
// quotation when they wrote nothing.
func TestTheSendersMessage(t *testing.T) {
	t.Parallel()
	facts := shareOf
	facts.Message = "Hi Bob,\n\nthe <b>report</b> & more: https://example.net/x\n--=_cactusfs_alternative_11a7\n.\nDownload it here:"
	m, err := ShareLinkMessage(settings, brand, "bob@example.org", token, facts, "11a7", sentAt)
	if err != nil {
		t.Fatal(err)
	}
	p := parse(t, m.Data)
	quoted := "Message from alice:\n\n> Hi Bob,\n>\n> the <b>report</b> & more: https://example.net/x\n" +
		"> --=_cactusfs_alternative_11a7\n> .\n> Download it here:\n\nFile:"
	if !strings.Contains(strings.ReplaceAll(p.text, "\r\n", "\n"), quoted) {
		t.Errorf("the text does not quote the message:\n%s", p.text)
	}
	if !strings.Contains(p.html, "Message from alice:") || !strings.Contains(p.html, "Hi Bob,<br><br>the &lt;b&gt;") ||
		!strings.Contains(p.html, "the &lt;b&gt;report&lt;/b&gt; &amp; more: https://example.net/x") {
		t.Errorf("the HTML does not show the message escaped:\n%s", p.html)
	}
	if p.partCount != 4 || strings.Count(p.html, "href=") != 1 {
		t.Errorf("%d parts and %d links", p.partCount, strings.Count(p.html, "href="))
	}
	second, err := SharePasswordMessage(settings, brand, "bob@example.org", otp, facts, "0b75", sentAt)
	if err != nil {
		t.Fatal(err)
	}
	if got := parse(t, second.Data); strings.Contains(got.text, "Hi Bob") || strings.Contains(got.html, "Hi Bob") {
		t.Error("the one-time password's message carries the sender's message")
	}
	for name, m := range shareMessages(t) {
		if got := parse(t, m.Data); strings.Contains(got.text, "Message from") || strings.Contains(got.html, "Message from") {
			t.Errorf("%s introduces a message when there is none", name)
		}
	}
}

// TestNoRemoteResources: the HTML of a message names no address but the
// mark's Content-ID and a share's link - no remote image, style sheet,
// font or script.
func TestNoRemoteResources(t *testing.T) {
	t.Parallel()
	attribute := regexp.MustCompile(`(?i)\b(src|href|background|srcset|action|poster)\s*=\s*"([^"]*)"`)
	for name, m := range shareMessages(t) {
		p := parse(t, m.Data)
		for _, match := range attribute.FindAllStringSubmatch(p.html, -1) {
			value := match[2]
			if value != markSource && value != "https://console.example.com/#/receive?token="+token {
				t.Errorf("%s: %s=%q", name, match[1], value)
			}
		}
		lower := strings.ToLower(p.html)
		for _, banned := range []string{"<script", "<link", "@import", "url(", "<iframe", "<object", "<embed", "<form"} {
			if strings.Contains(lower, banned) {
				t.Errorf("%s: the HTML holds %q", name, banned)
			}
		}
	}
}

// TestShareMessagesRefuse: every value that is not fixed is validated.
func TestShareMessagesRefuse(t *testing.T) {
	t.Parallel()
	with := func(f func(*ShareFacts)) ShareFacts {
		facts := shareOf
		f(&facts)
		return facts
	}
	noLogo, noVersion, newline := brand, brand, brand
	noLogo.LogoPNG = []byte("GIF89a")
	noVersion.Version = ""
	newline.Version = "1.0\r\nBcc: x@y.z"
	badFrom := settings
	badFrom.From = "x"
	badConsole := settings
	badConsole.ConsoleURL = "http://console.example.com"
	for name, call := range map[string]func() error{
		"a code that is not 8 digits": func() error {
			_, err := ShareCodeMessage(settings, brand, "alice", "a@example.com", "1234", "a.txt", "ab", sentAt)
			return err
		},
		"a user that is no name": func() error {
			_, err := ShareCodeMessage(settings, brand, "a\r\nb", "a@example.com", "12345678", "a.txt", "ab", sentAt)
			return err
		},
		"a file name with a newline": func() error {
			_, err := ShareCodeMessage(settings, brand, "alice", "a@example.com", "12345678", "a\r\nBcc: x@y.z", "ab", sentAt)
			return err
		},
		"a recipient that is no address": func() error {
			_, err := ShareLinkMessage(settings, brand, "bob@example.org>\r\nBcc: <x@y.z", token, shareOf, "ab", sentAt)
			return err
		},
		"a token that is not hexadecimal": func() error {
			_, err := ShareLinkMessage(settings, brand, "bob@example.org", "nothex", shareOf, "ab", sentAt)
			return err
		},
		"a console in the clear": func() error {
			_, err := ShareLinkMessage(badConsole, brand, "bob@example.org", token, shareOf, "ab", sentAt)
			return err
		},
		"a sender address that is no address": func() error {
			_, err := ShareLinkMessage(badFrom, brand, "bob@example.org", token, shareOf, "ab", sentAt)
			return err
		},
		"a message ID that is not hexadecimal": func() error {
			_, err := ShareLinkMessage(settings, brand, "bob@example.org", token, shareOf, "x y", sentAt)
			return err
		},
		"a password not as written": func() error {
			_, err := SharePasswordMessage(settings, brand, "bob@example.org", "7k2qd-m9x4p-hb6rt-1vz80", shareOf, "ab", sentAt)
			return err
		},
		"a logo that is no PNG": func() error {
			_, err := SharePasswordMessage(settings, noLogo, "bob@example.org", otp, shareOf, "ab", sentAt)
			return err
		},
		"no version": func() error {
			_, err := SharePasswordMessage(settings, noVersion, "bob@example.org", otp, shareOf, "ab", sentAt)
			return err
		},
		"a version with a header": func() error {
			_, err := SharePasswordMessage(settings, newline, "bob@example.org", otp, shareOf, "ab", sentAt)
			return err
		},
		"a sender's address that is no address": func() error {
			_, err := ShareLinkMessage(settings, brand, "bob@example.org", token, with(func(f *ShareFacts) { f.SenderEmail = "a@b>\r\nBcc: c@d.e" }), "ab", sentAt)
			return err
		},
		"a sender that is no name": func() error {
			_, err := SharePasswordMessage(settings, brand, "bob@example.org", otp, with(func(f *ShareFacts) { f.Sender = "a b" }), "ab", sentAt)
			return err
		},
		"a file name of a control": func() error {
			_, err := SharePasswordMessage(settings, brand, "bob@example.org", otp, with(func(f *ShareFacts) { f.FileName = "a\u0085b" }), "ab", sentAt)
			return err
		},
		"a file name not UTF-8": func() error {
			_, err := SharePasswordMessage(settings, brand, "bob@example.org", otp, with(func(f *ShareFacts) { f.FileName = "a\xffb" }), "ab", sentAt)
			return err
		},
		"a package not a zip": func() error {
			_, err := SharePasswordMessage(settings, brand, "bob@example.org", otp, with(func(f *ShareFacts) { f.ArchiveName = "a.exe" }), "ab", sentAt)
			return err
		},
		"a package name not ASCII": func() error {
			_, err := SharePasswordMessage(settings, brand, "bob@example.org", otp, with(func(f *ShareFacts) { f.ArchiveName = "é.zip" }), "ab", sentAt)
			return err
		},
		"a negative size": func() error {
			_, err := SharePasswordMessage(settings, brand, "bob@example.org", otp, with(func(f *ShareFacts) { f.Size = -1 }), "ab", sentAt)
			return err
		},
		"a message not as normalised": func() error {
			_, err := ShareLinkMessage(settings, brand, "bob@example.org", token, with(func(f *ShareFacts) { f.Message = "a\r\nb" }), "ab", sentAt)
			return err
		},
		"a message with a control": func() error {
			_, err := ShareLinkMessage(settings, brand, "bob@example.org", token, with(func(f *ShareFacts) { f.Message = "a\x1bb" }), "ab", sentAt)
			return err
		},
		"a link of two days": func() error {
			_, err := SharePasswordMessage(settings, brand, "bob@example.org", otp, with(func(f *ShareFacts) { f.Life = 48 * time.Hour }), "ab", sentAt)
			return err
		},
	} {
		if err := call(); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("%s: %v, want invalid", name, err)
		}
	}
}

// TestSizesAndTimes: sizes and a link's life as the messages write them.
func TestSizesAndTimes(t *testing.T) {
	t.Parallel()
	for n, want := range map[int64]string{
		0: "0 bytes", 1: "1 byte", 1023: "1,023 bytes", 1024: "1.0 KiB (1,024 bytes)",
		5 << 30: "5.0 GiB (5,368,709,120 bytes)", 3 << 40: "3.0 TiB (3,298,534,883,328 bytes)",
	} {
		if got := sizeText(n); got != want {
			t.Errorf("sizeText(%d) = %q, want %q", n, got, want)
		}
	}
	for life, want := range map[time.Duration]string{
		5 * time.Minute: "within 5 minutes", time.Hour: "within 60 minutes", 90 * time.Minute: "within 90 minutes",
		24 * time.Hour: "within 24 hours",
	} {
		if got := untilText(ShareFacts{ExpiresAt: sentAt, Life: life}); !strings.Contains(got, want) {
			t.Errorf("untilText(%s) = %q", life, got)
		}
	}
}

// FuzzShareMessageHeaders: whatever the file's name, a message has the
// headers it is built with and no other, one Subject that reads back as
// written, the parts it is built with, and the name escaped in its HTML.
func FuzzShareMessageHeaders(f *testing.F) {
	for _, name := range []string{
		"report.pdf", "a\r\nBcc: x@y.z", "<script>alert(1)</script>", "=?utf-8?q?x?=", "--=_cactusfs_alternative_ab",
		"é", strings.Repeat("x", 300), "\"quoted\" & 'single'", "a b",
	} {
		f.Add(name, "alice")
	}
	// The longest names there are: a user name of 64 and a file name of
	// 254 bytes that are none of them ASCII.
	f.Add(strings.Repeat("é", 127), strings.Repeat("u", 64))
	f.Fuzz(func(t *testing.T, fileName, sender string) {
		facts := shareOf
		facts.FileName, facts.Sender = fileName, sender
		m, err := ShareLinkMessage(settings, brand, "bob@example.org", token, facts, "ab", sentAt)
		if err != nil {
			if !errors.Is(err, domain.ErrInvalidArgument) {
				t.Fatalf("a refusal that is not invalid: %v", err)
			}
			return
		}
		p := parse(t, m.Data)
		want := []string{"Content-Type", "Date", "From", "Message-Id", "Mime-Version", "Subject", "To"}
		for key, values := range p.header {
			if len(values) != 1 {
				t.Fatalf("%d %s headers", len(values), key)
			}
		}
		if got := slices.Sorted(maps.Keys(p.header)); !slices.Equal(got, want) {
			t.Fatalf("headers %v, want %v", got, want)
		}
		for _, line := range strings.Split(string(m.Data), "\r\n") {
			if len(line) > 998 {
				t.Fatalf("a line of %d octets: %.60q", len(line), line)
			}
		}
		wantSubject := strings.ReplaceAll(sender+" sent you "+fileName+" with CactusFS", "=?", "= ?")
		if p.subject != wantSubject {
			t.Fatalf("the subject reads %q, want %q", p.subject, wantSubject)
		}
		if p.partCount != 4 || !bytes.Equal(p.image, logo) {
			t.Fatalf("%d parts", p.partCount)
		}
		if !strings.Contains(p.text, fileName) {
			t.Fatal("the text does not name the file")
		}
		// Escaped, a name adds no tag: the HTML has as many '<' as the
		// message of a plain name.
		plain := facts
		plain.FileName = "x"
		base, err := ShareLinkMessage(settings, brand, "bob@example.org", token, plain, "ab", sentAt)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := strings.Count(p.html, "<"), strings.Count(parse(t, base.Data).html, "<"); got != want {
			t.Fatalf("the HTML has %d '<', the message of a plain name %d", got, want)
		}
	})
}

// FuzzSendersMessage: whatever the sender writes, the link's message has
// the headers and the parts it is built with, and the text escaped in its
// HTML.
func FuzzSendersMessage(f *testing.F) {
	for _, message := range []string{
		"Hello", "a\nBcc: x@y.z\n\nb", "<script>alert(1)</script>", "{{.Link}}", "\n.\n", "--=_cactusfs_related_ab--", strings.Repeat("é", 1000),
	} {
		f.Add(message)
	}
	plain := shareOf
	plain.Message = "x"
	base, err := ShareLinkMessage(settings, brand, "bob@example.org", token, plain, "ab", sentAt)
	if err != nil {
		f.Fatal(err)
	}
	tags := strings.Count(parse(f, base.Data).html, "<")
	f.Fuzz(func(t *testing.T, message string) {
		normal, err := share.NormaliseMessage(message)
		if err != nil || normal == "" {
			return
		}
		facts := shareOf
		facts.Message = normal
		m, err := ShareLinkMessage(settings, brand, "bob@example.org", token, facts, "ab", sentAt)
		if err != nil {
			t.Fatal(err)
		}
		p := parse(t, m.Data)
		if len(p.header) != 7 || p.partCount != 4 || !bytes.Equal(p.image, logo) {
			t.Fatalf("%d headers and %d parts", len(p.header), p.partCount)
		}
		// A line break is a <br>, and nothing else of it is a tag.
		if got, want := strings.Count(p.html, "<"), tags+strings.Count(normal, "\n"); got != want {
			t.Fatalf("the HTML has %d '<', want %d", got, want)
		}
	})
}

// TestALongSubjectIsFolded: the Subject of the longest names is folded
// into encoded-words of a line each - a line is at most "Subject: " and one
// encoded-word of 75 characters, far within RFC 5322's 998 octets - and
// reads back whole.
func TestALongSubjectIsFolded(t *testing.T) {
	t.Parallel()
	facts := shareOf
	facts.FileName, facts.Sender = strings.Repeat("é", 127), strings.Repeat("u", 64)
	m, err := ShareLinkMessage(settings, brand, "bob@example.org", token, facts, "ab", sentAt)
	if err != nil {
		t.Fatal(err)
	}
	head, _, _ := strings.Cut(string(m.Data), "\r\n\r\n")
	subject := 0
	for _, line := range strings.Split(head, "\r\n") {
		if strings.HasPrefix(line, "Subject: ") || subject > 0 && strings.HasPrefix(line, " ") {
			subject++
			if len(line) > len("Subject: ")+75 {
				t.Errorf("a line of the Subject of %d octets: %q", len(line), line)
			}
		} else if subject > 0 {
			break
		}
	}
	if subject < 2 {
		t.Errorf("the Subject is %d lines, not folded", subject)
	}
	if got := parse(t, m.Data).subject; got != facts.Sender+" sent you "+facts.FileName+" with CactusFS" {
		t.Errorf("the Subject reads %q", got)
	}
}
