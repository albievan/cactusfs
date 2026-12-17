package raftmeta

import (
	"context"
	"encoding/json"
	"fmt"

	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// Entry schema 13 (ADR-0046): upload size limits - the deployment's default
// and a user's own.
//
//	uploadsettings   "settings" -> uploadSettingsRecord (JSON)
//
// What schema 13 changes:
//
//   - upload.settings.put keeps the deployment's settings of uploads, with
//     its audit record; what it refuses by (object.UploadSettings.Validate)
//     is part of the replicated format.
//   - iam.user.put may carry a user whose record has max_upload_bytes. A
//     member of schema 12 would drop the field silently and its replica
//     would part from the others, so such an entry is of schema 13
//     (versionOf), and one that claims an older schema stops the state
//     machine (decodeEntry), as the release of schema 12 stops at an entry
//     of 13. A user without a limit is written as before, at the schema it
//     was, and encodes byte for byte as before: the field is omitted when
//     it is 0, and iam.User.Version appends nothing for it.
//
// The first entry of schema 13 a state applies marks the state as schema 13:
// the release of schema 12 refuses to open it. No record of an older schema
// holds anything 13 reads differently, so nothing is rewritten.

// stateSchema13 is the state of ADR-0046: one that may hold the settings of
// uploads and users with a limit of their own.
const stateSchema13 = 13

// cmdPutUploadSettings keeps the deployment's settings of uploads.
const cmdPutUploadSettings = "upload.settings.put"

func uploadSettingsBucket() []byte { return []byte("uploadsettings") }
func uploadSettingsKey() []byte    { return []byte("settings") }

// uploadSettingsRecord is the settings of uploads as they are stored and
// replicated.
type uploadSettingsRecord struct {
	DefaultMaxBytes int64 `json:"default_max_upload_bytes"`
}

// uploadSettingsCmd replaces the settings of uploads.
type uploadSettingsCmd struct {
	Settings uploadSettingsRecord `json:"settings"`
	// Audit is the record of the change, appended in the same transaction.
	Audit *auditRecord `json:"audit,omitempty"`
}

// ofSchema13 reports whether an entry says what only schema 13 can: the
// settings of uploads, or a user with an upload limit of their own.
func ofSchema13(e entry) bool {
	return e.Type == cmdPutUploadSettings || e.IAM != nil && e.IAM.User != nil && e.IAM.User.MaxUploadBytes != 0
}

// readUploadSettings returns the settings of uploads in the state, or
// object.DefaultUploadSettings while none were kept.
func readUploadSettings(tx *bbolt.Tx) (object.UploadSettings, error) {
	holder := tx.Bucket(uploadSettingsBucket())
	if holder == nil {
		return object.DefaultUploadSettings(), nil
	}
	raw := holder.Get(uploadSettingsKey())
	if raw == nil {
		return object.DefaultUploadSettings(), nil
	}
	var record uploadSettingsRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return object.UploadSettings{}, fmt.Errorf("%w: stored settings of uploads: %w", domain.ErrIntegrity, err)
	}
	return object.UploadSettings{DefaultMaxBytes: record.DefaultMaxBytes}, nil
}

// applyPutUploadSettings keeps the settings of uploads.
func applyPutUploadSettings(tx *bbolt.Tx, cmd uploadSettingsCmd) (applyResult, error) {
	settings := object.UploadSettings{DefaultMaxBytes: cmd.Settings.DefaultMaxBytes}
	if err := settings.Validate(); err != nil {
		return applyResult{err: err}, nil
	}
	holder, err := tx.CreateBucketIfNotExists(uploadSettingsBucket())
	if err != nil {
		return applyResult{}, err
	}
	data, err := json.Marshal(uploadSettingsRecord{DefaultMaxBytes: settings.DefaultMaxBytes})
	if err != nil {
		return applyResult{}, err
	}
	return applyResult{}, holder.Put(uploadSettingsKey(), data)
}

// checkUserLimit refuses, where a user is applied, a limit no user can
// have: 0 (none) or 1 to object.MaxMultipartSize. It is part of the
// replicated format.
func checkUserLimit(limit int64) error {
	if limit == 0 {
		return nil
	}
	return object.ValidateUploadLimit("the maximum upload size of a user", limit)
}

// belowLevel13 wraps domain.ErrUnavailable while a member of the metadata
// group does not know entry schema 13.
func (s *Store) belowLevel13() error {
	var level byte
	err := s.use(func() (err error) {
		level, err = s.entryVersion()
		return err
	})
	if err != nil {
		return err
	}
	if level < entrySchema13 {
		return fmt.Errorf("%w: the cluster is at metadata level %d, upload limits are kept from %d", domain.ErrUnavailable, level, ports.Level13)
	}
	return nil
}

var _ ports.UploadSettingsStore = (*Store)(nil)

// GetUploadSettings implements ports.UploadSettingsStore.
func (s *Store) GetUploadSettings(ctx context.Context) (object.UploadSettings, error) {
	if err := s.belowLevel13(); err != nil {
		return object.UploadSettings{}, fmt.Errorf("raftmeta.GetUploadSettings: %w", err)
	}
	var settings object.UploadSettings
	err := s.view(ctx, func(tx *bbolt.Tx) (err error) {
		settings, err = readUploadSettings(tx)
		return err
	})
	if err != nil {
		return object.UploadSettings{}, fmt.Errorf("raftmeta.GetUploadSettings: %w", err)
	}
	return settings, nil
}

// PutUploadSettings implements ports.UploadSettingsStore.
func (s *Store) PutUploadSettings(ctx context.Context, settings object.UploadSettings, record audit.Record) error {
	// The level first, as the fake answers: below it the settings are
	// not there to be judged.
	if err := s.belowLevel13(); err != nil {
		return fmt.Errorf("raftmeta.PutUploadSettings: %w", err)
	}
	if err := settings.Validate(); err != nil {
		return fmt.Errorf("raftmeta.PutUploadSettings: %w", err)
	}
	trail, err := auditOf(record)
	if err != nil {
		return fmt.Errorf("raftmeta.PutUploadSettings: %w", err)
	}
	cmd := &uploadSettingsCmd{Settings: uploadSettingsRecord{DefaultMaxBytes: settings.DefaultMaxBytes}, Audit: trail}
	if _, err := s.propose(ctx, entry{Type: cmdPutUploadSettings, PutUploadSettings: cmd}); err != nil {
		return fmt.Errorf("raftmeta.PutUploadSettings: %w", err)
	}
	return nil
}

// UploadLimitOf implements ports.UploadSettingsStore. It asks nothing of the
// level: below 13 the state holds no settings and no user with a limit, and
// the built-in default is read.
func (s *Store) UploadLimitOf(ctx context.Context, user string) (ports.UploadLimit, error) {
	var limit ports.UploadLimit
	err := s.view(ctx, func(tx *bbolt.Tx) error {
		settings, err := readUploadSettings(tx)
		if err != nil {
			return err
		}
		limit = ports.UploadLimit{Settings: settings}
		if user == "" {
			return nil
		}
		var stored userRecord
		found, err := getJSON(tx, usersBucket(), user, &stored)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: user %s", domain.ErrEntityNotFound, user)
		}
		limit.UserBytes, limit.UserCreatedAt = stored.MaxUploadBytes, stored.CreatedAt
		return nil
	})
	if err != nil {
		return ports.UploadLimit{}, fmt.Errorf("raftmeta.UploadLimitOf: %w", err)
	}
	return limit, nil
}
