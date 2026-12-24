package preview_test

import (
	"bytes"
	"testing"

	"github.com/albievan/cactusfs/internal/domain/preview"
)

func TestSignature(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		head []byte
		want preview.Kind
	}{
		{"png", []byte("\x89PNG\r\n\x1a\n"), preview.KindPNG},
		{"jpeg", []byte("\xFF\xD8\xFF\xE0"), preview.KindJPEG},
		{"gif", []byte("GIF87a"), preview.KindGIF},
		{"webp", []byte("RIFF\x00\x00\x00\x00WEBP"), preview.KindWebP},
		{"pdf", []byte("%PDF-1.7"), preview.KindPDF},
		{"zip", []byte("PK\x03\x04"), ""},
		{"text", []byte("hello"), ""},
		{"none", nil, ""},
		// What lies past HeadSize is not looked at.
		{"past the head", append(bytes.Repeat([]byte{0}, preview.HeadSize), "%PDF-"...), ""},
	}
	for _, tt := range tests {
		if got := preview.Signature(tt.head); got != tt.want {
			t.Errorf("%s: Signature = %q, want %q", tt.name, got, tt.want)
		}
	}
}
