package share

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/albievan/cactusfs/internal/domain"
)

// MaxMessageCharacters is the longest message a sender may write to the
// recipient of a file, in characters (Unicode code points).
const MaxMessageCharacters = 1000

// lineBreaks are the ways of writing the end of a line that a message may
// come with; each is kept as a line feed.
var lineBreaks = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\u2028", "\n", "\u2029", "\n")

// NormaliseMessage returns a sender's message to the recipient as it is
// mailed: its lines ended by a line feed and the white space around it
// gone. An empty message is none. It is plain text of at most
// MaxMessageCharacters characters of UTF-8, with no control character but
// the line feed and the tab. The characters that override or isolate the
// direction of text are taken out, not refused: they can make text read as
// something it does not say, and come unseen with text that is pasted.
func NormaliseMessage(message string) (string, error) {
	if !utf8.ValidString(message) {
		return "", fmt.Errorf("%w: a message is UTF-8 text", domain.ErrInvalidArgument)
	}
	message = strings.TrimSpace(strings.Map(withoutDirection, lineBreaks.Replace(message)))
	if utf8.RuneCountInString(message) > MaxMessageCharacters {
		return "", fmt.Errorf("%w: a message is at most %d characters", domain.ErrInvalidArgument, MaxMessageCharacters)
	}
	for _, r := range message {
		if r == '\n' || r == '\t' {
			continue
		}
		if unicode.IsControl(r) {
			return "", fmt.Errorf("%w: a message has no control character but line breaks and tabs", domain.ErrInvalidArgument)
		}
	}
	return message, nil
}

// withoutDirection drops, for strings.Map, the characters that embed,
// override or isolate the direction of text (U+202A to U+202E, U+2066 to
// U+2069).
func withoutDirection(r rune) rune {
	if (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) {
		return -1
	}
	return r
}
