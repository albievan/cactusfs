package telemetry

import (
	"context"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/throttle"
	"github.com/albievan/cactusfs/internal/ports"
)

// portThrottleSettings is the port of the deployment's throttling settings
// (ADR-0059).
const portThrottleSettings = "throttle_settings"

// InstrumentThrottleSettings returns the store of the throttling settings
// wrapped so that every call is traced and counted. Nothing of the document
// - a limit, a user, a key, an address - is put on a span.
func (t *Telemetry) InstrumentThrottleSettings(next ports.ThrottleSettingsStore) ports.ThrottleSettingsStore {
	return &throttleSettings{t: t, next: next}
}

type throttleSettings struct {
	t    *Telemetry
	next ports.ThrottleSettingsStore
}

func (*throttleSettings) instrumented() {}

// GetThrottleSettings implements ports.ThrottleSettingsStore.
func (s *throttleSettings) GetThrottleSettings(ctx context.Context) (throttle.Settings, error) {
	ctx, done := s.t.call(ctx, portThrottleSettings, "GetThrottleSettings")
	settings, err := s.next.GetThrottleSettings(ctx)
	done(err)
	return settings, err
}

// LocalThrottleSettings implements ports.ThrottleSettingsStore. It is
// counted and timed without a span: every node reads it every second, and
// a trace of each read would be noise, not a request.
func (s *throttleSettings) LocalThrottleSettings(ctx context.Context) (throttle.Settings, error) {
	done := s.t.count(portThrottleSettings, "LocalThrottleSettings")
	settings, err := s.next.LocalThrottleSettings(ctx)
	done(err)
	return settings, err
}

// PutThrottleSettings implements ports.ThrottleSettingsStore.
func (s *throttleSettings) PutThrottleSettings(ctx context.Context, settings throttle.Settings, record audit.Record) (throttle.Settings, error) {
	ctx, done := s.t.call(ctx, portThrottleSettings, "PutThrottleSettings")
	kept, err := s.next.PutThrottleSettings(ctx, settings, record)
	done(err)
	return kept, err
}
