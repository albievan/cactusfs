package preview_test

import (
	"encoding/binary"
	"errors"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/preview"
	"github.com/albievan/cactusfs/internal/domain/preview/previewtest"
)

// TestImageBoundsOfTheNewKinds: the sizes the headers of BMP, ICO, AVIF,
// HEIC and TIFF say (ADR-0028 amended 2026-12-24, ADR-0055), and what is
// refused of them.
func TestImageBoundsOfTheNewKinds(t *testing.T) {
	t.Parallel()
	icon := func(images ...previewtest.ICOImage) []byte { return previewtest.ICO(images...) }
	bitmap := func(w, h byte) previewtest.ICOImage {
		return previewtest.ICOImage{Width: w, Height: h, Data: previewtest.ICOBitmap(uint32(w), uint32(h))}
	}
	tests := []struct {
		name string
		kind preview.Kind
		head []byte
		want preview.Bounds
		err  error
	}{
		{"bmp", preview.KindBMP, previewtest.BMPHeader(640, 480, false), preview.Bounds{Width: 640, Height: 480}, nil},
		{"bmp top-down", preview.KindBMP, previewtest.BMPHeader(640, 480, true), preview.Bounds{Width: 640, Height: 480}, nil},
		{"bmp at the bounds", preview.KindBMP, previewtest.BMPHeader(16384, 2441, false), preview.Bounds{Width: 16384, Height: 2441}, nil},
		{"bmp one past a side", preview.KindBMP, previewtest.BMPHeader(16385, 1, false), preview.Bounds{}, domain.ErrPreviewTooLarge},
		{"bmp of 65 535 × 65 535", preview.KindBMP, previewtest.BMPHeader(65535, 65535, true), preview.Bounds{}, domain.ErrPreviewTooLarge},
		{"bmp of the most negative height", preview.KindBMP, previewtest.BMPHeader(1, 0x8000_0000, false), preview.Bounds{}, domain.ErrPreviewTooLarge},
		{"bmp of a negative width", preview.KindBMP, previewtest.BMPHeader(0xFFFF_FFF0, 10, false), preview.Bounds{}, domain.ErrNotPreviewable},
		{"bmp of no height", preview.KindBMP, previewtest.BMPHeader(10, 0, false), preview.Bounds{}, domain.ErrNotPreviewable},
		{"bmp cut in its header", preview.KindBMP, previewtest.BMPHeader(10, 10, false)[:20], preview.Bounds{}, domain.ErrNotPreviewable},
		{"bmp core header", preview.KindBMP, append([]byte("BM\x1a\x00\x00\x00\x00\x00\x00\x00\x1a\x00\x00\x00\x0c\x00\x00\x00"), 0x20, 0x00, 0x10, 0x00), preview.Bounds{Width: 32, Height: 16}, nil},

		{"ico of one bitmap", preview.KindICO, icon(bitmap(16, 16)), preview.Bounds{Width: 16, Height: 16}, nil},
		{"ico, the largest of three", preview.KindICO, icon(bitmap(16, 16), previewtest.ICOImage{Data: pngHead(256, 256)}, bitmap(32, 32)), preview.Bounds{Width: 256, Height: 256}, nil},
		{"ico whose png claims 65 535 × 65 535", preview.KindICO, icon(bitmap(16, 16), previewtest.ICOImage{Width: 16, Height: 16, Data: pngHead(65535, 65535)}), preview.Bounds{}, domain.ErrPreviewTooLarge},
		{"ico whose bitmap claims 20 000 × 20 000", preview.KindICO, icon(previewtest.ICOImage{Data: previewtest.ICOBitmap(20000, 20000)}), preview.Bounds{}, domain.ErrPreviewTooLarge},
		{"ico whose image is no image", preview.KindICO, icon(previewtest.ICOImage{Data: []byte("<svg onload=alert(1)>")}), preview.Bounds{}, domain.ErrNotPreviewable},
		{"ico whose directory runs past the end", preview.KindICO, append([]byte{0, 0, 1, 0, 0xFF, 0xFF, 16, 16, 0, 0, 1, 0, 32, 0}, make([]byte, 8)...), preview.Bounds{}, domain.ErrNotPreviewable},
		{"ico whose image lies past the end", preview.KindICO, icon(bitmap(16, 16))[:22], preview.Bounds{}, domain.ErrNotPreviewable},

		{"avif", preview.KindAVIF, previewtest.AVIFHeader(1920, 1080), preview.Bounds{Width: 1920, Height: 1080}, nil},
		{"avif grid and tiles: the largest of each side", preview.KindAVIF, previewtest.ISOImage([]string{"avif"}, "av01", [2]uint32{4000, 3000}, [2]uint32{512, 512}), preview.Bounds{Width: 4000, Height: 3000}, nil},
		{"avif of a small canvas and a huge tile", preview.KindAVIF, previewtest.ISOImage([]string{"avif"}, "av01", [2]uint32{10, 10}, [2]uint32{100000, 10}), preview.Bounds{}, domain.ErrPreviewTooLarge},
		{"avif claiming 100 000 × 100 000", preview.KindAVIF, previewtest.AVIFHeader(100000, 100000), preview.Bounds{}, domain.ErrPreviewTooLarge},
		{"avif of no size", preview.KindAVIF, previewtest.ISOImage([]string{"avif"}, "av01"), preview.Bounds{}, domain.ErrNotPreviewable},
		{"avif of a size 0", preview.KindAVIF, previewtest.AVIFHeader(0, 10), preview.Bounds{}, domain.ErrNotPreviewable},
		{"avif read as heic", preview.KindHEIC, previewtest.AVIFHeader(10, 10), preview.Bounds{}, domain.ErrNotPreviewable},
		{"heic", preview.KindHEIC, previewtest.HEICHeader(4032, 3024), preview.Bounds{Width: 4032, Height: 3024}, nil},
		{"heic of 41 megapixels", preview.KindHEIC, previewtest.HEICHeader(8000, 5125), preview.Bounds{}, domain.ErrPreviewTooLarge},

		{"tiff", preview.KindTIFF, previewtest.TIFFHeader(false, 3000, 2000, 1, 0), preview.Bounds{Width: 3000, Height: 2000}, nil},
		{"tiff big-endian, lzw", preview.KindTIFF, previewtest.TIFFHeader(true, 100, 50, 5, 0), preview.Bounds{Width: 100, Height: 50}, nil},
		{"tiff at 25 megapixels, grey, in strips of 16 rows", preview.KindTIFF, tiffOf(5000, 5000, 8, 1, 16, 0, 0), preview.Bounds{Width: 5000, Height: 5000}, nil},
		{"tiff at 25 megapixels in one strip: its block alone would take 760 MiB", preview.KindTIFF, previewtest.TIFFHeader(false, 5000, 5000, 8, 0), preview.Bounds{}, domain.ErrPreviewTooLarge},
		{"tiff of 16-bit colour at 25 megapixels, in strips", preview.KindTIFF, tiffOf(5000, 5000, 16, 4, 1, 0, 0), preview.Bounds{}, domain.ErrPreviewTooLarge},
		{"tiff of 8-bit colour at 25 megapixels, in strips", preview.KindTIFF, tiffOf(5000, 5000, 8, 3, 16, 0, 0), preview.Bounds{Width: 5000, Height: 5000}, nil},
		{"tiff of 16-bit colour at 6 megapixels, in strips", preview.KindTIFF, tiffOf(3000, 2000, 16, 4, 1, 0, 0), preview.Bounds{Width: 3000, Height: 2000}, nil},
		{"tiff of 8-bit colour, in tiles of 256", preview.KindTIFF, tiffOf(4000, 3000, 8, 3, 0, 256, 256), preview.Bounds{Width: 4000, Height: 3000}, nil},
		{"tiff in tiles of 8 × 8", preview.KindTIFF, tiffOf(1000, 1000, 8, 1, 0, 8, 8), preview.Bounds{}, domain.ErrNotPreviewable},
		{"tiff in tiles of 64 × 63", preview.KindTIFF, tiffOf(1000, 1000, 8, 1, 0, 64, 63), preview.Bounds{}, domain.ErrNotPreviewable},
		{"tiff of 5 samples", preview.KindTIFF, tiffOf(100, 100, 8, 5, 1, 0, 0), preview.Bounds{}, domain.ErrNotPreviewable},
		{"tiff of 32-bit samples", preview.KindTIFF, tiffOf(100, 100, 32, 1, 1, 0, 0), preview.Bounds{}, domain.ErrNotPreviewable},
		{"tiff whose width says two values", preview.KindTIFF, previewtest.TIFF(false, 0, nil,
			previewtest.TIFFEntry{Tag: 256, Type: 4, Count: 2, Value: 10}, previewtest.TIFFEntry{Tag: 257, Type: 4, Count: 1, Value: 10}), preview.Bounds{}, domain.ErrNotPreviewable},
		{"tiff whose compression says no value", preview.KindTIFF, previewtest.TIFF(false, 0, nil,
			previewtest.TIFFEntry{Tag: 256, Type: 4, Count: 1, Value: 10}, previewtest.TIFFEntry{Tag: 257, Type: 4, Count: 1, Value: 10},
			previewtest.TIFFEntry{Tag: 259, Type: 3, Count: 0, Value: 7}), preview.Bounds{}, domain.ErrNotPreviewable},
		{"tiff whose compression is a byte", preview.KindTIFF, previewtest.TIFF(false, 0, nil,
			previewtest.TIFFEntry{Tag: 256, Type: 4, Count: 1, Value: 10}, previewtest.TIFFEntry{Tag: 257, Type: 4, Count: 1, Value: 10},
			previewtest.TIFFEntry{Tag: 259, Type: 1, Count: 1, Value: 7}), preview.Bounds{}, domain.ErrNotPreviewable},
		{"tiff whose bits per sample lie past its end", preview.KindTIFF, previewtest.TIFF(false, 0, nil,
			previewtest.TIFFEntry{Tag: 256, Type: 4, Count: 1, Value: 10}, previewtest.TIFFEntry{Tag: 257, Type: 4, Count: 1, Value: 10},
			previewtest.TIFFEntry{Tag: 258, Type: 3, Count: 3, Value: 4000}), preview.Bounds{}, domain.ErrNotPreviewable},
		{"tiff of three 8-bit samples, their bits at an offset", preview.KindTIFF, previewtest.TIFF(false, 0, []byte{8, 0, 8, 0, 8, 0},
			previewtest.TIFFEntry{Tag: 256, Type: 4, Count: 1, Value: 10}, previewtest.TIFFEntry{Tag: 257, Type: 4, Count: 1, Value: 10},
			previewtest.TIFFEntry{Tag: 258, Type: 3, Count: 3, Value: 8 + 2 + 4*12 + 4}, previewtest.TIFFEntry{Tag: 277, Type: 3, Count: 1, Value: 3}), preview.Bounds{Width: 10, Height: 10}, nil},
		{"tiff of three 16-bit samples by its bits alone, no samples per pixel: reckoned as colour", preview.KindTIFF, previewtest.TIFF(false, 0, []byte{16, 0, 16, 0, 16, 0},
			previewtest.TIFFEntry{Tag: 256, Type: 4, Count: 1, Value: 5000}, previewtest.TIFFEntry{Tag: 257, Type: 4, Count: 1, Value: 5000},
			previewtest.TIFFEntry{Tag: 258, Type: 3, Count: 3, Value: 8 + 2 + 5*12 + 4}, previewtest.TIFFEntry{Tag: 259, Type: 3, Count: 1, Value: 8},
			previewtest.TIFFEntry{Tag: 278, Type: 4, Count: 1, Value: 64}), preview.Bounds{}, domain.ErrPreviewTooLarge},
		{"tiff of 30 megapixels, under a native image's 40", preview.KindTIFF, previewtest.TIFFHeader(false, 6000, 5000, 1, 0), preview.Bounds{}, domain.ErrPreviewTooLarge},
		{"tiff claiming billions of pixels", preview.KindTIFF, previewtest.TIFFHeader(true, 0xFFFF_FFFF, 0xFFFF_FFFF, 1, 0), preview.Bounds{}, domain.ErrPreviewTooLarge},
		{"tiff whose directories loop: the first is judged", preview.KindTIFF, previewtest.TIFFHeader(false, 10, 10, 32773, 8), preview.Bounds{Width: 10, Height: 10}, nil},
		{"tiff whose directory lies past the end", preview.KindTIFF, append([]byte("II*\x00"), 0xFF, 0xFF, 0x00, 0x00), preview.Bounds{}, domain.ErrNotPreviewable},
		{"tiff whose directory points into its header", preview.KindTIFF, append([]byte("II*\x00"), 0x02, 0x00, 0x00, 0x00, 0, 0), preview.Bounds{}, domain.ErrNotPreviewable},
		{"tiff whose directory is cut short", preview.KindTIFF, previewtest.TIFFHeader(false, 10, 10, 1, 0)[:30], preview.Bounds{}, domain.ErrNotPreviewable},
		{"tiff compressed as jpeg", preview.KindTIFF, previewtest.TIFFHeader(false, 10, 10, 7, 0), preview.Bounds{}, domain.ErrNotPreviewable},
		{"tiff compressed as old jpeg", preview.KindTIFF, previewtest.TIFFHeader(true, 10, 10, 6, 0), preview.Bounds{}, domain.ErrNotPreviewable},
		{"tiff of a size not said", preview.KindTIFF, previewtest.TIFFHeader(false, 0, 10, 1, 0), preview.Bounds{}, domain.ErrNotPreviewable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := preview.ImageBounds(tt.kind, tt.head)
			if tt.err != nil {
				if !errors.Is(err, tt.err) {
					t.Fatalf("ImageBounds = %+v, %v; want %v", got, err, tt.err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("ImageBounds = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

// tiffOf is a TIFF header of the size, samples and blocks given: in strips
// of rowsPerStrip rows, or in tiles when tileWidth is not 0.
func tiffOf(width, height, bits, samples, rowsPerStrip, tileWidth, tileHeight uint32) []byte {
	entries := []previewtest.TIFFEntry{
		{Tag: 256, Type: 4, Count: 1, Value: width},
		{Tag: 257, Type: 4, Count: 1, Value: height},
		{Tag: 258, Type: 3, Count: 1, Value: bits},
		{Tag: 259, Type: 3, Count: 1, Value: 8},
		{Tag: 277, Type: 3, Count: 1, Value: samples},
	}
	if tileWidth != 0 {
		entries = append(entries, previewtest.TIFFEntry{Tag: 322, Type: 4, Count: 1, Value: tileWidth}, previewtest.TIFFEntry{Tag: 323, Type: 4, Count: 1, Value: tileHeight})
	} else {
		entries = append(entries, previewtest.TIFFEntry{Tag: 278, Type: 4, Count: 1, Value: rowsPerStrip})
	}
	return previewtest.TIFF(false, 0, nil, entries...)
}

// TestTIFFMemory: what a conversion takes, as ADR-0055 "As built" reckons
// it.
func TestTIFFMemory(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                        string
		w, h, bits, samples, bw, bh uint32
		want                        uint64
	}{
		{"grey, one row a strip", 1000, 1000, 8, 1, 1000, 1, 1_000_000 + 32_000 + 1_000_000 + 1000 + 15_625 + 4<<20},
		{"16-bit colour, one strip", 100, 100, 16, 4, 100, 100, 80_000 + 320_000 + 80_000 + 100 + 1250 + 4<<20},
		{"8-bit grey and alpha", 10, 10, 8, 2, 10, 10, 400 + 3200 + 400 + 10 + 6 + 4<<20},
		{"16-bit grey", 10, 10, 16, 1, 10, 10, 200 + 3200 + 200 + 10 + 3 + 4<<20},
	}
	for _, tt := range tests {
		if got := preview.TIFFMemory(preview.Bounds{Width: tt.w, Height: tt.h}, tt.bits, tt.samples, tt.bw, tt.bh); got != tt.want {
			t.Errorf("%s: TIFFMemory = %d, want %d", tt.name, got, tt.want)
		}
	}
}

// TestTheNewKindsAreDecidedByTheirBytes: a header of each new kind is that
// kind untyped, and is refused stored as another.
func TestTheNewKindsAreDecidedByTheirBytes(t *testing.T) {
	t.Parallel()
	heads := map[preview.Kind][]byte{
		preview.KindBMP:  previewtest.BMPHeader(1, 1, false),
		preview.KindICO:  previewtest.ICO(previewtest.ICOImage{Data: pngHead(1, 1)}),
		preview.KindAVIF: previewtest.AVIFHeader(1, 1),
		preview.KindHEIC: previewtest.HEICHeader(1, 1),
		preview.KindTIFF: previewtest.TIFFHeader(false, 1, 1, 1, 0),
	}
	types := map[preview.Kind]string{
		preview.KindBMP: "image/bmp", preview.KindICO: "image/x-icon", preview.KindAVIF: "image/avif",
		preview.KindHEIC: "image/heic", preview.KindTIFF: "image/tiff",
	}
	for kind, head := range heads {
		if got := preview.Signature(head); got != kind {
			t.Errorf("Signature of a %s = %q", kind, got)
		}
		for other, storedType := range types {
			got, err := preview.Classify(storedType, head)
			if other == kind && (err != nil || got != kind) {
				t.Errorf("%s stored as %s: %q, %v", kind, storedType, got, err)
			}
			if other != kind && !errors.Is(err, domain.ErrNotPreviewable) {
				t.Errorf("%s stored as %s: %q, %v", kind, storedType, got, err)
			}
		}
	}
}

// TestTIFFBoundsReadsADirectoryAfterThePixels: a TIFF whose directory lies
// past the first BoundsHeadSize bytes cannot be judged from its head, and
// is from the whole file.
func TestTIFFBoundsReadsADirectoryAfterThePixels(t *testing.T) {
	t.Parallel()
	const at = preview.BoundsHeadSize + 108
	header := previewtest.TIFFHeader(false, 100, 100, 1, 0)
	data := make([]byte, at, at+len(header))
	copy(data, header[:4])
	// The directory, as TIFFHeader writes it at 8, moved after the pixels.
	binary.LittleEndian.PutUint32(data[4:8], at)
	data = append(data, header[8:]...)
	if _, err := preview.ImageBounds(preview.KindTIFF, data); !errors.Is(err, domain.ErrNotPreviewable) {
		t.Fatalf("ImageBounds of a directory past its head: %v", err)
	}
	got, err := preview.TIFFBounds(data)
	if err != nil || got != (preview.Bounds{Width: 100, Height: 100}) {
		t.Fatalf("TIFFBounds = %+v, %v", got, err)
	}
	if _, err := preview.TIFFBounds(previewtest.TIFFHeader(false, 6000, 5000, 1, 0)); !errors.Is(err, domain.ErrPreviewTooLarge) {
		t.Fatalf("TIFFBounds of 30 MP: %v", err)
	}
}
