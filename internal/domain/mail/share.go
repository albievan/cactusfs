package mail

import (
	"bytes"
	"fmt"
	"html/template"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/share"
)

// The three messages of sending a file by email (PLAN Goal AT, ADR-0051
// item 8): the security code to the sender, then the link and the one-time
// password to the recipient, in two messages so that a message forwarded,
// indexed or scanned for links never carries both. Each is branded - the
// mark inline, the name and tagline as text, the product's version in the
// footer - and has a text part and an HTML part that say the same. Every word
// is fixed here but the sender's user name and address, the file's name and sizes,
// which are validated and escaped, and - in the link's message alone - the
// message the sender wrote (Albie, 2026-12-20): bounded plain text, escaped,
// never made a link here, and shown as a quotation under the sender's name,
// so that it does not read as words of the product's.

// Brand is how the messages name and show the product.
type Brand struct {
	// Product is the product's name, "CactusFS"; Version its version, as
	// buildinfo gives it.
	Product string
	Version string
	// LogoPNG is the mark as a PNG, attached inline.
	LogoPNG []byte
}

// validate checks the brand: short printable names and a PNG.
func (b Brand) validate() error {
	if !printable(b.Product, 32) || !printable(b.Version, 64) {
		return fmt.Errorf("%w: a product and a version are 1 to 64 printable characters", domain.ErrInvalidArgument)
	}
	if len(b.LogoPNG) < 8 || len(b.LogoPNG) > 64<<10 || !bytes.HasPrefix(b.LogoPNG, []byte("\x89PNG\r\n\x1a\n")) {
		return fmt.Errorf("%w: the logo is a PNG of at most 64 KiB", domain.ErrInvalidArgument)
	}
	return nil
}

// printable reports whether s is 1 to n bytes of printable ASCII.
func printable(s string, n int) bool {
	if s == "" || len(s) > n {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// MaxFileNameBytes is the longest file name a message shows.
const MaxFileNameBytes = 255

// validateFileName checks a file's name as a message shows it: 1 to
// MaxFileNameBytes bytes of UTF-8 without a control character, so that it
// can add no line and no header.
func validateFileName(name string) error {
	if name == "" || len(name) > MaxFileNameBytes || !utf8.ValidString(name) {
		return fmt.Errorf("%w: a file name in a message is 1 to %d bytes of UTF-8", domain.ErrInvalidArgument, MaxFileNameBytes)
	}
	for _, r := range name {
		if r < 0x20 || (r >= 0x7f && r < 0xa0) || r == 0x2028 || r == 0x2029 || r == utf8.RuneError {
			return fmt.Errorf("%w: a file name in a message has no control character", domain.ErrInvalidArgument)
		}
	}
	return nil
}

// ShareFacts are what the recipient's messages say of the file.
type ShareFacts struct {
	// Sender is the user name of who sent the file.
	Sender string
	// SenderEmail is the sender's address, shown beside their name in both
	// messages (Albie, 2026-12-21, open question 117) so that the recipient
	// knows who it is from; empty shows the name alone.
	SenderEmail string
	// FileName is the object's name: the last segment of its key.
	FileName string
	// ArchiveName is the package's file name (share.ArchiveFileName).
	ArchiveName string
	// Size is the file's size; ArchiveSize the package's.
	Size        int64
	ArchiveSize int64
	// ExpiresAt is when the link stops working; Life how long it works
	// from the moment the messages are sent.
	ExpiresAt time.Time
	Life      time.Duration
	// Message is what the sender wrote to the recipient, as
	// share.NormaliseMessage returns it; empty when they wrote nothing. The
	// link's message alone shows it.
	Message string
}

func (f ShareFacts) validate() error {
	if err := iam.ValidateName(f.Sender); err != nil {
		return err
	}
	if f.SenderEmail != "" {
		if err := iam.ValidateEmail(f.SenderEmail); err != nil {
			return err
		}
	}
	if err := validateFileName(f.FileName); err != nil {
		return err
	}
	if !strings.HasSuffix(f.ArchiveName, ".zip") || validateFileName(f.ArchiveName) != nil || !printable(f.ArchiveName, MaxFileNameBytes) {
		return fmt.Errorf("%w: the package's name is a portable name ending .zip", domain.ErrInvalidArgument)
	}
	if f.Size < 0 || f.ArchiveSize < 0 {
		return fmt.Errorf("%w: a size is not negative", domain.ErrInvalidArgument)
	}
	if f.Life < share.MinLinkTTL || f.Life > share.MaxLinkTTL || f.ExpiresAt.IsZero() {
		return fmt.Errorf("%w: a link works %s to %s", domain.ErrInvalidArgument, share.MinLinkTTL, share.MaxLinkTTL)
	}
	if normal, err := share.NormaliseMessage(f.Message); err != nil || normal != f.Message {
		return fmt.Errorf("%w: a sender's message is as share.NormaliseMessage writes it", domain.ErrInvalidArgument)
	}
	return nil
}

// Sentences the recipient's messages must say, as Albie asked.
const (
	// SamePasswordSentence says the one password does two things.
	SamePasswordSentence = "Use this same one-time password twice: to authorize the download, and to open (decompress) the ZIP file."
	// ToolsSentence says what opens the package.
	ToolsSentence = "To open the ZIP file you need a tool that reads AES-encrypted ZIP files: 7-Zip on Windows and Linux, " +
		"or Keka or The Unarchiver on macOS. The zip support built into Windows cannot open it."
	// OneDownloadSentence says the link ends.
	OneDownloadSentence = "The link works for one download."
)

// checkEnvelope validates what every message needs: the relay's settings,
// the brand, the recipient and the message ID.
func checkEnvelope(s Settings, b Brand, to, messageID string) error {
	if err := iam.ValidateEmail(s.From); err != nil {
		return err
	}
	if err := iam.ValidateEmail(to); err != nil {
		return err
	}
	if !isHex(messageID) {
		return fmt.Errorf("%w: a message ID is hexadecimal", domain.ErrInvalidArgument)
	}
	return b.validate()
}

// ShareCodeMessage is the message that carries a sender's security code:
// to their own address, for sending fileName, working once for
// share.CodeLife.
func ShareCodeMessage(s Settings, b Brand, user, to, code, fileName, messageID string, now time.Time) (Message, error) {
	if err := checkEnvelope(s, b, to, messageID); err != nil {
		return Message{}, err
	}
	if err := iam.ValidateName(user); err != nil {
		return Message{}, err
	}
	if err := share.ValidateCode(code); err != nil {
		return Message{}, err
	}
	if err := validateFileName(fileName); err != nil {
		return Message{}, err
	}
	minutes := strconv.Itoa(int(share.CodeLife / time.Minute))
	text := []string{
		"Hello " + user + ",",
		"",
		"Your security code to send a file by email is:",
		"",
		"    " + code,
		"",
		"It is for sending " + fileName + ". It works once, within " + minutes + " minutes,",
		"together with your password.",
		"",
		"If you did not ask to send a file, do not give this code to anyone, and change",
		"your password: someone may be signed in as you. " + b.Product + " never asks for",
		"this code by phone or by email.",
	}
	return render(b, branded{
		from: s.From, to: to, subject: "Your " + b.Product + " security code", messageID: messageID, now: now,
	}, text, page{
		Heading: "Your security code",
		Lines: []line{
			{Text: "Hello " + user + ","},
			{Text: "Your security code to send a file by email is:"},
			{Code: code},
			{Text: "It is for sending " + fileName + ". It works once, within " + minutes + " minutes, together with your password."},
			{Text: "If you did not ask to send a file, do not give this code to anyone, and change your password: someone may be signed in as you. " +
				b.Product + " never asks for this code by phone or by email.", Small: true},
		},
	})
}

// ShareLinkMessage is the first message to the recipient: who sent what,
// what they wrote, if anything, and the one-time link to download it. The
// one-time password follows in a message of its own.
func ShareLinkMessage(s Settings, b Brand, to, token string, f ShareFacts, messageID string, now time.Time) (Message, error) {
	if err := checkEnvelope(s, b, to, messageID); err != nil {
		return Message{}, err
	}
	if err := share.ValidateToken(token); err != nil {
		return Message{}, err
	}
	if err := validateConsoleURL(s.ConsoleURL); err != nil {
		return Message{}, err
	}
	if err := f.validate(); err != nil {
		return Message{}, err
	}
	link := strings.TrimRight(s.ConsoleURL, "/") + "/#/receive?token=" + token
	until := untilText(f)
	text := []string{
		f.from() + " sent you a file with " + b.Product + ".",
		"",
	}
	if f.Message != "" {
		text = append(text, messageFrom(f.Sender), "")
		for _, l := range messageLines(f.Message) {
			text = append(text, strings.TrimRight("> "+l, " \t"))
		}
		text = append(text, "")
	}
	text = append(text,
		"File:    "+f.FileName+", "+sizeText(f.Size),
		"Package: "+f.ArchiveName+", "+sizeText(f.ArchiveSize)+", a ZIP file encrypted with AES-256",
		"",
		"Download it here:",
		"",
		link,
		"",
		OneDownloadSentence+" It expires "+until+".",
		"",
		"A one-time password comes in a second email. "+SamePasswordSentence,
		"",
		ToolsSentence,
		"",
		"If you did not expect a file from "+f.from()+", do not open the link.",
	)
	return render(b, branded{
		from: s.From, to: to, subject: f.Sender + " sent you " + f.FileName + " with " + b.Product, messageID: messageID, now: now,
	}, text, page{
		Heading:     f.Sender + " sent you a file",
		MessageFrom: messageFrom(f.Sender),
		Message:     messageLines(f.Message),
		Facts: []fact{
			{"File", f.FileName + ", " + sizeText(f.Size)},
			{"Package", f.ArchiveName + ", " + sizeText(f.ArchiveSize) + ", a ZIP file encrypted with AES-256"},
			{"Expires", until},
		},
		Link:      link,
		LinkLabel: "Download the file",
		Lines: []line{
			{Text: OneDownloadSentence + " It expires " + until + "."},
			{Text: "A one-time password comes in a second email. " + SamePasswordSentence, Strong: true},
			{Text: ToolsSentence},
			{Text: "If you did not expect a file from " + f.from() + ", do not open the link.", Small: true},
		},
	})
}

// SharePasswordMessage is the second message to the recipient: the
// one-time password, which authorizes the download and opens the package.
// It holds no link.
func SharePasswordMessage(s Settings, b Brand, to, otp string, f ShareFacts, messageID string, now time.Time) (Message, error) {
	if err := checkEnvelope(s, b, to, messageID); err != nil {
		return Message{}, err
	}
	if normal, err := share.NormaliseOTP(otp); err != nil || normal != otp {
		return Message{}, fmt.Errorf("%w: a one-time password is written as share.NewOTP writes it", domain.ErrInvalidArgument)
	}
	if err := f.validate(); err != nil {
		return Message{}, err
	}
	until := untilText(f)
	text := []string{
		"Here is the one-time password for the file " + f.FileName + " that " + f.from() + " sent you",
		"with " + b.Product + ":",
		"",
		"    " + otp,
		"",
		SamePasswordSentence,
		"Type it as it is shown, with its dashes, when your ZIP tool asks for the password.",
		"",
		"The download link is in a separate email. " + OneDownloadSentence + " It expires " + until + ".",
		"",
		ToolsSentence,
		"",
		"Keep this password to yourself; anyone who has it and the link can download the file once.",
	}
	return render(b, branded{
		from: s.From, to: to, subject: "Your one-time password for " + f.FileName, messageID: messageID, now: now,
	}, text, page{
		Heading: "Your one-time password",
		Lines: []line{
			{Text: "Here is the one-time password for the file " + f.FileName + " that " + f.from() + " sent you with " + b.Product + ":"},
			{Code: otp},
			{Text: SamePasswordSentence, Strong: true},
			{Text: "Type it as it is shown, with its dashes, when your ZIP tool asks for the password."},
			{Text: "The download link is in a separate email. " + OneDownloadSentence + " It expires " + until + "."},
			{Text: ToolsSentence},
			{Text: "Keep this password to yourself; anyone who has it and the link can download the file once.", Small: true},
		},
	})
}

// from names the sender: their user name, and their address in brackets
// when it is known.
func (f ShareFacts) from() string {
	if f.SenderEmail == "" {
		return f.Sender
	}
	return f.Sender + " (" + f.SenderEmail + ")"
}

// messageFrom introduces what a sender wrote.
func messageFrom(sender string) string { return "Message from " + sender + ":" }

// messageLines is what a sender wrote, line by line; none when they wrote
// nothing.
func messageLines(message string) []string {
	if message == "" {
		return nil
	}
	return strings.Split(message, "\n")
}

// untilText is when a link expires: an absolute time in UTC and how long
// from the messages.
func untilText(f ShareFacts) string {
	minutes := int(f.Life / time.Minute)
	life := strconv.Itoa(minutes) + " minutes"
	if minutes%60 == 0 {
		hours := minutes / 60
		life = strconv.Itoa(hours) + " hours"
		if hours == 1 {
			life = "60 minutes"
		}
	}
	return "at " + f.ExpiresAt.UTC().Format("2006-01-02 15:04") + " UTC, within " + life + " of this email"
}

// sizeText is a size in bytes as people read it: "1.4 MiB (1,468,006
// bytes)".
func sizeText(n int64) string {
	exact := strconv.FormatInt(n, 10)
	for i := len(exact) - 3; i > 0; i -= 3 {
		exact = exact[:i] + "," + exact[i:]
	}
	unit, value := "", float64(n)
	for _, u := range []string{"KiB", "MiB", "GiB", "TiB"} {
		if value < 1024 {
			break
		}
		value, unit = value/1024, u
	}
	if unit == "" {
		if n == 1 {
			return "1 byte"
		}
		return exact + " bytes"
	}
	return strconv.FormatFloat(value, 'f', 1, 64) + " " + unit + " (" + exact + " bytes)"
}

// page is what the HTML of a message shows.
type page struct {
	Product, Version string
	Heading          string
	// Message is the lines of what the sender wrote, MessageFrom the line
	// above them. Each ends in a <br>: not every mail client keeps the line
	// breaks of white-space:pre-wrap.
	MessageFrom     string
	Message         []string
	Facts           []fact
	Link, LinkLabel string
	Lines           []line
}

type fact struct{ Name, Value string }

// line is a paragraph: text, or a code shown large.
type line struct {
	Text          string
	Code          string
	Strong, Small bool
}

// render writes a message with its text and its page.
func render(b Brand, m branded, text []string, p page) (Message, error) {
	p.Product, p.Version = b.Product, b.Version
	html, err := htmlPage(p)
	if err != nil {
		return Message{}, err
	}
	text = append(text, "", "-- ", b.Product+" "+b.Version+" - Secure object storage", "")
	m.text = strings.Join(text, "\n")
	m.html = html
	m.logo = b.LogoPNG
	// A Subject is one header: a name with "=?" is not read as an encoded
	// word, whatever a client does with it.
	m.subject = strings.ReplaceAll(m.subject, "=?", "= ?")
	return m.write()
}

// pageTemplate is the HTML of every message: tables and inline styles,
// as mail clients render them; the colours of CLAUDE.md §2. The only
// image is the mark, by its Content-ID; the only link is a share's.
const pageTemplate = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Heading}}</title>
</head>
<body style="margin:0;padding:0;background:#F4ECDD;">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="background:#F4ECDD;">
<tr><td align="center" style="padding:24px 12px;">
<table role="presentation" width="600" cellpadding="0" cellspacing="0" border="0" style="max-width:600px;width:100%;background:#ffffff;border-radius:12px;overflow:hidden;font-family:Helvetica,Arial,sans-serif;color:#163B2C;">
<tr><td style="background:#1c201d;padding:20px 24px;">
<table role="presentation" cellpadding="0" cellspacing="0" border="0"><tr>
<td style="padding-right:12px;"><img src="cid:mark@cactusfs" width="48" height="48" alt="{{.Product}}" style="display:block;border:0;"></td>
<td><div style="font-size:26px;font-weight:800;line-height:1;color:#9CC9B1;">cactus<span style="color:#77BF89;">FS</span></div>
<div style="font-size:11px;font-weight:700;letter-spacing:2.5px;line-height:1;padding-top:6px;color:#9CC9B1;text-transform:uppercase;">Secure object storage</div></td>
</tr></table>
</td></tr>
<tr><td style="padding:28px 24px 8px 24px;">
<h1 style="margin:0 0 16px 0;font-size:22px;color:#163B2C;">{{.Heading}}</h1>
{{- if .Message}}
<p style="margin:0 0 6px 0;font-size:13px;font-weight:700;color:#2E6B4E;">{{.MessageFrom}}</p>
<p style="margin:0 0 20px 0;padding:4px 0 4px 14px;border-left:4px solid #D9C39A;font-size:15px;line-height:1.5;white-space:pre-wrap;overflow-wrap:anywhere;word-break:break-word;">{{range $i, $l := .Message}}{{if $i}}<br>{{end}}{{$l}}{{end}}</p>
{{- end}}
{{- if .Facts}}
<table role="presentation" cellpadding="0" cellspacing="0" border="0" style="margin:0 0 16px 0;font-size:15px;">
{{- range .Facts}}
<tr><td style="padding:4px 16px 4px 0;color:#2E6B4E;font-weight:700;vertical-align:top;">{{.Name}}</td><td style="padding:4px 0;overflow-wrap:anywhere;word-break:break-word;">{{.Value}}</td></tr>
{{- end}}
</table>
{{- end}}
{{- if .Link}}
<table role="presentation" cellpadding="0" cellspacing="0" border="0" style="margin:8px 0 20px 0;"><tr>
<td style="background:#2E6B4E;border-radius:8px;"><a href="{{.Link}}" style="display:inline-block;padding:12px 24px;color:#ffffff;font-size:16px;font-weight:700;text-decoration:none;">{{.LinkLabel}}</a></td>
</tr></table>
<p style="margin:0 0 16px 0;font-size:12px;color:#555555;word-break:break-all;">{{.Link}}</p>
{{- end}}
{{- range .Lines}}
{{- if .Code}}
<p style="margin:0 0 16px 0;padding:14px 16px;background:#F4ECDD;border:1px solid #D9C39A;border-radius:8px;font-family:Menlo,Consolas,monospace;font-size:24px;font-weight:700;letter-spacing:2px;text-align:center;color:#163B2C;">{{.Code}}</p>
{{- else if .Strong}}
<p style="margin:0 0 16px 0;font-size:15px;line-height:1.5;font-weight:700;color:#163B2C;">{{.Text}}</p>
{{- else if .Small}}
<p style="margin:0 0 16px 0;font-size:13px;line-height:1.5;color:#555555;">{{.Text}}</p>
{{- else}}
<p style="margin:0 0 16px 0;font-size:15px;line-height:1.5;">{{.Text}}</p>
{{- end}}
{{- end}}
</td></tr>
<tr><td style="padding:16px 24px;border-top:1px solid #D9C39A;font-size:12px;color:#555555;">{{.Product}} {{.Version}} &middot; Secure object storage</td></tr>
</table>
</td></tr>
</table>
</body>
</html>
`

// htmlPage renders the page, every value escaped by html/template.
func htmlPage(p page) (string, error) {
	t, err := template.New("page").Parse(pageTemplate)
	if err != nil {
		return "", fmt.Errorf("mail: %w", err)
	}
	var out strings.Builder
	if err := t.Execute(&out, p); err != nil {
		return "", fmt.Errorf("mail: %w", err)
	}
	return out.String(), nil
}
