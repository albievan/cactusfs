package ports

import (
	"context"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
)

// BucketAccess is what a bucket says of who may do what in it, beside the
// caller's own policies: the policy of the bucket and the sub-buckets it has,
// each with its policy (ADR-0017), as one reading of the state has them.
type BucketAccess struct {
	// Policy is the bucket's policy document; empty when it has none.
	Policy []byte
	// SubBuckets are the bucket's sub-buckets in name order.
	SubBuckets []bucket.SubBucket
}

// BucketAccessReader reads the policy of a bucket and its sub-buckets in
// one strongly consistent read: what the authorizer decides a request about
// a bucket from, with one question to the leader and not one for each. A
// reader of a node's own copy of the state must never be one - a Deny just
// put must hold for the next request on every node - and that is why it is
// a port of its own, which SubBucketLister is not.
type BucketAccessReader interface {
	// GetBucketAccess returns the policy and the sub-buckets of a bucket,
	// read together. The error wraps domain.ErrBucketNotFound. It reads
	// every sub-bucket of the bucket, of which there may be any number
	// from entry schema 11 (ADR-0043): the authorizer reads through
	// GetSubBucketAccess.
	GetBucketAccess(ctx context.Context, bucketName string) (BucketAccess, error)
	// GetSubBucketAccess returns the policy of a bucket and, of its
	// sub-buckets, only the one named sub - when the bucket has it - read
	// together in one consistent read (ADR-0043): BucketAccess.SubBuckets
	// holds that one or none. An empty sub reads no sub-bucket. The error
	// wraps domain.ErrBucketNotFound; a sub-bucket that is not there is
	// none, not an error.
	GetSubBucketAccess(ctx context.Context, bucketName, sub string) (BucketAccess, error)
	// GetSubBucketChainAccess returns the policy of a bucket and, of the
	// sub-buckets of chain - paths, each the parent of the next, outermost
	// first, as bucket.SubBucketChain names them - those registered down
	// to the first that is not, read together in one consistent read
	// (ADR-0047): BucketAccess.SubBuckets holds them in chain order, and
	// holds fewer than chain when one is missing; the paths after it are
	// not read, since a sub-bucket is made only inside one that is. An
	// empty chain reads no sub-bucket. A chain of more than
	// bucket.MaxUnlimitedSubBucketDepth paths wraps
	// domain.ErrInvalidArgument. The error wraps domain.ErrBucketNotFound.
	GetSubBucketChainAccess(ctx context.Context, bucketName string, chain []string) (BucketAccess, error)
}

// Level11 is the first metadata level - the newest entry schema every member
// of the metadata group understands - at which a bucket may have any number
// of sub-buckets, a bucket may have name transformations, the outbox holds
// their rows, and a put may be made only if its key holds no live object
// (ADR-0043, ADR-0044). Below it each of these is refused with
// domain.ErrUnavailable, but the eleventh sub-bucket, which is
// domain.ErrTooManySubBuckets as it always was.
const Level11 = 11

// Level12 is the first metadata level at which sub-buckets nest and the
// deployment has settings of sub-buckets (ADR-0039), and a bucket's name
// transformations may copy into a sub-bucket of their target - a
// transformations document of version 2 (ADR-0045). Below it a sub-bucket
// whose name is a path, a change of the settings and such a document are
// refused with domain.ErrUnavailable, and the settings are not read.
const Level12 = 12

// Level14 is the first metadata level (ADR-0047) at which the deployment may
// have no limit of depth for sub-buckets - a setting of
// bucket.UnlimitedSubBucketDepth, and sub-buckets deeper than
// bucket.MaxSubBucketDepth levels - and at which a console sign-in records
// when the user signed in (SessionStore.PutSignIn). Below it a setting of 0
// is refused with domain.ErrUnavailable, a sub-bucket deeper than 15 levels
// with domain.ErrSubBucketTooDeep, as before, and a sign-in records no time.
const Level14 = 14

// MaxSubBucketPage is the most sub-buckets one page of ListSubBucketsPage
// holds (ADR-0043).
const MaxSubBucketPage = 1000

// SubBucketLister lists the sub-buckets of a bucket, with their policies.
// Every SubBucketStore is one, and reads consistently; a reader of a node's
// own copy of the state is one too, for a search, which reads the policies
// of buckets from that copy as well. The authorizer does not take one: it
// reads through a BucketAccessReader.
type SubBucketLister interface {
	// ListSubBuckets returns the sub-buckets of a bucket in name order.
	// The error wraps domain.ErrBucketNotFound.
	ListSubBuckets(ctx context.Context, bucketName string) ([]bucket.SubBucket, error)
	// ListSubBucketsPage returns at most limit sub-buckets of a bucket in
	// name order, of one level (ADR-0039): those of the first level when
	// parent is "", and otherwise those directly inside the sub-bucket
	// whose path is parent - never deeper ones. Of these, those whose path
	// is after startAfter (all when it is empty) and whose last segment
	// begins with namePrefix. A SubBucket's Name is its whole path. next is
	// the path of the last one returned when more follow, and "" when none
	// do; it is the startAfter of the next page. limit is 1 to
	// MaxSubBucketPage, and parent "" or a path of a sub-bucket that can
	// hold others; another wraps domain.ErrInvalidArgument. The error wraps
	// domain.ErrBucketNotFound, or domain.ErrSubBucketNotFound for a parent
	// the bucket does not have.
	ListSubBucketsPage(ctx context.Context, bucketName, parent, startAfter, namePrefix string, limit int) (subs []bucket.SubBucket, next string, err error)
}

// SubBucketGetter reads one sub-bucket of a bucket, consistently: what a
// use case that names a sub-bucket asks to learn that it is there.
type SubBucketGetter interface {
	// GetSubBucket returns a sub-bucket, by its name or its path. The error
	// wraps domain.ErrBucketNotFound or domain.ErrSubBucketNotFound.
	GetSubBucket(ctx context.Context, bucketName, name string) (bucket.SubBucket, error)
}

// SubBucketStore is the replicated store of the sub-buckets of buckets
// (ADR-0017). Every change is committed through Raft before the call
// returns and carries its audit record in the same entry, as changes to
// identities do; a record without an actor is not appended. Reads are
// strongly consistent. Until every member of the cluster knows sub-buckets
// a change is refused with domain.ErrUnavailable, and there are none to
// read.
type SubBucketStore interface {
	// PutSubBucket registers a sub-bucket of a bucket, or replaces the
	// policy of one that is registered; that one keeps the time it was
	// created. The error wraps domain.ErrBucketNotFound,
	// domain.ErrInvalidArgument for a name or a policy that cannot be
	// kept, and - while a member of the cluster is of an entry schema
	// below 11 (ADR-0043) - domain.ErrTooManySubBuckets when the bucket
	// has bucket.MaxSubBuckets others. From schema 11 there is no limit.
	//
	// From metadata level 12 a name may be a path (ADR-0039): a sub-bucket
	// nested in the one whose path is bucket.Parent of it. Creating one
	// whose parent is not registered wraps domain.ErrNoSuchParentSubBucket,
	// and one deeper than the deployment's SubBucketSettings allow
	// domain.ErrSubBucketTooDeep - both decided where the change is
	// applied, against the settings there. Below level 12 a path is
	// domain.ErrUnavailable. From level 14, with no limit of depth, a path
	// may be up to bucket.MaxSubBucketPathBytes long (ADR-0047); below it
	// one of more than bucket.MaxSubBucketDepth levels is
	// domain.ErrSubBucketTooDeep before anything is proposed.
	PutSubBucket(ctx context.Context, bucketName string, s bucket.SubBucket, record audit.Record) error
	// DeleteSubBucket removes a sub-bucket that holds nothing: no object,
	// no version of one, no delete marker and no upload in progress under
	// its name, and no sub-bucket inside it (ADR-0039). That is decided
	// when the change is committed. The error wraps
	// domain.ErrBucketNotFound, domain.ErrSubBucketNotFound or
	// domain.ErrSubBucketNotEmpty.
	DeleteSubBucket(ctx context.Context, bucketName, name string, record audit.Record) error
	// CreateSubBucket is PutSubBucket for a sub-bucket the bucket does not
	// have: one of that name there already is domain.ErrSubBucketExists,
	// decided where the change is applied, so that two creations of one
	// name cannot both be made (ADR-0038).
	CreateSubBucket(ctx context.Context, bucketName string, s bucket.SubBucket, record audit.Record) error
	// DeleteSubBucketWithoutPolicy is DeleteSubBucket for a sub-bucket that
	// has no policy of its own: one that has is domain.ErrConflict, decided
	// where the change is applied - removing a policy can widen access, and
	// whoever removes it so may not change policies (ADR-0038).
	DeleteSubBucketWithoutPolicy(ctx context.Context, bucketName, name string, record audit.Record) error
	// GetSubBucket returns a sub-bucket. The error wraps
	// domain.ErrBucketNotFound or domain.ErrSubBucketNotFound.
	GetSubBucket(ctx context.Context, bucketName, name string) (bucket.SubBucket, error)
	// ListSubBuckets returns the sub-buckets of a bucket in name order.
	// The error wraps domain.ErrBucketNotFound.
	ListSubBuckets(ctx context.Context, bucketName string) ([]bucket.SubBucket, error)
	// ListSubBucketsPage is SubBucketLister.ListSubBucketsPage, read
	// consistently.
	ListSubBucketsPage(ctx context.Context, bucketName, parent, startAfter, namePrefix string, limit int) (subs []bucket.SubBucket, next string, err error)
}

// SubBucketSettingsStore keeps the deployment's settings of sub-buckets
// (ADR-0039), replicated with the rest of the metadata (entry schema 12):
// the same on every node, and read where a creation is applied, so that
// every member refuses the same sub-bucket that is too deep. Below metadata
// level 12 both calls wrap domain.ErrUnavailable. Settings without a limit
// of depth (bucket.UnlimitedSubBucketDepth, ADR-0047) are kept only from
// Level14: below it they wrap domain.ErrUnavailable, decided before the
// settings are judged.
type SubBucketSettingsStore interface {
	// GetSubBucketSettings returns the settings, read consistently:
	// bucket.DefaultSubBucketSettings while none were set.
	GetSubBucketSettings(ctx context.Context) (bucket.SubBucketSettings, error)
	// PutSubBucketSettings keeps the settings, with the audit record in
	// the same entry. Settings that do not validate
	// (bucket.SubBucketSettings.ValidateAllowingNoLimit) wrap
	// domain.ErrInvalidArgument. Lowering the depth refuses later
	// creations deeper than it and removes nothing.
	PutSubBucketSettings(ctx context.Context, settings bucket.SubBucketSettings, record audit.Record) error
}
