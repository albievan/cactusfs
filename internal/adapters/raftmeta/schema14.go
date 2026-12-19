package raftmeta

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/ports"
)

// Entry schema 14 (ADR-0047): the last sign-in of a user, and sub-buckets
// without a limit of depth.
//
//	usersignins   user name -> signInRecord (JSON)
//
// What schema 14 changes:
//
//   - session.put may carry signed_in_at: the time a successful sign-in
//     opened the session. Applying it records the time under the user's
//     name in the same transaction as the session and its audit record,
//     held to the time of the entry (no later than the leader's stamp, so
//     that a gateway whose clock runs ahead cannot keep it in the future),
//     never moving it back in time. A member of schema 13 would drop the
//     field and its replica would part from the others, so such an entry is
//     of schema 14 (versionOf), and one that claims an older schema stops
//     the state machine (decodeEntry). iam.user.delete removes the record
//     whatever the schema of its entry: a state below 14 has none.
//   - subbucket.settings.put may keep a depth of 0
//     (bucket.UnlimitedSubBucketDepth): no limit, a path of at most
//     bucket.MaxSubBucketPathBytes. In an entry below 14 the settings are
//     judged as schema 12 judges them (bucket.SubBucketSettings.Validate),
//     and 0 is refused, as the release of schema 13 refuses it.
//   - subbucket.put may name a path deeper than bucket.MaxSubBucketDepth
//     levels (bucket.ValidateDeepSubBucketPath); a creation is still judged
//     against the settings in the state - with no limit, by its bytes only.
//     In an entry below 14 such a path is refused as too deep, as the
//     release of schema 13 refuses it.
//   - bucket.config.put may set a transformations document of version 3
//     (bucket.TransformationsVersion3, PLAN Goal AQ): a rule with a target
//     prefix or a target suffix, sub-buckets around the item. The release
//     of schema 13 does not read such a document, so the entry is of
//     schema 14 (versionOf), it is proposed only at level 14 (belowLevel14
//     in SetBucketConfig, ErrUnavailable), and checkTransformations refuses
//     it in an entry or a state below 14 on every member alike.
//
// The first entry of schema 14 a state applies marks the state as schema 14:
// the release of schema 13 refuses to open it. No record of an older schema
// holds anything 14 reads differently, so nothing is rewritten.

// stateSchema14 is the state of ADR-0047: one that may hold the last
// sign-ins of users, settings without a limit of depth and sub-buckets
// deeper than 15 levels.
const stateSchema14 = 14

func userSignInsBucket() []byte { return []byte("usersignins") }

// signInRecord is the last sign-in of a user, as it is stored.
type signInRecord struct {
	At time.Time `json:"at"`
}

// ofSchema14 reports whether an entry says what only schema 14 can: a
// session.put with the time of a sign-in, settings of sub-buckets without a
// limit of depth, a sub-bucket deeper than bucket.MaxSubBucketDepth
// levels, or a transformations document of version 3.
func ofSchema14(e entry) bool {
	switch {
	case e.IAM != nil && !e.IAM.SignedInAt.IsZero(),
		e.PutSubBucketSettings != nil && e.PutSubBucketSettings.Settings.MaxDepth == bucket.UnlimitedSubBucketDepth,
		e.PutSubBucket != nil && bucket.Depth(e.PutSubBucket.SubBucket.Name) > bucket.MaxSubBucketDepth,
		e.SetBucketConfig != nil && e.SetBucketConfig.Kind == bucket.ConfigTransformations && transformationsOfVersion3(e.SetBucketConfig.Document):
		return true
	}
	return false
}

// transformationsOfVersion3 reports whether a transformations document is
// one of version 3 (PLAN Goal AQ). A document that is not read is none: it
// is refused where it is applied, at any schema.
func transformationsOfVersion3(document []byte) bool {
	version, err := bucket.TransformationsDocumentVersion(document)
	return err == nil && version == bucket.TransformationsVersion3
}

// recordSignIn keeps the time a user signed in at, unless the time kept is
// as new or newer. The caller has made sure the user exists.
func recordSignIn(tx *bbolt.Tx, user string, at time.Time) error {
	holder, err := tx.CreateBucketIfNotExists(userSignInsBucket())
	if err != nil {
		return err
	}
	var stored signInRecord
	if raw := holder.Get([]byte(user)); raw != nil {
		if err := json.Unmarshal(raw, &stored); err != nil {
			return fmt.Errorf("%w: stored sign-in of %s: %w", domain.ErrIntegrity, user, err)
		}
	}
	if !at.After(stored.At) {
		return nil
	}
	data, err := json.Marshal(signInRecord{At: at.UTC()})
	if err != nil {
		return err
	}
	return holder.Put([]byte(user), data)
}

// forgetSignIn removes the last sign-in of a user, when there is one.
func forgetSignIn(tx *bbolt.Tx, user string) error {
	holder := tx.Bucket(userSignInsBucket())
	if holder == nil {
		return nil
	}
	return holder.Delete([]byte(user))
}

// lastSignIn returns the last sign-in of a user made at createdAt: zero when
// none is kept, or the one kept is older than the user - a sign-in of a user
// of the same name before (ADR-0047).
func lastSignIn(tx *bbolt.Tx, user string, createdAt time.Time) (time.Time, error) {
	holder := tx.Bucket(userSignInsBucket())
	if holder == nil {
		return time.Time{}, nil
	}
	raw := holder.Get([]byte(user))
	if raw == nil {
		return time.Time{}, nil
	}
	var stored signInRecord
	if err := json.Unmarshal(raw, &stored); err != nil {
		return time.Time{}, fmt.Errorf("%w: stored sign-in of %s: %w", domain.ErrIntegrity, user, err)
	}
	if stored.At.Before(createdAt) {
		return time.Time{}, nil
	}
	return stored.At, nil
}

// checkSubBucketSettings refuses, where they are applied, settings an entry
// of the schema given cannot keep: from 14 a depth of 0 too.
func checkSubBucketSettings(settings bucket.SubBucketSettings, schema byte) error {
	if schema >= entrySchema14 {
		return settings.ValidateAllowingNoLimit()
	}
	return settings.Validate()
}

// level returns the metadata level: the newest entry schema every member of
// the group understands.
func (s *Store) level() (byte, error) {
	var level byte
	err := s.use(func() (err error) {
		level, err = s.entryVersion()
		return err
	})
	return level, err
}

// belowLevel14 is a ports.BelowLevelError, which wraps domain.ErrUnavailable,
// while a member of the metadata group does not know entry schema 14; what
// needs the level is said in words.
func (s *Store) belowLevel14(what string) error {
	level, err := s.level()
	if err != nil {
		return err
	}
	if level < entrySchema14 {
		return &ports.BelowLevelError{At: int(level), Needs: ports.Level14, What: what}
	}
	return nil
}

// PutSignIn implements ports.SessionStore: from level 14 the session and the
// time of the sign-in in one entry; below it the session alone. Which of the
// two is written is decided where the entry is written for the level
// (heldTo), at every attempt of propose: a leader that refuses schema 14
// gets the session alone.
func (s *Store) PutSignIn(ctx context.Context, session ports.Session, at time.Time, record audit.Record) error {
	c := iamCmd{Session: sessionToRecord(session)}
	if !at.IsZero() {
		c.SignedInAt = at.UTC()
	}
	return s.proposeIAM(ctx, "PutSignIn", cmdPutSession, c, record)
}

// GetSubBucketChainAccess implements ports.BucketAccessReader: the policy of
// a bucket and the registered sub-buckets of a chain down to the first that
// is not, in one read transaction once the state reflects everything
// committed before the call - one question to the leader, whatever the
// depth (ADR-0047).
func (s *Store) GetSubBucketChainAccess(ctx context.Context, bucketName string, chain []string) (ports.BucketAccess, error) {
	if err := checkChain(chain); err != nil {
		return ports.BucketAccess{}, fmt.Errorf("raftmeta.GetSubBucketChainAccess: %w", err)
	}
	var access ports.BucketAccess
	err := s.view(ctx, func(tx *bbolt.Tx) (err error) {
		access, err = readChainAccess(tx, bucketName, chain)
		return err
	})
	if err != nil {
		return ports.BucketAccess{}, fmt.Errorf("raftmeta.GetSubBucketChainAccess: %w", err)
	}
	return access, nil
}

// readChainAccess reads the policy of a bucket and the registered
// sub-buckets of a chain, outermost first, down to the first that is not.
// The bucket's record is decoded once and its sub-buckets opened once,
// whatever the length of the chain: each level is one Get and the decode of
// its own record. The error wraps domain.ErrBucketNotFound.
func readChainAccess(tx *bbolt.Tx, bucketName string, chain []string) (ports.BucketAccess, error) {
	var access ports.BucketAccess
	b, err := readBucket(tx, bucketName)
	if err != nil {
		return ports.BucketAccess{}, err
	}
	if b == nil {
		return ports.BucketAccess{}, fmt.Errorf("%w: %s", domain.ErrBucketNotFound, bucketName)
	}
	if document := b.Config[bucket.ConfigPolicy]; len(document) > 0 {
		access.Policy = append([]byte(nil), document...)
	}
	if len(chain) == 0 {
		return access, nil
	}
	subs, err := lazyNested(tx, subBucketsBucket(), bucketName, false)
	if err != nil || subs == nil {
		return access, err
	}
	for _, path := range chain {
		raw := subs.Get([]byte(path))
		if raw == nil {
			break
		}
		var record subBucketRecord
		if err := json.Unmarshal(raw, &record); err != nil {
			return ports.BucketAccess{}, fmt.Errorf("%w: stored sub-bucket: %w", domain.ErrIntegrity, err)
		}
		// The policy was decoded into memory of its own, not the
		// transaction's: it is the caller's without another copy.
		access.SubBuckets = append(access.SubBuckets, bucket.SubBucket{Name: record.Name, CreatedAt: record.CreatedAt, Policy: record.Policy})
	}
	return access, nil
}

// checkChain refuses a chain no key can have: more than
// bucket.MaxUnlimitedSubBucketDepth paths, an empty path, or one that is not
// inside the one before it. The first may be at any level: a reader asks
// from the first level it does not know.
func checkChain(chain []string) error {
	if len(chain) > bucket.MaxUnlimitedSubBucketDepth {
		return fmt.Errorf("%w: a chain of %d sub-buckets, at most %d", domain.ErrInvalidArgument, len(chain), bucket.MaxUnlimitedSubBucketDepth)
	}
	for i, path := range chain {
		if path == "" || i > 0 && bucket.Parent(path) != chain[i-1] {
			return fmt.Errorf("%w: a chain of sub-buckets is of paths each inside the one before it", domain.ErrInvalidArgument)
		}
	}
	return nil
}
