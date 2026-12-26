package telemetry_test

import (
	"errors"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/throttle"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// TestThrottleSettingsAreInstrumented: the store of the throttling settings
// passes every call through, answers as what it wraps does, errors
// included, and counts each method under its port; it traces all but the
// read of this node's copy, without a key of the document on a span.
func TestThrottleSettingsAreInstrumented(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	recorder := tracetest.NewSpanRecorder()
	tel := newTelemetry(t, recorder)
	store := tel.InstrumentThrottleSettings(&porttest.MemThrottleSettings{})
	if got, err := store.GetThrottleSettings(ctx); err != nil || got.Revision != 0 {
		t.Fatalf("GetThrottleSettings of none = %+v, %v", got, err)
	}
	kept, err := store.PutThrottleSettings(ctx, porttest.SampleThrottleSettings(0), audit.Record{})
	if err != nil || kept.Revision != 1 {
		t.Fatalf("PutThrottleSettings = %+v, %v", kept, err)
	}
	if got, err := store.LocalThrottleSettings(ctx); err != nil || got.Revision != 1 {
		t.Errorf("LocalThrottleSettings = %+v, %v", got, err)
	}
	if _, err := store.PutThrottleSettings(ctx, porttest.SampleThrottleSettings(0), audit.Record{}); err == nil {
		t.Error("a put of a revision that moved was not refused")
	}
	bad := porttest.SampleThrottleSettings(1)
	bad.Mode = "nonsense"
	if _, err := store.PutThrottleSettings(ctx, bad, audit.Record{}); !errors.Is(err, throttle.ErrInvalidSettings) {
		t.Errorf("error not passed through: %v", err)
	}
	spans := map[string]bool{}
	for _, span := range recorder.Ended() {
		spans[span.Name()] = true
		for _, a := range span.Attributes() {
			if v := a.Value.String(); strings.Contains(v, "alice") || strings.Contains(v, "AKIA") || strings.Contains(v, "photos") {
				t.Errorf("span %s tells %s", span.Name(), v)
			}
		}
	}
	for _, want := range []string{"throttle_settings.GetThrottleSettings", "throttle_settings.PutThrottleSettings"} {
		if !spans[want] {
			t.Errorf("no span %s: %v", want, spans)
		}
	}
	// The read of this node's copy, every second on every node, is counted
	// and has no span.
	if spans["throttle_settings.LocalThrottleSettings"] {
		t.Error("LocalThrottleSettings is traced")
	}
	families, err := tel.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	counted := false
	for _, family := range families {
		if family.GetName() != "cactusfs_port_calls_total" {
			continue
		}
		for _, m := range family.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "method" && l.GetValue() == "LocalThrottleSettings" {
					counted = true
				}
			}
		}
	}
	if !counted {
		t.Error("LocalThrottleSettings is not counted")
	}
}
