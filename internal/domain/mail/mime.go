package mail

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/textproto"
	"strings"
	"time"
)

// A branded message (PLAN AT.4, ADR-0051 item 8) is written from the
// standard library alone:
//
//	multipart/related
//	├── multipart/alternative
//	│   ├── text/plain; charset=utf-8   (quoted-printable)
//	│   └── text/html; charset=utf-8    (quoted-printable)
//	└── image/png, Content-ID <mark@cactusfs>, inline (base64, lines of 76)
//
// The logo is a part of the message, named by its Content-ID, and the HTML
// shows it by "cid:"; nothing in a message is fetched from elsewhere. The
// boundaries hold "=_", which neither quoted-printable nor base64 ever
// writes, so no text a user chose can end a part.

// markContentID is the Content-ID of the logo, and markSource the address
// the HTML shows it by.
const (
	markContentID = "<mark@cactusfs>"
	markSource    = "cid:mark@cactusfs"
)

// base64Line is the length of a line of base64 (RFC 2045, 6.8).
const base64Line = 76

// branded is a message before it is written: its envelope, its headers'
// values and its two bodies.
type branded struct {
	from, to, subject, messageID string
	now                          time.Time
	text, html                   string
	logo                         []byte
}

// write returns the message as RFC 5322 and RFC 2046 write it, lines
// ending in CRLF.
func (m branded) write() (Message, error) {
	_, host, _ := strings.Cut(m.from, "@")
	related := "=_cactusfs_related_" + m.messageID
	alternative := "=_cactusfs_alternative_" + m.messageID

	var body bytes.Buffer
	outer := multipart.NewWriter(&body)
	if err := outer.SetBoundary(related); err != nil {
		return Message{}, fmt.Errorf("mail: %w", err)
	}
	inner, err := outer.CreatePart(textproto.MIMEHeader{
		"Content-Type": {mime.FormatMediaType("multipart/alternative", map[string]string{"boundary": alternative})},
	})
	if err != nil {
		return Message{}, fmt.Errorf("mail: %w", err)
	}
	parts := multipart.NewWriter(inner)
	if err := parts.SetBoundary(alternative); err != nil {
		return Message{}, fmt.Errorf("mail: %w", err)
	}
	for _, part := range []struct{ mediaType, content string }{
		{"text/plain", m.text},
		{"text/html", m.html},
	} {
		w, err := parts.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {mime.FormatMediaType(part.mediaType, map[string]string{"charset": "utf-8"})},
			"Content-Transfer-Encoding": {"quoted-printable"},
		})
		if err != nil {
			return Message{}, fmt.Errorf("mail: %w", err)
		}
		qp := quotedprintable.NewWriter(w)
		if _, err := qp.Write([]byte(part.content)); err != nil {
			return Message{}, fmt.Errorf("mail: %w", err)
		}
		if err := qp.Close(); err != nil {
			return Message{}, fmt.Errorf("mail: %w", err)
		}
	}
	if err := parts.Close(); err != nil {
		return Message{}, fmt.Errorf("mail: %w", err)
	}
	image, err := outer.CreatePart(textproto.MIMEHeader{
		"Content-Type":              {"image/png"},
		"Content-Transfer-Encoding": {"base64"},
		"Content-Id":                {markContentID},
		"Content-Disposition":       {mime.FormatMediaType("inline", map[string]string{"filename": "cactusfs.png"})},
	})
	if err != nil {
		return Message{}, fmt.Errorf("mail: %w", err)
	}
	if _, err := image.Write(base64Lines(m.logo)); err != nil {
		return Message{}, fmt.Errorf("mail: %w", err)
	}
	if err := outer.Close(); err != nil {
		return Message{}, fmt.Errorf("mail: %w", err)
	}

	headers := []string{
		"From: CactusFS <" + m.from + ">",
		"To: <" + m.to + ">",
		"Subject: " + foldEncodedWords(mime.QEncoding.Encode("utf-8", m.subject)),
		"Date: " + m.now.UTC().Format(time.RFC1123Z),
		"Message-ID: <" + m.messageID + "@" + host + ">",
		"MIME-Version: 1.0",
		"Content-Type: " + mime.FormatMediaType("multipart/related", map[string]string{
			"boundary": related, "type": "multipart/alternative",
		}),
		"",
		"",
	}
	data := append([]byte(strings.Join(headers, "\r\n")), body.Bytes()...)
	return Message{From: m.from, To: m.to, Data: data}, nil
}

// foldEncodedWords folds a header value of RFC 2047 encoded-words, each at
// most 75 characters and joined by spaces, into one line for each word
// (RFC 5322 folding), so that no line of the header is longer than RFC
// 5322's 998 octets, however long the name it carries. The white space
// between two encoded-words is not part of the text.
func foldEncodedWords(value string) string {
	return strings.ReplaceAll(value, "?= =?", "?=\r\n =?")
}

// base64Lines is data in base64, in lines of base64Line ending in CRLF.
func base64Lines(data []byte) []byte {
	encoded := base64.StdEncoding.EncodeToString(data)
	var out bytes.Buffer
	for len(encoded) > 0 {
		n := min(len(encoded), base64Line)
		out.WriteString(encoded[:n])
		out.WriteString("\r\n")
		encoded = encoded[n:]
	}
	return out.Bytes()
}
