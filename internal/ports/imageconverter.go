package ports

import (
	"context"
	"io"

	"github.com/albievan/cactusfs/internal/domain/preview"
)

// ConvertLimits bound one conversion of an image for a preview (ADR-0055).
// A converter holds to every one of them before it decodes a pixel.
type ConvertLimits struct {
	// MaxBytes is the most bytes of input it takes; more wraps
	// domain.ErrPreviewTooLarge.
	MaxBytes int64
	// MaxSide and MaxPixels are the most pixels the image may have on a
	// side and in all, read from its header before it is decoded; more
	// wraps domain.ErrPreviewTooLarge.
	MaxSide   uint32
	MaxPixels uint64
}

// Converted is an image converted for a preview: a PNG, whole, of Length
// bytes. It is held in memory, never stored.
type Converted struct {
	Body   io.Reader
	Length int64
}

// ImageConverter converts an image a browser does not draw into a PNG that
// it does, for a preview (ADR-0055): a TIFF, of its first image. It
// converts one image at a time on a node. Only the use case calls it, once
// the caller is authorized and the kind is decided.
type ImageConverter interface {
	// Reserve takes the node's one place for a conversion, before any byte
	// of the image is read. The error wraps domain.ErrTooManyRequests while
	// another holds it: it waits for none.
	Reserve(ctx context.Context) (ImageConversion, error)
}

// ImageConversion is the place for one conversion, held until Release.
type ImageConversion interface {
	// ToPNG converts the image of the kind given, within limits, into a
	// PNG; it is called at most once. The error wraps
	// domain.ErrNotPreviewable for a kind it does not convert or bytes it
	// cannot read, and domain.ErrPreviewTooLarge past a limit or the memory
	// a conversion may take (preview.TIFFBounds).
	ToPNG(ctx context.Context, kind preview.Kind, image []byte, limits ConvertLimits) (Converted, error)
	// Release gives the place back; calling it more than once gives it
	// back once.
	Release()
}
