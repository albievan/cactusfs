package telemetry

import (
	"context"
	"errors"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/preview"
	"github.com/albievan/cactusfs/internal/ports"
)

// The telemetry of the conversions of images for a preview (ADR-0055).
// Neither the span nor the counter names a bucket, a key or a size.

// portImageConverter is the port that converts an image for a preview.
const portImageConverter = "image_converter"

// The values of the result label of a conversion.
const (
	conversionOK      = "ok"
	conversionRefused = "refused"
	conversionBusy    = "busy"
	conversionFailed  = "failed"
)

// newPreviewConversions is the counter of the conversions of images for a
// preview, by kind and result; every series of a converted kind is there
// from the start.
func newPreviewConversions() *prometheus.CounterVec {
	conversions := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cactusfs_preview_conversions_total",
		Help: "Conversions of an image for a preview, by kind and result (ok, refused, busy, failed).",
	}, []string{"kind", "result"})
	for _, kind := range preview.Kinds() {
		if !kind.Converted() {
			continue
		}
		for _, result := range []string{conversionOK, conversionRefused, conversionBusy, conversionFailed} {
			conversions.WithLabelValues(string(kind), result)
		}
	}
	return conversions
}

// conversionResult names the outcome of a conversion.
func conversionResult(err error) string {
	switch {
	case err == nil:
		return conversionOK
	case errors.Is(err, domain.ErrTooManyRequests):
		return conversionBusy
	case errors.Is(err, domain.ErrNotPreviewable), errors.Is(err, domain.ErrPreviewTooLarge):
		return conversionRefused
	default:
		return conversionFailed
	}
}

// InstrumentImageConverter returns the converter of images for a preview
// wrapped so that every reservation and conversion is traced and counted: a
// reservation refused is a conversion counted busy.
func (t *Telemetry) InstrumentImageConverter(next ports.ImageConverter) ports.ImageConverter {
	return &imageConverter{t: t, next: next}
}

type imageConverter struct {
	t    *Telemetry
	next ports.ImageConverter
}

func (*imageConverter) instrumented() {}

// Reserve implements ports.ImageConverter.
func (c *imageConverter) Reserve(ctx context.Context) (ports.ImageConversion, error) {
	ctx, done := c.t.call(ctx, portImageConverter, "Reserve")
	place, err := c.next.Reserve(ctx)
	done(err)
	if err != nil {
		if errors.Is(err, domain.ErrTooManyRequests) {
			// Only a TIFF is converted: a reservation is for one.
			c.t.conversions.WithLabelValues(string(preview.KindTIFF), conversionBusy).Inc()
		}
		return nil, err
	}
	return &imageConversion{t: c.t, next: place}, nil
}

// imageConversion is a place for a conversion whose conversion is traced
// and counted.
type imageConversion struct {
	t    *Telemetry
	next ports.ImageConversion
}

// ToPNG implements ports.ImageConversion.
func (v *imageConversion) ToPNG(ctx context.Context, kind preview.Kind, image []byte, limits ports.ConvertLimits) (ports.Converted, error) {
	ctx, done := v.t.call(ctx, portImageConverter, "ToPNG")
	out, err := v.next.ToPNG(ctx, kind, image, limits)
	done(err)
	label := "other"
	if kind.Converted() {
		label = string(kind)
	}
	v.t.conversions.WithLabelValues(label, conversionResult(err)).Inc()
	return out, err
}

// Release implements ports.ImageConversion.
func (v *imageConversion) Release() {
	v.next.Release()
}
