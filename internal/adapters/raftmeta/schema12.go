package raftmeta

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/ports"
)

// Entry schema 12 (ADR-0039, ADR-0045): sub-buckets that nest, the
// deployment's settings of sub-buckets, and transformations that copy into
// a sub-bucket of their target.
//
//	subbucketsettings   "settings" -> subBucketSettingsRecord (JSON)
//
// What schema 12 changes:
//
//   - subbucket.put of schema 12 takes a path (bucket.ValidateSubBucketPath):
//     a sub-bucket nested in the one whose path is bucket.Parent of it. A
//     creation is refused deeper than the settings in the state allow
//     (domain.ErrSubBucketTooDeep) - judged before the parent is looked up -
//     and when its parent is not registered
//     (domain.ErrNoSuchParentSubBucket). A sub-bucket that is there keeps
//     its place whatever the settings say. There is no count at any depth
//     (ADR-0043). In an entry below schema 12 a name is one segment
//     (bucket.ValidateSubBucketName), as the release of schema 11 has it.
//   - subbucket.delete refuses a sub-bucket with one inside it
//     (domain.ErrSubBucketNotEmpty), whatever the schema of the entry: a
//     state below schema 12 holds no path, so the release of schema 11
//     decides alike.
//   - subbucket.settings.put keeps the settings, with its audit record.
//   - bucket.config.put of the kind "transformations" takes a document of
//     version 2 (a rule into a sub-bucket) only in an entry of schema 12;
//     in an entry or a state below it such a document is refused, as the
//     release of schema 11 refuses it.
//
// The first entry of schema 12 a state applies marks the state as schema 12:
// the release of schema 11 refuses to open it. No record of an older schema
// holds anything 12 reads differently, so nothing is rewritten.

// stateSchema12 is the state of ADR-0039 and ADR-0045: one that may hold
// nested sub-buckets, the settings of sub-buckets and transformations of
// version 2.
const stateSchema12 = 12

// cmdPutSubBucketSettings keeps the deployment's settings of sub-buckets.
const cmdPutSubBucketSettings = "subbucket.settings.put"

func subBucketSettingsBucket() []byte { return []byte("subbucketsettings") }
func subBucketSettingsKey() []byte    { return []byte("settings") }

// subBucketSettingsRecord is the settings of sub-buckets as they are stored
// and replicated.
type subBucketSettingsRecord struct {
	MaxDepth int `json:"max_depth"`
}

// subBucketSettingsCmd replaces the settings of sub-buckets.
type subBucketSettingsCmd struct {
	Settings subBucketSettingsRecord `json:"settings"`
	// Audit is the record of the change, appended in the same transaction.
	Audit *auditRecord `json:"audit,omitempty"`
}

// ofSchema12 reports whether an entry says what only schema 12 can: a
// sub-bucket whose name is a path, the settings of sub-buckets, or a
// transformations document of version 2.
func ofSchema12(e entry) bool {
	switch {
	case e.Type == cmdPutSubBucketSettings,
		e.PutSubBucket != nil && strings.Contains(e.PutSubBucket.SubBucket.Name, "/"),
		e.SetBucketConfig != nil && e.SetBucketConfig.Kind == bucket.ConfigTransformations && transformationsOfVersion2(e.SetBucketConfig.Document):
		return true
	}
	return false
}

// transformationsOfVersion2 reports whether a transformations document is
// one of version 2 (ADR-0045). A document that is not read is none: it is
// refused where it is applied, at any schema.
func transformationsOfVersion2(document []byte) bool {
	version, err := bucket.TransformationsDocumentVersion(document)
	return err == nil && version == bucket.TransformationsVersion2
}

// readSubBucketSettings returns the settings of sub-buckets in the state,
// or bucket.DefaultSubBucketSettings while none were kept.
func readSubBucketSettings(tx *bbolt.Tx) (bucket.SubBucketSettings, error) {
	holder := tx.Bucket(subBucketSettingsBucket())
	if holder == nil {
		return bucket.DefaultSubBucketSettings(), nil
	}
	raw := holder.Get(subBucketSettingsKey())
	if raw == nil {
		return bucket.DefaultSubBucketSettings(), nil
	}
	var record subBucketSettingsRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return bucket.SubBucketSettings{}, fmt.Errorf("%w: stored settings of sub-buckets: %w", domain.ErrIntegrity, err)
	}
	return bucket.SubBucketSettings{MaxDepth: record.MaxDepth}, nil
}

// applyPutSubBucketSettings keeps the settings of sub-buckets. What it
// refuses by - bucket.SubBucketSettings.Validate in an entry below schema
// 14, ValidateAllowingNoLimit from it (ADR-0047) - is part of the
// replicated format.
func applyPutSubBucketSettings(tx *bbolt.Tx, cmd subBucketSettingsCmd, schema byte) (applyResult, error) {
	settings := bucket.SubBucketSettings{MaxDepth: cmd.Settings.MaxDepth}
	if err := checkSubBucketSettings(settings, schema); err != nil {
		return applyResult{err: err}, nil
	}
	holder, err := tx.CreateBucketIfNotExists(subBucketSettingsBucket())
	if err != nil {
		return applyResult{}, err
	}
	data, err := json.Marshal(subBucketSettingsRecord{MaxDepth: settings.MaxDepth})
	if err != nil {
		return applyResult{}, err
	}
	return applyResult{}, holder.Put(subBucketSettingsKey(), data)
}

// nestable reports, as a refusal, why a sub-bucket that is not there cannot
// be created at path: deeper than the settings in the state allow - decided
// before its parent is looked up - or inside a parent the bucket does not
// have. A first-level sub-bucket is decided as in schema 11. Settings
// without a limit of depth (schema 14, ADR-0047) bound the path by its
// bytes only.
func nestable(tx *bbolt.Tx, subs *bbolt.Bucket, bucketName, path string) (*applyResult, error) {
	parent := bucket.Parent(path)
	if parent == "" {
		return nil, nil
	}
	settings, err := readSubBucketSettings(tx)
	if err != nil {
		return nil, err
	}
	deepEnough := bucket.ValidateSubBucketPath(path, settings.MaxDepth)
	if settings.Unlimited() {
		deepEnough = bucket.ValidateDeepSubBucketPath(path)
	}
	if deepEnough != nil {
		return &applyResult{err: deepEnough}, nil
	}
	if subs.Get([]byte(parent)) == nil {
		return refusal(domain.ErrNoSuchParentSubBucket, "%s/%s", bucketName, parent), nil
	}
	return nil, nil
}

// holdsSubBuckets reports whether a sub-bucket has one inside it: a key of
// the bucket's sub-buckets that begins with its path and a slash.
func holdsSubBuckets(subs *bbolt.Bucket, name string) bool {
	prefix := []byte(name + "/")
	k, _ := subs.Cursor().Seek(prefix)
	return k != nil && bytes.HasPrefix(k, prefix)
}

// checkSubBucketName refuses a name a sub-bucket cannot have in an entry of
// the schema given: a path of at most bucket.MaxSubBucketPathBytes from
// schema 14 (ADR-0047), a path of at most bucket.MaxSubBucketDepth levels
// from schema 12, one segment below it.
func checkSubBucketName(name string, schema byte) error {
	if schema >= entrySchema14 {
		return bucket.ValidateDeepSubBucketPath(name)
	}
	if schema >= entrySchema12 {
		// The depth of the settings is the creation's to judge
		// (nestable): a replaced sub-bucket keeps its place.
		return bucket.ValidateSubBucketPath(name, bucket.MaxSubBucketDepth)
	}
	return bucket.ValidateSubBucketName(name)
}

// proposableSubBucketName refuses, before anything is proposed, a name no
// schema takes: one segment is a name of every schema from 3, a path one of
// schema 12 (versionOf), which below level 12 is domain.ErrUnavailable at
// the proposer, and a path deeper than bucket.MaxSubBucketDepth levels one
// of schema 14 (ADR-0047), which putSubBucket refuses as too deep below
// level 14.
func proposableSubBucketName(name string) error {
	if bucket.ValidateSubBucketName(name) == nil {
		return nil
	}
	return bucket.ValidateDeepSubBucketPath(name)
}

// belowLevel12 wraps domain.ErrUnavailable while a member of the metadata
// group does not know entry schema 12.
func (s *Store) belowLevel12() error {
	var level byte
	err := s.use(func() (err error) {
		level, err = s.entryVersion()
		return err
	})
	if err != nil {
		return err
	}
	if level < entrySchema12 {
		return fmt.Errorf("%w: the cluster is at metadata level %d, sub-buckets nest from %d", domain.ErrUnavailable, level, ports.Level12)
	}
	return nil
}

// checkParent refuses a parent of a page of sub-buckets that cannot be one:
// below level 12 any but the first level (""), from it a path no sub-bucket
// that holds others can have - of 1 to 14 segments, and from level 14
// (ADR-0047) of at most bucket.MaxSubBucketParentBytes.
func checkParent(parent string, level func() (byte, error)) error {
	if parent == "" {
		return nil
	}
	now, err := level()
	if err != nil {
		return err
	}
	if now < entrySchema12 {
		return fmt.Errorf("%w: the cluster is at metadata level %d, sub-buckets nest from %d", domain.ErrUnavailable, now, ports.Level12)
	}
	if now >= entrySchema14 {
		return bucket.ValidateSubBucketParentPath(parent)
	}
	if err := bucket.ValidateSubBucketPath(parent, bucket.MaxSubBucketDepth-1); err != nil {
		return fmt.Errorf("%w: a parent of sub-buckets is a path of 1 to %d segments", domain.ErrInvalidArgument, bucket.MaxSubBucketDepth-1)
	}
	return nil
}

var _ ports.SubBucketSettingsStore = (*Store)(nil)

// GetSubBucketSettings implements ports.SubBucketSettingsStore.
func (s *Store) GetSubBucketSettings(ctx context.Context) (bucket.SubBucketSettings, error) {
	if err := s.belowLevel12(); err != nil {
		return bucket.SubBucketSettings{}, fmt.Errorf("raftmeta.GetSubBucketSettings: %w", err)
	}
	var settings bucket.SubBucketSettings
	err := s.view(ctx, func(tx *bbolt.Tx) (err error) {
		settings, err = readSubBucketSettings(tx)
		return err
	})
	if err != nil {
		return bucket.SubBucketSettings{}, fmt.Errorf("raftmeta.GetSubBucketSettings: %w", err)
	}
	return settings, nil
}

// PutSubBucketSettings implements ports.SubBucketSettingsStore.
func (s *Store) PutSubBucketSettings(ctx context.Context, settings bucket.SubBucketSettings, record audit.Record) error {
	// The level first, as the fake answers: below it the settings are
	// not there to be judged.
	if err := s.belowLevel12(); err != nil {
		return fmt.Errorf("raftmeta.PutSubBucketSettings: %w", err)
	}
	if settings.Unlimited() {
		// No limit is of schema 14 (ADR-0047): below it nothing is kept.
		if err := s.belowLevel14("sub-buckets without a depth limit"); err != nil {
			return fmt.Errorf("raftmeta.PutSubBucketSettings: %w", err)
		}
	}
	if err := settings.ValidateAllowingNoLimit(); err != nil {
		return fmt.Errorf("raftmeta.PutSubBucketSettings: %w", err)
	}
	trail, err := auditOf(record)
	if err != nil {
		return fmt.Errorf("raftmeta.PutSubBucketSettings: %w", err)
	}
	cmd := &subBucketSettingsCmd{Settings: subBucketSettingsRecord{MaxDepth: settings.MaxDepth}, Audit: trail}
	if _, err := s.propose(ctx, entry{Type: cmdPutSubBucketSettings, PutSubBucketSettings: cmd}); err != nil {
		return fmt.Errorf("raftmeta.PutSubBucketSettings: %w", err)
	}
	return nil
}
