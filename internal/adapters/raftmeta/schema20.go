package raftmeta

import (
	"context"
	"encoding/json"
	"fmt"

	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/throttle"
	"github.com/albievan/cactusfs/internal/ports"
)

// Entry schema 20 (ADR-0059): request throttling - the deployment's one
// document of limits and queues.
//
//	throttle   "settings" -> throttleSettingsRecord (JSON)
//
// What schema 20 changes:
//
//   - throttle.settings.put replaces the document whole, with its audit
//     record, when the revision it was based on is the one stored (the
//     apply decides the CAS, so every replica decides alike; a conflict is
//     a refusal that changes nothing and appends no record). What it
//     refuses by (throttle.Settings.Validate) is part of the replicated
//     format. A member of schema 19 would stop at the command.
//
// The first entry of schema 20 a state applies marks the state as schema 20:
// the release of schema 19 refuses to open it. No record of an older schema
// holds anything 20 reads differently, so nothing is rewritten.

// stateSchema20 is the state of ADR-0059: one that may hold the throttling
// settings.
const stateSchema20 = 20

// cmdPutThrottleSettings replaces the deployment's throttling settings.
const cmdPutThrottleSettings = "throttle.settings.put"

func throttleBucket() []byte      { return []byte("throttle") }
func throttleSettingsKey() []byte { return []byte("settings") }

// throttleLimitRecord is a throttle.Limit as it is stored and replicated.
type throttleLimitRecord struct {
	RateMilli  int64  `json:"rate_milli"`
	Burst      int    `json:"burst,omitempty"`
	Queue      string `json:"queue,omitempty"`
	MaxWaitMS  int    `json:"max_wait_ms,omitempty"`
	QueueDepth int    `json:"queue_depth,omitempty"`
}

// throttleEntryRecord is a throttle.Entry as it is stored and replicated:
// the scope by name, the key, and the limit's fields beside them.
type throttleEntryRecord struct {
	Scope string `json:"scope"`
	Key   string `json:"key"`
	throttleLimitRecord
}

// throttleDefaultsRecord are the throttle.Defaults as they are stored.
type throttleDefaultsRecord struct {
	User      throttleLimitRecord `json:"user"`
	AccessKey throttleLimitRecord `json:"access_key"`
	Address   throttleLimitRecord `json:"address"`
	Bucket    throttleLimitRecord `json:"bucket"`
}

// throttleQueueRecord is the throttle.QueueSettings as they are stored.
type throttleQueueRecord struct {
	Enabled      bool `json:"enabled"`
	MaxWaitMS    int  `json:"max_wait_ms"`
	Depth        int  `json:"depth"`
	NodeCapacity int  `json:"node_capacity"`
}

// throttleSettingsRecord is the document as it is stored and replicated.
type throttleSettingsRecord struct {
	Revision uint64                 `json:"revision"`
	Enabled  bool                   `json:"enabled"`
	Mode     string                 `json:"mode"`
	Defaults throttleDefaultsRecord `json:"defaults"`
	Queue    throttleQueueRecord    `json:"queue"`
	Entries  []throttleEntryRecord  `json:"entries"`
}

// throttleSettingsCmd replaces the document when Base is the revision
// stored; the document stored is Settings at revision Base+1 (the
// revision Settings carries is not read).
type throttleSettingsCmd struct {
	Base     uint64                 `json:"base"`
	Settings throttleSettingsRecord `json:"settings"`
	// Audit is the record of the change, appended in the same transaction.
	Audit *auditRecord `json:"audit,omitempty"`
}

func throttleLimitToRecord(l throttle.Limit) throttleLimitRecord {
	return throttleLimitRecord{RateMilli: int64(l.Rate), Burst: l.Burst, Queue: string(l.Queue), MaxWaitMS: l.MaxWaitMS, QueueDepth: l.QueueDepth}
}

func (r throttleLimitRecord) toDomain() throttle.Limit {
	return throttle.Limit{Rate: throttle.Rate(r.RateMilli), Burst: r.Burst, Queue: throttle.QueueMode(r.Queue), MaxWaitMS: r.MaxWaitMS, QueueDepth: r.QueueDepth}
}

// throttleSettingsToRecord returns the record of a document. A scope that
// has no name is written as its number's words, which the apply refuses.
func throttleSettingsToRecord(s throttle.Settings) throttleSettingsRecord {
	r := throttleSettingsRecord{
		Revision: s.Revision, Enabled: s.Enabled, Mode: string(s.Mode),
		Defaults: throttleDefaultsRecord{
			User: throttleLimitToRecord(s.Defaults.User), AccessKey: throttleLimitToRecord(s.Defaults.AccessKey),
			Address: throttleLimitToRecord(s.Defaults.Address), Bucket: throttleLimitToRecord(s.Defaults.Bucket),
		},
		Queue:   throttleQueueRecord{Enabled: s.Queue.Enabled, MaxWaitMS: s.Queue.MaxWaitMS, Depth: s.Queue.Depth, NodeCapacity: s.Queue.NodeCapacity},
		Entries: make([]throttleEntryRecord, len(s.Entries)),
	}
	for i, e := range s.Entries {
		r.Entries[i] = throttleEntryRecord{Scope: e.Scope.String(), Key: e.Key, throttleLimitRecord: throttleLimitToRecord(e.Limit)}
	}
	return r
}

// toDomain returns the document of a record. The error wraps
// throttle.ErrInvalidSettings for a scope that has no name.
func (r throttleSettingsRecord) toDomain() (throttle.Settings, error) {
	s := throttle.Settings{
		Revision: r.Revision, Enabled: r.Enabled, Mode: throttle.Mode(r.Mode),
		Defaults: throttle.Defaults{
			User: r.Defaults.User.toDomain(), AccessKey: r.Defaults.AccessKey.toDomain(),
			Address: r.Defaults.Address.toDomain(), Bucket: r.Defaults.Bucket.toDomain(),
		},
		Queue:   throttle.QueueSettings{Enabled: r.Queue.Enabled, MaxWaitMS: r.Queue.MaxWaitMS, Depth: r.Queue.Depth, NodeCapacity: r.Queue.NodeCapacity},
		Entries: make([]throttle.Entry, len(r.Entries)),
	}
	for i, e := range r.Entries {
		scope, err := throttle.ParseScope(e.Scope)
		if err != nil {
			return throttle.Settings{}, fmt.Errorf("entry %d: %w", i, err)
		}
		s.Entries[i] = throttle.Entry{Scope: scope, Key: e.Key, Limit: e.toDomain()}
	}
	return s, nil
}

// ofSchema20 reports whether an entry says what only schema 20 can: the
// throttling settings.
func ofSchema20(e entry) bool {
	return e.Type == cmdPutThrottleSettings
}

// readThrottleSettings returns the throttling settings in the state, or
// throttle.DefaultSettings while none were kept.
func readThrottleSettings(tx *bbolt.Tx) (throttle.Settings, error) {
	holder := tx.Bucket(throttleBucket())
	if holder == nil {
		return throttle.DefaultSettings(), nil
	}
	raw := holder.Get(throttleSettingsKey())
	if raw == nil {
		return throttle.DefaultSettings(), nil
	}
	var record throttleSettingsRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return throttle.Settings{}, fmt.Errorf("%w: stored throttling settings: %w", domain.ErrIntegrity, err)
	}
	settings, err := record.toDomain()
	if err != nil {
		return throttle.Settings{}, fmt.Errorf("%w: stored throttling settings: %w", domain.ErrIntegrity, err)
	}
	return settings, nil
}

// applyPutThrottleSettings replaces the throttling settings when the
// command's base is the revision stored. A conflict and a document the
// domain refuses are refusals: nothing is changed.
func applyPutThrottleSettings(tx *bbolt.Tx, cmd throttleSettingsCmd) (applyResult, error) {
	stored, err := readThrottleSettings(tx)
	if err != nil {
		return applyResult{}, err
	}
	if cmd.Base != stored.Revision {
		return applyResult{err: fmt.Errorf("%w: the throttling settings are at revision %d, not %d", domain.ErrConflict, stored.Revision, cmd.Base)}, nil
	}
	settings, err := cmd.Settings.toDomain()
	if err != nil {
		return applyResult{err: err}, nil
	}
	if err := settings.Validate(); err != nil {
		return applyResult{err: err}, nil
	}
	settings.Revision = cmd.Base + 1
	holder, err := tx.CreateBucketIfNotExists(throttleBucket())
	if err != nil {
		return applyResult{}, err
	}
	data, err := json.Marshal(throttleSettingsToRecord(settings))
	if err != nil {
		return applyResult{}, err
	}
	return applyResult{}, holder.Put(throttleSettingsKey(), data)
}

// belowLevel20 is a ports.BelowLevelError, which wraps domain.ErrUnavailable,
// while a member of the metadata group does not know entry schema 20.
func (s *Store) belowLevel20() error {
	var level byte
	err := s.use(func() (err error) {
		level, err = s.entryVersion()
		return err
	})
	if err != nil {
		return err
	}
	if level < entrySchema20 {
		return &ports.BelowLevelError{At: int(level), Needs: ports.Level20, What: "request throttling is kept"}
	}
	return nil
}

var _ ports.ThrottleSettingsStore = (*Store)(nil)

// GetThrottleSettings implements ports.ThrottleSettingsStore. It asks
// nothing of the level: below 20 the state holds no document, and the
// built-in one, which enforces nothing, is read.
func (s *Store) GetThrottleSettings(ctx context.Context) (throttle.Settings, error) {
	var settings throttle.Settings
	err := s.view(ctx, func(tx *bbolt.Tx) (err error) {
		settings, err = readThrottleSettings(tx)
		return err
	})
	if err != nil {
		return throttle.Settings{}, fmt.Errorf("raftmeta.GetThrottleSettings: %w", err)
	}
	return settings, nil
}

// LocalThrottleSettings implements ports.ThrottleSettingsStore: the state
// as this node has applied it, without asking the leader.
func (s *Store) LocalThrottleSettings(context.Context) (throttle.Settings, error) {
	var settings throttle.Settings
	err := s.peek(func(tx *bbolt.Tx) (err error) {
		settings, err = readThrottleSettings(tx)
		return err
	})
	if err != nil {
		return throttle.Settings{}, fmt.Errorf("raftmeta.LocalThrottleSettings: %w", err)
	}
	return settings, nil
}

// PutThrottleSettings implements ports.ThrottleSettingsStore.
func (s *Store) PutThrottleSettings(ctx context.Context, settings throttle.Settings, record audit.Record) (throttle.Settings, error) {
	// The level first, as the fake answers: below it the document is not
	// there to be judged.
	if err := s.belowLevel20(); err != nil {
		return throttle.Settings{}, fmt.Errorf("raftmeta.PutThrottleSettings: %w", err)
	}
	if err := settings.Validate(); err != nil {
		return throttle.Settings{}, fmt.Errorf("raftmeta.PutThrottleSettings: %w", err)
	}
	trail, err := auditOf(record)
	if err != nil {
		return throttle.Settings{}, fmt.Errorf("raftmeta.PutThrottleSettings: %w", err)
	}
	base := settings.Revision
	doc := throttleSettingsToRecord(settings)
	doc.Revision = 0
	cmd := &throttleSettingsCmd{Base: base, Settings: doc, Audit: trail}
	if _, err := s.propose(ctx, entry{Type: cmdPutThrottleSettings, PutThrottleSettings: cmd}); err != nil {
		return throttle.Settings{}, fmt.Errorf("raftmeta.PutThrottleSettings: %w", err)
	}
	stored := settings
	stored.Revision = base + 1
	stored.Entries = append([]throttle.Entry{}, settings.Entries...)
	return stored, nil
}
