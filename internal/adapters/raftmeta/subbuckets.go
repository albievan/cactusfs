package raftmeta

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// Sub-buckets in the state (ADR-0017).
//
//	subbuckets/<bucket>   sub-bucket name -> subBucketRecord
//
// A sub-bucket is a name registered with its bucket, and a policy. Its
// objects are keys of the bucket like any other: nothing in the object index
// knows of it. The bucket exists in the state only once a sub-bucket was
// registered (schema 3).

const (
	cmdPutSubBucket    = "subbucket.put"
	cmdDeleteSubBucket = "subbucket.delete"
)

func subBucketsBucket() []byte { return []byte("subbuckets") }

// subBucketRecord is a sub-bucket as it is stored and replicated.
type subBucketRecord struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	// Policy is the policy document as it was sent; none when empty.
	Policy []byte `json:"policy,omitempty"`
}

func (r subBucketRecord) toDomain() bucket.SubBucket {
	return bucket.SubBucket{Name: r.Name, CreatedAt: r.CreatedAt, Policy: bytes.Clone(r.Policy)}
}

// subBucketCmd registers a sub-bucket, or replaces the policy of one.
type subBucketCmd struct {
	Bucket    string          `json:"bucket"`
	SubBucket subBucketRecord `json:"sub_bucket"`
	// Create puts it only if the bucket has none of that name (schema 8,
	// ADR-0038): otherwise domain.ErrSubBucketExists, decided here.
	Create bool `json:"create,omitempty"`
	// Audit is the record of the change, appended in the same transaction.
	Audit *auditRecord `json:"audit,omitempty"`
}

// subBucketRefCmd names a sub-bucket: to delete it.
type subBucketRefCmd struct {
	Bucket string `json:"bucket"`
	Name   string `json:"name"`
	// NoPolicy removes it only if it has no policy of its own (schema 8,
	// ADR-0038): otherwise domain.ErrConflict, decided here - removing a
	// policy can widen access.
	NoPolicy bool         `json:"no_policy,omitempty"`
	Audit    *auditRecord `json:"audit,omitempty"`
}

// audited returns what turns the outcome of a change into the outcome of
// the entry: when the change took effect and came with an audit record, the
// record is appended in the same transaction, as applyIAM does it. A change
// the state machine refused is not audited, here or by the proposers that
// use this today: SubBucketService and TagDefinitionService answer such a
// refusal (a full or non-empty sub-bucket, a definition a rule needs, a
// full catalogue) to their caller and record nothing. Only a refusal by the
// authorizer, before anything is proposed, is in the audit trail.
func audited(tx *bbolt.Tx, record *auditRecord) func(applyResult, error) (applyResult, error) {
	return func(result applyResult, err error) (applyResult, error) {
		if err != nil || result.err != nil || record == nil {
			return result, err
		}
		event, err := appendAudit(tx, *record)
		if err != nil {
			return applyResult{}, err
		}
		result.events = append(result.events, event)
		return result, nil
	}
}

// applyPutSubBucket registers a sub-bucket or replaces the policy of one
// that is registered. In a state below schema 11, how many a bucket has is
// counted here, where every replica counts the same; in a state of schema 11
// - raised, in log order, by the first entry of schema 11, before it is
// applied - there is no limit, whatever the schema byte of the entry
// (ADR-0043): the release of schema 10 cannot open such a state, so every
// member that applies the entry decides alike. What the policy means is the business of whoever
// reads it; the state machine checks that it is of a size it keeps.
//
// From entry schema 12 a name may be a path (ADR-0039; schema12.go): a
// creation is judged against the settings of sub-buckets in the state and
// needs its parent; below it a name is one segment.
//
// What it refuses by - bucket.ValidateSubBucketName below entry schema 12
// and bucket.ValidateSubBucketPath from it, iam.MaxPolicyBytes,
// bucket.MaxSubBuckets below state schema 11, the depth of the settings and
// the parent - is part of the replicated format: changing any of it needs a
// rise of the entry schema.
func applyPutSubBucket(tx *bbolt.Tx, cmd subBucketCmd, now applied) (applyResult, error) {
	b, err := readBucket(tx, cmd.Bucket)
	if err != nil {
		return applyResult{}, err
	}
	if b == nil {
		return refuse(domain.ErrBucketNotFound, "%s", cmd.Bucket)
	}
	sub := cmd.SubBucket
	if err := checkSubBucketName(sub.Name, now.schema); err != nil {
		return applyResult{err: err}, nil
	}
	if len(sub.Policy) > iam.MaxPolicyBytes {
		return refuse(domain.ErrInvalidArgument, "sub-bucket policy of %d bytes", len(sub.Policy))
	}
	subs, err := lazyNested(tx, subBucketsBucket(), cmd.Bucket, true)
	if err != nil {
		return applyResult{}, err
	}
	if raw := subs.Get([]byte(sub.Name)); raw != nil {
		if cmd.Create {
			return refuse(domain.ErrSubBucketExists, "%s/%s", cmd.Bucket, sub.Name)
		}
		// It is the policy that is replaced: the sub-bucket is as old as
		// it was.
		var stored subBucketRecord
		if err := json.Unmarshal(raw, &stored); err != nil {
			return applyResult{}, fmt.Errorf("%w: stored sub-bucket: %w", domain.ErrIntegrity, err)
		}
		sub.CreatedAt = stored.CreatedAt
	} else if readStateSchema(tx) < stateSchema11 {
		count := 0
		c := subs.Cursor()
		for k, _ := c.First(); k != nil && count < bucket.MaxSubBuckets; k, _ = c.Next() {
			count++
		}
		if count >= bucket.MaxSubBuckets {
			return refuse(domain.ErrTooManySubBuckets, "bucket %s has %d", cmd.Bucket, bucket.MaxSubBuckets)
		}
	} else if refused, err := nestable(tx, subs, cmd.Bucket, sub.Name); err != nil || refused != nil {
		if refused != nil {
			return *refused, nil
		}
		return applyResult{}, err
	}
	if len(sub.Policy) == 0 {
		sub.Policy = nil
	}
	data, err := json.Marshal(sub)
	if err != nil {
		return applyResult{}, err
	}
	return applyResult{}, subs.Put([]byte(sub.Name), data)
}

// holdsKeyUnder reports whether an index whose keys begin with object keys -
// plain, or encoded as encodeKey does - has one under prefix. The prefix of
// a sub-bucket has no zero byte, so both encodings of it are the prefix
// itself.
func holdsKeyUnder(index *bbolt.Bucket, prefix []byte) bool {
	if index == nil {
		return false
	}
	k, _ := index.Cursor().Seek(prefix)
	return k != nil && bytes.HasPrefix(k, prefix)
}

// applyDeleteSubBucket removes a sub-bucket that holds nothing. Whether it
// does is decided here, against the state as this entry finds it, as it is
// for a bucket: a put that was committed a moment before is seen.
func applyDeleteSubBucket(tx *bbolt.Tx, cmd subBucketRefCmd) (applyResult, error) {
	b, err := readBucket(tx, cmd.Bucket)
	if err != nil {
		return applyResult{}, err
	}
	if b == nil {
		return refuse(domain.ErrBucketNotFound, "%s", cmd.Bucket)
	}
	subs, err := lazyNested(tx, subBucketsBucket(), cmd.Bucket, false)
	if err != nil {
		return applyResult{}, err
	}
	raw := []byte(nil)
	if subs != nil {
		raw = subs.Get([]byte(cmd.Name))
	}
	if raw == nil {
		return refuse(domain.ErrSubBucketNotFound, "%s/%s", cmd.Bucket, cmd.Name)
	}
	if cmd.NoPolicy {
		var stored subBucketRecord
		if err := json.Unmarshal(raw, &stored); err != nil {
			return applyResult{}, fmt.Errorf("%w: stored sub-bucket: %w", domain.ErrIntegrity, err)
		}
		if len(stored.Policy) > 0 {
			return refuse(domain.ErrConflict, "sub-bucket %s/%s has a policy of its own", cmd.Bucket, cmd.Name)
		}
	}
	// Empty means: no object, no version that is no longer current, no
	// delete marker, no upload in progress. The first is in "objects", the
	// next two in "versions", the last in the listing order of uploads.
	prefix := []byte(bucket.SubBucket{Name: cmd.Name}.Prefix())
	for _, parent := range [][]byte{objectsBucket(), versionsBucket(), uploadKeysBucket()} {
		if holder := tx.Bucket(parent); holder != nil && holdsKeyUnder(holder.Bucket([]byte(cmd.Bucket)), prefix) {
			return refuse(domain.ErrSubBucketNotEmpty, "%s/%s", cmd.Bucket, cmd.Name)
		}
	}
	// Nor one with a sub-bucket inside it (ADR-0039). A state below schema
	// 12 holds no path, so this finds none there.
	if holdsSubBuckets(subs, cmd.Name) {
		return refuse(domain.ErrSubBucketNotEmpty, "%s/%s has sub-buckets", cmd.Bucket, cmd.Name)
	}
	return applyResult{}, subs.Delete([]byte(cmd.Name))
}

var _ ports.SubBucketStore = (*Store)(nil)

// auditOf returns the audit record a change carries in its entry: none when
// the record has no actor.
func auditOf(record audit.Record) (*auditRecord, error) {
	if record.Actor == "" {
		return nil, nil
	}
	if err := record.Validate(); err != nil {
		return nil, err
	}
	return auditToRecord(record), nil
}

// PutSubBucket implements ports.SubBucketStore.
func (s *Store) PutSubBucket(ctx context.Context, bucketName string, sub bucket.SubBucket, record audit.Record) error {
	return s.putSubBucket(ctx, "PutSubBucket", bucketName, sub, false, record)
}

// CreateSubBucket implements ports.SubBucketStore.
func (s *Store) CreateSubBucket(ctx context.Context, bucketName string, sub bucket.SubBucket, record audit.Record) error {
	return s.putSubBucket(ctx, "CreateSubBucket", bucketName, sub, true, record)
}

func (s *Store) putSubBucket(ctx context.Context, op, bucketName string, sub bucket.SubBucket, create bool, record audit.Record) error {
	// What can be refused without looking at the state is refused before
	// anything is proposed: the first entry of schema 3 a state applies is
	// where going back to the release before ends, whether the entry took
	// effect or not. A path is a name of schema 12 (ADR-0039), and below
	// level 12 it is refused as unavailable when it is proposed.
	if err := proposableSubBucketName(sub.Name); err != nil {
		return fmt.Errorf("raftmeta.%s: %w", op, err)
	}
	if depth := bucket.Depth(sub.Name); depth > bucket.MaxSubBucketDepth {
		// Deeper than 15 levels is of schema 14 (ADR-0047): below it the
		// path is too deep, as the release of schema 13 says.
		level, err := s.level()
		if err != nil {
			return fmt.Errorf("raftmeta.%s: %w", op, err)
		}
		if level < entrySchema14 {
			return fmt.Errorf("raftmeta.%s: %w: %d levels, and the cluster allows %d below metadata level %d", op, domain.ErrSubBucketTooDeep, depth, bucket.MaxSubBucketDepth, ports.Level14)
		}
	}
	if len(sub.Policy) > iam.MaxPolicyBytes {
		return fmt.Errorf("raftmeta.%s: %w: sub-bucket policy of %d bytes, at most %d", op, domain.ErrInvalidArgument, len(sub.Policy), iam.MaxPolicyBytes)
	}
	trail, err := auditOf(record)
	if err != nil {
		return fmt.Errorf("raftmeta.%s: %w", op, err)
	}
	cmd := &subBucketCmd{
		Bucket: bucketName, Audit: trail, Create: create,
		SubBucket: subBucketRecord{Name: sub.Name, CreatedAt: sub.CreatedAt.UTC(), Policy: sub.Policy},
	}
	if _, err := s.propose(ctx, entry{Type: cmdPutSubBucket, PutSubBucket: cmd}); err != nil {
		return fmt.Errorf("raftmeta.%s: %w", op, err)
	}
	return nil
}

// DeleteSubBucket implements ports.SubBucketStore.
func (s *Store) DeleteSubBucket(ctx context.Context, bucketName, name string, record audit.Record) error {
	return s.deleteSubBucket(ctx, "DeleteSubBucket", bucketName, name, false, record)
}

// DeleteSubBucketWithoutPolicy implements ports.SubBucketStore.
func (s *Store) DeleteSubBucketWithoutPolicy(ctx context.Context, bucketName, name string, record audit.Record) error {
	return s.deleteSubBucket(ctx, "DeleteSubBucketWithoutPolicy", bucketName, name, true, record)
}

func (s *Store) deleteSubBucket(ctx context.Context, op, bucketName, name string, noPolicy bool, record audit.Record) error {
	trail, err := auditOf(record)
	if err != nil {
		return fmt.Errorf("raftmeta.%s: %w", op, err)
	}
	cmd := &subBucketRefCmd{Bucket: bucketName, Name: name, NoPolicy: noPolicy, Audit: trail}
	if _, err := s.propose(ctx, entry{Type: cmdDeleteSubBucket, DeleteSubBucket: cmd}); err != nil {
		return fmt.Errorf("raftmeta.%s: %w", op, err)
	}
	return nil
}

// readSubBuckets visits the sub-buckets of a bucket in name order. The error
// wraps domain.ErrBucketNotFound.
func readSubBuckets(tx *bbolt.Tx, bucketName string, visit func(subBucketRecord)) error {
	if b, err := readBucket(tx, bucketName); err != nil {
		return err
	} else if b == nil {
		return fmt.Errorf("%w: %s", domain.ErrBucketNotFound, bucketName)
	}
	subs, err := lazyNested(tx, subBucketsBucket(), bucketName, false)
	if err != nil || subs == nil {
		return err
	}
	return subs.ForEach(func(_, raw []byte) error {
		var record subBucketRecord
		if err := json.Unmarshal(raw, &record); err != nil {
			return fmt.Errorf("%w: stored sub-bucket: %w", domain.ErrIntegrity, err)
		}
		visit(record)
		return nil
	})
}

// readSubBucket returns one sub-bucket of a bucket, or nil: one record is
// read, whatever the number the bucket has. The error wraps
// domain.ErrBucketNotFound.
func readSubBucket(tx *bbolt.Tx, bucketName, name string) (*bucket.SubBucket, error) {
	if b, err := readBucket(tx, bucketName); err != nil {
		return nil, err
	} else if b == nil {
		return nil, fmt.Errorf("%w: %s", domain.ErrBucketNotFound, bucketName)
	}
	if name == "" {
		return nil, nil
	}
	subs, err := lazyNested(tx, subBucketsBucket(), bucketName, false)
	if err != nil || subs == nil {
		return nil, err
	}
	raw := subs.Get([]byte(name))
	if raw == nil {
		return nil, nil
	}
	var record subBucketRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil, fmt.Errorf("%w: stored sub-bucket: %w", domain.ErrIntegrity, err)
	}
	sub := record.toDomain()
	return &sub, nil
}

// readSubBucketPage returns at most limit sub-buckets of one level of a
// bucket in path order - those of the first level when parent is "", and
// otherwise those directly inside parent - after a path and whose last
// segment begins with a prefix, and the path to go on after when more
// follow. The sub-buckets of a bucket are kept by their whole path, so the
// ones inside a child sort among its siblings: each such subtree is passed
// over with one seek. A page is a seek, at most limit + 1 records read and
// a seek past each of their subtrees. The error wraps
// domain.ErrBucketNotFound, or domain.ErrSubBucketNotFound for a parent the
// bucket does not have.
func readSubBucketPage(tx *bbolt.Tx, bucketName, parent, startAfter, namePrefix string, limit int) ([]bucket.SubBucket, string, error) {
	if b, err := readBucket(tx, bucketName); err != nil {
		return nil, "", err
	} else if b == nil {
		return nil, "", fmt.Errorf("%w: %s", domain.ErrBucketNotFound, bucketName)
	}
	subs, err := lazyNested(tx, subBucketsBucket(), bucketName, false)
	if err != nil {
		return nil, "", err
	}
	if parent != "" && (subs == nil || subs.Get([]byte(parent)) == nil) {
		return nil, "", fmt.Errorf("%w: %s/%s", domain.ErrSubBucketNotFound, bucketName, parent)
	}
	if subs == nil {
		return nil, "", nil
	}
	base := ""
	if parent != "" {
		base = parent + "/"
	}
	within := []byte(base + namePrefix)
	from := within
	if startAfter > string(within) {
		from = []byte(startAfter)
	}
	var page []bucket.SubBucket
	c := subs.Cursor()
	for k, raw := c.Seek(from); k != nil && bytes.HasPrefix(k, within); {
		if slash := bytes.IndexByte(k[len(base):], '/'); slash >= 0 {
			// A sub-bucket inside a child: past the child's subtree,
			// whose paths all begin with the child's and a slash ('/' + 1
			// is '0').
			past := append(bytes.Clone(k[:len(base)+slash]), '0')
			k, raw = c.Seek(past)
			continue
		}
		if string(k) <= startAfter {
			k, raw = c.Next()
			continue
		}
		if len(page) == limit {
			return page, page[len(page)-1].Name, nil
		}
		var record subBucketRecord
		if err := json.Unmarshal(raw, &record); err != nil {
			return nil, "", fmt.Errorf("%w: stored sub-bucket: %w", domain.ErrIntegrity, err)
		}
		page = append(page, record.toDomain())
		k, raw = c.Next()
	}
	return page, "", nil
}

// pageLimit refuses a limit of a page that cannot be.
func pageLimit(limit int) error {
	if limit < 1 || limit > ports.MaxSubBucketPage {
		return fmt.Errorf("%w: a page of %d sub-buckets, from 1 to %d", domain.ErrInvalidArgument, limit, ports.MaxSubBucketPage)
	}
	return nil
}

// ListSubBucketsPage implements ports.SubBucketStore.
func (s *Store) ListSubBucketsPage(ctx context.Context, bucketName, parent, startAfter, namePrefix string, limit int) ([]bucket.SubBucket, string, error) {
	if err := pageLimit(limit); err != nil {
		return nil, "", fmt.Errorf("raftmeta.ListSubBucketsPage: %w", err)
	}
	if err := checkParent(parent, s.level); err != nil {
		return nil, "", fmt.Errorf("raftmeta.ListSubBucketsPage: %w", err)
	}
	var (
		page []bucket.SubBucket
		next string
	)
	err := s.view(ctx, func(tx *bbolt.Tx) (err error) {
		page, next, err = readSubBucketPage(tx, bucketName, parent, startAfter, namePrefix, limit)
		return err
	})
	if err != nil {
		return nil, "", fmt.Errorf("raftmeta.ListSubBucketsPage: %w", err)
	}
	return page, next, nil
}

// GetSubBucket implements ports.SubBucketStore.
func (s *Store) GetSubBucket(ctx context.Context, bucketName, name string) (bucket.SubBucket, error) {
	var found *bucket.SubBucket
	err := s.view(ctx, func(tx *bbolt.Tx) (err error) {
		found, err = readSubBucket(tx, bucketName, name)
		return err
	})
	if err == nil && found == nil {
		err = fmt.Errorf("%w: %s/%s", domain.ErrSubBucketNotFound, bucketName, name)
	}
	if err != nil {
		return bucket.SubBucket{}, fmt.Errorf("raftmeta.GetSubBucket: %w", err)
	}
	return *found, nil
}

// ListSubBuckets implements ports.SubBucketStore.
func (s *Store) ListSubBuckets(ctx context.Context, bucketName string) ([]bucket.SubBucket, error) {
	var out []bucket.SubBucket
	err := s.view(ctx, func(tx *bbolt.Tx) error {
		out = nil
		return readSubBuckets(tx, bucketName, func(record subBucketRecord) { out = append(out, record.toDomain()) })
	})
	if err != nil {
		return nil, fmt.Errorf("raftmeta.ListSubBuckets: %w", err)
	}
	return out, nil
}

// GetBucketAccess implements ports.BucketAccessReader: the policy of a
// bucket and its sub-buckets, read in one read transaction once the state
// reflects everything committed before the call - one question to the
// leader for both. LocalConfig has no such method, and must not: what it
// reads may lag.
func (s *Store) GetBucketAccess(ctx context.Context, bucketName string) (ports.BucketAccess, error) {
	var access ports.BucketAccess
	err := s.view(ctx, func(tx *bbolt.Tx) error {
		access = ports.BucketAccess{}
		b, err := readBucket(tx, bucketName)
		if err != nil {
			return err
		}
		if b == nil {
			return fmt.Errorf("%w: %s", domain.ErrBucketNotFound, bucketName)
		}
		if document := b.Config[bucket.ConfigPolicy]; len(document) > 0 {
			access.Policy = append([]byte(nil), document...)
		}
		return readSubBuckets(tx, bucketName, func(record subBucketRecord) {
			access.SubBuckets = append(access.SubBuckets, record.toDomain())
		})
	})
	if err != nil {
		return ports.BucketAccess{}, fmt.Errorf("raftmeta.GetBucketAccess: %w", err)
	}
	return access, nil
}

// GetSubBucketAccess implements ports.BucketAccessReader: the policy of a
// bucket and the one sub-bucket named, read in one read transaction once the
// state reflects everything committed before the call, as GetBucketAccess
// reads - but one record of a sub-bucket, whatever the number the bucket has
// (ADR-0043).
func (s *Store) GetSubBucketAccess(ctx context.Context, bucketName, sub string) (ports.BucketAccess, error) {
	var access ports.BucketAccess
	err := s.view(ctx, func(tx *bbolt.Tx) error {
		access = ports.BucketAccess{}
		b, err := readBucket(tx, bucketName)
		if err != nil {
			return err
		}
		if b == nil {
			return fmt.Errorf("%w: %s", domain.ErrBucketNotFound, bucketName)
		}
		if document := b.Config[bucket.ConfigPolicy]; len(document) > 0 {
			access.Policy = append([]byte(nil), document...)
		}
		found, err := readSubBucket(tx, bucketName, sub)
		if found != nil {
			access.SubBuckets = []bucket.SubBucket{*found}
		}
		return err
	})
	if err != nil {
		return ports.BucketAccess{}, fmt.Errorf("raftmeta.GetSubBucketAccess: %w", err)
	}
	return access, nil
}

var _ ports.BucketAccessReader = (*Store)(nil)

// ListSubBuckets implements ports.SubBucketLister from this node's own copy
// of the state, without confirming with the leader that it is current - as
// LocalConfig.BucketPolicies reads the policies of buckets, and for the same
// reader: a search, which has just made a consistent read, and finds the
// copy at least as new as that read.
func (l LocalConfig) ListSubBuckets(_ context.Context, bucketName string) ([]bucket.SubBucket, error) {
	var out []bucket.SubBucket
	err := l.store.peek(func(tx *bbolt.Tx) error {
		out = nil
		return readSubBuckets(tx, bucketName, func(record subBucketRecord) { out = append(out, record.toDomain()) })
	})
	if err != nil {
		return nil, fmt.Errorf("raftmeta.LocalConfig.ListSubBuckets: %w", err)
	}
	return out, nil
}

// ListSubBucketsPage implements ports.SubBucketLister from this node's own
// copy of the state, as ListSubBuckets does.
func (l LocalConfig) ListSubBucketsPage(_ context.Context, bucketName, parent, startAfter, namePrefix string, limit int) ([]bucket.SubBucket, string, error) {
	if err := pageLimit(limit); err != nil {
		return nil, "", fmt.Errorf("raftmeta.LocalConfig.ListSubBucketsPage: %w", err)
	}
	if err := checkParent(parent, l.store.level); err != nil {
		return nil, "", fmt.Errorf("raftmeta.LocalConfig.ListSubBucketsPage: %w", err)
	}
	var (
		page []bucket.SubBucket
		next string
	)
	err := l.store.peek(func(tx *bbolt.Tx) (err error) {
		page, next, err = readSubBucketPage(tx, bucketName, parent, startAfter, namePrefix, limit)
		return err
	})
	if err != nil {
		return nil, "", fmt.Errorf("raftmeta.LocalConfig.ListSubBucketsPage: %w", err)
	}
	return page, next, nil
}

var _ ports.SubBucketLister = LocalConfig{}
