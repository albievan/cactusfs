package telemetry

import (
	"context"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/ports"
)

// portSubBucketSettings is the port of the deployment's settings of
// sub-buckets (ADR-0039).
const portSubBucketSettings = "sub_bucket_settings"

// InstrumentSubBucketSettings returns the store of the settings of
// sub-buckets wrapped so that every call is traced and counted. The
// settings are a number and no secret, but they are not put on a span
// either: a span says what was asked, not what is kept.
func (t *Telemetry) InstrumentSubBucketSettings(next ports.SubBucketSettingsStore) ports.SubBucketSettingsStore {
	return &subBucketSettings{t: t, next: next}
}

type subBucketSettings struct {
	t    *Telemetry
	next ports.SubBucketSettingsStore
}

func (*subBucketSettings) instrumented() {}

// GetSubBucketSettings implements ports.SubBucketSettingsStore.
func (s *subBucketSettings) GetSubBucketSettings(ctx context.Context) (bucket.SubBucketSettings, error) {
	ctx, done := s.t.call(ctx, portSubBucketSettings, "GetSubBucketSettings")
	settings, err := s.next.GetSubBucketSettings(ctx)
	done(err)
	return settings, err
}

// PutSubBucketSettings implements ports.SubBucketSettingsStore.
func (s *subBucketSettings) PutSubBucketSettings(ctx context.Context, settings bucket.SubBucketSettings, record audit.Record) error {
	ctx, done := s.t.call(ctx, portSubBucketSettings, "PutSubBucketSettings")
	err := s.next.PutSubBucketSettings(ctx, settings, record)
	done(err)
	return err
}
