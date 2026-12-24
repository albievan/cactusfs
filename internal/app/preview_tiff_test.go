package app_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"testing"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/preview"
	"github.com/albievan/cactusfs/internal/domain/preview/previewtest"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// tiffWithItsDirectoryLast is a TIFF of 100 × 100 whose directory follows
// pixels bytes of pixels, as many writers lay a TIFF out.
func tiffWithItsDirectoryLast(pixels uint32) []byte {
	header := previewtest.TIFFHeader(false, 100, 100, 1, 0)
	data := make([]byte, 8+int(pixels))
	copy(data, header[:4])
	binary.LittleEndian.PutUint32(data[4:8], 8+pixels)
	return append(data, header[8:]...)
}

// TestPreviewOfATIFF: a TIFF is converted by the node's converter, within
// the limits of ADR-0055, once it is read whole and judged; without a
// converter, or while it converts another, it is refused.
func TestPreviewOfATIFF(t *testing.T) {
	t.Parallel()
	small := previewtest.TIFFHeader(true, 640, 480, 5, 0)
	overTheCap := append(bytes.Clone(small), make([]byte, app.MinPreviewMaxSize+1-len(small))...)
	tests := []struct {
		name       string
		maxSize    int64
		storedType string
		data       []byte
		noneToUse  bool
		fail       error
		err        error
		byType     bool
		limit      int64
		denied     bool
	}{
		{name: "typed", maxSize: app.MinPreviewMaxSize, storedType: "image/tiff", data: small, limit: app.MinPreviewMaxSize},
		{name: "untyped", maxSize: app.MinPreviewMaxSize, storedType: "", data: small, limit: app.MinPreviewMaxSize},
		{name: "its directory after 300 KiB of pixels", maxSize: app.MinPreviewMaxSize, storedType: "image/tiff", data: tiffWithItsDirectoryLast(300 << 10), limit: app.MinPreviewMaxSize},
		{name: "under a cap past 64 MiB, held to 64 MiB", maxSize: app.MaxPreviewMaxSize, storedType: "image/tiff", data: small, limit: preview.MaxConvertedSize},
		{name: "no converter", maxSize: app.MinPreviewMaxSize, storedType: "image/tiff", data: small, noneToUse: true, err: domain.ErrNotPreviewable, byType: true},
		{name: "no converter, untyped", maxSize: app.MinPreviewMaxSize, storedType: "", data: small, noneToUse: true, err: domain.ErrNotPreviewable},
		{name: "the converter busy: refused before a shard is read", maxSize: app.MinPreviewMaxSize, storedType: "image/tiff", data: small, fail: domain.ErrTooManyRequests, err: domain.ErrTooManyRequests, byType: true},
		{name: "the converter busy, untyped", maxSize: app.MinPreviewMaxSize, storedType: "", data: small, fail: domain.ErrTooManyRequests, err: domain.ErrTooManyRequests},
		{name: "not allowed: nothing reserved, opened or converted", maxSize: app.MinPreviewMaxSize, storedType: "image/tiff", data: small, err: domain.ErrAccessDenied, byType: true, denied: true},
		{name: "the converter cannot read it", maxSize: app.MinPreviewMaxSize, storedType: "image/tiff", data: small, fail: domain.ErrNotPreviewable, err: domain.ErrNotPreviewable},
		{name: "over the cap, untyped", maxSize: app.MinPreviewMaxSize, storedType: "", data: overTheCap, err: domain.ErrPreviewTooLarge},
		{name: "30 megapixels", maxSize: app.MinPreviewMaxSize, storedType: "image/tiff", data: previewtest.TIFFHeader(false, 6000, 5000, 1, 0), err: domain.ErrPreviewTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newPreviewFixture(t, tt.maxSize)
			if tt.noneToUse {
				f = newPreviewFixtureWithout(t, tt.maxSize)
			}
			f.converter.Fail(tt.fail)
			data := tt.data
			f.store(t, porttest.Root(), "k", tt.storedType, data)
			who := porttest.Root()
			if tt.denied {
				who = anonymous()
			}
			out, got, err := f.look(who, app.PreviewInput{Bucket: "b", Key: "k"})
			if _, held := f.converter.Places(); held != 0 {
				t.Fatalf("%d places for a conversion are held after the preview", held)
			}
			if tt.err != nil {
				if !errors.Is(err, tt.err) || out.Body != nil {
					t.Fatalf("Preview = %+v, %v; want %v", out, err, tt.err)
				}
				if tt.byType && f.opens.Load() != 0 {
					t.Fatalf("refused by its type, and %d shards were opened", f.opens.Load())
				}
				if calls, _ := f.converter.Calls(); tt.denied && calls != 0 {
					t.Fatalf("refused, and %d conversions were asked for", calls)
				}
				if reserved, _ := f.converter.Places(); tt.denied && reserved != 0 {
					t.Fatalf("refused, and %d places were reserved", reserved)
				}
				return
			}
			want := porttest.ConvertedPNG(data)
			if err != nil || out.Kind != preview.KindTIFF || out.Converted != preview.KindTIFF || out.Length != int64(len(want)) || !bytes.Equal(got, want) {
				t.Fatalf("Preview = kind %s converted %q, length %d, %d bytes, %v", out.Kind, out.Converted, out.Length, len(got), err)
			}
			calls, limits := f.converter.Calls()
			if calls != 1 || limits.MaxBytes != tt.limit || limits.MaxSide != preview.MaxImageSide || limits.MaxPixels != preview.MaxConvertedPixels {
				t.Fatalf("%d conversions, the last within %+v", calls, limits)
			}
		})
	}
}

// TestABusyConversionGivesItsPlaceBack: a preview refused because the
// converter is busy takes no place among the previews being read.
func TestABusyConversionGivesItsPlaceBack(t *testing.T) {
	t.Parallel()
	f := newPreviewFixture(t, app.MinPreviewMaxSize)
	f.store(t, porttest.Root(), "k", "image/tiff", previewtest.TIFFHeader(false, 10, 10, 1, 0))
	f.converter.Fail(domain.ErrTooManyRequests)
	for range app.PreviewsPerPrincipal + 1 {
		if _, _, err := f.look(porttest.Root(), app.PreviewInput{Bucket: "b", Key: "k"}); !errors.Is(err, domain.ErrTooManyRequests) {
			t.Fatalf("Preview while busy: %v", err)
		}
	}
	f.converter.Fail(nil)
	if out, _, err := f.look(porttest.Root(), app.PreviewInput{Bucket: "b", Key: "k"}); err != nil || out.Converted != preview.KindTIFF {
		t.Fatalf("Preview once it is free: %+v, %v", out, err)
	}
}

// TestAConvertedPreviewHoldsItsPlaceUntilClosed: the node's place for a
// conversion is held while the PNG is being read, so that a node holds one
// converted PNG at a time however slowly its client reads, and given back
// when its body is closed - once.
func TestAConvertedPreviewHoldsItsPlaceUntilClosed(t *testing.T) {
	t.Parallel()
	for _, storedType := range []string{"image/tiff", ""} {
		f := newPreviewFixture(t, app.MinPreviewMaxSize)
		f.store(t, porttest.Root(), "k", storedType, previewtest.TIFFHeader(false, 10, 10, 1, 0))
		out, err := f.objects.Preview(context.Background(), porttest.Root(), app.PreviewInput{Bucket: "b", Key: "k"})
		if err != nil || out.Converted != preview.KindTIFF {
			t.Fatalf("%q: Preview = %+v, %v", storedType, out, err)
		}
		if _, held := f.converter.Places(); held != 1 {
			t.Fatalf("%q: %d places held before the body is read", storedType, held)
		}
		if _, err := io.ReadAll(out.Body); err != nil {
			t.Fatal(err)
		}
		if _, held := f.converter.Places(); held != 1 {
			t.Fatalf("%q: %d places held once read, before it is closed", storedType, held)
		}
		if err := out.Body.Close(); err != nil {
			t.Fatal(err)
		}
		_ = out.Body.Close()
		if reserved, held := f.converter.Places(); reserved != 1 || held != 0 {
			t.Fatalf("%q: %d places reserved, %d held after Close", storedType, reserved, held)
		}
	}
}
