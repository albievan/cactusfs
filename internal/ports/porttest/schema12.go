package porttest

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/ports"
)

// What entry schema 12 adds to the metadata ports (ADR-0039), in memory and
// with the rules the real store applies from PLAN AC.4: a sub-bucket is a
// path, made only inside one that is there and no deeper than the
// deployment's settings allow; a sub-bucket with one inside it is not
// deleted; pages are read a level at a time; and there is no count at any
// depth (ADR-0043).

var _ ports.SubBucketSettingsStore = (*MemMetadata)(nil)

// subBucketName refuses a name no sub-bucket can have at the fake's level:
// a path from level 12, a name of one segment below it - where a path that
// would be one from 12 is domain.ErrUnavailable. The caller holds mu.
func (m *MemMetadata) subBucketName(name string) error {
	if m.level() >= ports.Level12 {
		// The depth of the settings is the creation's to judge
		// (nestable): a replaced sub-bucket keeps its place.
		return bucket.ValidateSubBucketPath(name, bucket.MaxSubBucketDepth)
	}
	err := bucket.ValidateSubBucketName(name)
	if err != nil && bucket.ValidateSubBucketPath(name, bucket.MaxSubBucketDepth) == nil {
		return fmt.Errorf("%w: sub-buckets nest from metadata level %d", domain.ErrUnavailable, ports.Level12)
	}
	return err
}

// nestable refuses the creation of a sub-bucket whose path is deeper than
// the settings allow - before its parent is looked up - or whose parent the
// bucket does not have. The caller holds mu.
func (m *MemMetadata) nestable(bucketName, path string) error {
	parent := bucket.Parent(path)
	if parent == "" {
		return nil
	}
	if err := bucket.ValidateSubBucketPath(path, m.subBucketSettings().MaxDepth); err != nil {
		return err
	}
	if _, ok := m.subs[bucketName][parent]; !ok {
		return fmt.Errorf("%w: %s/%s", domain.ErrNoSuchParentSubBucket, bucketName, parent)
	}
	return nil
}

// subBucketSettings are the settings kept, or the default; the caller holds
// mu.
func (m *MemMetadata) subBucketSettings() bucket.SubBucketSettings {
	if m.subSettings == nil {
		return bucket.DefaultSubBucketSettings()
	}
	return *m.subSettings
}

// belowLevel12 wraps domain.ErrUnavailable below the level of nested
// sub-buckets; the caller holds mu.
func (m *MemMetadata) belowLevel12() error {
	if level := m.level(); level < ports.Level12 {
		return fmt.Errorf("%w: the cluster is at metadata level %d, sub-buckets nest from %d", domain.ErrUnavailable, level, ports.Level12)
	}
	return nil
}

// GetSubBucketSettings implements ports.SubBucketSettingsStore.
func (m *MemMetadata) GetSubBucketSettings(context.Context) (bucket.SubBucketSettings, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.belowLevel12(); err != nil {
		return bucket.SubBucketSettings{}, err
	}
	return m.subBucketSettings(), nil
}

// PutSubBucketSettings implements ports.SubBucketSettingsStore.
func (m *MemMetadata) PutSubBucketSettings(ctx context.Context, settings bucket.SubBucketSettings, record audit.Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.audited(ctx, record, func() error {
		if err := m.belowLevel12(); err != nil {
			return err
		}
		if err := settings.Validate(); err != nil {
			return err
		}
		m.subSettings = &settings
		return nil
	})
}

// ListSubBucketsPage implements ports.SubBucketStore: one level of the
// sub-buckets of a bucket, a page at a time.
func (m *MemMetadata) ListSubBucketsPage(
	_ context.Context, bucketName, parent, startAfter, namePrefix string, limit int,
) ([]bucket.SubBucket, string, error) {
	if limit < 1 || limit > ports.MaxSubBucketPage {
		return nil, "", fmt.Errorf("%w: a page of %d sub-buckets, from 1 to %d", domain.ErrInvalidArgument, limit, ports.MaxSubBucketPage)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if parent != "" {
		if err := m.belowLevel12(); err != nil {
			return nil, "", err
		}
		if err := bucket.ValidateSubBucketPath(parent, bucket.MaxSubBucketDepth-1); err != nil {
			return nil, "", fmt.Errorf("%w: a parent of sub-buckets is a path of 1 to %d segments", domain.ErrInvalidArgument, bucket.MaxSubBucketDepth-1)
		}
	}
	if _, ok := m.buckets[bucketName]; !ok {
		return nil, "", fmt.Errorf("%w: %s", domain.ErrBucketNotFound, bucketName)
	}
	if _, ok := m.subs[bucketName][parent]; parent != "" && !ok {
		return nil, "", fmt.Errorf("%w: %s/%s", domain.ErrSubBucketNotFound, bucketName, parent)
	}
	var page []bucket.SubBucket
	for _, path := range slices.Sorted(maps.Keys(m.subs[bucketName])) {
		if path <= startAfter || bucket.Parent(path) != parent {
			continue
		}
		if name := path[strings.LastIndexByte(path, '/')+1:]; !strings.HasPrefix(name, namePrefix) {
			continue
		}
		if len(page) == limit {
			return page, page[len(page)-1].Name, nil
		}
		page = append(page, cloneSubBucket(m.subs[bucketName][path]))
	}
	return page, "", nil
}
