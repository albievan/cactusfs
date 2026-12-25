package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// ObjectService holds the object use cases.
type ObjectService struct {
	index   ports.ObjectIndex
	buckets ports.BucketStore
	uploads ports.UploadStore
	storage *shardStorage
	kms     ports.KMS
	authz   ports.Authorizer
	clock   ports.Clock
	logger  *slog.Logger
	auditor *Auditor
	healer  *Healer
	// access counts who reads what; accessStore answers who did. Either
	// may be nil: then nothing is counted, or nothing can be asked.
	access      *AccessRecorder
	accessStore ports.ObjectAccessStore
	// tagDefinitions is the deployment's catalogue of tags, read where a
	// bucket's tag rules take only tags of it; nil cannot read it.
	tagDefinitions ports.TagDefinitionStore

	// entropy is the source of identifiers and nonce prefixes. It is read
	// under entropyMu because a source need not be safe for concurrent use.
	entropyMu sync.Mutex
	entropy   io.Reader

	// counts is the count the metadata store keeps of every bucket; nil
	// has none. usage holds the last walk of every bucket that was asked
	// about whose count is not exact.
	counts  ports.BucketUsageStore
	usageMu sync.Mutex
	usage   map[string]*usageEntry

	// quota is the pre-check of the write path (ADR-0024); nil has none,
	// and leaves every quota to the store.
	quota *QuotaService

	// limits reads the upload limit a principal is held to (ADR-0046);
	// nil holds everyone to the built-in default, S3's own maxima.
	limits ports.UploadSettingsStore

	// previewMaxSize is the largest object previewed, but for the text
	// kinds; previews counts the previews being read (ADR-0028).
	previewMaxSize int64
	previews       previewLimiter
	// converter turns a TIFF into a PNG for a preview (ADR-0055); nil
	// converts nothing, and a TIFF is not previewed.
	converter ports.ImageConverter

	// governor counts the uploads and downloads in flight, which the
	// background gives way to (PLAN Goal AG); nil counts nothing. tracker
	// follows each upload as an activity, once it is given.
	governor *Governor
	tracker  tracked
}

// Newest returns the newest version of a key, a delete marker included, as
// the index has it. It is what a resumed bulk deletion asks of a key it may
// have deleted before (ADR-0041), and is judged as the delete of that key
// would be: only who may delete it learns whether it is there.
func (s *ObjectService) Newest(ctx context.Context, principal iam.Principal, bucketName, key string) (object.Version, error) {
	resource := iam.Resource{Bucket: bucketName, Key: key}
	if err := s.authz.Authorize(ctx, iam.Request{Principal: principal, Action: iam.ActionDeleteObject, Resource: resource}); err != nil {
		return object.Version{}, fmt.Errorf("object.Newest: %w", err)
	}
	v, err := s.index.GetObject(ctx, bucketName, key)
	if err != nil {
		return object.Version{}, fmt.Errorf("object.Newest: %w", err)
	}
	return v, nil
}

// TrackWith has every upload followed as an activity (PLAN Goal AG): the
// activities are made after the objects they delete with, so they are given
// here, before the node serves.
func (s *ObjectService) TrackWith(t Tracker) {
	s.tracker.set(t)
}

// ObjectServiceConfig lists what an ObjectService depends on.
type ObjectServiceConfig struct {
	Index   ports.ObjectIndex
	Buckets ports.BucketStore
	// Uploads keeps the multipart uploads in progress.
	Uploads ports.UploadStore
	// Drives finds the drive topology and the drives, wherever they are.
	Drives ports.DriveSource
	// Codec computes parity.
	Codec ports.ErasureCodec
	// OnHeal, when not nil, is called with the outcome of every heal.
	OnHeal func(HealResult)
	KMS    ports.KMS
	Authz  ports.Authorizer
	Clock  ports.Clock
	// Entropy must be a cryptographically secure random source.
	Entropy io.Reader
	Logger  *slog.Logger
	// Auditor, when not nil, records every lock that is lifted: a
	// governance retention bypassed, a legal hold taken off.
	Auditor *Auditor
	// Access, when not nil, counts every download and every copy of a
	// version. AccessStore, when not nil, answers who uploaded and who read
	// a version (ADR-0016).
	Access      *AccessRecorder
	AccessStore ports.ObjectAccessStore
	// TagDefinitions is the deployment's catalogue of tags (ADR-0018). It
	// is read where a bucket's tag rules take only tags of it; without it
	// such a bucket takes no tags (domain.ErrUnavailable).
	TagDefinitions ports.TagDefinitionStore
	// Usage, when not nil, is the count the metadata store keeps of every
	// bucket (ADR-0023): Usage answers from it where it is exact. Without
	// it, and where it is not, Usage walks the index as far as
	// MaxUsageScan.
	Usage ports.BucketUsageStore
	// Quota, when not nil, is asked before any shard of a put, a copy or
	// a part is written whether the bucket's quota leaves room for it
	// (ADR-0024). Without it a write past a quota still writes its shards
	// and is refused by the store at commit, which removes them.
	Quota *QuotaService
	// PreviewMaxSize is the largest object previewed, but for text, CSV
	// and JSON, of which the beginning is shown whatever their size: from
	// MinPreviewMaxSize to MaxPreviewMaxSize bytes, or 0 for
	// DefaultPreviewMaxSize (ADR-0028).
	PreviewMaxSize int64
	// Governor, when not nil, counts every put, part and copy as an upload
	// and every read as a download until its body is closed, so that the
	// node's background work gives way to them (PLAN Goal AG).
	Governor *Governor
	// UploadLimits reads the size of the largest object a principal may
	// upload - their own limit, or the deployment's default (ADR-0046) -
	// which every put, part, completion and copy is held to. Without it
	// everyone is held to the built-in default: S3's own maxima.
	UploadLimits ports.UploadSettingsStore
	// ImageConverter, when not nil, converts a TIFF into a PNG for a
	// preview (ADR-0055). Without it a TIFF is refused as not previewable.
	ImageConverter ports.ImageConverter
}

// NewObjectService returns an ObjectService.
func NewObjectService(cfg ObjectServiceConfig) (*ObjectService, error) {
	previewMaxSize := cfg.PreviewMaxSize
	if previewMaxSize == 0 {
		previewMaxSize = DefaultPreviewMaxSize
	}
	if previewMaxSize < MinPreviewMaxSize || previewMaxSize > MaxPreviewMaxSize {
		return nil, fmt.Errorf("app.NewObjectService: %w: a preview's cap of %d bytes is not between %d and %d",
			domain.ErrInvalidArgument, previewMaxSize, MinPreviewMaxSize, MaxPreviewMaxSize)
	}
	storage, err := newShardStorage(cfg.Drives, cfg.Codec, cfg.Logger)
	if err != nil {
		return nil, fmt.Errorf("app.NewObjectService: %w", err)
	}
	return &ObjectService{
		index: cfg.Index, buckets: cfg.Buckets, uploads: cfg.Uploads, storage: storage, kms: cfg.KMS,
		authz: cfg.Authz, clock: cfg.Clock, logger: cfg.Logger, entropy: cfg.Entropy, auditor: cfg.Auditor,
		access: cfg.Access, accessStore: cfg.AccessStore, tagDefinitions: cfg.TagDefinitions, counts: cfg.Usage, quota: cfg.Quota, previewMaxSize: previewMaxSize,
		governor: cfg.Governor, limits: cfg.UploadLimits, converter: cfg.ImageConverter,
		healer: newHealer(cfg.Index, cfg.Uploads, storage, cfg.Logger, cfg.OnHeal),
	}, nil
}

// InFlight reports whether a write that uses the data ID has not been
// resolved yet: its shards exist but its version is neither committed nor
// definitely refused. The garbage collector must leave such shards alone.
func (s *ObjectService) InFlight(dataID object.ID) bool {
	return s.storage.isPinned(dataID)
}

// Healer returns the service that repairs damaged objects. Its Run method
// must be running for degraded reads and writes to be repaired.
func (s *ObjectService) Healer() *Healer {
	return s.healer
}

// PutInput describes an object to store.
type PutInput struct {
	Bucket string
	Key    string
	// Body is the object's content.
	Body io.Reader
	// Size is the declared length of Body, or -1 when it is not known.
	Size int64

	ContentType        string
	ContentEncoding    string
	ContentDisposition string
	ContentLanguage    string
	CacheControl       string
	UserMetadata       map[string]string

	// Lock, when not empty, keeps the new version from being removed. The
	// bucket must have been created with Object Lock.
	Lock object.Lock
	// SSE says whose key it takes to read the object. The zero value is
	// the default: the deployment's KMS.
	SSE object.SSE
	// Tags are the tags of the new version, as they were given: a key
	// given twice is refused. Setting them is a permission of its own, and
	// the bucket's tag rules (ADR-0018) decide how they are kept and
	// whether the version may be stored with them.
	Tags []object.Tag

	// Abort, when not nil, ends a read of Body that waits for a client that
	// has stopped sending: the inbound adapter sets it, and it is called
	// when the upload is stopped by its kill switch (PLAN Goal AG).
	Abort func()

	// Verify is called once Body has been read to its end and before
	// anything becomes durable. It returns the entity tag of the content,
	// or an error wrapping domain.ErrBadDigest when the content does not
	// match a digest the client declared. The inbound adapter supplies it,
	// because which digests a client may declare is protocol.
	Verify func() (etag string, err error)

	// Replica, when not nil, says that the object is the copy of a version
	// of another deployment (ADR-0026). It needs s3:ReplicateObject on the
	// object, not s3:PutObject; the bucket must be the replica of its
	// source; and the version is committed with the ID, the time and the
	// sequence it has there. The entity tag of the content must be the
	// one the replica names (domain.ErrBadDigest otherwise). A copy is
	// encrypted under this deployment's default key: it asks for no
	// SSE-KMS or SSE-C.
	Replica *ReplicaWrite

	// Automatic, when not nil, gives the new version the automatic tags
	// of the store (ADR-0054) beside the client's own: an upload through
	// the management API's putObject. It is nil for S3, whose clients
	// expect back exactly the tags they set - but for original_filename,
	// where the bucket's tag rules ask for it (ADR-0054 item 12).
	Automatic *AutomaticInput

	// ifAbsent commits the version only if its key holds no live object
	// then (object.Version.IfAbsent): a transformation's copy, which is
	// written once (ADR-0044). Only this package sets it.
	ifAbsent bool

	// s3Upload says that the put is an S3 upload's - neither a replica
	// nor an upload of the management API, nor a copy, which put is
	// called for directly: the bucket's rules may give it
	// original_filename (ADR-0054 item 12). Only putObject sets it.
	s3Upload bool

	// clientTags, when not nil, says that the tags given are a client's,
	// judged once the put is authorized: none sets an automatic tag
	// (ADR-0054) but by repeating one of *clientTags unchanged - the tags
	// of a copy's source. Only this package sets it.
	clientTags *map[string]string
}

// AutomaticInput is what an upload's client says toward its automatic tags
// (ADR-0054). The client's address is not here: it is the principal's
// (iam.Session.SourceIP), as the listener decided it, never the client's
// word.
type AutomaticInput struct {
	// OriginalPath is the path of the uploaded file as the client gave
	// it, decoded; "" gives no tag original_filepath, and no tag
	// original_filename, which is its last segment.
	OriginalPath string
}

// Put stores an object and returns its committed version. The order is the
// write path of the architecture: encrypt, write the shards and flush them to
// stable storage, commit the version through Raft, and only then return.
func (s *ObjectService) Put(ctx context.Context, principal iam.Principal, in PutInput) (object.Version, error) {
	defer s.governor.Foreground(principal, LoadUpload)()
	// Each upload is an activity (PLAN Goal AG): seen, with its bytes,
	// stopped by its kill switch, and committed when its client has gone
	// once every byte has arrived.
	ctx, pass := s.tracker.beginUpload(ctx, principal, in.Bucket, in.Size, in.Abort)
	if pass != nil {
		in.Body = &countedUpload{Reader: in.Body, pass: pass}
	}
	v, err := s.putObject(ctx, principal, in)
	pass.End(ctx, err)
	return v, err
}

func (s *ObjectService) putObject(ctx context.Context, principal iam.Principal, in PutInput) (object.Version, error) {
	tags, err := object.TagMap(in.Tags)
	if err != nil {
		return object.Version{}, fmt.Errorf("object.Put: %w", err)
	}
	// The automatic tags are the store's: a client gives none of their
	// keys, which put judges once it authorized the put. A replica
	// carries those of its source as lineage (ADR-0054 item 11).
	if in.Replica == nil {
		in.clientTags = &map[string]string{}
	}
	in.s3Upload = in.Replica == nil && in.Automatic == nil
	version, err := s.put(ctx, principal, in, tags)
	if err != nil {
		return object.Version{}, fmt.Errorf("object.Put: %w", err)
	}
	return version, nil
}

// put stores an object with the tags given, as a map: those of in are not
// read. The tags are kept as the bucket's tag rules say, and the version is
// refused when they break them.
func (s *ObjectService) put(ctx context.Context, principal iam.Principal, in PutInput, tags map[string]string) (object.Version, error) {
	resource := iam.Resource{Bucket: in.Bucket, Key: in.Key}
	if in.Replica != nil {
		// A copy is the replicate action's, and s3:PutObject does not
		// make one; nor does the replicate action make anything else.
		if err := s.admitReplica(ctx, principal, resource, *in.Replica, false); err != nil {
			return object.Version{}, err
		}
		if in.SSE.Mode != "" {
			return object.Version{}, errReplicaSSE
		}
	} else if err := s.authz.Authorize(ctx, iam.Request{Principal: principal, Action: iam.ActionPutObject, Resource: resource}); err != nil {
		return object.Version{}, err
	}
	if in.Size > object.MaxSize {
		return object.Version{}, fmt.Errorf("%w: %d bytes declared", domain.ErrEntityTooLarge, in.Size)
	}
	if err := s.admit(ctx, principal, resource, in.UserMetadata, in.Lock); err != nil {
		return object.Version{}, err
	}
	if in.clientTags != nil {
		if err := object.RefuseAutomaticChanges(tags, *in.clientTags); err != nil {
			return object.Version{}, err
		}
	}
	// The limit in force when the request begins, as the authorization: a
	// declared size over it is refused before a byte is read or the quota
	// asked; and nothing is written that the quota cannot take. Both are
	// asked once everything the request is authorized by was, but for an
	// upload with automatic tags (ADR-0054), whose head is read before its
	// tags are judged: there they are asked before that read, so that a
	// refusal still reaches a client that has sent nothing yet.
	action := iam.ActionPutObject
	if in.Replica != nil {
		action = iam.ActionReplicateObject
	}
	admitSize := func() (int64, error) {
		limit, err := s.uploadLimitOf(ctx, iam.Request{Principal: principal, Action: action, Resource: resource})
		if err != nil {
			return 0, err
		}
		if in.Size > limit {
			return 0, &object.TooLargeError{Size: in.Size, Limit: limit}
		}
		if err := s.admitQuota(ctx, in.Bucket, in.Size, s.replacedVersion(in.Bucket, in.Key)); err != nil {
			return 0, err
		}
		return limit, nil
	}
	limit := int64(-1)
	if in.Automatic != nil && in.Replica == nil {
		var err error
		if limit, err = admitSize(); err != nil {
			return object.Version{}, err
		}
		if in.Body, tags, err = withAutomaticTags(principal, in, tags); err != nil {
			return object.Version{}, err
		}
	}
	tags, err := s.admitTags(ctx, principal, resource, tags, in.s3Upload)
	if err != nil {
		return object.Version{}, err
	}
	if limit < 0 {
		if limit, err = admitSize(); err != nil {
			return object.Version{}, err
		}
	}
	version := object.Version{
		Bucket: in.Bucket, Key: in.Key, Lock: in.Lock, Tags: tags,
		// Who commits the version, in the words of the audit trail. What
		// the store kept of it is what the answer says (ADR-0016).
		CreatedBy:   actorOf(principal),
		ContentType: in.ContentType, ContentEncoding: in.ContentEncoding, ContentDisposition: in.ContentDisposition,
		ContentLanguage: in.ContentLanguage, CacheControl: in.CacheControl, UserMetadata: in.UserMetadata,
		IfAbsent: in.ifAbsent,
	}
	if err := in.SSE.Validate(); err != nil {
		return object.Version{}, err
	}
	keys, err := s.newVersionKeys(ctx, &version, in.SSE)
	if err != nil {
		return object.Version{}, err
	}
	defer keys.tag.forget()
	verify := keys.tag.verify(in.Verify)
	if in.Replica != nil {
		// The copy is the version it says it is: its ID, its time and its
		// sequence are its source's, and its content has its entity tag.
		if !in.Replica.Version.Null {
			version.VersionID = in.Replica.Version.ID
		}
		version.Replica = in.Replica.replica()
		verify = in.Replica.verify(verify)
	}
	err = s.write(ctx, version.DataID, keys.stream, in.Body, in.Size, capOf(limit, object.MaxSize), verify, func(w written) (object.Extent, error) {
		version.Size, version.ETag, version.Layout = w.size, w.etag, w.layout
		// ... then visible, through Raft. Nothing was acknowledged before this.
		version.ModifiedAt = s.clock.Now().UTC()
		if in.Replica != nil {
			version.ModifiedAt = in.Replica.ModifiedAt.UTC()
		}
		committed, err := s.index.PutVersion(ctx, version)
		if err != nil {
			s.quotaRefused(err)
			return version.Extent(), err
		}
		// What the put removed for good has no reader any more. A version
		// that is merely no longer current keeps its data.
		s.discard(ctx, committed.Removed, committed.RemovedParts)
		version = committed.Stored
		if w.degraded {
			// Committed on a quorum, but not on every drive: rebuild the rest.
			s.healer.Enqueue(version)
		}
		return version.Extent(), nil
	})
	if err != nil {
		return object.Version{}, err
	}
	if in.Replica != nil {
		s.auditReplica(ctx, principal, resource, "PutObject", *in.Replica, false)
	}
	return version, nil
}

// admitQuota asks the pre-check of the quota, when there is one, whether a
// write of declared bytes (-1: not known) into a bucket may be made; frees
// returns what the write would replace.
func (s *ObjectService) admitQuota(ctx context.Context, bucketName string, declared int64, frees func(context.Context) (int64, error)) error {
	if s.quota == nil {
		return nil
	}
	return s.quota.Admit(ctx, bucketName, declared, frees)
}

// quotaRefused counts a commit the store refused for a quota.
func (s *ObjectService) quotaRefused(err error) {
	if s.quota != nil && errors.Is(err, domain.ErrQuotaExceeded) {
		s.quota.refused()
	}
}

// replacedVersion returns what a put of a key frees, as the store reckons
// it: in a bucket that keeps no versions, or whose versioning is suspended,
// the null version of the key, which the put replaces; otherwise nothing.
// A size below nothing counts as nothing.
func (s *ObjectService) replacedVersion(bucketName, key string) func(context.Context) (int64, error) {
	return func(ctx context.Context) (int64, error) {
		b, err := s.buckets.GetBucket(ctx, bucketName)
		if err != nil {
			return 0, err
		}
		if b.Versioning == bucket.VersioningEnabled {
			return 0, nil
		}
		null, err := s.index.GetVersion(ctx, bucketName, key, object.VersionRef{Null: true})
		switch {
		case errors.Is(err, domain.ErrVersionNotFound), errors.Is(err, domain.ErrObjectNotFound):
			return 0, nil
		case err != nil:
			return 0, err
		}
		return max(null.Size, 0), nil
	}
}

// written is what the write path stored of one stream.
type written struct {
	size     int64
	etag     string
	layout   object.Layout
	degraded bool
}

// write is the write path of one stream, a whole object or a part of one:
// encrypt body with stream, write the shards under dataID and flush them to
// stable storage on a write quorum, and only then call commit, which makes
// them visible through Raft. Nothing is acknowledged before commit returns.
//
// declared is the length the client declared, or -1; bound is the most the
// body may hold (streamCap), past which nothing is committed. verify is
// called once the body has been read to its end and before anything becomes
// durable. When commit fails, it returns what was written so that it can be
// removed.
func (s *ObjectService) write(
	ctx context.Context, dataID object.ID, stream *object.Stream, source io.Reader, declared int64, bound streamCap,
	verify func() (string, error), commit func(w written) (object.Extent, error),
) error {
	writer, err := s.storage.create(ctx, dataID)
	if err != nil {
		return err
	}
	// From here until the data is committed or definitely refused, the
	// shards are unreferenced and must be kept from the collector.
	s.storage.pin(dataID)
	resolved := true
	defer func() {
		writer.abort()
		if resolved {
			s.storage.unpin(dataID)
		}
	}()

	body := &countingReader{reader: io.LimitReader(source, bound.bytes+1)}
	if _, err := io.Copy(writer, stream.Encrypt(body)); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			// The transport reports a body that was cut short.
			return fmt.Errorf("%w: %w", domain.ErrIncompleteBody, err)
		}
		return err
	}
	switch {
	case body.count > bound.bytes:
		// Cut at the cap: nothing over it is committed, and what was
		// written is left to the collector, as any write that does not
		// commit.
		return bound.refusal()
	case declared >= 0 && body.count < declared:
		return fmt.Errorf("%w: got %d of %d bytes", domain.ErrIncompleteBody, body.count, declared)
	case declared >= 0 && body.count > declared:
		return fmt.Errorf("%w: got %d bytes, %d declared", domain.ErrInvalidArgument, body.count, declared)
	}
	w := written{size: body.count}
	if verify != nil {
		if w.etag, err = verify(); err != nil {
			return err
		}
	}

	// Durable on a write quorum of drives first ...
	if w.layout, w.degraded, err = writer.commit(ctx); err != nil {
		return err
	}
	extent, err := commit(w)
	if err != nil {
		// Remove the shards only when the data was definitely not
		// committed. When the outcome is unknown the entry may still be
		// applied, after a restart for example, and would then point at
		// data that is gone; the unreferenced shards of data that never
		// appears are left to the collector instead.
		if errors.Is(err, domain.ErrOutcomeUnknown) {
			// Stays pinned for as long as this process lives.
			resolved = false
		} else {
			s.storage.remove(ctx, extent.DataID, extent.Layout)
		}
		return err
	}
	return nil
}

// streamCap is the most one stream may hold, and what a stream past it is
// refused as.
type streamCap struct {
	// bytes is the most the stream may hold: never more than
	// object.MaxSize.
	bytes int64
	// limit is the upload limit the cap comes of (ADR-0046): what the
	// refusal names. It is at least bytes; above object.MaxSize no limit
	// but S3's is in the way.
	limit int64
}

// capOf returns the cap of a stream that may hold room bytes of an object
// whose upload limit is limit, and never more than object.MaxSize.
func capOf(limit, room int64) streamCap {
	return streamCap{bytes: max(min(room, limit, object.MaxSize), 0), limit: limit}
}

// refusal is the error of a stream past the cap: S3's own when only
// object.MaxSize was in the way, and the upload limit's otherwise.
func (c streamCap) refusal() error {
	if c.bytes == object.MaxSize && c.limit > object.MaxSize {
		return fmt.Errorf("%w: more than %d bytes", domain.ErrEntityTooLarge, int64(object.MaxSize))
	}
	return &object.TooLargeError{Limit: c.limit}
}

// UploadLimit returns the size of the largest object principal may upload,
// in bytes, as the state is now (ADR-0046): what the console tells its user
// before a file is sent. Every upload is judged again when it is made.
func (s *ObjectService) UploadLimit(ctx context.Context, principal iam.Principal) (int64, error) {
	limit, err := s.uploadLimit(ctx, principal)
	if err != nil {
		return 0, fmt.Errorf("object.UploadLimit: %w", err)
	}
	return limit, nil
}

// uploadLimit returns the size of the largest object principal may upload,
// as the state is when the request begins (ADR-0046): a user's own limit,
// or the deployment's default; root, a service and a node have no user
// record and are held to the default, as is a caller who is no one. An API
// key acts as its owner. A user who is gone, or one of another time of
// creation than the principal's, is refused access, as an authorization
// would be.
func (s *ObjectService) uploadLimit(ctx context.Context, principal iam.Principal) (int64, error) {
	if s.limits == nil {
		return object.MaxMultipartSize, nil
	}
	user := ""
	if !principal.Root && principal.NodeID == "" && principal.Service == "" {
		user = principal.User
	}
	limit, err := s.limits.UploadLimitOf(ctx, user)
	switch {
	case errors.Is(err, domain.ErrEntityNotFound):
		return 0, fmt.Errorf("%w: the user is no longer there", domain.ErrAccessDenied)
	case err != nil:
		return 0, err
	case user != "" && !principal.UserCreatedAt.IsZero() && !limit.UserCreatedAt.Equal(principal.UserCreatedAt):
		return 0, fmt.Errorf("%w: the user is no longer who signed the request", domain.ErrAccessDenied)
	}
	return limit.Bytes(), nil
}

// reasonUserNotCurrent is why an upload is refused to a principal whose user
// is gone, or was made again since the request was authenticated: its upload
// limit is not the principal's to be held to.
const reasonUserNotCurrent = "UserNotCurrent"

// uploadLimitOf is uploadLimit for the request req is: a refusal of access
// - the user gone, or made again - is an authorization denial, and is
// audited as one, with the request's action and resource (§3).
func (s *ObjectService) uploadLimitOf(ctx context.Context, req iam.Request) (int64, error) {
	limit, err := s.uploadLimit(ctx, req.Principal)
	if errors.Is(err, domain.ErrAccessDenied) && s.auditor != nil {
		s.auditor.Denied(ctx, req, reasonUserNotCurrent)
	}
	return limit, err
}

// random returns n bytes from the service's source of randomness.
func (s *ObjectService) random(n int) ([]byte, error) {
	out := make([]byte, n)
	s.entropyMu.Lock()
	_, err := io.ReadFull(s.entropy, out)
	s.entropyMu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("read randomness: %w", err)
	}
	return out, nil
}

// newVersionKeys fills in the identifiers and the encryption parameters of a
// new version and returns the stream that encrypts it.
func (s *ObjectService) newVersionKeys(ctx context.Context, version *object.Version, sse object.SSE) (keyed, error) {
	random, err := s.random(2*object.IDSize + object.NoncePrefixSize)
	if err != nil {
		return keyed{}, err
	}
	copy(version.VersionID[:], random[:object.IDSize])
	copy(version.DataID[:], random[object.IDSize:2*object.IDSize])
	noncePrefix := random[2*object.IDSize:]

	// The data ID ties both the wrapped key and the ciphertext to this
	// version's data: neither can be moved to another object.
	enc := object.Encryption{NoncePrefix: noncePrefix}
	key, err := s.newDataKey(ctx, &enc, sse, version.DataID[:])
	if err != nil {
		return keyed{}, err
	}
	defer clear(key)
	stream, err := object.NewStream(key, noncePrefix, version.DataID[:], enc.SegmentSize)
	if err != nil {
		return keyed{}, err
	}
	tag, err := newTagger(key, enc)
	if err != nil {
		return keyed{}, err
	}
	version.Encryption = enc
	return keyed{stream: stream, tag: tag}, nil
}

// keyed is what a new data key gives the write path: the stream that
// encrypts, and what makes the entity tag.
type keyed struct {
	stream *object.Stream
	tag    tagger
}

// tagger decides what entity tag a stored stream gets. For an object under
// SSE-C it is not the digest the inbound adapter computed but an HMAC of it
// (object.OpaqueTag); otherwise it is that digest.
type tagger struct {
	opaque func(etag string) (string, error)
	// forget clears the key the tagger holds; it is safe to call twice.
	forget func()
}

func newTagger(key []byte, enc object.Encryption) (tagger, error) {
	if enc.Mode != object.SSEC {
		return tagger{forget: func() {}}, nil
	}
	// The tag is made when the body has been read, after the key this
	// function was given has been cleared: keep a copy until then.
	held := slices.Clone(key)
	return tagger{
		opaque: func(etag string) (string, error) { return object.OpaqueTag(held, etag) },
		forget: func() { clear(held) },
	}, nil
}

// verify wraps the adapter's Verify so that what it returns is the entity
// tag to store.
func (t tagger) verify(verify func() (string, error)) func() (string, error) {
	if t.opaque == nil {
		return verify
	}
	return func() (string, error) {
		etag := ""
		if verify != nil {
			var err error
			if etag, err = verify(); err != nil {
				return "", err
			}
		}
		return t.opaque(etag)
	}
}

// newDataKey asks the KMS for a data key bound to base and to what the
// request says about encryption, fills in enc, and returns the key that data
// is to be encrypted with - or, for an upload, derived from. With SSE-C that
// is not the KMS data key but one made of it and the client's key together.
// The caller clears it.
func (s *ObjectService) newDataKey(ctx context.Context, enc *object.Encryption, sse object.SSE, base []byte) ([]byte, error) {
	if sse.KMSKeyID != "" && sse.KMSKeyID != s.kms.KeyID() {
		return nil, fmt.Errorf("%w: KMS key %q is not the key of this deployment", domain.ErrInvalidArgument, sse.KMSKeyID)
	}
	if err := sse.Apply(enc); err != nil {
		return nil, err
	}
	enc.Scheme, enc.KMSKeyID, enc.SegmentSize = object.StreamSchemeV1, s.kms.KeyID(), object.DefaultSegmentSize
	key, err := s.kms.GenerateDataKey(ctx, enc.KeyContext(base))
	if err != nil {
		return nil, err
	}
	enc.WrappedKey = key.Wrapped
	if sse.Mode != object.SSEC {
		return key.Plaintext, nil
	}
	defer clear(key.Plaintext)
	combined, err := object.CustomerDataKey(key.Plaintext, sse.CustomerKey)
	if err != nil {
		return nil, err
	}
	enc.KeyCheck = object.KeyCheck(combined)
	return combined, nil
}

// admitKey decides, before the KMS is asked, whether a request brings the
// customer key that stored data needs, and none that it does not.
func admitKey(enc object.Encryption, customerKey []byte) error {
	switch {
	case enc.Mode == object.SSEC && len(customerKey) == 0:
		return fmt.Errorf("%w", domain.ErrCustomerKeyRequired)
	case enc.Mode != object.SSEC && len(customerKey) != 0:
		return fmt.Errorf("%w", domain.ErrCustomerKeyUnexpected)
	}
	return nil
}

// dataKey turns the unwrapped KMS data key of stored data into the key the
// data was encrypted with or derived from. For SSE-C it combines it with the
// client's key and checks that this is the key the data was written with.
// It takes over kmsKey; the caller clears what is returned.
func dataKey(kmsKey []byte, enc object.Encryption, customerKey []byte) ([]byte, error) {
	if err := admitKey(enc, customerKey); err != nil {
		clear(kmsKey)
		return nil, err
	}
	if enc.Mode != object.SSEC {
		return kmsKey, nil
	}
	defer clear(kmsKey)
	combined, err := object.CustomerDataKey(kmsKey, customerKey)
	if err != nil {
		return nil, err
	}
	if err := object.VerifyKeyCheck(combined, enc.KeyCheck); err != nil {
		clear(combined)
		return nil, err
	}
	return combined, nil
}

type countingReader struct {
	reader io.Reader
	count  int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.count += int64(n)
	return n, err
}

// GetInput selects an object, and optionally a range of it, to read.
type GetInput struct {
	Bucket string
	Key    string
	// Range, when not nil, asks for part of the object.
	Range *object.RangeSpec
	// Version, when not nil, names the version to read instead of the
	// current one.
	Version *object.VersionRef
	// CustomerKey is the client's key, for an object under SSE-C.
	CustomerKey []byte
	// Conditions are what the version must be for it to be served.
	Conditions object.Conditions
	// Source says that the object is read to be copied: a condition that
	// would answer "not modified" to a reader fails the copy instead.
	Source bool
}

// conditions judges a version against the conditions of a request.
func (in GetInput) conditions(version object.Version) error {
	if in.Conditions.IsZero() {
		return nil
	}
	return in.Conditions.Check(version.ETag, version.ModifiedAt, !in.Source)
}

// Stat returns the metadata of an object as Get would serve it: for an
// object under SSE-C only to a caller that holds its key.
func (s *ObjectService) Stat(ctx context.Context, principal iam.Principal, in GetInput) (object.Version, error) {
	version, err := s.head(ctx, principal, in.Bucket, in.Key, in.Version)
	if err != nil {
		return object.Version{}, fmt.Errorf("object.Stat: %w", err)
	}
	if err := admitKey(version.Encryption, in.CustomerKey); err != nil {
		return object.Version{}, fmt.Errorf("object.Stat: %w", err)
	}
	if version.Encryption.Mode == object.SSEC {
		base := version.DataID[:]
		if version.Multipart() {
			base = object.UploadKeyContext(version.DataID)
		}
		kmsKey, err := s.unwrap(ctx, version.Encryption, base)
		if err != nil {
			return object.Version{}, fmt.Errorf("object.Stat: %w", err)
		}
		key, err := dataKey(kmsKey, version.Encryption, in.CustomerKey)
		if err != nil {
			return object.Version{}, fmt.Errorf("object.Stat: %w", err)
		}
		clear(key)
	}
	// Judged last: what a condition says about an object is said to
	// those who may read it, and for SSE-C that takes the key.
	if err := in.conditions(version); err != nil {
		// The version is returned with the verdict: "not modified" is
		// answered with its entity tag.
		return version, fmt.Errorf("object.Stat: %w", err)
	}
	return version, nil
}

// GetOutput is an object being read.
type GetOutput struct {
	// Version is the object version being served.
	Version object.Version
	// Range is the part of the object in Body: the whole object unless a
	// range was asked for.
	Range object.Range
	// Partial says that Body is the range that was asked for. It is false
	// when no range was, and when the If-Range of the range names another
	// version than the one served: Body is then the whole object.
	Partial bool
	// Body yields the bytes of Range. Every byte it returns has been
	// authenticated; a read fails with an error wrapping
	// domain.ErrIntegrity rather than return damaged data. The caller must
	// close it.
	Body io.ReadCloser
}

// Get opens an object for reading: a download. It is counted, for whoever
// asked, when the body is closed - not here, and not for a read that could
// not be opened or that a condition answered (ADR-0016). Nothing the store
// reads for itself comes this way.
func (s *ObjectService) Get(ctx context.Context, principal iam.Principal, in GetInput) (GetOutput, error) {
	release := s.governor.Foreground(principal, LoadDownload)
	out, err := s.get(ctx, principal, in)
	if err != nil || out.Body == nil {
		release()
	} else {
		out.Body = &releasedBody{ReadCloser: out.Body, release: release}
	}
	if err != nil {
		// With a verdict on a condition comes the version it was about,
		// and nothing to read.
		return GetOutput{Version: out.Version}, fmt.Errorf("object.Get: %w", err)
	}
	if s.access != nil {
		version := out.Version
		out.Body = &countedBody{ReadCloser: out.Body, count: func() { s.access.Download(principal, version) }}
	}
	return out, nil
}

// getAttempts bounds how often Get starts over when the version it was about
// to read is replaced or deleted underneath it.
const getAttempts = 4

func (s *ObjectService) get(ctx context.Context, principal iam.Principal, in GetInput) (GetOutput, error) {
	var lastData object.ID
	for attempt := 1; ; attempt++ {
		version, err := s.head(ctx, principal, in.Bucket, in.Key, in.Version)
		if err != nil {
			return GetOutput{}, err
		}
		// Conditions first, where they can be: a caller that already
		// has the version is told so, whatever range it asked for. For
		// an object under a customer key the verdict waits until the
		// key was shown, which opening does.
		if version.Encryption.Mode != object.SSEC {
			if err := admitKey(version.Encryption, in.CustomerKey); err != nil {
				return GetOutput{}, err
			}
			if failed := in.conditions(version); failed != nil {
				return GetOutput{Version: version}, failed
			}
		}
		out, err := s.open(ctx, version, in)
		// A concurrent overwrite or delete removes the replaced shards
		// right after its commit. A reader that fetched the old version
		// just before finds some or all of them gone and must then serve
		// the new state, not an error: it looks again, and gives up only
		// when the same version is still current and its data is really
		// missing or damaged.
		gone := errors.Is(err, domain.ErrShardNotFound) || errors.Is(err, domain.ErrIntegrity)
		if gone && attempt < getAttempts && version.DataID != lastData {
			lastData = version.DataID
			continue
		}
		if err == nil {
			// Judged once the object is known to be readable by this
			// caller - with the right key, for SSE-C.
			if failed := in.conditions(version); failed != nil && version.Encryption.Mode == object.SSEC {
				_ = out.Body.Close()
				return GetOutput{Version: version}, failed
			}
		}
		return out, err
	}
}

// open opens the stored data of one version for reading.
func (s *ObjectService) open(ctx context.Context, version object.Version, in GetInput) (GetOutput, error) {
	var err error
	span := object.Range{Offset: 0, Length: version.Size}
	// A range of another version than the one the caller has would be
	// spliced into the wrong object: its If-Range says which it has.
	partial := in.Range != nil && in.Range.Applies(version.ETag, version.ModifiedAt)
	if partial {
		if span, err = in.Range.Resolve(version.Size); err != nil {
			return GetOutput{}, err
		}
	}

	body, err := s.openSpan(ctx, version, span, in.CustomerKey)
	if err != nil {
		return GetOutput{}, err
	}
	return GetOutput{Version: version, Range: span, Partial: partial, Body: body}, nil
}

// openSpan opens span of the stored data of one version for reading: every
// byte the body yields is authenticated, and the first segment is before it
// is returned. The caller has authorized the read and closes the body.
func (s *ObjectService) openSpan(ctx context.Context, version object.Version, span object.Range, customerKey []byte) (io.ReadCloser, error) {
	return s.openSpanFrom(ctx, version, span, customerKey, s.index.ObjectParts)
}

// openHeld opens the whole stored data of a version a backup's cut names,
// whose data the backup's hold keeps: the version's record and its parts'
// are the cut's, as the version may have been removed since (PLAN BQ.15).
// It is read without a customer's key; the caller closes the body.
func (s *ObjectService) openHeld(ctx context.Context, version object.Version, parts partsSource) (io.ReadCloser, error) {
	return s.openSpanFrom(ctx, version, object.Range{Offset: 0, Length: version.Size}, nil, parts)
}

// openSpanFrom is openSpan with the part records read from parts.
func (s *ObjectService) openSpanFrom(ctx context.Context, version object.Version, span object.Range, customerKey []byte, parts partsSource) (io.ReadCloser, error) {
	if err := admitKey(version.Encryption, customerKey); err != nil {
		return nil, err
	}
	if version.Multipart() {
		return s.openParts(ctx, version, span, customerKey, parts)
	}

	stream, err := s.openVersionKeys(ctx, version, customerKey)
	if err != nil {
		return nil, err
	}
	if version.Layout.StoredSize != stream.CiphertextSize(version.Size) {
		return nil, fmt.Errorf("%w: stored size %d does not match object size %d",
			domain.ErrIntegrity, version.Layout.StoredSize, version.Size)
	}
	shard, err := s.storage.open(ctx, version.Extent())
	if err != nil {
		return nil, err
	}

	section := stream.Locate(span, version.Size)
	plain := bufio.NewReaderSize(
		stream.Decrypt(io.NewSectionReader(shard, section.Offset, section.Length), section, version.Size),
		version.Encryption.SegmentSize,
	)
	if _, err := plain.Discard(int(section.Skip)); err != nil {
		_ = shard.Close()
		return nil, err
	}
	// Authenticate the first segment now, so that damage is reported as an
	// error rather than discovered after the response has begun.
	if _, err := plain.Peek(1); err != nil && !errors.Is(err, io.EOF) {
		_ = shard.Close()
		return nil, err
	}

	var body io.Reader = plain
	if span.Length > 0 {
		body = io.LimitReader(plain, span.Length)
	}
	return &objectBody{Reader: body, shards: shard, healer: s.healer, version: version}, nil
}

// openVersionKeys unwraps the data key of a stored version and returns the
// stream that decrypts it.
func (s *ObjectService) openVersionKeys(ctx context.Context, version object.Version, customerKey []byte) (*object.Stream, error) {
	enc := version.Encryption
	if enc.KeyMode != "" {
		// The key of a version made of parts encrypts no stream.
		return nil, fmt.Errorf("%w: key mode %q of a version that is not made of parts", domain.ErrUnsupportedFormat, enc.KeyMode)
	}
	kmsKey, err := s.unwrap(ctx, enc, version.DataID[:])
	if err != nil {
		return nil, err
	}
	key, err := dataKey(kmsKey, enc, customerKey)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	return object.NewStream(key, enc.NoncePrefix, version.DataID[:], enc.SegmentSize)
}

// unwrap returns the KMS data key of stored data. base is the ID it was
// wrapped for; the mode and the encryption context of the record are bound
// with it. The caller clears the key.
func (s *ObjectService) unwrap(ctx context.Context, enc object.Encryption, base []byte) ([]byte, error) {
	if !object.KnownMode(enc.Mode) {
		return nil, fmt.Errorf("%w: server-side encryption %q", domain.ErrUnsupportedFormat, enc.Mode)
	}
	if enc.Scheme != object.StreamSchemeV1 {
		return nil, fmt.Errorf("%w: encryption scheme %q", domain.ErrUnsupportedFormat, enc.Scheme)
	}
	if enc.KMSKeyID != s.kms.KeyID() {
		return nil, fmt.Errorf("%w: object is encrypted under KMS key %s, this node uses %s",
			domain.ErrKeyUnavailable, enc.KMSKeyID, s.kms.KeyID())
	}
	return s.kms.UnwrapDataKey(ctx, enc.WrappedKey, enc.KeyContext(base))
}

type objectBody struct {
	io.Reader
	shards  *streamReader
	healer  *Healer
	version object.Version
}

// Close releases the underlying shards. A read that had to work around a
// missing or damaged shard queues the object for healing.
func (b *objectBody) Close() error {
	if b.shards.Degraded() {
		b.healer.Enqueue(b.version)
	}
	return b.shards.Close()
}

// Head returns the current version of an object without reading its content.
func (s *ObjectService) Head(ctx context.Context, principal iam.Principal, bucketName, key string) (object.Version, error) {
	version, err := s.head(ctx, principal, bucketName, key, nil)
	if err != nil {
		return object.Version{}, fmt.Errorf("object.Head: %w", err)
	}
	return version, nil
}

// HeadVersion returns one named version of an object without reading its
// content. Reading a version by name needs a permission of its own. The
// error wraps domain.ErrVersionNotFound when there is no such version, and
// domain.ErrMethodNotAllowed when it is a delete marker: a marker has no
// content.
func (s *ObjectService) HeadVersion(ctx context.Context, principal iam.Principal, bucketName, key string, ref object.VersionRef) (object.Version, error) {
	version, err := s.head(ctx, principal, bucketName, key, &ref)
	if err != nil {
		return object.Version{}, fmt.Errorf("object.HeadVersion: %w", err)
	}
	return version, nil
}

func (s *ObjectService) head(ctx context.Context, principal iam.Principal, bucketName, key string, ref *object.VersionRef) (object.Version, error) {
	action := iam.ActionGetObject
	if ref != nil {
		action = iam.ActionGetObjectVersion
	}
	resource := iam.Resource{Bucket: bucketName, Key: key}
	if err := s.authz.Authorize(ctx, iam.Request{Principal: principal, Action: action, Resource: resource}); err != nil {
		return object.Version{}, err
	}
	if err := object.ValidateKey(key); err != nil {
		return object.Version{}, err
	}
	if ref == nil {
		return s.index.GetObject(ctx, bucketName, key)
	}
	version, err := s.index.GetVersion(ctx, bucketName, key, *ref)
	if err != nil {
		return object.Version{}, err
	}
	if version.DeleteMarker {
		return object.Version{}, fmt.Errorf("%w: version %s of %s/%s is a delete marker", domain.ErrMethodNotAllowed, ref, bucketName, key)
	}
	return version, nil
}

// sourcePresent reports whether a version sent by email is still there: the
// version itself, and its key, whose newest version is no delete marker
// (open question 115). The version "null" of a bucket that keeps no
// versions is replaced by every write to its key: it is the one sent only
// when it was committed no later than pinnedAt - the share's SentAt, by
// which its package was read - so a file deleted and stored again, or
// overwritten, is gone. Clocks of nodes that differ blur that line by
// their skew. It
// authorizes nothing: the receive service has judged the sender's rights
// before it asks. A lookup that fails for another reason than absence is
// an error, and decides nothing.
func (s *ObjectService) sourcePresent(ctx context.Context, bucketName, key, versionID string, pinnedAt time.Time) (bool, error) {
	ref, err := object.ParseVersionRef(versionID)
	if err != nil {
		return false, err
	}
	absent := func(err error) bool {
		return errors.Is(err, domain.ErrBucketNotFound) || errors.Is(err, domain.ErrObjectNotFound) || errors.Is(err, domain.ErrVersionNotFound)
	}
	newest, err := s.index.GetObject(ctx, bucketName, key)
	switch {
	case absent(err):
		return false, nil
	case err != nil:
		return false, err
	case newest.DeleteMarker:
		return false, nil
	}
	version, err := s.index.GetVersion(ctx, bucketName, key, ref)
	switch {
	case absent(err):
		return false, nil
	case err != nil:
		return false, err
	case version.DeleteMarker:
		return false, nil
	case ref.Null && version.ModifiedAt.After(pinnedAt):
		return false, nil
	}
	return true, nil
}

// LockInput names the version whose lock is read or changed.
type LockInput struct {
	Bucket string
	Key    string
	// Version, when nil, means the current version.
	Version *object.VersionRef
	// ReplicaSource, when not empty, says that the change is a later
	// change of a copy, sent by that source deployment (ADR-0026): it is
	// taken only for a version named by its ID, in a bucket that is the
	// replica of exactly that source (domain.ErrInvalidBucketState
	// otherwise), and never bypasses a governance retention. The action
	// asked is the ordinary one. Only a change sets it.
	ReplicaSource string
}

// admitChange decides whether a later change sent by a source may be made:
// none was sent by one, or it names its version and the bucket is the
// replica of that source. The caller has authorized it.
func (s *ObjectService) admitChange(ctx context.Context, in LockInput) error {
	if in.ReplicaSource == "" {
		return nil
	}
	if err := object.ValidateReplicaSource(in.ReplicaSource); err != nil {
		return err
	}
	if in.Version == nil {
		return fmt.Errorf("%w: a change sent by a source names the version it changes", domain.ErrInvalidArgument)
	}
	return s.admitSource(ctx, in.Bucket, in.ReplicaSource)
}

// lockTarget authorizes a lock operation and resolves which version it is
// about.
func (s *ObjectService) lockTarget(ctx context.Context, principal iam.Principal, action iam.Action, in LockInput) (object.Version, error) {
	resource := iam.Resource{Bucket: in.Bucket, Key: in.Key}
	if err := s.authz.Authorize(ctx, iam.Request{Principal: principal, Action: action, Resource: resource}); err != nil {
		return object.Version{}, err
	}
	if err := object.ValidateKey(in.Key); err != nil {
		return object.Version{}, err
	}
	if err := s.admitChange(ctx, in); err != nil {
		return object.Version{}, err
	}
	target, err := s.buckets.GetBucket(ctx, in.Bucket)
	if err != nil {
		return object.Version{}, err
	}
	if !target.ObjectLock {
		return object.Version{}, fmt.Errorf("%w: bucket %s was not created with Object Lock", domain.ErrLockNotConfigured, in.Bucket)
	}
	if in.Version == nil {
		return s.index.GetObject(ctx, in.Bucket, in.Key)
	}
	version, err := s.index.GetVersion(ctx, in.Bucket, in.Key, *in.Version)
	if err != nil {
		return object.Version{}, err
	}
	if version.DeleteMarker {
		return object.Version{}, fmt.Errorf("%w: a delete marker has no lock", domain.ErrMethodNotAllowed)
	}
	return version, nil
}

// Retention returns the retention of a version. The error wraps
// domain.ErrLockNotConfigured when the version has none.
func (s *ObjectService) Retention(ctx context.Context, principal iam.Principal, in LockInput) (object.Retention, error) {
	version, err := s.lockTarget(ctx, principal, iam.ActionGetObjectRetention, in)
	if err != nil {
		return object.Retention{}, fmt.Errorf("object.Retention: %w", err)
	}
	if version.Lock.Retention == nil {
		return object.Retention{}, fmt.Errorf("object.Retention: %w: the version has no retention", domain.ErrLockNotConfigured)
	}
	return *version.Lock.Retention, nil
}

// SetRetention replaces the retention of a version; nil removes it. A
// retention can always be extended. Shortening or removing a governance
// retention needs bypassGovernance and the permission to bypass; a
// compliance retention that has not ended can only be extended, by anybody.
// Whether the change is allowed is decided when it is committed.
func (s *ObjectService) SetRetention(
	ctx context.Context, principal iam.Principal, in LockInput, retention *object.Retention, bypassGovernance bool,
) (object.Version, error) {
	version, err := s.lockTarget(ctx, principal, iam.ActionPutObjectRetention, in)
	if err != nil {
		return object.Version{}, fmt.Errorf("object.SetRetention: %w", err)
	}
	if bypassGovernance && in.ReplicaSource != "" {
		// A source carries what its version has, and never lifts a lock
		// at the destination.
		return object.Version{}, fmt.Errorf("object.SetRetention: %w: a change sent by a source bypasses no retention", domain.ErrInvalidArgument)
	}
	if bypassGovernance {
		resource := iam.Resource{Bucket: in.Bucket, Key: in.Key}
		if err := s.authz.Authorize(ctx, iam.Request{Principal: principal, Action: iam.ActionOverrideGovernance, Resource: resource}); err != nil {
			return object.Version{}, fmt.Errorf("object.SetRetention: %w", err)
		}
	}
	// Refuse early what is plainly not allowed; the commit decides.
	if err := version.Lock.CheckRetention(retention, s.clock.Now(), bypassGovernance); err != nil {
		return object.Version{}, fmt.Errorf("object.SetRetention: %w", err)
	}
	stored, err := s.index.SetRetention(ctx, in.Bucket, in.Key, version.Ref(), retention, bypassGovernance)
	if err != nil {
		return object.Version{}, fmt.Errorf("object.SetRetention: %w", err)
	}
	if bypassGovernance && s.auditor != nil {
		details := map[string]string{"operation": "PutObjectRetention", "version": stored.Ref().String(), "retention": "none"}
		if retention != nil {
			details["retention"] = string(retention.Mode) + " until " + retention.Until.UTC().Format(time.RFC3339)
		}
		s.auditor.Succeeded(ctx, s.auditor.Record(principal, iam.ActionOverrideGovernance,
			iam.Resource{Bucket: in.Bucket, Key: in.Key}, audit.Succeeded, details))
	}
	return stored, nil
}

// LegalHold reports whether a version is under legal hold.
func (s *ObjectService) LegalHold(ctx context.Context, principal iam.Principal, in LockInput) (bool, error) {
	version, err := s.lockTarget(ctx, principal, iam.ActionGetObjectLegalHold, in)
	if err != nil {
		return false, fmt.Errorf("object.LegalHold: %w", err)
	}
	return version.Lock.LegalHold, nil
}

// SetLegalHold puts a version under legal hold or takes it off.
func (s *ObjectService) SetLegalHold(ctx context.Context, principal iam.Principal, in LockInput, on bool) (object.Version, error) {
	version, err := s.lockTarget(ctx, principal, iam.ActionPutObjectLegalHold, in)
	if err != nil {
		return object.Version{}, fmt.Errorf("object.SetLegalHold: %w", err)
	}
	stored, err := s.index.SetLegalHold(ctx, in.Bucket, in.Key, version.Ref(), on)
	if err != nil {
		return object.Version{}, fmt.Errorf("object.SetLegalHold: %w", err)
	}
	if !on && version.Lock.LegalHold && s.auditor != nil {
		// A legal hold was taken off: what it kept can now be removed.
		s.auditor.Succeeded(ctx, s.auditor.Record(principal, iam.ActionPutObjectLegalHold,
			iam.Resource{Bucket: in.Bucket, Key: in.Key}, audit.Succeeded, map[string]string{"legal_hold": "off", "version": stored.Ref().String()}))
	}
	return stored, nil
}

// VersionListOptions select a page of the versions of a bucket.
type VersionListOptions struct {
	Prefix    string
	Delimiter string
	// KeyMarker and VersionMarker continue a listing: it resumes after
	// that version of that key, or, without a version, after the key.
	KeyMarker     string
	VersionMarker *object.VersionRef
	// MaxKeys bounds the number of versions plus common prefixes returned.
	MaxKeys int
}

// ListedVersion is one entry of a version listing.
type ListedVersion struct {
	Version object.Version
	// Latest says that this is the newest version of its key.
	Latest bool
}

// VersionListPage is one page of the versions of a bucket: keys in order, the
// versions of a key from the newest to the oldest, delete markers included.
type VersionListPage struct {
	Versions       []ListedVersion
	CommonPrefixes []string
	Truncated      bool
	// NextKeyMarker and NextVersionMarker continue the listing.
	NextKeyMarker     string
	NextVersionMarker *object.VersionRef
}

// ListVersions returns one page of every version of the objects in a bucket.
func (s *ObjectService) ListVersions(
	ctx context.Context, principal iam.Principal, bucketName string, opts VersionListOptions,
) (VersionListPage, error) {
	resource := iam.Resource{Bucket: bucketName}
	// The prefix is the listing's: a sub-bucket's policy has a say in a
	// listing of its keys only (ADR-0017).
	listing := iam.Request{Principal: principal, Action: iam.ActionListBucketVersions, Resource: resource, ListPrefix: opts.Prefix}
	if err := s.authz.Authorize(ctx, listing); err != nil {
		return VersionListPage{}, fmt.Errorf("object.ListVersions: %w", err)
	}
	if opts.MaxKeys < 0 {
		return VersionListPage{}, fmt.Errorf("object.ListVersions: %w: negative max-keys", domain.ErrInvalidArgument)
	}
	limit := min(opts.MaxKeys, object.MaxListKeys)
	if limit == 0 {
		// Still answer for a missing bucket.
		if _, err := s.buckets.GetBucket(ctx, bucketName); err != nil {
			return VersionListPage{}, fmt.Errorf("object.ListVersions: %w", err)
		}
		return VersionListPage{}, nil
	}

	var page VersionListPage
	// Where to begin: at the prefix, or after what the previous page ended
	// with - a version of a key, a key, or a common prefix, which stands
	// for every key under it.
	start := ports.VersionCursor{Key: opts.Prefix}
	skipKey := ""
	switch group, grouped := object.CommonPrefix(opts.KeyMarker, opts.Prefix, opts.Delimiter); {
	case opts.KeyMarker == "" || opts.KeyMarker < opts.Prefix:
	case opts.VersionMarker != nil:
		start = ports.VersionCursor{Key: opts.KeyMarker, After: opts.VersionMarker}
	case grouped && group == opts.KeyMarker:
		end, more := object.PrefixEnd(group)
		if !more {
			return page, nil
		}
		start.Key = end
	default:
		start.Key, skipKey = opts.KeyMarker, opts.KeyMarker
	}
	count := 0
	err := s.index.ScanVersions(ctx, bucketName, start, func(v object.Version, latest bool) ports.ScanControl {
		switch {
		case !strings.HasPrefix(v.Key, opts.Prefix):
			if v.Key < opts.Prefix {
				return ports.ScanControl{SeekTo: opts.Prefix}
			}
			// Keys are ordered: past the prefix nothing can match.
			return ports.ScanControl{Stop: true}
		case v.Key == skipKey:
			// Every version of the marker's key was on an earlier page.
			return ports.ScanControl{SeekTo: v.Key + "\x00"}
		case count == limit:
			page.Truncated = true
			return ports.ScanControl{Stop: true}
		}
		count++
		if group, ok := object.CommonPrefix(v.Key, opts.Prefix, opts.Delimiter); ok {
			page.CommonPrefixes = append(page.CommonPrefixes, group)
			page.NextKeyMarker, page.NextVersionMarker = group, nil
			// Jump over every other key of the group.
			end, more := object.PrefixEnd(group)
			return ports.ScanControl{Stop: !more, SeekTo: end}
		}
		page.Versions = append(page.Versions, ListedVersion{Version: v, Latest: latest})
		ref := v.Ref()
		page.NextKeyMarker, page.NextVersionMarker = v.Key, &ref
		return ports.ScanControl{}
	})
	if err != nil {
		return VersionListPage{}, fmt.Errorf("object.ListVersions: %w", err)
	}
	if !page.Truncated {
		page.NextKeyMarker, page.NextVersionMarker = "", nil
	}
	return page, nil
}

// discard removes the stored data of a version that was removed for good.
// The index is asked first whether anything still refers to the data: it is
// the last word, and data that is still referred to, or about which the
// index cannot be asked, is left where it is. What is left behind without a
// reference is the collector's.
func (s *ObjectService) discard(ctx context.Context, removed *object.Version, parts []object.Part) {
	if removed != nil && !removed.DeleteMarker && !removed.Multipart() {
		s.discardData(ctx, removed.Extent())
	}
	for _, part := range parts {
		s.discardData(ctx, part.Extent())
	}
}

// discardData removes stored data that nothing refers to. The index is asked
// first; when it says otherwise, or cannot say, the data stays.
func (s *ObjectService) discardData(ctx context.Context, extent object.Extent) {
	referenced, err := s.index.IsDataReferenced(context.WithoutCancel(ctx), extent.DataID)
	if err != nil || referenced {
		return
	}
	s.storage.remove(ctx, extent.DataID, extent.Layout)
}

// DeleteInput names what to delete.
type DeleteInput struct {
	Bucket string
	Key    string
	// Version, when not nil, names one version to remove for good.
	Version *object.VersionRef
	// BypassGovernance asks to remove a version although a governance
	// retention holds it. The caller needs the permission to; without it
	// the request is refused, never carried out without the bypass.
	BypassGovernance bool
	// Expect, when not zero, is the version ID of the version the caller
	// decided to delete: the one Version names, or else the newest of
	// the key. If another has taken its place, nothing is deleted and the
	// error wraps domain.ErrConflict.
	Expect object.ID
	// Replica, when not nil, says that the delete is the copy of a delete
	// marker of another deployment (ADR-0026): it needs
	// s3:ReplicateDelete on the object, not s3:DeleteObject; it names no
	// version and lifts no retention; the bucket must be the replica of
	// its source; and the marker is made with the ID, the time and the
	// sequence it has there. A marker that is the null version of its key
	// there is given an ID of its own here, as every marker has one.
	Replica *ReplicaWrite
}

// DeleteOutput says what a delete did.
type DeleteOutput struct {
	// Marker is the delete marker that became the newest version, in a
	// bucket that keeps versions.
	Marker *object.Version
	// Removed is the version that was removed for good, if one was.
	Removed *object.Version
}

// Delete deletes an object, or one version of it. In a bucket that keeps
// versions, deleting an object adds a delete marker and removes nothing;
// naming a version removes that version for good, and needs the permission
// to do so. Deleting what does not exist succeeds, as S3 clients expect.
func (s *ObjectService) Delete(ctx context.Context, principal iam.Principal, in DeleteInput) (DeleteOutput, error) {
	if in.Replica != nil {
		out, err := s.deleteReplica(ctx, principal, in)
		if err != nil {
			return DeleteOutput{}, fmt.Errorf("object.Delete: %w", err)
		}
		return out, nil
	}
	action := iam.ActionDeleteObject
	if in.Version != nil {
		action = iam.ActionDeleteObjectVersion
	}
	resource := iam.Resource{Bucket: in.Bucket, Key: in.Key}
	if err := s.authz.Authorize(ctx, iam.Request{Principal: principal, Action: action, Resource: resource}); err != nil {
		return DeleteOutput{}, fmt.Errorf("object.Delete: %w", err)
	}
	if in.BypassGovernance {
		if err := s.authz.Authorize(ctx, iam.Request{Principal: principal, Action: iam.ActionOverrideGovernance, Resource: resource}); err != nil {
			return DeleteOutput{}, fmt.Errorf("object.Delete: %w", err)
		}
	}
	if err := object.ValidateKey(in.Key); err != nil {
		return DeleteOutput{}, fmt.Errorf("object.Delete: %w", err)
	}
	// Should the delete make a marker, this is its ID.
	s.entropyMu.Lock()
	markerID, err := object.NewID(s.entropy)
	s.entropyMu.Unlock()
	if err != nil {
		return DeleteOutput{}, fmt.Errorf("object.Delete: %w", err)
	}
	// Who deletes is recorded as who put is: a receiver of the change is
	// told, and a delete marker the lifecycle service makes
	// (bucket.LifecycleActor) is told apart from a caller's and not sent to
	// another deployment (ADR-0026).
	result, err := s.index.DeleteObject(ctx, in.Bucket, in.Key, ports.DeleteOptions{
		Version: in.Version, MarkerID: markerID, At: s.clock.Now().UTC(), BypassGovernance: in.BypassGovernance, Expect: in.Expect,
		By: actorOf(principal),
	})
	if err != nil {
		return DeleteOutput{}, fmt.Errorf("object.Delete: %w", err)
	}
	s.discard(ctx, result.Removed, result.RemovedParts)
	if in.BypassGovernance && result.Removed != nil && s.auditor != nil {
		// A retention was lifted to remove this: that is said in the trail.
		s.auditor.Succeeded(ctx, s.auditor.Record(principal, iam.ActionOverrideGovernance, resource, audit.Succeeded, map[string]string{
			"operation": "DeleteObjectVersion", "version": result.Removed.Ref().String(),
		}))
	}
	return DeleteOutput{Marker: result.Marker, Removed: result.Removed}, nil
}

// deleteReplica commits the copy of a delete marker of another deployment.
// Removing a version is never the copy of anything: a replica that names a
// version, or asks to lift a retention, is refused before anything is
// asked of the store.
func (s *ObjectService) deleteReplica(ctx context.Context, principal iam.Principal, in DeleteInput) (DeleteOutput, error) {
	resource := iam.Resource{Bucket: in.Bucket, Key: in.Key}
	w := *in.Replica
	if err := s.admitReplica(ctx, principal, resource, w, true); err != nil {
		return DeleteOutput{}, err
	}
	if in.Version != nil || in.BypassGovernance || !in.Expect.IsZero() {
		return DeleteOutput{}, fmt.Errorf("%w: the copy of a delete marker removes no version", domain.ErrInvalidArgument)
	}
	if err := object.ValidateKey(in.Key); err != nil {
		return DeleteOutput{}, err
	}
	markerID := w.Version.ID
	if w.Version.Null {
		// The null version of its key at the source, which is named
		// without an ID; here, as everywhere, a marker has one.
		s.entropyMu.Lock()
		id, err := object.NewID(s.entropy)
		s.entropyMu.Unlock()
		if err != nil {
			return DeleteOutput{}, err
		}
		markerID = id
	}
	result, err := s.index.DeleteObject(ctx, in.Bucket, in.Key, ports.DeleteOptions{
		MarkerID: markerID, At: w.ModifiedAt.UTC(), Replica: w.replica(),
	})
	if err != nil {
		return DeleteOutput{}, err
	}
	// A marker removes nothing; should the store say otherwise, what it
	// removed has no reader any more.
	s.discard(ctx, result.Removed, result.RemovedParts)
	s.auditReplica(ctx, principal, resource, "DeleteObject", w, true)
	return DeleteOutput{Marker: result.Marker, Removed: result.Removed}, nil
}

// BucketUsage is how much a bucket holds.
type BucketUsage struct {
	// Objects is the number of objects: current versions, not delete
	// markers, not older versions, not uploads in progress.
	Objects int64
	// Bytes is their sizes added up.
	Bytes int64
	// Complete is false when the count stopped at MaxUsageScan. It is
	// true whenever Exact is.
	Complete bool
	// Exact says that the figures are the count the metadata store keeps
	// of the bucket, which every change keeps right (ADR-0023), and that
	// Versions, StoredBytes, UploadBytes and QuotaBytes are filled. Without
	// it the figures were counted for this call by walking the index, and
	// those four are 0.
	Exact bool
	// Versions are all the versions the bucket keeps, current or not,
	// delete markers among them.
	Versions int64
	// StoredBytes are the sizes of all those versions added up.
	StoredBytes int64
	// UploadBytes are the sizes of the parts of multipart uploads that are
	// neither completed nor aborted.
	UploadBytes int64
	// QuotaBytes is the bucket's quota, or 0 when it has none.
	QuotaBytes int64
}

// MaxUsageScan bounds how many keys Usage counts in one call. The count is
// a walk of the index under the metadata store's read lock, which a change
// waiting to be applied must wait for: about four microseconds a key was
// measured, so this many keys hold changes up for a few tenths of a second
// at most.
const MaxUsageScan = 100_000

// usageFor is how long a count is answered again without another walk.
const usageFor = 30 * time.Second

// usageEntry is the count of one bucket and when it was made. Its lock is
// held for a walk, so that one walk of a bucket runs at a time on a node and
// whoever asks meanwhile waits for it and gets its figure.
type usageEntry struct {
	mu    sync.Mutex
	usage BucketUsage
	at    time.Time
	known bool
}

// Usage counts the objects of a bucket and adds up their sizes. It needs
// what listing the bucket needs: it tells nothing a listing does not - and
// the quota, which who may fill a bucket may know (ADR-0024).
//
// Where the metadata store keeps an exact count of the bucket, that is the
// answer, from this node's copy of the state: Exact and Complete, with
// every figure. Otherwise - a bucket older than the count that has not been
// counted yet, a deployment that does not count yet - the index is walked
// as far as MaxUsageScan, and such a figure is up to half a minute old:
// every caller is authorized, but the walk is made once in that time for a
// bucket, however many ask.
func (s *ObjectService) Usage(ctx context.Context, principal iam.Principal, bucketName string) (BucketUsage, error) {
	resource := iam.Resource{Bucket: bucketName}
	if err := s.authz.Authorize(ctx, iam.Request{Principal: principal, Action: iam.ActionListBucket, Resource: resource}); err != nil {
		return BucketUsage{}, fmt.Errorf("object.Usage: %w", err)
	}
	kept, ok, err := s.keptUsage(ctx, bucketName)
	if err != nil {
		return BucketUsage{}, fmt.Errorf("object.Usage: %w", err)
	}
	if ok {
		return kept, nil
	}
	s.usageMu.Lock()
	if s.usage == nil {
		s.usage = map[string]*usageEntry{}
	}
	entry := s.usage[bucketName]
	if entry == nil {
		entry = &usageEntry{}
		s.usage[bucketName] = entry
	}
	s.usageMu.Unlock()

	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.known && s.clock.Now().Sub(entry.at) < usageFor {
		return entry.usage, nil
	}
	usage, err := s.countObjects(ctx, bucketName, MaxUsageScan)
	if err != nil {
		// Nothing is kept of a bucket that is not there.
		entry.known = false
		if errors.Is(err, domain.ErrBucketNotFound) {
			s.usageMu.Lock()
			delete(s.usage, bucketName)
			s.usageMu.Unlock()
		}
		return BucketUsage{}, fmt.Errorf("object.Usage: %w", err)
	}
	entry.usage, entry.at, entry.known = usage, s.clock.Now(), true
	return usage, nil
}

// keptUsage returns the count the metadata store keeps of a bucket, when
// there is one and it is exact.
func (s *ObjectService) keptUsage(ctx context.Context, bucketName string) (BucketUsage, bool, error) {
	if s.counts == nil {
		return BucketUsage{}, false, nil
	}
	records, err := s.counts.BucketUsages(ctx, []string{bucketName})
	switch {
	case errors.Is(err, domain.ErrUnavailable):
		return BucketUsage{}, false, nil
	case err != nil:
		return BucketUsage{}, false, err
	}
	record := records[0]
	if !record.Usage.Exact {
		return BucketUsage{}, false, nil
	}
	t := record.Usage.UsageTotals
	return BucketUsage{
		Objects: t.Objects, Bytes: t.CurrentBytes, Complete: true, Exact: true,
		Versions: t.Versions, StoredBytes: t.StoredBytes, UploadBytes: t.UploadBytes, QuotaBytes: record.QuotaBytes,
	}, true, nil
}

// countObjects walks the index of a bucket, for at most limit keys.
func (s *ObjectService) countObjects(ctx context.Context, bucketName string, limit int) (BucketUsage, error) {
	usage := BucketUsage{Complete: true}
	seen := 0
	err := s.index.ScanObjects(ctx, bucketName, "", func(v object.Version) ports.ScanControl {
		if seen == limit {
			usage.Complete = false
			return ports.ScanControl{Stop: true}
		}
		seen++
		if !v.DeleteMarker {
			usage.Objects++
			usage.Bytes += v.Size
		}
		return ports.ScanControl{}
	})
	if err != nil {
		return BucketUsage{}, err
	}
	return usage, nil
}

// List returns one page of a bucket listing.
func (s *ObjectService) List(
	ctx context.Context, principal iam.Principal, bucketName string, opts object.ListOptions,
) (object.ListPage, error) {
	resource := iam.Resource{Bucket: bucketName}
	// The prefix is the listing's: a sub-bucket's policy has a say in a
	// listing of its keys only (ADR-0017).
	listing := iam.Request{Principal: principal, Action: iam.ActionListBucket, Resource: resource, ListPrefix: opts.Prefix}
	if err := s.authz.Authorize(ctx, listing); err != nil {
		return object.ListPage{}, fmt.Errorf("object.List: %w", err)
	}
	if opts.MaxKeys < 0 {
		return object.ListPage{}, fmt.Errorf("object.List: %w: negative max-keys", domain.ErrInvalidArgument)
	}
	limit := min(opts.MaxKeys, object.MaxListKeys)

	seek, skip, more := opts.StartKey()
	if limit == 0 || !more {
		// Still answer for a missing bucket.
		if _, err := s.buckets.GetBucket(ctx, bucketName); err != nil {
			return object.ListPage{}, fmt.Errorf("object.List: %w", err)
		}
		return object.ListPage{}, nil
	}

	var page object.ListPage
	count := 0
	err := s.index.ScanObjects(ctx, bucketName, seek, func(v object.Version) ports.ScanControl {
		switch {
		case !strings.HasPrefix(v.Key, opts.Prefix):
			// Keys are ordered: past the prefix nothing can match.
			return ports.ScanControl{Stop: true}
		case v.Key == skip:
			return ports.ScanControl{}
		case count == limit:
			page.Truncated = true
			return ports.ScanControl{Stop: true}
		}
		count++
		if group, ok := object.CommonPrefix(v.Key, opts.Prefix, opts.Delimiter); ok {
			page.CommonPrefixes = append(page.CommonPrefixes, group)
			page.NextContinuation = group
			// Jump over every other key of the group.
			end, more := object.PrefixEnd(group)
			return ports.ScanControl{Stop: !more, SeekTo: end}
		}
		page.Objects = append(page.Objects, v)
		page.NextContinuation = v.Key
		return ports.ScanControl{}
	})
	if err != nil {
		return object.ListPage{}, fmt.Errorf("object.List: %w", err)
	}
	if !page.Truncated {
		page.NextContinuation = ""
	}
	return page, nil
}

// Tags returns the tags of a version.
func (s *ObjectService) Tags(ctx context.Context, principal iam.Principal, in LockInput) (object.Version, error) {
	version, err := s.tagTarget(ctx, principal, iam.ActionGetObjectTagging, in)
	if err != nil {
		return object.Version{}, fmt.Errorf("object.Tags: %w", err)
	}
	return version, nil
}

// SetTags replaces the tags of a version; none removes them, and is asked as
// s3:DeleteObjectTagging. A key given twice is refused. The bucket's tag
// rules (ADR-0018) hold as for a put: the tags are kept in lower case where
// they say so, and tags they do not allow are refused (domain.ErrTagRule) -
// none included, where a tag is required of the key.
func (s *ObjectService) SetTags(ctx context.Context, principal iam.Principal, in LockInput, list []object.Tag) (object.Version, error) {
	action := iam.ActionPutObjectTagging
	if len(list) == 0 {
		action = iam.ActionDeleteObjectTagging
	}
	tags, err := object.TagMap(list)
	if err != nil {
		return object.Version{}, fmt.Errorf("object.SetTags: %w", err)
	}
	if err := object.ValidateTags(tags, object.MaxObjectTags); err != nil {
		return object.Version{}, fmt.Errorf("object.SetTags: %w", err)
	}
	version, err := s.tagTarget(ctx, principal, action, in)
	if err != nil {
		return object.Version{}, fmt.Errorf("object.SetTags: %w", err)
	}
	// The automatic tags (ADR-0054) are the store's: a client changes or
	// adds none - repeating one unchanged is no change - and those the
	// version has are kept. A change sent by a replica's source is the
	// source's whole tag set, its automatic tags included, taken as it is
	// (ADR-0054 item 11) - but only from who holds s3:ReplicateObject on
	// the object: the header alone, which admitChange judges with the
	// ordinary action, makes nobody the source's replicator.
	replicates := false
	if in.ReplicaSource != "" {
		if replicates, err = s.authz.Allowed(ctx, iam.Request{
			Principal: principal, Action: iam.ActionReplicateObject, Resource: iam.Resource{Bucket: in.Bucket, Key: in.Key},
		}); err != nil {
			return object.Version{}, fmt.Errorf("object.SetTags: %w", err)
		}
	}
	if !replicates {
		if err := object.RefuseAutomaticChanges(tags, version.Tags); err != nil {
			return object.Version{}, fmt.Errorf("object.SetTags: %w", err)
		}
		if tags, err = keepAutomatic(version.Tags, object.DropUnchangedAutomatic(tags, version.Tags)); err != nil {
			return object.Version{}, fmt.Errorf("object.SetTags: %w", err)
		}
	}
	rules, err := readTagRules(ctx, s.buckets, in.Bucket)
	if err != nil {
		return object.Version{}, fmt.Errorf("object.SetTags: %w", err)
	}
	if tags, err = s.keepObjectTags(ctx, rules, in.Key, tags); err != nil {
		return object.Version{}, fmt.Errorf("object.SetTags: %w", err)
	}
	stored, err := s.index.SetTags(ctx, in.Bucket, in.Key, version.Ref(), tags)
	if err != nil {
		return object.Version{}, fmt.Errorf("object.SetTags: %w", err)
	}
	return stored, nil
}

// tagTarget authorizes a request about the tags of a version and finds it.
func (s *ObjectService) tagTarget(ctx context.Context, principal iam.Principal, action iam.Action, in LockInput) (object.Version, error) {
	resource := iam.Resource{Bucket: in.Bucket, Key: in.Key}
	if err := s.authz.Authorize(ctx, iam.Request{Principal: principal, Action: action, Resource: resource}); err != nil {
		return object.Version{}, err
	}
	if err := object.ValidateKey(in.Key); err != nil {
		return object.Version{}, err
	}
	if err := s.admitChange(ctx, in); err != nil {
		return object.Version{}, err
	}
	if in.Version == nil {
		return s.index.GetObject(ctx, in.Bucket, in.Key)
	}
	version, err := s.index.GetVersion(ctx, in.Bucket, in.Key, *in.Version)
	if err != nil {
		return object.Version{}, err
	}
	if version.DeleteMarker {
		return object.Version{}, fmt.Errorf("%w: version %s of %s/%s is a delete marker", domain.ErrMethodNotAllowed, in.Version, in.Bucket, in.Key)
	}
	return version, nil
}

// CopyInput describes a copy: an object that is read, and the object its
// bytes become.
type CopyInput struct {
	// Source names what is read, with the customer key and the
	// conditions that reading takes. Its Range, when set, copies part.
	Source GetInput
	// Destination describes the new object: where it goes, its lock and
	// encryption, and - when ReplaceMetadata is set - its metadata. Its
	// Body, Size and Verify are not used.
	Destination PutInput
	// ReplaceMetadata gives the copy the metadata of Destination instead
	// of the source's; ReplaceTags does the same for tags.
	ReplaceMetadata bool
	ReplaceTags     bool
	// Digest wraps the bytes on their way and returns what yields the
	// entity tag once they have all passed. The inbound adapter supplies
	// it, because what an entity tag is, is protocol.
	Digest func(body io.Reader) (io.Reader, func() (string, error))
}

// CopyOutput is a copy that was made.
type CopyOutput struct {
	Source  object.Version
	Version object.Version
}

// Copy stores the bytes of one object as another: the source is read as any
// reader reads it - decrypted and verified - and written as any writer
// writes it, under keys of its own. Reading the source and writing the
// destination are each authorized as what they are.
func (s *ObjectService) Copy(ctx context.Context, principal iam.Principal, in CopyInput) (CopyOutput, error) {
	defer s.governor.Foreground(principal, LoadUpload)()
	if in.Digest == nil {
		return CopyOutput{}, fmt.Errorf("object.Copy: %w: no digest for the copy", domain.ErrInvalidArgument)
	}
	out, err := s.copySource(ctx, principal, in)
	if err != nil {
		return CopyOutput{}, fmt.Errorf("object.Copy: %w", err)
	}
	defer func() { _ = out.Body.Close() }()
	source, dest := out.Version, in.Destination
	if !in.ReplaceMetadata {
		dest.ContentType, dest.ContentEncoding, dest.ContentDisposition = source.ContentType, source.ContentEncoding, source.ContentDisposition
		dest.ContentLanguage, dest.CacheControl, dest.UserMetadata = source.ContentLanguage, source.CacheControl, source.UserMetadata
	}
	// The source's tags travel with the copy, its automatic tags among
	// them as lineage (ADR-0054); tags given in their place are a
	// client's, and set none of their keys but by repeating one of the
	// source's unchanged - judged once put authorized the copy.
	tags := source.Tags
	if in.ReplaceTags {
		if tags, err = object.TagMap(dest.Tags); err != nil {
			return CopyOutput{}, fmt.Errorf("object.Copy: %w", err)
		}
		dest.clientTags = &source.Tags
	}
	dest.Automatic = nil
	same := in.Source.Bucket == dest.Bucket && in.Source.Key == dest.Key && in.Source.Version == nil && in.Source.Range == nil
	// Another mode of encryption is a change; so is a customer key, which
	// may be another than the source's - that is how one is rotated - and
	// an encryption context.
	rekeyed := dest.SSE.Mode != source.Encryption.Mode || dest.SSE.Mode == object.SSEC || len(dest.SSE.Context) > 0
	if same && !in.ReplaceMetadata && !in.ReplaceTags && !rekeyed && dest.Lock.IsZero() {
		return CopyOutput{}, fmt.Errorf("object.Copy: %w: an object is copied onto itself only to change something about it", domain.ErrInvalidArgument)
	}
	body, verify := in.Digest(out.Body)
	dest.Body, dest.Size, dest.Verify = body, out.Range.Length, verify
	// The copy's tags - the source's or those given - are judged by the
	// destination's rules, as any other put's.
	version, err := s.put(ctx, principal, dest, tags)
	if err != nil {
		return CopyOutput{}, fmt.Errorf("object.Copy: %w", err)
	}
	// The destination is committed: the source was read, as a copy.
	s.access.Copy(principal, source)
	return CopyOutput{Source: source, Version: version}, nil
}

// copyIfAbsent is the copy a transformation makes (ADR-0044): the source
// is read as Copy reads it, as principal, and dest says from the version
// that was read what the copy is - its key, its metadata, tags of its own -
// or why there is none; the copy keeps the source's tags, with those dest
// gives in place of any of the same key in any case, and is committed only if its key
// holds no live object (domain.ErrPreconditionFailed otherwise), under a
// data ID of its own each time. It is not counted as an upload: the caller
// counts it as background work (Governor.Background).
func (s *ObjectService) copyIfAbsent(
	ctx context.Context, principal iam.Principal, source GetInput,
	digest func(body io.Reader) (io.Reader, func() (string, error)), dest func(source object.Version) (PutInput, error),
) (CopyOutput, error) {
	out, err := s.copySource(ctx, principal, CopyInput{Source: source})
	if err != nil {
		return CopyOutput{}, fmt.Errorf("object.copyIfAbsent: %w", err)
	}
	defer func() { _ = out.Body.Close() }()
	in, err := dest(out.Version)
	if err != nil {
		return CopyOutput{}, fmt.Errorf("object.copyIfAbsent: %w", err)
	}
	tags := out.Version.Tags
	if len(in.Tags) > 0 {
		if tags, err = withTags(out.Version.Tags, in.Tags); err != nil {
			return CopyOutput{}, fmt.Errorf("object.copyIfAbsent: %w", err)
		}
	}
	body, verify := digest(out.Body)
	in.Body, in.Size, in.Verify, in.ifAbsent, in.Replica = body, out.Range.Length, verify, true, nil
	version, err := s.put(ctx, principal, in, tags)
	if err != nil {
		return CopyOutput{}, fmt.Errorf("object.copyIfAbsent: %w", err)
	}
	s.access.Copy(principal, out.Version)
	return CopyOutput{Source: out.Version, Version: version}, nil
}

// withTags returns the tags of a source with those given in place of any of
// the same key, whatever its case. A key given twice is refused, as TagMap
// refuses it; whether the result can be kept - at most object.MaxObjectTags
// - is for the put to say.
func withTags(source map[string]string, own []object.Tag) (map[string]string, error) {
	given, err := object.TagMap(own)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(source)+len(given))
	for key, value := range source {
		replaced := false
		for ownKey := range given {
			replaced = replaced || strings.EqualFold(key, ownKey)
		}
		if !replaced {
			out[key] = value
		}
	}
	for key, value := range given {
		out[key] = value
	}
	return out, nil
}

// copySource opens what a copy reads. Tags that travel with the copy are
// read with the permission to read tags.
func (s *ObjectService) copySource(ctx context.Context, principal iam.Principal, in CopyInput) (GetOutput, error) {
	source := in.Source
	source.Source = true
	out, err := s.get(ctx, principal, source)
	if err != nil {
		return GetOutput{}, err
	}
	if len(out.Version.Tags) > 0 && !in.ReplaceTags {
		resource := iam.Resource{Bucket: source.Bucket, Key: source.Key}
		if err := s.authz.Authorize(ctx, iam.Request{Principal: principal, Action: iam.ActionGetObjectTagging, Resource: resource}); err != nil {
			_ = out.Body.Close()
			return GetOutput{}, err
		}
	}
	return out, nil
}

// CopyPartInput is a part of a multipart upload whose bytes are those of an
// object, or of a range of one.
type CopyPartInput struct {
	Source GetInput
	Part   UploadPartInput
	// Digest is as in CopyInput.
	Digest func(body io.Reader) (io.Reader, func() (string, error))
}

// CopyPart stores a range of an object as a part of a multipart upload.
func (s *ObjectService) CopyPart(ctx context.Context, principal iam.Principal, in CopyPartInput) (object.Part, error) {
	defer s.governor.Foreground(principal, LoadUpload)()
	if in.Digest == nil {
		return object.Part{}, fmt.Errorf("object.CopyPart: %w: no digest for the copy", domain.ErrInvalidArgument)
	}
	source := in.Source
	source.Source = true
	out, err := s.get(ctx, principal, source)
	if errors.Is(err, domain.ErrInvalidRange) {
		// To a reader a range outside the object cannot be satisfied; to
		// a copy it is a wrong argument.
		return object.Part{}, fmt.Errorf("object.CopyPart: %w: the range is outside the source", domain.ErrInvalidArgument)
	}
	if err != nil {
		return object.Part{}, fmt.Errorf("object.CopyPart: %w", err)
	}
	defer func() { _ = out.Body.Close() }()
	// A reader that asks for more than there is gets what there is. A
	// part that is shorter than was asked for, without a word, is an
	// object that is not what its author assembled.
	if r := source.Range; r != nil && r.Suffix == 0 && r.Last >= out.Version.Size {
		return object.Part{}, fmt.Errorf("object.CopyPart: %w: the range ends after the %d bytes of the source", domain.ErrInvalidArgument, out.Version.Size)
	}
	part := in.Part
	part.Body, part.Verify = in.Digest(out.Body)
	part.Size, part.Checksums = out.Range.Length, nil
	// A copy is no part a replica upload takes (admitPart).
	part.copied = true
	stored, err := s.uploadPart(ctx, principal, part)
	if err != nil {
		return object.Part{}, fmt.Errorf("object.CopyPart: %w", err)
	}
	// The part is committed: the source was read, as a copy.
	s.access.Copy(principal, out.Version)
	return stored, nil
}
