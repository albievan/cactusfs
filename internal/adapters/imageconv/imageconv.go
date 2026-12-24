// Package imageconv converts an image a browser does not draw into a PNG
// that it does, for a preview (ADR-0055): a TIFF, of its first image, with
// golang.org/x/image/tiff and the standard library's image/png.
//
// A conversion is held to its limits before a pixel is decoded, and one
// place for a conversion is reserved at a time on a node, before its image
// is read: a second is refused, never queued.
package imageconv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/png"
	"log/slog"
	"sync"

	"golang.org/x/image/tiff"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/preview"
	"github.com/albievan/cactusfs/internal/ports"
)

// Converter implements ports.ImageConverter.
type Converter struct {
	// slot holds the one conversion reserved.
	slot   chan struct{}
	logger *slog.Logger
}

// New returns a Converter. The decoder's own words about a file it cannot
// read go to logger at debug, never to an answer.
func New(logger *slog.Logger) *Converter {
	return &Converter{slot: make(chan struct{}, 1), logger: logger}
}

// Reserve implements ports.ImageConverter.
func (c *Converter) Reserve(ctx context.Context) (ports.ImageConversion, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("imageconv.Reserve: %w", err)
	}
	select {
	case c.slot <- struct{}{}:
		return &conversion{c: c}, nil
	default:
		return nil, fmt.Errorf("imageconv.Reserve: %w: this node is converting another image", domain.ErrTooManyRequests)
	}
}

// conversion is the place of one conversion.
type conversion struct {
	c        *Converter
	once     sync.Once
	released sync.Once
}

// Release implements ports.ImageConversion.
func (v *conversion) Release() {
	v.released.Do(func() { <-v.c.slot })
}

// ToPNG implements ports.ImageConversion. It judges the TIFF's first
// directory (preview.TIFFBounds: size, blocks, the memory its conversion
// would take) and the decoder's own reading of its header (DecodeConfig)
// against the limits, and only then decodes it and writes it as a PNG, in
// memory: once to count its bytes, once into a buffer of that length. A
// panic of the decoder is a file that cannot be read.
func (v *conversion) ToPNG(ctx context.Context, kind preview.Kind, data []byte, limits ports.ConvertLimits) (out ports.Converted, err error) {
	first := false
	v.once.Do(func() { first = true })
	if !first {
		return ports.Converted{}, errors.New("imageconv.ToPNG: a place converts one image")
	}
	defer func() {
		if r := recover(); r != nil {
			out, err = ports.Converted{}, v.c.unreadable(ctx, "panic", fmt.Errorf("%v", r))
		}
	}()
	if kind != preview.KindTIFF {
		return ports.Converted{}, fmt.Errorf("imageconv.ToPNG: %w: %q is not converted", domain.ErrNotPreviewable, kind)
	}
	if err := ctx.Err(); err != nil {
		return ports.Converted{}, fmt.Errorf("imageconv.ToPNG: %w", err)
	}
	if int64(len(data)) > limits.MaxBytes {
		return ports.Converted{}, fmt.Errorf("imageconv.ToPNG: %w: the image is more than %d bytes", domain.ErrPreviewTooLarge, limits.MaxBytes)
	}
	// BigTIFF, a compression not converted, a size or a memory past the
	// domain's bounds: refused before the decoder sees a byte.
	if _, err := preview.TIFFBounds(data); err != nil {
		return ports.Converted{}, fmt.Errorf("imageconv.ToPNG: %w", err)
	}
	config, err := tiff.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return ports.Converted{}, v.c.unreadable(ctx, "DecodeConfig", err)
	}
	if err := within(config.Width, config.Height, limits); err != nil {
		return ports.Converted{}, fmt.Errorf("imageconv.ToPNG: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return ports.Converted{}, fmt.Errorf("imageconv.ToPNG: %w", err)
	}
	img, err := tiff.Decode(bytes.NewReader(data))
	if err != nil {
		return ports.Converted{}, v.c.unreadable(ctx, "Decode", err)
	}
	// What was decoded must be what the header said: never more.
	if b := img.Bounds(); within(b.Dx(), b.Dy(), limits) != nil {
		return ports.Converted{}, fmt.Errorf("imageconv.ToPNG: %w: the decoded image is larger than its header said", domain.ErrNotPreviewable)
	}
	var counted countingWriter
	if err := png.Encode(&counted, img); err != nil {
		return ports.Converted{}, fmt.Errorf("imageconv.ToPNG: writing the PNG: %w", err)
	}
	buf := bytes.NewBuffer(make([]byte, 0, counted.n))
	if err := png.Encode(buf, img); err != nil {
		return ports.Converted{}, fmt.Errorf("imageconv.ToPNG: writing the PNG: %w", err)
	}
	return ports.Converted{Body: buf, Length: int64(buf.Len())}, nil
}

// countingWriter counts what is written to it, and keeps none of it.
type countingWriter struct{ n int }

// Write implements io.Writer.
func (w *countingWriter) Write(p []byte) (int, error) {
	w.n += len(p)
	return len(p), nil
}

// unreadable is the refusal of a TIFF the decoder cannot read. Its words
// are logged at debug, and the answer says only that it could not be read.
func (c *Converter) unreadable(ctx context.Context, step string, err error) error {
	if c.logger != nil {
		c.logger.DebugContext(ctx, "a TIFF could not be read for a preview", "step", step, "error", err)
	}
	return fmt.Errorf("imageconv.ToPNG: %w: the TIFF could not be read", domain.ErrNotPreviewable)
}

// within judges a size against the limits: none, or past them, is refused.
func within(width, height int, limits ports.ConvertLimits) error {
	w, h := side(width), side(height)
	if w == 0 || h == 0 {
		return fmt.Errorf("%w: the TIFF says no size", domain.ErrNotPreviewable)
	}
	most := uint64(limits.MaxSide)
	if w > most || h > most || w*h > limits.MaxPixels {
		return fmt.Errorf("%w: the image is %d × %d pixels; a conversion is at most %d on a side and %d in all",
			domain.ErrPreviewTooLarge, w, h, limits.MaxSide, limits.MaxPixels)
	}
	return nil
}

// side is a side of an image as a count: 0 for none, and never more than
// a side can be, so that a product of two cannot overflow.
func side(n int) uint64 {
	if n <= 0 {
		return 0
	}
	return uint64(min(n, 1<<31))
}
