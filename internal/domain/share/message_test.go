package share_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/share"
)

// TestNormaliseMessage: a message is bounded plain text, its line breaks
// made one kind.
func TestNormaliseMessage(t *testing.T) {
	t.Parallel()
	longest := strings.Repeat("é", share.MaxMessageCharacters)
	for name, c := range map[string]struct {
		in, want string
		refused  bool
	}{
		"none":                         {in: "", want: ""},
		"white space alone":            {in: " \r\n\t ", want: ""},
		"one line":                     {in: " Hello Bob ", want: "Hello Bob"},
		"every kind of line break":     {in: "a\r\nb\rc\u2028d\u2029e\n\nf", want: "a\nb\nc\nd\ne\n\nf"},
		"a tab and other scripts":      {in: "a\tb \u0645\u0631\u062d\u0628\u0627 \U0001f600", want: "a\tb \u0645\u0631\u062d\u0628\u0627 \U0001f600"},
		"markup is text":               {in: "<b>x</b>", want: "<b>x</b>"},
		"the longest, in characters":   {in: longest, want: longest},
		"one character too many":       {in: longest + "x", refused: true},
		"not UTF-8":                    {in: "a\xffb", refused: true},
		"a NUL":                        {in: "a\x00b", refused: true},
		"an escape":                    {in: "a\x1b[31mb", refused: true},
		"a C1 control":                 {in: "a\u0085b", refused: true},
		"an override of the direction": {in: "a\u202eb", want: "ab"},
		"an isolate of the direction":  {in: "\u2066 a \u2069", want: "a"},
	} {
		got, err := share.NormaliseMessage(c.in)
		if c.refused != errors.Is(err, domain.ErrInvalidArgument) || (!c.refused && err != nil) || got != c.want {
			t.Errorf("%s: %q, %v, want %q, refused %t", name, got, err, c.want, c.refused)
		}
	}
}
