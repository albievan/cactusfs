package telemetry_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/albievan/cactusfs/internal/adapters/telemetry"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/preview"
	"github.com/albievan/cactusfs/internal/ports"
)

// answeringConverter reserves a place unless reserve is set, and answers
// every conversion with convert.
type answeringConverter struct{ reserve, convert error }

func (c answeringConverter) Reserve(context.Context) (ports.ImageConversion, error) {
	if c.reserve != nil {
		return nil, c.reserve
	}
	return answeringConversion(c), nil
}

type answeringConversion answeringConverter

func (c answeringConversion) ToPNG(context.Context, preview.Kind, []byte, ports.ConvertLimits) (ports.Converted, error) {
	if c.convert != nil {
		return ports.Converted{}, c.convert
	}
	return ports.Converted{Body: strings.NewReader("png"), Length: 3}, nil
}

func (answeringConversion) Release() {}

// TestImageConversionsAreInstrumented: every reservation and conversion is
// passed through, traced under its port, and counted by kind and result -
// a reservation refused as busy; every series of a converted kind is there
// before the first.
func TestImageConversionsAreInstrumented(t *testing.T) {
	t.Parallel()
	recorder := tracetest.NewSpanRecorder()
	tel := newTelemetry(t, recorder)
	if got := conversionCounts(t, tel); len(got) != 4 || got["tiff/ok"] != 0 || got["tiff/busy"] != 0 {
		t.Fatalf("before any conversion: %v", got)
	}
	for _, tt := range []struct {
		kind             preview.Kind
		reserve, convert error
	}{
		{preview.KindTIFF, nil, nil},
		{preview.KindTIFF, nil, nil},
		{preview.KindTIFF, nil, fmt.Errorf("x: %w", domain.ErrNotPreviewable)},
		{preview.KindTIFF, nil, domain.ErrPreviewTooLarge},
		{preview.KindTIFF, domain.ErrTooManyRequests, nil},
		{preview.KindTIFF, context.Canceled, nil},
		{preview.KindTIFF, nil, errors.New("out of memory")},
		{preview.KindPNG, nil, domain.ErrNotPreviewable},
	} {
		place, err := tel.InstrumentImageConverter(answeringConverter{reserve: tt.reserve, convert: tt.convert}).Reserve(t.Context())
		if tt.reserve != nil {
			if !errors.Is(err, tt.reserve) || place != nil {
				t.Fatalf("Reserve = %v, %v; want %v", place, err, tt.reserve)
			}
			continue
		}
		out, err := place.ToPNG(t.Context(), tt.kind, nil, ports.ConvertLimits{})
		place.Release()
		if !errors.Is(err, tt.convert) || (tt.convert == nil && out.Length != 3) {
			t.Fatalf("ToPNG = %+v, %v; want %v", out, err, tt.convert)
		}
	}
	want := map[string]float64{"other/refused": 1, "tiff/busy": 1, "tiff/failed": 1, "tiff/ok": 2, "tiff/refused": 2}
	if got := conversionCounts(t, tel); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("counts = %v, want %v", got, want)
	}
	spans := map[string]int{}
	for _, span := range recorder.Ended() {
		spans[span.Name()]++
	}
	if spans["image_converter.Reserve"] != 8 || spans["image_converter.ToPNG"] != 6 {
		t.Errorf("spans %v, want 8 image_converter.Reserve and 6 image_converter.ToPNG", spans)
	}
	wantEveryMethod(t, scrape(t, tel), "image_converter", methodsOf[ports.ImageConverter]())
}

// conversionCounts are the counts of cactusfs_preview_conversions_total by
// kind/result.
func conversionCounts(t *testing.T, tel *telemetry.Telemetry) map[string]float64 {
	t.Helper()
	families, err := tel.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, family := range families {
		if family.GetName() != "cactusfs_preview_conversions_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if value := metric.GetCounter().GetValue(); value > 0 || labels["kind"] == "tiff" {
				out[labels["kind"]+"/"+labels["result"]] = value
			}
		}
	}
	return out
}
