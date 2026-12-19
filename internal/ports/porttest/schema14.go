package porttest

import (
	"context"
	"fmt"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// What entry schema 14 adds (ADR-0047), in memory and with the rules of the
// real store: the last sign-in of a user, kept by MemIAM, and one read of a
// chain of sub-buckets, by MemMetadata. Settings without a limit of depth
// and sub-buckets deeper than 15 levels are in schema12.go, beside the
// rules of 12 they widen. Below ports.Level14 a sign-in records no time,
// settings without a limit and a transformations document of version 3
// (PLAN Goal AQ, refused in SetBucketConfig beside version 2) are
// domain.ErrUnavailable, and a sub-bucket deeper than 15 levels
// domain.ErrSubBucketTooDeep.

// transformationsOfVersion3 reports whether a transformations document is
// one of version 3 (PLAN Goal AQ): one with a rule that has a target prefix
// or a target suffix, which is entry schema 14's.
func transformationsOfVersion3(document []byte) bool {
	version, err := bucket.TransformationsDocumentVersion(document)
	return err == nil && version == bucket.TransformationsVersion3
}

// withSignIn returns u with the last sign-in kept of it, when it is not
// older than u; the caller holds mu.
func (m *MemIAM) withSignIn(u iam.User) iam.User {
	if at, ok := m.signIns[u.Name]; ok && !at.Before(u.CreatedAt) {
		u.LastSignInAt = at
	}
	return u
}

// PutSignIn implements ports.SessionStore: the session and, from level 14,
// the time of the sign-in, never moved back.
func (m *MemIAM) PutSignIn(_ context.Context, s ports.Session, at time.Time, record audit.Record) error {
	return m.change(record, func() error {
		if _, ok := m.users[s.User]; !ok {
			return fmt.Errorf("%w: user %s", domain.ErrEntityNotFound, s.User)
		}
		m.sessions[s.TokenHash] = s
		if m.signIns == nil {
			m.signIns = map[string]time.Time{}
		}
		if m.iamLevel() >= ports.Level14 && !at.IsZero() && at.After(m.signIns[s.User]) {
			m.signIns[s.User] = at.UTC()
		}
		return nil
	})
}

// GetSubBucketChainAccess implements ports.BucketAccessReader: the policy
// of a bucket and the registered sub-buckets of a chain down to the first
// that is not, under one hold of the lock.
func (m *MemMetadata) GetSubBucketChainAccess(_ context.Context, bucketName string, chain []string) (ports.BucketAccess, error) {
	if len(chain) > bucket.MaxUnlimitedSubBucketDepth {
		return ports.BucketAccess{}, fmt.Errorf("%w: a chain of %d sub-buckets, at most %d", domain.ErrInvalidArgument, len(chain), bucket.MaxUnlimitedSubBucketDepth)
	}
	for i, path := range chain {
		if path == "" || i > 0 && bucket.Parent(path) != chain[i-1] {
			return ports.BucketAccess{}, fmt.Errorf("%w: a chain of sub-buckets is of paths each inside the one before it", domain.ErrInvalidArgument)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.buckets[bucketName]; !ok {
		return ports.BucketAccess{}, fmt.Errorf("%w: %s", domain.ErrBucketNotFound, bucketName)
	}
	var access ports.BucketAccess
	if document := m.config[bucketName][bucket.ConfigPolicy]; len(document) > 0 {
		access.Policy = append([]byte(nil), document...)
	}
	for _, path := range chain {
		found, ok := m.subs[bucketName][path]
		if !ok {
			break
		}
		access.SubBuckets = append(access.SubBuckets, cloneSubBucket(found))
	}
	return access, nil
}
