package brand

import (
	"bytes"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

// TestTheMarkIsTheCommittedRendering: the embedded mark is the PNG `make
// brand-png` wrote to docs/brand, a 96 x 96 image with a transparent
// corner (the ground's rounded square) and the ground's colour inside.
func TestTheMarkIsTheCommittedRendering(t *testing.T) {
	t.Parallel()
	master, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "docs", "brand", "cactusfs-mail-mark.png"))
	if err != nil {
		t.Fatal(err)
	}
	mark := MarkPNG()
	if !bytes.Equal(mark, master) {
		t.Fatal("internal/adapters/mail/brand/mark.png differs from docs/brand/cactusfs-mail-mark.png: run make brand-png")
	}
	img, err := png.Decode(bytes.NewReader(mark))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 96 || b.Dy() != 96 {
		t.Fatalf("the mark is %v, want 96 x 96", b)
	}
	if _, _, _, a := img.At(0, 0).RGBA(); a != 0 {
		t.Error("the corner of the mark is not transparent")
	}
	// Inside the ground, clear of the strokes: #1c201d.
	if r, g, b, a := img.At(8, 48).RGBA(); r>>8 != 0x1c || g>>8 != 0x20 || b>>8 != 0x1d || a>>8 != 0xff {
		t.Errorf("the ground is %02x%02x%02x/%02x, want 1c201d/ff", r>>8, g>>8, b>>8, a>>8)
	}
	mark[0] ^= 0xff
	if MarkPNG()[0] == mark[0] {
		t.Error("MarkPNG returns the slice it keeps")
	}
}
