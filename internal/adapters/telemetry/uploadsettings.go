package telemetry

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// portUploadSettings is the port of the deployment's settings of uploads and
// of the upload limit a user is held to (ADR-0046).
const portUploadSettings = "upload_settings"

// The values of the api label of the refusals for an upload limit.
const (
	apiS3    = "s3"
	apiAdmin = "admin"
)

// newUploadLimitRefusals is the counter of the uploads refused for being
// larger than the caller's upload limit (ADR-0046), by the API that refused
// them; both series are there from the start.
func newUploadLimitRefusals() *prometheus.CounterVec {
	refusals := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cactusfs_upload_limit_refusals_total",
		Help: "Uploads refused for being larger than the caller's upload limit, by the API that refused them.",
	}, []string{"api"})
	for _, api := range []string{apiS3, apiAdmin} {
		refusals.WithLabelValues(api)
	}
	return refusals
}

// InstrumentUploadSettings returns the store of the settings of uploads
// wrapped so that every call is traced and counted. Neither a limit nor a
// user's name is put on a span: a span says what was asked, not of whom or
// what is kept.
func (t *Telemetry) InstrumentUploadSettings(next ports.UploadSettingsStore) ports.UploadSettingsStore {
	return &uploadSettings{t: t, next: next}
}

type uploadSettings struct {
	t    *Telemetry
	next ports.UploadSettingsStore
}

func (*uploadSettings) instrumented() {}

// GetUploadSettings implements ports.UploadSettingsStore.
func (s *uploadSettings) GetUploadSettings(ctx context.Context) (object.UploadSettings, error) {
	ctx, done := s.t.call(ctx, portUploadSettings, "GetUploadSettings")
	settings, err := s.next.GetUploadSettings(ctx)
	done(err)
	return settings, err
}

// PutUploadSettings implements ports.UploadSettingsStore.
func (s *uploadSettings) PutUploadSettings(ctx context.Context, settings object.UploadSettings, record audit.Record) error {
	ctx, done := s.t.call(ctx, portUploadSettings, "PutUploadSettings")
	err := s.next.PutUploadSettings(ctx, settings, record)
	done(err)
	return err
}

// UploadLimitOf implements ports.UploadSettingsStore.
func (s *uploadSettings) UploadLimitOf(ctx context.Context, user string) (ports.UploadLimit, error) {
	ctx, done := s.t.call(ctx, portUploadSettings, "UploadLimitOf")
	limit, err := s.next.UploadLimitOf(ctx, user)
	done(err)
	return limit, err
}
