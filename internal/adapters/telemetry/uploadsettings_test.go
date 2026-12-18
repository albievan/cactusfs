package telemetry_test

import (
	"errors"
	"testing"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/albievan/cactusfs/internal/adapters/adminapi"
	"github.com/albievan/cactusfs/internal/adapters/s3api"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// TestUploadSettingsAreInstrumented: the store of the settings of uploads
// passes every call through, answers as what it wraps does, errors
// included, and counts and times each method under its port.
func TestUploadSettingsAreInstrumented(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	recorder := tracetest.NewSpanRecorder()
	tel := newTelemetry(t, recorder)
	mem := porttest.NewMemIAM()
	store := tel.InstrumentUploadSettings(mem)
	if got, err := store.GetUploadSettings(ctx); err != nil || got != object.DefaultUploadSettings() {
		t.Fatalf("GetUploadSettings of none = %+v, %v", got, err)
	}
	if err := store.PutUploadSettings(ctx, object.UploadSettings{DefaultMaxBytes: 8 << 20}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetUploadSettings(ctx); err != nil || got.DefaultMaxBytes != 8<<20 {
		t.Errorf("GetUploadSettings = %+v, %v", got, err)
	}
	if err := store.PutUploadSettings(ctx, object.UploadSettings{}, audit.Record{}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("error not passed through: %v", err)
	}
	if err := mem.PutUser(ctx, iam.User{Name: "ann", MaxUploadBytes: 1 << 20}, true, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if got, err := store.UploadLimitOf(ctx, "ann"); err != nil || got.Bytes() != 1<<20 {
		t.Errorf("UploadLimitOf = %+v, %v", got, err)
	}
	if _, err := store.UploadLimitOf(ctx, "nobody"); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("error not passed through: %v", err)
	}
	spans := map[string]bool{}
	for _, span := range recorder.Ended() {
		spans[span.Name()] = true
		for _, attribute := range span.Attributes() {
			if attribute.Value.AsString() == "ann" {
				t.Errorf("span %s names the user", span.Name())
			}
		}
	}
	for _, want := range []string{"upload_settings.GetUploadSettings", "upload_settings.PutUploadSettings", "upload_settings.UploadLimitOf"} {
		if !spans[want] {
			t.Errorf("no span %s in %v", want, spans)
		}
	}
	wantEveryMethod(t, scrape(t, tel), "upload_settings", methodsOf[ports.UploadSettingsStore]())
}

// TestUploadLimitRefusalsAreCounted: a request refused for an upload limit
// is counted under the API that refused it, and nothing else is; both
// series are there before the first.
func TestUploadLimitRefusalsAreCounted(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tel := newTelemetry(t, nil)
	if got := counts(t, tel, "cactusfs_upload_limit_refusals_total"); len(got) != 2 || got["s3"] != 0 || got["admin"] != 0 {
		t.Fatalf("before any refusal: %v", got)
	}
	tel.ObserveS3(ctx, s3api.Observation{Operation: "PutObject", Status: 400, OverUploadLimit: true})
	tel.ObserveS3(ctx, s3api.Observation{Operation: "UploadPart", Status: 400, OverUploadLimit: true})
	tel.ObserveS3(ctx, s3api.Observation{Operation: "PutObject", Status: 400})
	tel.ObserveAdmin(ctx, adminapi.Observation{Operation: "PUT /api/v1/buckets/{bucket}/objects/{key}", Status: 413, OverUploadLimit: true})
	tel.ObserveAdmin(ctx, adminapi.Observation{Operation: "PUT /api/v1/buckets/{bucket}/objects/{key}", Status: 413})
	if got := counts(t, tel, "cactusfs_upload_limit_refusals_total"); got["s3"] != 2 || got["admin"] != 1 {
		t.Errorf("after three refusals: %v", got)
	}
}
