package telemetry

import (
	"context"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/domain/tagging"
	"github.com/albievan/cactusfs/internal/ports"
)

// Metadata is the set of metadata ports a store implements together.
type Metadata interface {
	ports.BucketStore
	ports.ObjectIndex
	ports.UploadStore
	ports.RootCredentialStore
	ports.TopologyStore
}

// Instrumented is implemented by every decorator of this package, and by
// nothing else: its one method cannot be written outside it. The composition
// root's test tells by it that a port a use case was given is reached
// through a decorator.
type Instrumented interface {
	instrumented()
}

// InstrumentKMS returns next wrapped so that every call is traced and
// counted.
func (t *Telemetry) InstrumentKMS(next ports.KMS) ports.KMS {
	return &kms{t: t, next: next}
}

type kms struct {
	t    *Telemetry
	next ports.KMS
}

const portKMS = "kms"

func (*kms) instrumented() {}

// KeyID implements ports.KMS.
func (k *kms) KeyID() string { return k.next.KeyID() }

// GenerateDataKey implements ports.KMS.
func (k *kms) GenerateDataKey(ctx context.Context, aad []byte) (ports.DataKey, error) {
	ctx, done := k.t.call(ctx, portKMS, "GenerateDataKey")
	key, err := k.next.GenerateDataKey(ctx, aad)
	done(err)
	return key, err
}

// UnwrapDataKey implements ports.KMS.
func (k *kms) UnwrapDataKey(ctx context.Context, wrapped, aad []byte) ([]byte, error) {
	ctx, done := k.t.call(ctx, portKMS, "UnwrapDataKey")
	key, err := k.next.UnwrapDataKey(ctx, wrapped, aad)
	done(err)
	return key, err
}

// InstrumentShardStore returns next wrapped so that every call is traced and
// counted.
func (t *Telemetry) InstrumentShardStore(next ports.ShardStore) ports.ShardStore {
	return &shardStore{t: t, next: next}
}

type shardStore struct {
	t    *Telemetry
	next ports.ShardStore
}

const portShards = "shards"

func (*shardStore) instrumented() {}

// DriveID implements ports.ShardStore.
func (s *shardStore) DriveID() string { return s.next.DriveID() }

// Create implements ports.ShardStore. The returned writer measures Commit,
// which is where the data is flushed to stable storage.
func (s *shardStore) Create(ctx context.Context, id object.ShardID) (ports.ShardWriter, error) {
	ctx, done := s.t.call(ctx, portShards, "Create")
	writer, err := s.next.Create(ctx, id)
	done(err)
	if err != nil {
		return nil, err
	}
	return &shardWriter{ShardWriter: writer, t: s.t}, nil
}

// Rewrite implements ports.ShardStore.
func (s *shardStore) Rewrite(ctx context.Context, id object.ShardID) (ports.ShardWriter, error) {
	ctx, done := s.t.call(ctx, portShards, "Rewrite")
	writer, err := s.next.Rewrite(ctx, id)
	done(err)
	if err != nil {
		return nil, err
	}
	return &shardWriter{ShardWriter: writer, t: s.t}, nil
}

// Open implements ports.ShardStore.
func (s *shardStore) Open(ctx context.Context, id object.ShardID) (ports.ShardReader, error) {
	ctx, done := s.t.call(ctx, portShards, "Open")
	reader, err := s.next.Open(ctx, id)
	done(err)
	return reader, err
}

// Delete implements ports.ShardStore.
func (s *shardStore) Delete(ctx context.Context, id object.ShardID) error {
	ctx, done := s.t.call(ctx, portShards, "Delete")
	err := s.next.Delete(ctx, id)
	done(err)
	return err
}

// List implements ports.ShardStore.
func (s *shardStore) List(ctx context.Context, visit func(ports.ShardInfo) error) error {
	ctx, done := s.t.call(ctx, portShards, "List")
	err := s.next.List(ctx, visit)
	done(err)
	return err
}

type shardWriter struct {
	ports.ShardWriter
	t *Telemetry
}

func (*shardWriter) instrumented() {}

// Commit implements ports.ShardWriter.
func (w *shardWriter) Commit(ctx context.Context) error {
	ctx, done := w.t.call(ctx, portShards, "Commit")
	err := w.ShardWriter.Commit(ctx)
	done(err)
	return err
}

// InstrumentMetadata returns next wrapped so that every call is traced and
// counted.
func (t *Telemetry) InstrumentMetadata(next Metadata) Metadata {
	return &metadata{t: t, next: next}
}

type metadata struct {
	t    *Telemetry
	next Metadata
}

const portMetadata = "metadata"

func (*metadata) instrumented() {}

// CreateBucket implements ports.BucketStore.
func (m *metadata) CreateBucket(ctx context.Context, b bucket.Bucket) error {
	ctx, done := m.t.call(ctx, portMetadata, "CreateBucket")
	err := m.next.CreateBucket(ctx, b)
	done(err)
	return err
}

// DeleteBucket implements ports.BucketStore.
func (m *metadata) DeleteBucket(ctx context.Context, name string) error {
	ctx, done := m.t.call(ctx, portMetadata, "DeleteBucket")
	err := m.next.DeleteBucket(ctx, name)
	done(err)
	return err
}

// GetBucket implements ports.BucketStore.
func (m *metadata) GetBucket(ctx context.Context, name string) (bucket.Bucket, error) {
	ctx, done := m.t.call(ctx, portMetadata, "GetBucket")
	b, err := m.next.GetBucket(ctx, name)
	done(err)
	return b, err
}

// ListBuckets implements ports.BucketStore.
func (m *metadata) ListBuckets(ctx context.Context) ([]bucket.Bucket, error) {
	ctx, done := m.t.call(ctx, portMetadata, "ListBuckets")
	list, err := m.next.ListBuckets(ctx)
	done(err)
	return list, err
}

// PutVersion implements ports.ObjectIndex.
func (m *metadata) PutVersion(ctx context.Context, v object.Version) (ports.PutResult, error) {
	ctx, done := m.t.call(ctx, portMetadata, "PutVersion")
	result, err := m.next.PutVersion(ctx, v)
	done(err)
	return result, err
}

// DeleteObject implements ports.ObjectIndex.
func (m *metadata) DeleteObject(ctx context.Context, bucketName, key string, o ports.DeleteOptions) (ports.DeleteResult, error) {
	ctx, done := m.t.call(ctx, portMetadata, "DeleteObject")
	result, err := m.next.DeleteObject(ctx, bucketName, key, o)
	done(err)
	return result, err
}

// GetVersion implements ports.ObjectIndex.
func (m *metadata) GetVersion(ctx context.Context, bucketName, key string, ref object.VersionRef) (object.Version, error) {
	ctx, done := m.t.call(ctx, portMetadata, "GetVersion")
	v, err := m.next.GetVersion(ctx, bucketName, key, ref)
	done(err)
	return v, err
}

// ScanVersions implements ports.ObjectIndex.
func (m *metadata) ScanVersions(
	ctx context.Context, bucketName string, start ports.VersionCursor, visit func(object.Version, bool) ports.ScanControl,
) error {
	ctx, done := m.t.call(ctx, portMetadata, "ScanVersions")
	err := m.next.ScanVersions(ctx, bucketName, start, visit)
	done(err)
	return err
}

// SetBucketDefaultRetention implements ports.BucketStore.
func (m *metadata) SetBucketDefaultRetention(ctx context.Context, name string, d *bucket.DefaultRetention) error {
	ctx, done := m.t.call(ctx, portMetadata, "SetBucketDefaultRetention")
	err := m.next.SetBucketDefaultRetention(ctx, name, d)
	done(err)
	return err
}

// SetRetention implements ports.ObjectIndex.
func (m *metadata) SetRetention(
	ctx context.Context, bucketName, key string, ref object.VersionRef, r *object.Retention, bypassGovernance bool,
) (object.Version, error) {
	ctx, done := m.t.call(ctx, portMetadata, "SetRetention")
	v, err := m.next.SetRetention(ctx, bucketName, key, ref, r, bypassGovernance)
	done(err)
	return v, err
}

// SetLegalHold implements ports.ObjectIndex.
func (m *metadata) SetLegalHold(ctx context.Context, bucketName, key string, ref object.VersionRef, on bool) (object.Version, error) {
	ctx, done := m.t.call(ctx, portMetadata, "SetLegalHold")
	v, err := m.next.SetLegalHold(ctx, bucketName, key, ref, on)
	done(err)
	return v, err
}

// SetBucketVersioning implements ports.BucketStore.
func (m *metadata) SetBucketVersioning(ctx context.Context, name string, state bucket.Versioning) error {
	ctx, done := m.t.call(ctx, portMetadata, "SetBucketVersioning")
	err := m.next.SetBucketVersioning(ctx, name, state)
	done(err)
	return err
}

// GetObject implements ports.ObjectIndex.
func (m *metadata) GetObject(ctx context.Context, bucketName, key string) (object.Version, error) {
	ctx, done := m.t.call(ctx, portMetadata, "GetObject")
	v, err := m.next.GetObject(ctx, bucketName, key)
	done(err)
	return v, err
}

// IsDataReferenced implements ports.ObjectIndex.
func (m *metadata) IsDataReferenced(ctx context.Context, dataID object.ID) (bool, error) {
	ctx, done := m.t.call(ctx, portMetadata, "IsDataReferenced")
	referenced, err := m.next.IsDataReferenced(ctx, dataID)
	done(err)
	return referenced, err
}

// GetTopology implements ports.TopologyStore.
func (m *metadata) GetTopology(ctx context.Context) (cluster.Topology, error) {
	ctx, done := m.t.call(ctx, portMetadata, "GetTopology")
	t, err := m.next.GetTopology(ctx)
	done(err)
	return t, err
}

// SetTopology implements ports.TopologyStore.
func (m *metadata) SetTopology(ctx context.Context, t cluster.Topology) error {
	ctx, done := m.t.call(ctx, portMetadata, "SetTopology")
	err := m.next.SetTopology(ctx, t)
	done(err)
	return err
}

// ScanObjects implements ports.ObjectIndex.
func (m *metadata) ScanObjects(
	ctx context.Context, bucketName, start string, visit func(object.Version) ports.ScanControl,
) error {
	ctx, done := m.t.call(ctx, portMetadata, "ScanObjects")
	err := m.next.ScanObjects(ctx, bucketName, start, visit)
	done(err)
	return err
}

// GetRootCredential implements ports.RootCredentialStore.
func (m *metadata) GetRootCredential(ctx context.Context) (iam.RootCredential, error) {
	ctx, done := m.t.call(ctx, portMetadata, "GetRootCredential")
	c, err := m.next.GetRootCredential(ctx)
	done(err)
	return c, err
}

// SetRootCredential implements ports.RootCredentialStore.
func (m *metadata) SetRootCredential(ctx context.Context, c iam.RootCredential) error {
	ctx, done := m.t.call(ctx, portMetadata, "SetRootCredential")
	err := m.next.SetRootCredential(ctx, c)
	done(err)
	return err
}

// ObjectParts implements ports.ObjectIndex.
func (m *metadata) ObjectParts(ctx context.Context, bucketName string, dataID object.ID, offset int64, limit int) ([]object.Part, error) {
	ctx, done := m.t.call(ctx, portMetadata, "ObjectParts")
	parts, err := m.next.ObjectParts(ctx, bucketName, dataID, offset, limit)
	done(err)
	return parts, err
}

// CreateUpload implements ports.UploadStore.
func (m *metadata) CreateUpload(ctx context.Context, u object.Upload) error {
	ctx, done := m.t.call(ctx, portMetadata, "CreateUpload")
	err := m.next.CreateUpload(ctx, u)
	done(err)
	return err
}

// GetUpload implements ports.UploadStore.
func (m *metadata) GetUpload(ctx context.Context, bucketName, key string, id object.ID) (object.Upload, error) {
	ctx, done := m.t.call(ctx, portMetadata, "GetUpload")
	upload, err := m.next.GetUpload(ctx, bucketName, key, id)
	done(err)
	return upload, err
}

// PutPart implements ports.UploadStore.
func (m *metadata) PutPart(ctx context.Context, bucketName, key string, id object.ID, p object.Part) (*object.Part, error) {
	ctx, done := m.t.call(ctx, portMetadata, "PutPart")
	replaced, err := m.next.PutPart(ctx, bucketName, key, id, p)
	done(err)
	return replaced, err
}

// ListParts implements ports.UploadStore.
func (m *metadata) ListParts(ctx context.Context, bucketName, key string, id object.ID, after, limit int) ([]object.Part, error) {
	ctx, done := m.t.call(ctx, portMetadata, "ListParts")
	parts, err := m.next.ListParts(ctx, bucketName, key, id, after, limit)
	done(err)
	return parts, err
}

// PartsSize implements ports.UploadStore.
func (m *metadata) PartsSize(ctx context.Context, bucketName, key string, id object.ID) (int64, error) {
	ctx, done := m.t.call(ctx, portMetadata, "PartsSize")
	total, err := m.next.PartsSize(ctx, bucketName, key, id)
	done(err)
	return total, err
}

// CompleteUpload implements ports.UploadStore.
func (m *metadata) CompleteUpload(ctx context.Context, c ports.Completion) (ports.PutResult, error) {
	ctx, done := m.t.call(ctx, portMetadata, "CompleteUpload")
	result, err := m.next.CompleteUpload(ctx, c)
	done(err)
	return result, err
}

// AbortUpload implements ports.UploadStore.
func (m *metadata) AbortUpload(ctx context.Context, bucketName, key string, id object.ID) ([]object.Part, error) {
	ctx, done := m.t.call(ctx, portMetadata, "AbortUpload")
	parts, err := m.next.AbortUpload(ctx, bucketName, key, id)
	done(err)
	return parts, err
}

// ScanUploads implements ports.UploadStore.
func (m *metadata) ScanUploads(ctx context.Context, bucketName string, start ports.UploadCursor, visit func(object.Upload) ports.ScanControl) error {
	ctx, done := m.t.call(ctx, portMetadata, "ScanUploads")
	err := m.next.ScanUploads(ctx, bucketName, start, visit)
	done(err)
	return err
}

// SetBucketConfig implements ports.BucketStore.
func (m *metadata) SetBucketConfig(ctx context.Context, name, kind string, document []byte) error {
	ctx, done := m.t.call(ctx, portMetadata, "SetBucketConfig")
	err := m.next.SetBucketConfig(ctx, name, kind, document)
	done(err)
	return err
}

// GetBucketConfig implements ports.BucketStore.
func (m *metadata) GetBucketConfig(ctx context.Context, name, kind string) ([]byte, error) {
	ctx, done := m.t.call(ctx, portMetadata, "GetBucketConfig")
	document, err := m.next.GetBucketConfig(ctx, name, kind)
	done(err)
	return document, err
}

// SetTags implements ports.ObjectIndex.
func (m *metadata) SetTags(ctx context.Context, bucketName, key string, ref object.VersionRef, tags map[string]string) (object.Version, error) {
	ctx, done := m.t.call(ctx, portMetadata, "SetTags")
	version, err := m.next.SetTags(ctx, bucketName, key, ref, tags)
	done(err)
	return version, err
}

// InstrumentBucketPolicies returns next wrapped so that every page it reads
// is traced and counted, as a read of the metadata store.
func (t *Telemetry) InstrumentBucketPolicies(next ports.BucketPolicies) ports.BucketPolicies {
	return &bucketPolicies{t: t, next: next}
}

type bucketPolicies struct {
	t    *Telemetry
	next ports.BucketPolicies
}

func (*bucketPolicies) instrumented() {}

// BucketPolicies implements ports.BucketPolicies.
func (p *bucketPolicies) BucketPolicies(ctx context.Context, from string, visit func(name string, document []byte) error) (string, error) {
	ctx, done := p.t.call(ctx, portMetadata, "BucketPolicies")
	next, err := p.next.BucketPolicies(ctx, from, visit)
	done(err)
	return next, err
}

// InstrumentObjectAccess returns next wrapped so that every call is traced
// and counted.
func (t *Telemetry) InstrumentObjectAccess(next ports.ObjectAccessStore) ports.ObjectAccessStore {
	return &objectAccess{t: t, next: next}
}

type objectAccess struct {
	t    *Telemetry
	next ports.ObjectAccessStore
}

const portObjectAccess = "object_access"

func (*objectAccess) instrumented() {}

// AddObjectReads implements ports.ObjectAccessStore.
func (a *objectAccess) AddObjectReads(ctx context.Context, batch ports.ReadBatch) error {
	ctx, done := a.t.call(ctx, portObjectAccess, "AddObjectReads")
	err := a.next.AddObjectReads(ctx, batch)
	done(err)
	return err
}

// ObjectAccess implements ports.ObjectAccessStore.
func (a *objectAccess) ObjectAccess(ctx context.Context, bucketName, key string, ref object.VersionRef) (object.Access, error) {
	ctx, done := a.t.call(ctx, portObjectAccess, "ObjectAccess")
	access, err := a.next.ObjectAccess(ctx, bucketName, key, ref)
	done(err)
	return access, err
}

// ObjectAccesses implements ports.ObjectAccessStore.
func (a *objectAccess) ObjectAccesses(ctx context.Context, bucketName string, versions []ports.ListedVersion) ([]object.Access, error) {
	ctx, done := a.t.call(ctx, portObjectAccess, "ObjectAccesses")
	accesses, err := a.next.ObjectAccesses(ctx, bucketName, versions)
	done(err)
	return accesses, err
}

// InstrumentBucketActivity returns next wrapped so that every call is traced
// and counted.
func (t *Telemetry) InstrumentBucketActivity(next ports.BucketActivityStore) ports.BucketActivityStore {
	return &bucketActivity{t: t, next: next}
}

type bucketActivity struct {
	t    *Telemetry
	next ports.BucketActivityStore
}

const portBucketActivity = "bucket_activity"

func (*bucketActivity) instrumented() {}

// BucketActivities implements ports.BucketActivityStore.
func (a *bucketActivity) BucketActivities(ctx context.Context, names []string) ([]bucket.Activity, error) {
	ctx, done := a.t.call(ctx, portBucketActivity, "BucketActivities")
	activities, err := a.next.BucketActivities(ctx, names)
	done(err)
	return activities, err
}

// BucketConfigSource reads the configuration of a bucket from this node's
// own copy of the state, without asking the metadata leader.
type BucketConfigSource interface {
	GetBucketConfig(ctx context.Context, name, kind string) ([]byte, error)
}

// InstrumentLocalConfig returns next wrapped so that every call is traced
// and counted, under a port of its own: a read of this node's copy is not a
// read the leader answered, and the two are not to be added up.
func (t *Telemetry) InstrumentLocalConfig(next BucketConfigSource) BucketConfigSource {
	return &localConfig{t: t, next: next}
}

type localConfig struct {
	t    *Telemetry
	next BucketConfigSource
}

const portLocalConfig = "local_config"

func (*localConfig) instrumented() {}

// GetBucketConfig implements BucketConfigSource.
func (c *localConfig) GetBucketConfig(ctx context.Context, name, kind string) ([]byte, error) {
	ctx, done := c.t.call(ctx, portLocalConfig, "GetBucketConfig")
	document, err := c.next.GetBucketConfig(ctx, name, kind)
	done(err)
	return document, err
}

// InstrumentSubBuckets returns a reader of the policy and the sub-buckets
// of a bucket that reads consistently - the authorizer's - wrapped so that
// every call is traced and counted as a read of the metadata store. It takes
// and gives a ports.BucketAccessReader, which a reader of this node's own
// copy of the state is not: that one cannot be wired here.
func (t *Telemetry) InstrumentSubBuckets(next ports.BucketAccessReader) ports.BucketAccessReader {
	return &bucketAccess{t: t, next: next}
}

type bucketAccess struct {
	t    *Telemetry
	next ports.BucketAccessReader
}

func (*bucketAccess) instrumented() {}

// GetBucketAccess implements ports.BucketAccessReader.
func (b *bucketAccess) GetBucketAccess(ctx context.Context, bucketName string) (ports.BucketAccess, error) {
	ctx, done := b.t.call(ctx, portMetadata, "GetBucketAccess")
	access, err := b.next.GetBucketAccess(ctx, bucketName)
	done(err)
	return access, err
}

// GetSubBucketAccess implements ports.BucketAccessReader.
func (b *bucketAccess) GetSubBucketAccess(ctx context.Context, bucketName, sub string) (ports.BucketAccess, error) {
	ctx, done := b.t.call(ctx, portMetadata, "GetSubBucketAccess")
	access, err := b.next.GetSubBucketAccess(ctx, bucketName, sub)
	done(err)
	return access, err
}

// GetSubBucketChainAccess implements ports.BucketAccessReader. Neither the
// paths nor their number is a label or an attribute.
func (b *bucketAccess) GetSubBucketChainAccess(ctx context.Context, bucketName string, chain []string) (ports.BucketAccess, error) {
	ctx, done := b.t.call(ctx, portMetadata, "GetSubBucketChainAccess")
	access, err := b.next.GetSubBucketChainAccess(ctx, bucketName, chain)
	done(err)
	return access, err
}

// InstrumentSubBucketStore returns the replicated store of sub-buckets
// wrapped so that every call is traced and counted as one of the metadata
// store. Neither a name nor a policy is a label or an attribute. It is no
// ports.BucketAccessReader: the authorizer reads through
// InstrumentSubBuckets.
func (t *Telemetry) InstrumentSubBucketStore(next ports.SubBucketStore) ports.SubBucketStore {
	return &subBucketStore{t: t, next: next}
}

type subBucketStore struct {
	t    *Telemetry
	next ports.SubBucketStore
}

func (*subBucketStore) instrumented() {}

// PutSubBucket implements ports.SubBucketStore.
func (s *subBucketStore) PutSubBucket(ctx context.Context, bucketName string, sub bucket.SubBucket, record audit.Record) error {
	ctx, done := s.t.call(ctx, portMetadata, "PutSubBucket")
	err := s.next.PutSubBucket(ctx, bucketName, sub, record)
	done(err)
	return err
}

// DeleteSubBucket implements ports.SubBucketStore.
func (s *subBucketStore) DeleteSubBucket(ctx context.Context, bucketName, name string, record audit.Record) error {
	ctx, done := s.t.call(ctx, portMetadata, "DeleteSubBucket")
	err := s.next.DeleteSubBucket(ctx, bucketName, name, record)
	done(err)
	return err
}

// CreateSubBucket implements ports.SubBucketStore.
func (s *subBucketStore) CreateSubBucket(ctx context.Context, bucketName string, sub bucket.SubBucket, record audit.Record) error {
	ctx, done := s.t.call(ctx, portMetadata, "CreateSubBucket")
	err := s.next.CreateSubBucket(ctx, bucketName, sub, record)
	done(err)
	return err
}

// DeleteSubBucketWithoutPolicy implements ports.SubBucketStore.
func (s *subBucketStore) DeleteSubBucketWithoutPolicy(ctx context.Context, bucketName, name string, record audit.Record) error {
	ctx, done := s.t.call(ctx, portMetadata, "DeleteSubBucketWithoutPolicy")
	err := s.next.DeleteSubBucketWithoutPolicy(ctx, bucketName, name, record)
	done(err)
	return err
}

// GetSubBucket implements ports.SubBucketStore.
func (s *subBucketStore) GetSubBucket(ctx context.Context, bucketName, name string) (bucket.SubBucket, error) {
	ctx, done := s.t.call(ctx, portMetadata, "GetSubBucket")
	sub, err := s.next.GetSubBucket(ctx, bucketName, name)
	done(err)
	return sub, err
}

// ListSubBuckets implements ports.SubBucketStore.
func (s *subBucketStore) ListSubBuckets(ctx context.Context, bucketName string) ([]bucket.SubBucket, error) {
	ctx, done := s.t.call(ctx, portMetadata, "ListSubBuckets")
	subs, err := s.next.ListSubBuckets(ctx, bucketName)
	done(err)
	return subs, err
}

// ListSubBucketsPage implements ports.SubBucketStore.
func (s *subBucketStore) ListSubBucketsPage(
	ctx context.Context, bucketName, parent, startAfter, namePrefix string, limit int,
) ([]bucket.SubBucket, string, error) {
	ctx, done := s.t.call(ctx, portMetadata, "ListSubBucketsPage")
	subs, next, err := s.next.ListSubBucketsPage(ctx, bucketName, parent, startAfter, namePrefix, limit)
	done(err)
	return subs, next, err
}

// InstrumentLocalSubBuckets returns a lister of sub-buckets that reads this
// node's own copy of the state wrapped so that every call is traced and
// counted under the port of such reads, as InstrumentLocalConfig does.
func (t *Telemetry) InstrumentLocalSubBuckets(next ports.SubBucketLister) ports.SubBucketLister {
	return &subBuckets{t: t, next: next}
}

type subBuckets struct {
	t    *Telemetry
	next ports.SubBucketLister
}

func (*subBuckets) instrumented() {}

// ListSubBuckets implements ports.SubBucketLister.
func (s *subBuckets) ListSubBuckets(ctx context.Context, bucketName string) ([]bucket.SubBucket, error) {
	ctx, done := s.t.call(ctx, portLocalConfig, "ListSubBuckets")
	subs, err := s.next.ListSubBuckets(ctx, bucketName)
	done(err)
	return subs, err
}

// ListSubBucketsPage implements ports.SubBucketLister.
func (s *subBuckets) ListSubBucketsPage(
	ctx context.Context, bucketName, parent, startAfter, namePrefix string, limit int,
) ([]bucket.SubBucket, string, error) {
	ctx, done := s.t.call(ctx, portLocalConfig, "ListSubBucketsPage")
	subs, next, err := s.next.ListSubBucketsPage(ctx, bucketName, parent, startAfter, namePrefix, limit)
	done(err)
	return subs, next, err
}

// InstrumentNodeSettings returns next wrapped so that every question to
// another node about its settings is traced and counted. The node that is
// asked is neither a label nor an attribute, and nothing of its answer is:
// a setting, a directory or the name of a certificate has no place in a
// metric or a span.
func (t *Telemetry) InstrumentNodeSettings(next ports.NodeSettingsReader) ports.NodeSettingsReader {
	return &nodeSettings{t: t, next: next}
}

type nodeSettings struct {
	t    *Telemetry
	next ports.NodeSettingsReader
}

const portNodeSettings = "node_settings"

func (*nodeSettings) instrumented() {}

// NodeSettings implements ports.NodeSettingsReader.
func (s *nodeSettings) NodeSettings(ctx context.Context, nodeID string) (cluster.NodeSettings, error) {
	ctx, done := s.t.call(ctx, portNodeSettings, "NodeSettings")
	settings, err := s.next.NodeSettings(ctx, nodeID)
	done(err)
	return settings, err
}

// InstrumentTargets returns next wrapped so that every call is traced and
// counted. The target is neither a label nor an attribute: its name is
// chosen by somebody, and nothing else of it - an endpoint, a sealed
// secret - has a place in a metric or a span (ADR-0023).
func (t *Telemetry) InstrumentTargets(next ports.TargetStore) ports.TargetStore {
	return &targetStore{t: t, next: next}
}

type targetStore struct {
	t    *Telemetry
	next ports.TargetStore
}

const portTargets = "targets"

func (*targetStore) instrumented() {}

// PutTarget implements ports.TargetStore.
func (s *targetStore) PutTarget(ctx context.Context, target delivery.Target, record audit.Record) error {
	ctx, done := s.t.call(ctx, portTargets, "PutTarget")
	err := s.next.PutTarget(ctx, target, record)
	done(err)
	return err
}

// PutTargetIf implements ports.TargetStore.
func (s *targetStore) PutTargetIf(ctx context.Context, target delivery.Target, read ports.TargetRead, record audit.Record) error {
	ctx, done := s.t.call(ctx, portTargets, "PutTargetIf")
	err := s.next.PutTargetIf(ctx, target, read, record)
	done(err)
	return err
}

// DeleteTarget implements ports.TargetStore.
func (s *targetStore) DeleteTarget(ctx context.Context, name string, record audit.Record) error {
	ctx, done := s.t.call(ctx, portTargets, "DeleteTarget")
	err := s.next.DeleteTarget(ctx, name, record)
	done(err)
	return err
}

// GetTarget implements ports.TargetStore.
func (s *targetStore) GetTarget(ctx context.Context, name string) (delivery.Target, error) {
	ctx, done := s.t.call(ctx, portTargets, "GetTarget")
	target, err := s.next.GetTarget(ctx, name)
	done(err)
	return target, err
}

// ListTargets implements ports.TargetStore.
func (s *targetStore) ListTargets(ctx context.Context) ([]delivery.Target, error) {
	ctx, done := s.t.call(ctx, portTargets, "ListTargets")
	targets, err := s.next.ListTargets(ctx)
	done(err)
	return targets, err
}

// InstrumentTagDefinitions returns next wrapped so that every call is traced
// and counted. A key of the catalogue is neither a label nor an attribute:
// it is chosen by somebody (ADR-0018).
func (t *Telemetry) InstrumentTagDefinitions(next ports.TagDefinitionStore) ports.TagDefinitionStore {
	return &tagDefinitionStore{t: t, next: next}
}

type tagDefinitionStore struct {
	t    *Telemetry
	next ports.TagDefinitionStore
}

const portTagDefinitions = "tag_definitions"

func (*tagDefinitionStore) instrumented() {}

// PutTagDefinition implements ports.TagDefinitionStore.
func (s *tagDefinitionStore) PutTagDefinition(ctx context.Context, d tagging.Definition, record audit.Record) error {
	ctx, done := s.t.call(ctx, portTagDefinitions, "PutTagDefinition")
	err := s.next.PutTagDefinition(ctx, d, record)
	done(err)
	return err
}

// DeleteTagDefinition implements ports.TagDefinitionStore.
func (s *tagDefinitionStore) DeleteTagDefinition(ctx context.Context, key string, record audit.Record) error {
	ctx, done := s.t.call(ctx, portTagDefinitions, "DeleteTagDefinition")
	err := s.next.DeleteTagDefinition(ctx, key, record)
	done(err)
	return err
}

// GetTagDefinition implements ports.TagDefinitionStore.
func (s *tagDefinitionStore) GetTagDefinition(ctx context.Context, key string) (tagging.Definition, error) {
	ctx, done := s.t.call(ctx, portTagDefinitions, "GetTagDefinition")
	d, err := s.next.GetTagDefinition(ctx, key)
	done(err)
	return d, err
}

// ListTagDefinitions implements ports.TagDefinitionStore.
func (s *tagDefinitionStore) ListTagDefinitions(ctx context.Context) ([]tagging.Definition, error) {
	ctx, done := s.t.call(ctx, portTagDefinitions, "ListTagDefinitions")
	definitions, err := s.next.ListTagDefinitions(ctx)
	done(err)
	return definitions, err
}

// InstrumentBucketUsage returns next wrapped so that every call is traced
// and counted (ADR-0023, ADR-0024). A bucket is neither a label nor an
// attribute: its name is chosen by a tenant.
func (t *Telemetry) InstrumentBucketUsage(next ports.BucketUsageStore) ports.BucketUsageStore {
	return &bucketUsageStore{t: t, next: next}
}

type bucketUsageStore struct {
	t    *Telemetry
	next ports.BucketUsageStore
}

const portBucketUsage = "bucket_usage"

func (*bucketUsageStore) instrumented() {}

// BucketUsages implements ports.BucketUsageStore.
func (s *bucketUsageStore) BucketUsages(ctx context.Context, names []string) ([]ports.BucketUsage, error) {
	ctx, done := s.t.call(ctx, portBucketUsage, "BucketUsages")
	usages, err := s.next.BucketUsages(ctx, names)
	done(err)
	return usages, err
}

// WalkBucketUsage implements ports.BucketUsageStore.
func (s *bucketUsageStore) WalkBucketUsage(ctx context.Context, name string, limit int, restart bool) (ports.UsageWalk, error) {
	ctx, done := s.t.call(ctx, portBucketUsage, "WalkBucketUsage")
	walk, err := s.next.WalkBucketUsage(ctx, name, limit, restart)
	done(err)
	return walk, err
}

// SetBucketQuota implements ports.BucketUsageStore.
func (s *bucketUsageStore) SetBucketQuota(ctx context.Context, name string, quotaBytes int64, record audit.Record) error {
	ctx, done := s.t.call(ctx, portBucketUsage, "SetBucketQuota")
	err := s.next.SetBucketQuota(ctx, name, quotaBytes, record)
	done(err)
	return err
}

// InstrumentReplication returns next wrapped so that every call is traced
// and counted (ADR-0026). Neither a bucket nor a deployment is a label or an
// attribute: a bucket's name is chosen by a tenant, and the ID of another
// deployment names a site.
func (t *Telemetry) InstrumentReplication(next ports.ReplicationStore) ports.ReplicationStore {
	return &replicationStore{t: t, next: next}
}

type replicationStore struct {
	t    *Telemetry
	next ports.ReplicationStore
}

const portReplication = "replication"

func (*replicationStore) instrumented() {}

// SetBucketReplica implements ports.ReplicationStore.
func (s *replicationStore) SetBucketReplica(ctx context.Context, name, source string, record audit.Record) error {
	ctx, done := s.t.call(ctx, portReplication, "SetBucketReplica")
	err := s.next.SetBucketReplica(ctx, name, source, record)
	done(err)
	return err
}

// PutResync implements ports.ReplicationStore.
func (s *replicationStore) PutResync(ctx context.Context, r bucket.Resync) error {
	ctx, done := s.t.call(ctx, portReplication, "PutResync")
	err := s.next.PutResync(ctx, r)
	done(err)
	return err
}

// GetResync implements ports.ReplicationStore.
func (s *replicationStore) GetResync(ctx context.Context, bucketName string) (bucket.Resync, error) {
	ctx, done := s.t.call(ctx, portReplication, "GetResync")
	r, err := s.next.GetResync(ctx, bucketName)
	done(err)
	return r, err
}
