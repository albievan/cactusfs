package imageconv_test

import (
	"bytes"
	"compress/zlib"
	"context"
	cryptorand "crypto/rand"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/color/palette"
	"image/png"
	"io"
	"math"
	"runtime"
	"runtime/debug"
	"slices"
	"testing"
	"time"

	"golang.org/x/image/tiff"

	"github.com/albievan/cactusfs/internal/adapters/imageconv"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/preview"
	"github.com/albievan/cactusfs/internal/domain/preview/previewtest"
	"github.com/albievan/cactusfs/internal/ports"
)

// convert reserves the converter's place, converts data and gives the place
// back.
func convert(ctx context.Context, c *imageconv.Converter, kind preview.Kind, data []byte, l ports.ConvertLimits) (ports.Converted, error) {
	place, err := c.Reserve(ctx)
	if err != nil {
		return ports.Converted{}, err
	}
	defer place.Release()
	return place.ToPNG(ctx, kind, data, l)
}

// limits are those of ADR-0055 at a preview-max-size of 32 MiB.
var limits = ports.ConvertLimits{MaxBytes: 32 << 20, MaxSide: preview.MaxImageSide, MaxPixels: preview.MaxConvertedPixels}

// var _ checks that the adapter implements its port.
var _ ports.ImageConverter = (*imageconv.Converter)(nil)

// encoded is img written as a TIFF of the compression given.
func encoded(t testing.TB, img image.Image, compression tiff.CompressionType) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := tiff.Encode(&b, img, &tiff.Options{Compression: compression}); err != nil {
		t.Fatalf("tiff.Encode: %v", err)
	}
	return b.Bytes()
}

// gradient is an image of w × h of each colour model, its pixels varied.
func gradient(model string, w, h int) image.Image {
	r := image.Rect(0, 0, w, h)
	switch model {
	case "gray":
		img := image.NewGray(r)
		for i := range img.Pix {
			img.Pix[i] = byte(i % 251)
		}
		return img
	case "rgba64":
		img := image.NewRGBA64(r)
		for i := range img.Pix {
			img.Pix[i] = byte(i % 253)
		}
		return img
	case "paletted":
		img := image.NewPaletted(r, palette.Plan9)
		for i := range img.Pix {
			img.Pix[i] = byte(i % 256)
		}
		return img
	default:
		img := image.NewNRGBA(r)
		for i := range img.Pix {
			img.Pix[i] = byte(i % 255)
		}
		return img
	}
}

// u32 is n as a count of bytes of a TIFF, within what one can say.
func u32(n int) uint32 { return uint32(max(0, min(n, math.MaxUint32))) }

// handTIFF is a TIFF of 2 × 2 grey pixels made by hand, of one strip
// compressed as given: the encoder writes neither LZW nor PackBits.
func handTIFF(compression uint16, strip []byte) []byte {
	le := binary.LittleEndian
	b := []byte("II*\x00")
	b = le.AppendUint32(b, 8)
	type entry struct {
		tag, kind uint16
		value     uint32
	}
	const count = 9
	const stripAt = 8 + 2 + count*12 + 4
	entries := [count]entry{
		{256, 3, 2},
		{257, 3, 2},
		{258, 3, 8},
		{259, 3, uint32(compression)},
		{262, 3, 1},
		{273, 4, stripAt},
		{277, 3, 1},
		{278, 3, 2},
		{279, 4, u32(len(strip))},
	}
	b = le.AppendUint16(b, count)
	for _, e := range entries {
		b = le.AppendUint16(b, e.tag)
		b = le.AppendUint16(b, e.kind)
		b = le.AppendUint32(b, 1)
		if e.kind == 3 {
			b = le.AppendUint16(b, uint16(min(e.value, math.MaxUint16)))
			b = append(b, 0, 0)
		} else {
			b = le.AppendUint32(b, e.value)
		}
	}
	b = le.AppendUint32(b, 0)
	return append(b, strip...)
}

// packBits is the 2 × 2 TIFF compressed with PackBits: one literal run of
// 2 bytes a row.
func packBits() []byte {
	return handTIFF(32773, []byte{1, 0x10, 0x20, 1, 0x30, 0x40})
}

// lzw is the 2 × 2 TIFF compressed with LZW: the clear code, the four
// bytes as literals and the end code, each of 9 bits, first bit first.
func lzw() []byte {
	var (
		strip []byte
		acc   uint32
		bits  uint
	)
	for _, code := range []uint32{256, 0x10, 0x20, 0x30, 0x40, 257} {
		acc = acc<<9 | code
		bits += 9
		for bits >= 8 {
			bits -= 8
			strip = append(strip, byte(acc>>bits&0xFF))
		}
	}
	if bits > 0 {
		strip = append(strip, byte(acc<<(8-bits)&0xFF))
	}
	return handTIFF(5, strip)
}

// TestToPNG: TIFFs of each colour model and compression the decoder reads
// come back as a PNG of the same pixels; what may not be decoded is refused
// before it is.
func TestToPNG(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		data []byte
		size image.Point
		err  error
	}{
		{"8-bit colour, uncompressed", encoded(t, gradient("nrgba", 40, 30), tiff.Uncompressed), image.Pt(40, 30), nil},
		{"16-bit colour", encoded(t, gradient("rgba64", 17, 9), tiff.Uncompressed), image.Pt(17, 9), nil},
		{"grey", encoded(t, gradient("gray", 64, 64), tiff.Uncompressed), image.Pt(64, 64), nil},
		{"palette", encoded(t, gradient("paletted", 33, 21), tiff.Uncompressed), image.Pt(33, 21), nil},
		{"lzw", lzw(), image.Pt(2, 2), nil},
		{"deflate, colour", encoded(t, gradient("nrgba", 50, 50), tiff.Deflate), image.Pt(50, 50), nil},
		{"deflate", encoded(t, gradient("gray", 80, 10), tiff.Deflate), image.Pt(80, 10), nil},
		{"packbits", packBits(), image.Pt(2, 2), nil},
		{"jpeg-compressed", previewtest.TIFFHeader(false, 10, 10, 7, 0), image.Point{}, domain.ErrNotPreviewable},
		{"old jpeg-compressed", previewtest.TIFFHeader(true, 10, 10, 6, 0), image.Point{}, domain.ErrNotPreviewable},
		{"bigtiff", []byte("II+\x00\x08\x00\x00\x00\x10\x00\x00\x00\x00\x00\x00\x00"), image.Point{}, domain.ErrNotPreviewable},
		{"30 megapixels, refused by its header with no decode", previewtest.TIFFHeader(false, 6000, 5000, 1, 0), image.Point{}, domain.ErrPreviewTooLarge},
		{"a header and no pixels", previewtest.TIFFHeader(false, 10, 10, 1, 0), image.Point{}, domain.ErrNotPreviewable},
		{"a png", previewtest.PNGHeader(10, 10), image.Point{}, domain.ErrNotPreviewable},
		{"nothing", nil, image.Point{}, domain.ErrNotPreviewable},
	}
	c := imageconv.New(nil)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Not parallel: one conversion runs at a time.
			out, err := convert(context.Background(), c, preview.KindTIFF, tt.data, limits)
			if tt.err != nil {
				if !errors.Is(err, tt.err) || out.Body != nil {
					t.Fatalf("ToPNG = %v, %v; want %v", out, err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ToPNG: %v", err)
			}
			got, err := io.ReadAll(out.Body)
			if err != nil || int64(len(got)) != out.Length {
				t.Fatalf("the PNG is %d bytes of %d: %v", len(got), out.Length, err)
			}
			img, err := png.Decode(bytes.NewReader(got))
			if err != nil || img.Bounds().Size() != tt.size {
				t.Fatalf("the PNG decodes to %v, %v; want %v", img, err, tt.size)
			}
			want, err := tiff.Decode(bytes.NewReader(tt.data))
			if err != nil {
				t.Fatalf("tiff.Decode: %v", err)
			}
			for y := range tt.size.Y {
				for x := range tt.size.X {
					if !sameColour(img.At(x, y), want.At(x, y)) {
						t.Fatalf("pixel %d,%d is %v, want %v", x, y, img.At(x, y), want.At(x, y))
					}
				}
			}
		})
	}
}

// sameColour says that two colours are the same once both are 16-bit
// non-premultiplied.
func sameColour(a, b color.Color) bool {
	return color.NRGBA64Model.Convert(a) == color.NRGBA64Model.Convert(b)
}

// TestToPNGHoldsToItsLimits: past a limit of the caller's - bytes, a side,
// pixels - a TIFF is refused; a kind other than TIFF is not converted.
func TestToPNGHoldsToItsLimits(t *testing.T) {
	t.Parallel()
	c := imageconv.New(nil)
	data := encoded(t, gradient("gray", 100, 50), tiff.Uncompressed)
	tests := []struct {
		name   string
		kind   preview.Kind
		limits ports.ConvertLimits
		err    error
	}{
		{"one byte too many", preview.KindTIFF, ports.ConvertLimits{MaxBytes: int64(len(data)) - 1, MaxSide: 1000, MaxPixels: 1 << 20}, domain.ErrPreviewTooLarge},
		{"a side too wide", preview.KindTIFF, ports.ConvertLimits{MaxBytes: 1 << 20, MaxSide: 99, MaxPixels: 1 << 20}, domain.ErrPreviewTooLarge},
		{"a pixel too many", preview.KindTIFF, ports.ConvertLimits{MaxBytes: 1 << 20, MaxSide: 1000, MaxPixels: 4999}, domain.ErrPreviewTooLarge},
		{"no limits", preview.KindTIFF, ports.ConvertLimits{}, domain.ErrPreviewTooLarge},
		{"a png", preview.KindPNG, limits, domain.ErrNotPreviewable},
		{"a heic", preview.KindHEIC, limits, domain.ErrNotPreviewable},
		{"exactly at them", preview.KindTIFF, ports.ConvertLimits{MaxBytes: int64(len(data)), MaxSide: 100, MaxPixels: 5000}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := convert(context.Background(), c, tt.kind, data, tt.limits)
			if tt.err == nil {
				if err != nil || out.Length == 0 {
					t.Fatalf("ToPNG = %v, %v", out, err)
				}
				return
			}
			if !errors.Is(err, tt.err) {
				t.Fatalf("ToPNG = %v, %v; want %v", out, err, tt.err)
			}
		})
	}
}

// TestOneConversionAtATime: while one place is reserved, a second is
// refused at once with domain.ErrTooManyRequests; once it is given back -
// however often - the next is had. A place converts one image.
func TestOneConversionAtATime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := imageconv.New(nil)
	data := encoded(t, gradient("gray", 8, 8), tiff.Uncompressed)
	first, err := c.Reserve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Reserve(ctx); !errors.Is(err, domain.ErrTooManyRequests) {
		t.Fatalf("a second place at a time: %v", err)
	}
	if _, err := first.ToPNG(ctx, preview.KindTIFF, data, limits); err != nil {
		t.Fatalf("the first: %v", err)
	}
	if _, err := first.ToPNG(ctx, preview.KindTIFF, data, limits); err == nil {
		t.Fatal("a place converted a second image")
	}
	first.Release()
	first.Release()
	next, err := c.Reserve(ctx)
	if err != nil {
		t.Fatalf("the next, after the first: %v", err)
	}
	if _, err := c.Reserve(ctx); !errors.Is(err, domain.ErrTooManyRequests) {
		t.Fatalf("a second Release gave back a place it did not hold: %v", err)
	}
	next.Release()
}

// TestACancelledConversionDecodesNothing: a context already ended reserves
// nothing, and converts nothing.
func TestACancelledConversionDecodesNothing(t *testing.T) {
	t.Parallel()
	c := imageconv.New(nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Reserve(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Reserve of a cancelled context: %v", err)
	}
	place, err := c.Reserve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer place.Release()
	if _, err := place.ToPNG(ctx, preview.KindTIFF, encoded(t, gradient("gray", 8, 8), tiff.Uncompressed), limits); !errors.Is(err, context.Canceled) {
		t.Fatalf("ToPNG of a cancelled context: %v", err)
	}
}

// stripTIFF is a grey TIFF of width × height pixels of bits bits, in strips
// of rows rows, each strip the Deflate of n zero bytes: a decompression
// bomb when n is more than the strip's pixels need.
func stripTIFF(t testing.TB, width, height, bits, rows uint32, n int) []byte {
	t.Helper()
	return stripTIFFOf(t, width, height, bits, rows, n, false)
}

// stripTIFFOf is stripTIFF, or with colour an RGB TIFF whose BitsPerSample
// holds three values of bits and which says no SamplesPerPixel (so 1, by
// default): the decoder makes a colour image of it from BitsPerSample
// alone.
func stripTIFFOf(t testing.TB, width, height, bits, rows uint32, n int, colour bool) []byte {
	t.Helper()
	var z bytes.Buffer
	w := zlib.NewWriter(&z)
	if _, err := w.Write(make([]byte, n)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	strip := z.Bytes()
	strips := (height + rows - 1) / rows
	le := binary.LittleEndian
	type entry struct {
		tag, kind    uint16
		count, value uint32
	}
	count := uint32(9)
	if colour {
		count = 8
	}
	offsetsAt := 8 + 2 + count*12 + 4
	countsAt := offsetsAt + 4*strips
	bitsAt := countsAt + 4*strips
	dataAt := bitsAt
	if colour {
		dataAt += 6
	}
	entries := []entry{
		{256, 4, 1, width},
		{257, 4, 1, height},
		{258, 3, 1, bits},
		{259, 3, 1, 8},
		{262, 3, 1, 1},
		{273, 4, strips, offsetsAt},
		{277, 3, 1, 1},
		{278, 4, 1, rows},
		{279, 4, strips, countsAt},
	}
	if colour {
		entries[2] = entry{258, 3, 3, bitsAt}
		entries[4] = entry{262, 3, 1, 2}
		entries = slices.Delete(entries, 6, 7)
	}
	b := []byte("II*\x00")
	b = le.AppendUint32(b, 8)
	b = le.AppendUint16(b, uint16(count))
	for _, e := range entries {
		b = le.AppendUint16(b, e.tag)
		b = le.AppendUint16(b, e.kind)
		b = le.AppendUint32(b, e.count)
		if e.kind == 3 && e.count == 1 {
			b = le.AppendUint16(b, uint16(min(e.value, math.MaxUint16)))
			b = append(b, 0, 0)
		} else {
			b = le.AppendUint32(b, e.value)
		}
	}
	b = le.AppendUint32(b, 0)
	for range strips {
		b = le.AppendUint32(b, dataAt)
	}
	for range strips {
		b = le.AppendUint32(b, u32(len(strip)))
	}
	if colour {
		for range 3 {
			b = le.AppendUint16(b, uint16(min(bits, math.MaxUint16)))
		}
	}
	// Every strip is the same bytes.
	return append(b, strip...)
}

// peak is the most heap f holds at once above what was held before it,
// sampled every millisecond while the collector runs at 1 % growth: what is
// alive, and little garbage.
func peak(f func()) uint64 {
	defer debug.SetGCPercent(debug.SetGCPercent(1))
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	done, most := make(chan struct{}), make(chan uint64)
	go func() {
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		var highest uint64
		for {
			var now runtime.MemStats
			runtime.ReadMemStats(&now)
			highest = max(highest, now.HeapAlloc)
			select {
			case <-done:
				most <- highest
				return
			case <-ticker.C:
			}
		}
	}()
	f()
	close(done)
	highest := <-most
	// A last sample, after f: the ticker may have missed its end.
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	return max(highest, after.HeapAlloc, before.HeapAlloc) - before.HeapAlloc
}

// TestAConversionTakesNoMoreThanItsBudget: the most a conversion holds at
// once stays within what preview.TIFFMemory reckons for it, and so within
// preview.MaxConversionMemory - for a bomb whose strips
// each inflate to the most the decoder reads of one, at the largest size a
// conversion takes, and for colour of 16 bits a sample that does not
// compress - and the bomb that would take more, in one strip, is refused
// before it is decoded. Not parallel: the counts are the process's.
func TestAConversionTakesNoMoreThanItsBudget(t *testing.T) {
	ctx := context.Background()
	c := imageconv.New(nil)
	// 25 megapixels of 1 bit, in strips of 16 rows, each inflating to the
	// 8 bytes a pixel the decoder reads at most.
	bomb := stripTIFF(t, 5000, 5000, 1, 16, 5000*16*8+1<<20)
	var err error
	used := peak(func() { _, err = convert(ctx, c, preview.KindTIFF, bomb, limits) })
	if err != nil {
		t.Fatalf("the bomb in strips: %v", err)
	}
	t.Logf("the bomb in strips held %d MiB at most", used>>20)
	if used > preview.TIFFMemory(preview.Bounds{Width: 5000, Height: 5000}, 1, 1, 5000, 16) || used > preview.MaxConversionMemory {
		t.Errorf("the bomb in strips held %d MiB, over its reckoning or the %d MiB of the budget", used>>20, preview.MaxConversionMemory>>20)
	}

	colour := image.NewRGBA64(image.Rect(0, 0, 1500, 1000))
	// Pixels that do not compress: the PNG is as large as it gets.
	if _, err := cryptorand.Read(colour.Pix); err != nil {
		t.Fatal(err)
	}
	data := encoded(t, colour, tiff.Deflate)
	used = peak(func() { _, err = convert(ctx, c, preview.KindTIFF, data, limits) })
	if err != nil {
		t.Fatalf("16-bit colour: %v", err)
	}
	t.Logf("16-bit colour held %d MiB at most", used>>20)
	if used > preview.TIFFMemory(preview.Bounds{Width: 1500, Height: 1000}, 16, 4, 1500, 1000) || used > preview.MaxConversionMemory {
		t.Errorf("16-bit colour held %d MiB, over its reckoning or the %d MiB of the budget", used>>20, preview.MaxConversionMemory>>20)
	}

	oneStrip := stripTIFF(t, 5000, 5000, 1, 5000, 1<<20)
	used = peak(func() { _, err = convert(ctx, c, preview.KindTIFF, oneStrip, limits) })
	if !errors.Is(err, domain.ErrPreviewTooLarge) || used > 1<<20 {
		t.Errorf("the bomb in one strip: %v, %d bytes allocated", err, used)
	}

	// 25 megapixels the decoder makes 16-bit colour of from BitsPerSample,
	// with no SamplesPerPixel: reckoned as colour, so refused before decode
	// (it would hold some 336 MiB).
	rgb := stripTIFFOf(t, 5000, 5000, 16, 64, 5000*64*6, true)
	used = peak(func() { _, err = convert(ctx, c, preview.KindTIFF, rgb, limits) })
	if !errors.Is(err, domain.ErrPreviewTooLarge) || used > 1<<20 {
		t.Errorf("colour by BitsPerSample alone: %v, %d bytes allocated", err, used)
	}
	// The same at 1.5 megapixels is converted, within its reckoning as colour.
	small := stripTIFFOf(t, 1500, 1000, 16, 64, 1500*64*6, true)
	used = peak(func() { _, err = convert(ctx, c, preview.KindTIFF, small, limits) })
	if err != nil {
		t.Fatalf("colour by BitsPerSample alone at 1.5 megapixels: %v", err)
	}
	if used > preview.TIFFMemory(preview.Bounds{Width: 1500, Height: 1000}, 16, 3, 1500, 64) {
		t.Errorf("colour by BitsPerSample alone held %d MiB, over its reckoning", used>>20)
	}
}

// FuzzToPNG: whatever the bytes, a conversion never panics - a panic of the
// decoder is answered as a file that cannot be read - and what it returns is
// a PNG within the limits.
func FuzzToPNG(f *testing.F) {
	f.Add(encoded(f, gradient("gray", 8, 8), tiff.Uncompressed))
	f.Add(lzw())
	f.Add(encoded(f, gradient("paletted", 5, 5), tiff.Deflate))
	f.Add(packBits())
	f.Add(previewtest.TIFFHeader(false, 10, 10, 1, 0))
	f.Add(previewtest.TIFFHeader(true, 6000, 5000, 5, 8))
	small := ports.ConvertLimits{MaxBytes: 1 << 20, MaxSide: 512, MaxPixels: 1 << 16}
	c := imageconv.New(nil)
	f.Fuzz(func(t *testing.T, data []byte) {
		out, err := convert(context.Background(), c, preview.KindTIFF, data, small)
		if err != nil {
			if !errors.Is(err, domain.ErrNotPreviewable) && !errors.Is(err, domain.ErrPreviewTooLarge) {
				t.Fatalf("ToPNG: %v", err)
			}
			return
		}
		got, err := io.ReadAll(out.Body)
		if err != nil {
			t.Fatal(err)
		}
		config, err := png.DecodeConfig(bytes.NewReader(got))
		if err != nil || config.Width > 512 || config.Height > 512 || config.Width*config.Height > 1<<16 {
			t.Fatalf("ToPNG made %+v, %v", config, err)
		}
	})
}
