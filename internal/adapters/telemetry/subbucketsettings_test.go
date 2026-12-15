package telemetry_test

import (
	"errors"
	"testing"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// TestSubBucketSettingsAreInstrumented: the store of the settings of
// sub-buckets passes every call through, answers as what it wraps does,
// errors included, and counts and times each method under its port.
func TestSubBucketSettingsAreInstrumented(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	recorder := tracetest.NewSpanRecorder()
	tel := newTelemetry(t, recorder)
	mem := porttest.NewMemMetadata()
	store := tel.InstrumentSubBucketSettings(mem)
	if got, err := store.GetSubBucketSettings(ctx); err != nil || got != bucket.DefaultSubBucketSettings() {
		t.Fatalf("GetSubBucketSettings of none = %+v, %v", got, err)
	}
	if err := store.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: 4}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetSubBucketSettings(ctx); err != nil || got.MaxDepth != 4 {
		t.Errorf("GetSubBucketSettings = %+v, %v", got, err)
	}
	if err := store.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: 16}, audit.Record{}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("error not passed through: %v", err)
	}
	spans := map[string]bool{}
	for _, span := range recorder.Ended() {
		spans[span.Name()] = true
	}
	for _, want := range []string{"sub_bucket_settings.GetSubBucketSettings", "sub_bucket_settings.PutSubBucketSettings"} {
		if !spans[want] {
			t.Errorf("no span %s in %v", want, spans)
		}
	}
	wantEveryMethod(t, scrape(t, tel), "sub_bucket_settings", methodsOf[ports.SubBucketSettingsStore]())
}
