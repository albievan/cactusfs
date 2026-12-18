package porttest

import (
	"context"
	"fmt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// What entry schema 13 adds to the identities (ADR-0046), in memory and with
// the rules of the real store: the deployment's settings of uploads, and a
// user with an upload limit of their own. Below ports.Level13 setting either
// is domain.ErrUnavailable and changes nothing; the limit an upload is held
// to is read all the same, and is the built-in default.

var _ ports.UploadSettingsStore = (*MemIAM)(nil)

// newestIAMLevel is the level of a MemIAM whose IAMLevel is not set.
const newestIAMLevel = ports.Level14

// iamLevel is IAMLevel, or the newest; the caller holds mu.
func (m *MemIAM) iamLevel() int {
	if m.IAMLevel == 0 {
		return newestIAMLevel
	}
	return m.IAMLevel
}

// IdentitiesLevel returns the metadata level of the fake's cluster as its
// identities see it: IAMLevel, or the newest.
func (m *MemIAM) IdentitiesLevel() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.iamLevel()
}

// belowLevel13 wraps domain.ErrUnavailable below the level of upload
// limits; the caller holds mu.
func (m *MemIAM) belowLevel13() error {
	if level := m.iamLevel(); level < ports.Level13 {
		return fmt.Errorf("%w: the cluster is at metadata level %d, upload limits are kept from %d", domain.ErrUnavailable, level, ports.Level13)
	}
	return nil
}

// uploadSettingsNow are the settings kept, or the default; the caller holds
// mu.
func (m *MemIAM) uploadSettingsNow() object.UploadSettings {
	if m.uploadSettings == nil {
		return object.DefaultUploadSettings()
	}
	return *m.uploadSettings
}

// GetUploadSettings implements ports.UploadSettingsStore.
func (m *MemIAM) GetUploadSettings(context.Context) (object.UploadSettings, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.belowLevel13(); err != nil {
		return object.UploadSettings{}, err
	}
	return m.uploadSettingsNow(), nil
}

// PutUploadSettings implements ports.UploadSettingsStore.
func (m *MemIAM) PutUploadSettings(_ context.Context, settings object.UploadSettings, record audit.Record) error {
	return m.change(record, func() error {
		if err := m.belowLevel13(); err != nil {
			return err
		}
		if err := settings.Validate(); err != nil {
			return err
		}
		m.uploadSettings = &settings
		return nil
	})
}

// UploadLimitOf implements ports.UploadSettingsStore.
func (m *MemIAM) UploadLimitOf(_ context.Context, user string) (ports.UploadLimit, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	limit := ports.UploadLimit{Settings: m.uploadSettingsNow()}
	if user == "" {
		return limit, nil
	}
	stored, ok := m.users[user]
	if !ok {
		return ports.UploadLimit{}, fmt.Errorf("%w: user %s", domain.ErrEntityNotFound, user)
	}
	limit.UserBytes, limit.UserCreatedAt = stored.MaxUploadBytes, stored.CreatedAt
	return limit, nil
}
