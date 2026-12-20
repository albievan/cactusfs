package app

import (
	"container/list"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"

	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// Authorizer is the single authorization decision point. It applies the
// domain's rules - default deny, explicit deny wins, a key never exceeds its
// owner - to the principal a request was authenticated as, and records every
// refusal in the audit trail and in the log. Neither ever contains a secret.
// It is not a ports.AccessExplainer: NewExplainer makes one over it.
type Authorizer struct {
	logger  *slog.Logger
	clock   ports.Clock
	auditor *Auditor
	// policies reads the policy of a bucket; empty when there are none.
	// A node gives it to its authorizer once the metadata store is open,
	// by which time the authorizer already answers for node RPC.
	policies atomic.Pointer[BucketPolicySource]
	// access reads the policy of a bucket and the one sub-bucket a request
	// is in together, consistently; empty when the authorizer was given
	// none. When it is given, a request reads the policy of its bucket from
	// it and not from policies.
	access atomic.Pointer[ports.BucketAccessReader]
	// parsed remembers, from one search to the next, what the policies of
	// buckets say, and from one request to the next what the policies of
	// sub-buckets say. Of buckets, nothing but a walk of all policies
	// reads it.
	parsed policyCache
}

// BucketPolicySource is where the authorizer reads the policy of a bucket.
// ports.BucketStore is one.
type BucketPolicySource interface {
	GetBucketConfig(ctx context.Context, name, kind string) ([]byte, error)
}

// WithBucketPolicies makes the authorizer take the policy of the bucket a
// request is about into its decision. Once the authorizer is given a reader
// by WithSubBuckets, it reads the policy of a bucket from that reader, with
// the sub-buckets, and no longer from source. It may be called while the
// authorizer is in use.
//
// Given alone, it decides without the policies of sub-buckets: a
// sub-bucket's Deny does not hold. It is for an authorizer over a store that
// has no sub-buckets - a test of bucket policies alone - and never for a
// node, which gives WithSubBuckets only (ADR-0017).
func (a *Authorizer) WithBucketPolicies(source BucketPolicySource) *Authorizer {
	a.policies.Store(&source)
	return a
}

// WithSubBuckets makes the authorizer take the policy of the sub-bucket a
// request is in into its decision (ADR-0017), beside the policy of the
// bucket. The bucket's policy is read from source once per request scope and
// bucket, in one consistent read with the sub-bucket the first request of
// the scope is in - only that one, never the bucket's list of them
// (ADR-0043). Each other sub-bucket the scope comes to is a consistent read
// of its own, which also reads the bucket's policy: the sub-bucket is
// decided beside the policy read first only when that read finds the same
// document, and the request is refused with domain.ErrUnavailable when it
// does not. A request bound by policies about one key costs one question to
// the leader, whatever the number of sub-buckets its bucket has, and a Deny
// just put on either holds for the next request. Only a walk of the
// policies of all buckets (a search) takes the bucket's from elsewhere. A reader of a node's
// own copy of the state is not a ports.BucketAccessReader, so it cannot be
// given here by mistake. It may be called while the authorizer is in use.
func (a *Authorizer) WithSubBuckets(source ports.BucketAccessReader) *Authorizer {
	a.access.Store(&source)
	return a
}

// bindsPolicies reports whether the policies of buckets and sub-buckets
// have a say in a request: one of the S3 API about a bucket, by somebody
// such a policy binds. The root identity, a node, a service and the
// recipient of a file sent by email (a share principal, ADR-0051) are bound
// by none; a caller who has not authenticated is.
func bindsPolicies(req iam.Request) bool {
	return req.Resource.Bucket != "" && !req.Principal.Root && req.Principal.NodeID == "" &&
		req.Principal.Service == "" && req.Principal.Share == "" && strings.HasPrefix(string(req.Action), "s3:")
}

// bound reports whether the policy of a bucket has a say in a request.
// Whoever is bound by no policy - the root identity, a node - is asked
// nothing about one, and neither is an authorizer that was given none.
func (a *Authorizer) bound(req iam.Request) bool {
	return (a.policies.Load() != nil || a.access.Load() != nil) && bindsPolicies(req)
}

// subBucketOf returns the name of the sub-bucket of the first level a
// request would be in: the first segment of the key it is about or, for a
// request about no key, of the prefix of its listing - "reports" for
// "reports/2026/q1.csv" and for a listing of "reports/". A key or a prefix
// without a slash, or whose first segment cannot name a sub-bucket, is in
// none: "reports" is not in "reports", and "reports-x/a" is in "reports-x"
// and never in "reports". Whether a sub-bucket of that name is registered is
// for the store to say; subBucketChainOf names every level.
func subBucketOf(req iam.Request) (string, bool) {
	if req.Resource.Key != "" {
		return bucket.SubBucketOf(req.Resource.Key)
	}
	return bucket.SubBucketOf(req.ListPrefix)
}

// subBucketChainOf returns the paths of every sub-bucket a request would be
// in, outermost first (ADR-0039): "a", "a/b" and "a/b/c" for the key
// "a/b/c/k" or a listing of "a/b/c/". The first is subBucketOf's.
func subBucketChainOf(req iam.Request) []string {
	if req.Resource.Key != "" {
		return bucket.SubBucketChain(req.Resource.Key)
	}
	return bucket.SubBucketChain(req.ListPrefix)
}

// subBucketsOf is what one request knows of the sub-buckets of one bucket:
// the policy document of each it knows to be registered - empty for one
// without a policy - the paths it knows are not, and what each was parsed
// to, as far as it was asked about. It knows only what it read or was told.
// A path it knows nothing of is read (subBucketPolicies), never taken to be
// no sub-bucket, unless it is of the first level and the scope was told
// every sub-bucket of that level: a sub-bucket missing from a page or a
// partial list could carry a Deny (ADR-0043).
type subBucketsOf struct {
	documents map[string][]byte
	absent    map[string]struct{}
	// complete says that documents holds every sub-bucket of the first
	// level: a name of one segment not among them is in none. Of nested
	// paths it says nothing.
	complete bool
	read     map[string]readSubBucketPolicy
	// readAt numbers, of each path the scope read itself, the read of the
	// scope (requestScope.reads) at which what is kept of it was last
	// known to hold; a path a list told of has none. Paths read at
	// different numbers are decided together only once each older one has
	// been read again and found the same (sameChain).
	readAt map[string]uint64
}

// readSubBucketPolicy is the policy of one sub-bucket, or why it cannot be
// read: the stored document is damaged.
type readSubBucketPolicy struct {
	policy *iam.SubBucketPolicy
	err    error
}

// newSubBucketsOf keeps what a list of sub-buckets of a bucket says: those
// it holds are registered. complete says that the list holds every one of
// the first level - the first page of the first level with nothing after
// it, of no prefix - and only then is a name of that level it does not hold
// known to be in none.
func newSubBucketsOf(subs []bucket.SubBucket, complete bool) *subBucketsOf {
	known := &subBucketsOf{
		documents: make(map[string][]byte, len(subs)), absent: map[string]struct{}{},
		complete: complete, read: map[string]readSubBucketPolicy{}, readAt: map[string]uint64{},
	}
	for _, sub := range subs {
		known.documents[sub.Name] = sub.Policy
	}
	return known
}

// lookup returns the policy document of the sub-bucket path, empty when it
// has none or is not registered, whether it is registered, and whether that
// is known.
func (k *subBucketsOf) lookup(path string) (document []byte, registered, known bool) {
	if k == nil {
		return nil, false, false
	}
	if document, ok := k.documents[path]; ok {
		return document, true, true
	}
	if _, ok := k.absent[path]; ok {
		return nil, false, true
	}
	return nil, false, k.complete && strings.IndexByte(path, '/') < 0
}

// lookupFor is lookup as a request of action may rely on it: what a list
// told of a path (a page, or the completeness of the first level) answers
// only a listing - the decisions those lists are read for. Any other action
// is decided only from what the scope read itself, so a stale page cannot
// allow a read or a write: a path the scope did not read is unknown to it.
func (k *subBucketsOf) lookupFor(path string, action iam.Action) (document []byte, registered, known bool) {
	document, registered, known = k.lookup(path)
	if !known || listingAction(action) {
		return document, registered, known
	}
	if _, read := k.readAt[path]; !read {
		return nil, false, false
	}
	return document, registered, true
}

// registeredBelow reports whether the scope knows a path of chain deeper
// than chain[i] to be registered: chain[i] is then registered too, since a
// sub-bucket is made only inside one that is (ADR-0039).
func (k *subBucketsOf) registeredBelow(chain []string, i int) bool {
	for _, deeper := range chain[i+1:] {
		if _, ok := k.documents[deeper]; ok {
			return true
		}
	}
	return false
}

// learn keeps what the read numbered at of the one sub-bucket path found:
// subs holds it, or it is not registered. What it was parsed to before is
// forgotten.
func (k *subBucketsOf) learn(path string, subs []bucket.SubBucket, at uint64) {
	delete(k.read, path)
	k.readAt[path] = at
	for _, sub := range subs {
		if sub.Name == path {
			k.documents[path] = sub.Policy
			delete(k.absent, path)
			return
		}
	}
	delete(k.documents, path)
	k.absent[path] = struct{}{}
}

// keep copies into k what from knows of the sub-bucket path, if anything.
func (k *subBucketsOf) keep(from *subBucketsOf, path string) {
	document, registered, known := from.lookup(path)
	if !known {
		return
	}
	if registered {
		k.documents[path] = document
		delete(k.absent, path)
	} else if _, listed := k.documents[path]; !listed {
		k.absent[path] = struct{}{}
	}
	if at, ok := from.readAt[path]; ok {
		k.readAt[path] = at
	}
	if read, ok := from.read[path]; ok {
		k.read[path] = read
	}
}

// readAccess reads the policy of a bucket and, when sub is not empty, the
// sub-bucket of that path - only that one, whatever the number the bucket
// has (ADR-0043) - in one consistent read. A bucket that is not there has
// neither. Any other failure is an error: the request is refused, because
// either policy might have denied it. A sub-bucket the read finds gone, or
// without a policy, is forgotten by the memory of parsed policies.
func (a *Authorizer) readAccess(ctx context.Context, source ports.BucketAccessReader, bucketName, sub string) (ports.BucketAccess, error) {
	access, err := source.GetSubBucketAccess(ctx, bucketName, sub)
	if errors.Is(err, domain.ErrBucketNotFound) {
		access, err = ports.BucketAccess{}, nil
	}
	if err != nil {
		return ports.BucketAccess{}, fmt.Errorf("bucket access: %w", err)
	}
	if sub != "" && !slices.ContainsFunc(access.SubBuckets, func(s bucket.SubBucket) bool { return s.Name == sub && len(s.Policy) > 0 }) {
		a.parsed.dropSubBucketPolicy(bucketName, sub)
	}
	return access, nil
}

// readChainAccess reads the policy of a bucket and the registered
// sub-buckets of chain - paths each inside the one before - down to the
// first that is not, in one consistent read (ADR-0047), whatever the depth:
// one question to the leader where a level at a time would be one each. A
// bucket that is not there has neither. What the read answers must be the
// paths asked, in their order; anything else is refused. Any failure is an
// error: the request is refused, because either policy might have denied
// it. A level the read finds gone, or without a policy, is forgotten by the
// memory of parsed policies, as readAccess forgets one.
func (a *Authorizer) readChainAccess(ctx context.Context, source ports.BucketAccessReader, bucketName string, chain []string) (ports.BucketAccess, error) {
	access, err := source.GetSubBucketChainAccess(ctx, bucketName, chain)
	if errors.Is(err, domain.ErrBucketNotFound) {
		access, err = ports.BucketAccess{}, nil
	}
	if err != nil {
		return ports.BucketAccess{}, fmt.Errorf("bucket access: %w", err)
	}
	if len(access.SubBuckets) > len(chain) {
		return ports.BucketAccess{}, fmt.Errorf("%w: a read of %d sub-buckets answered %d", domain.ErrIntegrity, len(chain), len(access.SubBuckets))
	}
	for i, path := range chain {
		switch {
		case i < len(access.SubBuckets) && access.SubBuckets[i].Name != path:
			return ports.BucketAccess{}, fmt.Errorf("%w: a read of the chain of sub-buckets answered another path", domain.ErrIntegrity)
		case i < len(access.SubBuckets) && len(access.SubBuckets[i].Policy) > 0:
		case i <= len(access.SubBuckets):
			a.parsed.dropSubBucketPolicy(bucketName, path)
		}
	}
	return access, nil
}

// samePolicy refuses a read that found another policy document of the
// bucket than the one the scope decided by: a sub-bucket is decided beside
// the bucket's policy the scope read first. Should that have changed
// between the two reads - a Deny moved from the sub-bucket into it - the
// pair would be a state that was never committed, and might allow what
// neither state does. The lock is held.
func (s *requestScope) samePolicy(bucketName string, policy []byte) error {
	if sum, read := s.policySums[bucketName]; read && sum != sha256.Sum256(policy) {
		return fmt.Errorf("%w: the policy of bucket %s changed during the request", domain.ErrUnavailable, bucketName)
	}
	return nil
}

// subBucketPolicies returns the policies of the registered sub-buckets on
// the chain of the request (ADR-0039), outermost first: first is the
// outermost that has a policy and rest those inside it that have one. Both
// are empty when the request is in no registered sub-bucket, in none with a
// policy, or when no policy binds it. A sub-bucket is registered only
// inside one that is: the chain is read down to the first that is not, and
// no further.
//
// The scope knows a sub-bucket when it was read with the policy of the
// bucket (scopedPolicy), read here before, or told by a list
// (primeSubBuckets); one it does not know is read here - never judged
// absent because a list did not hold it - together with every level of the
// chain inside it, down to the first that is not registered, in one read
// whatever the depth (ADR-0047), and is decided beside the bucket's policy
// the scope read before only when this read finds the same policy
// document. Sub-buckets of the chain that were
// read at different moments are decided together only when each read
// before the last is read again and found the same (sameChain): a Deny moved
// from "a/b" into "a" between two reads must not be missed by both. A policy
// is parsed only when the authorizer does not remember what a document of
// that hash was parsed to.
//
// A stored policy that does not parse is an error wrapping
// domain.ErrIntegrity, and says nothing of what the document holds; one
// that cannot be read at all is an error too. Either way the request is
// refused: the policy might have denied it.
func (a *Authorizer) subBucketPolicies(ctx context.Context, scope *requestScope, req iam.Request) (first *iam.SubBucketPolicy, rest []*iam.SubBucketPolicy, err error) {
	source := a.access.Load()
	if source == nil || !bindsPolicies(req) {
		return nil, nil, nil
	}
	chain := subBucketChainOf(req)
	if len(chain) == 0 {
		return nil, nil, nil
	}
	bucketName := req.Resource.Bucket
	scope.mu.Lock()
	defer scope.mu.Unlock()
	known := scope.subBuckets[bucketName]
	consulted := 0
	readNow := func(path string) error {
		access, err := a.readAccess(ctx, *source, bucketName, path)
		if err != nil {
			return err
		}
		if err := scope.samePolicy(bucketName, access.Policy); err != nil {
			return err
		}
		scope.reads++
		known = scope.learnSubBucket(bucketName, path, access.SubBuckets, scope.reads)
		return nil
	}
	// readFrom reads the levels of the chain from the i-th on, in one
	// read: each found, and the first missing, are learnt at one number.
	readFrom := func(i int) error {
		access, err := a.readChainAccess(ctx, *source, bucketName, chain[i:])
		if err != nil {
			return err
		}
		if err := scope.samePolicy(bucketName, access.Policy); err != nil {
			return err
		}
		scope.reads++
		known = scope.learnChain(bucketName, chain[i:], access.SubBuckets, scope.reads)
		return nil
	}
	for i, path := range chain {
		document, registered, ok := known.lookupFor(path, req.Action)
		fresh := false
		if !ok {
			if err := readFrom(i); err != nil {
				return nil, nil, err
			}
			document, registered, _ = known.lookup(path)
			fresh = true
		}
		if !registered && known.registeredBelow(chain, i) {
			// Absent, yet something inside it is known registered: one of
			// the two is stale. The level is read again; still absent, the
			// two are no one state, and the request is not decided.
			if !fresh {
				if err := readNow(path); err != nil {
					return nil, nil, err
				}
				document, registered, _ = known.lookup(path)
			}
			if !registered {
				return nil, nil, fmt.Errorf("%w: sub-bucket %s/%s is gone while one inside it is known", domain.ErrUnavailable, bucketName, path)
			}
		}
		consulted++
		if !registered {
			break
		}
		read, ok := known.read[path]
		if !ok {
			read = a.parseSubBucketPolicy(bucketName, path, document)
			known.read[path] = read
		}
		switch {
		case read.err != nil:
			return nil, nil, read.err
		case read.policy == nil:
		case first == nil:
			first = read.policy
		default:
			rest = append(rest, read.policy)
		}
	}
	if err := a.sameChain(ctx, *source, scope, bucketName, known, chain[:consulted]); err != nil {
		return nil, nil, err
	}
	return first, rest, nil
}

// sameChain makes sure that the sub-buckets of a chain the scope read at
// different moments are decided as one state had them: those read before
// the newest are read again - together, in one read of the chain from the
// first of them (ADR-0047) - and the request is refused with
// domain.ErrUnavailable when one is no longer what was read - or when the
// bucket's policy is no longer the one the scope decided by. Once all are
// found the same they are numbered as of the newest read, so that the next
// request of the scope about the same chain reads nothing. A sub-bucket a
// list told of is no read of the scope's, and is not read again
// (ADR-0043 item 4). The lock is held.
func (a *Authorizer) sameChain(ctx context.Context, source ports.BucketAccessReader, scope *requestScope, bucketName string, known *subBucketsOf, chain []string) error {
	var newest uint64
	for _, path := range chain {
		newest = max(newest, known.readAt[path])
	}
	first := slices.IndexFunc(chain, func(path string) bool {
		at, read := known.readAt[path]
		return read && at != newest
	})
	if first >= 0 {
		access, err := a.readChainAccess(ctx, source, bucketName, chain[first:])
		if err != nil {
			return err
		}
		if err := scope.samePolicy(bucketName, access.Policy); err != nil {
			return err
		}
		for j, path := range chain[first:] {
			at, read := known.readAt[path]
			if !read || at == newest {
				continue
			}
			// The read stops at the first level that is missing: one at
			// j or deeper is not registered now.
			document, registered, _ := known.lookup(path)
			now := j < len(access.SubBuckets)
			if registered != now || (registered && sha256.Sum256(document) != sha256.Sum256(access.SubBuckets[j].Policy)) {
				return fmt.Errorf("%w: the policy of sub-bucket %s/%s changed during the request", domain.ErrUnavailable, bucketName, path)
			}
		}
	}
	for _, path := range chain {
		if _, read := known.readAt[path]; read {
			known.readAt[path] = newest
		}
	}
	return nil
}

// parseSubBucketPolicy reads the stored policy document of a sub-bucket;
// nil when it has none. What a document was parsed to is remembered under
// its hash, as the policies of buckets are: a policy that was changed has
// another hash and is parsed anew.
func (a *Authorizer) parseSubBucketPolicy(bucketName, name string, document []byte) readSubBucketPolicy {
	if len(document) == 0 {
		return readSubBucketPolicy{}
	}
	sum := sha256.Sum256(document)
	if policy, ok := a.parsed.getSubBucket(bucketName, name, sum); ok {
		return readSubBucketPolicy{policy: policy}
	}
	// Strictly, as it was put: no sub-bucket's policy was ever stored with
	// a closing bracket after it (PLAN 9.2a), unlike a bucket's.
	policy, err := iam.ParseSubBucketPolicy(document, bucketName, name)
	if err != nil {
		// The stored policy is damaged; that is no fault of the request.
		// Neither the document nor the parser's reason is kept: a reason
		// can quote the document.
		return readSubBucketPolicy{err: fmt.Errorf("%w: the stored policy of sub-bucket %s/%s does not parse", domain.ErrIntegrity, bucketName, name)}
	}
	a.parsed.putSubBucket(bucketName, name, sum, len(document), &policy)
	return readSubBucketPolicy{policy: &policy}
}

// bucketPolicy loads the policy of the bucket a request is about from the
// source of WithBucketPolicies, for an authorizer that was given no
// ports.BucketAccessReader. A policy that cannot be read is an error: the
// request is refused, because the policy might have denied it.
func (a *Authorizer) bucketPolicy(ctx context.Context, req iam.Request) (*iam.BucketPolicy, error) {
	source := a.policies.Load()
	if source == nil || !bindsPolicies(req) {
		return nil, nil
	}
	raw, err := (*source).GetBucketConfig(ctx, req.Resource.Bucket, bucket.ConfigPolicy)
	if errors.Is(err, domain.ErrBucketNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return storedBucketPolicy(raw, req.Resource.Bucket)
}

// storedBucketPolicy reads the policy document a bucket has; nil when it has
// none. It is read as it was stored (iam.ParseStoredBucketPolicy): a policy
// put before PLAN 9.2a may be followed by a closing bracket, and must not
// become unreadable for that.
func storedBucketPolicy(raw []byte, bucketName string) (*iam.BucketPolicy, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	policy, err := iam.ParseStoredBucketPolicy(raw, bucketName)
	if err != nil {
		// The stored policy is damaged; that is no fault of the request.
		// Only what it says is kept, not what it is: a damaged record must
		// not read as an invalid argument of the caller's.
		return nil, fmt.Errorf("%w: stored bucket policy: %s", domain.ErrIntegrity, err.Error())
	}
	return &policy, nil
}

// Bounds of what an authorizer remembers of parsed bucket policies. A parsed
// policy takes about 1.6 bytes of heap for a byte of its document
// (BenchmarkSearchDeciding reports it as heap/doc), so 128 MiB of documents
// are some 200 MiB of a node that has that many policies: 7 800 buckets whose
// policies are 16 KiB each, or every bucket of a deployment of 100 000 with
// policies of 1 KiB. Past either bound the policies that found no room are
// parsed again by every search that reads them - about half a millisecond for
// one of 16 KiB: slower, never wrong. The policies of sub-buckets take at
// most half of either bound (policyCache).
const (
	maxParsedPolicies    = 1 << 17
	maxParsedPolicyBytes = 128 << 20
)

// policyCache remembers the parsed policies of buckets by the name of the
// bucket, and those of sub-buckets by the names of the bucket and the
// sub-bucket, each under the SHA-256 of the document it was parsed from. It
// is only ever asked with the hash of a document that was just read, so it
// cannot answer with what an older document said: a policy that was changed
// has another hash and is parsed anew. A document that does not parse is
// never remembered - not as a policy and not as the absence of one.
//
// It is bounded in entries and in bytes of documents, the two kinds
// together; what finds no room is not remembered. A bucket may have any
// number of sub-buckets (ADR-0043), so their policies are bounded besides
// by half of either bound: past it the policy of the sub-bucket asked about
// least recently is forgotten to make room, and the policies of buckets
// always keep the other half. What a walk of all policies did not come by -
// the policy of a bucket that was deleted, a policy that was removed - is
// dropped when that walk ends, and so is the policy of every sub-bucket no
// request asked about since that walk began. The policy of a sub-bucket
// that a read finds gone, or without a policy, is dropped by that read.
// Nothing here is pruned by a list of sub-buckets: no list is read whole.
type policyCache struct {
	maxEntries int
	maxBytes   int

	mu      sync.Mutex
	entries map[string]parsedPolicy
	// subBuckets holds the policies of sub-buckets by bucket, then by
	// sub-bucket; each element is a *parsedSubBucket of recent, which
	// orders them from the one asked about last to the one asked about
	// least recently. subBucketBytes is the size of their documents.
	subBuckets     map[string]map[string]*list.Element
	recent         list.List
	subBucketBytes int
	// bytes is the size of all documents, of buckets and sub-buckets.
	bytes int
	// walk numbers the walks of all policies that have begun.
	walk uint64
}

// parsedPolicy is one remembered policy: of a bucket or of a sub-bucket. It
// is shared by every request that is decided from it and never changed.
type parsedPolicy struct {
	sum       [sha256.Size]byte
	policy    *iam.BucketPolicy
	subBucket *iam.SubBucketPolicy
	size      int
	// seen is the newest walk that had begun when the policy was last read.
	seen uint64
}

// parsedSubBucket is the remembered policy of one sub-bucket, with the
// names it is remembered under.
type parsedSubBucket struct {
	bucket, name string
	parsedPolicy
}

// full reports whether a document of size more finds no room.
func (c *policyCache) full(size int) bool {
	return len(c.entries)+c.recent.Len() >= c.maxEntries || c.bytes+size > c.maxBytes
}

// begin numbers a walk of all policies.
func (c *policyCache) begin() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.walk++
	return c.walk
}

// get returns what the document of that hash, the policy of that bucket,
// was parsed to, when that is remembered.
func (c *policyCache) get(bucketName string, sum [sha256.Size]byte) (*iam.BucketPolicy, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[bucketName]
	if !ok || entry.sum != sum {
		return nil, false
	}
	entry.seen = c.walk
	c.entries[bucketName] = entry
	return entry.policy, true
}

// put remembers what a document was parsed to, and reports whether there
// was room for it. What was remembered of the bucket before is forgotten
// either way: its document is no longer the one stored.
func (c *policyCache) put(bucketName string, sum [sha256.Size]byte, size int, policy *iam.BucketPolicy) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.entries[bucketName]; ok {
		c.bytes -= old.size
		delete(c.entries, bucketName)
	}
	if c.full(size) {
		return false
	}
	if c.entries == nil {
		c.entries = map[string]parsedPolicy{}
	}
	c.entries[bucketName] = parsedPolicy{sum: sum, policy: policy, size: size, seen: c.walk}
	c.bytes += size
	return true
}

// getSubBucket returns what the document of that hash, the policy of that
// sub-bucket of that bucket, was parsed to, when that is remembered.
func (c *policyCache) getSubBucket(bucketName, name string, sum [sha256.Size]byte) (*iam.SubBucketPolicy, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	element, ok := c.subBuckets[bucketName][name]
	if !ok {
		return nil, false
	}
	entry, _ := element.Value.(*parsedSubBucket)
	if entry == nil || entry.sum != sum {
		return nil, false
	}
	entry.seen = c.walk
	c.recent.MoveToFront(element)
	return entry.subBucket, true
}

// putSubBucket remembers what the policy of a sub-bucket was parsed to, as
// put does the policy of a bucket, forgetting the policies of the
// sub-buckets asked about least recently while those take more than half
// of either bound.
func (c *policyCache) putSubBucket(bucketName, name string, sum [sha256.Size]byte, size int, policy *iam.SubBucketPolicy) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dropSubBucket(bucketName, name)
	maxEntries, maxBytes := c.maxEntries/2, c.maxBytes/2
	if maxEntries == 0 || size > maxBytes {
		return false
	}
	for c.recent.Len() >= maxEntries || c.subBucketBytes+size > maxBytes {
		oldest, _ := c.recent.Back().Value.(*parsedSubBucket)
		c.dropSubBucket(oldest.bucket, oldest.name)
	}
	if c.full(size) {
		return false
	}
	if c.subBuckets == nil {
		c.subBuckets = map[string]map[string]*list.Element{}
	}
	if c.subBuckets[bucketName] == nil {
		c.subBuckets[bucketName] = map[string]*list.Element{}
	}
	entry := &parsedSubBucket{bucket: bucketName, name: name, parsedPolicy: parsedPolicy{sum: sum, subBucket: policy, size: size, seen: c.walk}}
	c.subBuckets[bucketName][name] = c.recent.PushFront(entry)
	c.subBucketBytes += size
	c.bytes += size
	return true
}

// dropSubBucketPolicy forgets the policy of a sub-bucket: a read found it
// gone, or without a policy.
func (c *policyCache) dropSubBucketPolicy(bucketName, name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dropSubBucket(bucketName, name)
}

// dropSubBucket forgets the policy of a sub-bucket. The lock is held.
func (c *policyCache) dropSubBucket(bucketName, name string) {
	subs := c.subBuckets[bucketName]
	element, ok := subs[name]
	if !ok {
		return
	}
	if old, _ := c.recent.Remove(element).(*parsedSubBucket); old != nil {
		c.bytes -= old.size
		c.subBucketBytes -= old.size
	}
	delete(subs, name)
	if len(subs) == 0 {
		delete(c.subBuckets, bucketName)
	}
}

// end is called when a walk has read the policies of all buckets, from the
// first to the last: what no walk has come by since this one began is of a
// bucket that is gone or has no policy any more, and is dropped. remembered
// is how many policies of buckets the walk found or put here; when that is
// all there are, none of them is looked through. The policies of
// sub-buckets are no walk's to come by: each that no request has asked
// about since the walk began is dropped.
func (c *policyCache) end(began uint64, remembered int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for element := c.recent.Back(); element != nil; {
		previous := element.Prev()
		if entry, _ := element.Value.(*parsedSubBucket); entry != nil && entry.seen < began {
			c.dropSubBucket(entry.bucket, entry.name)
		}
		element = previous
	}
	if remembered >= len(c.entries) {
		return
	}
	for name, entry := range c.entries {
		if entry.seen < began {
			c.bytes -= entry.size
			delete(c.entries, name)
		}
	}
}

// requestScopeKey marks a context that carries what one request has already
// learned.
type requestScopeKey struct{}

// requestScope remembers the policies of the buckets one request has asked
// about, and what it learned of the sub-buckets of those buckets. A request
// is decided against one reading of a bucket's policy, and one of each
// sub-bucket it is about: a DeleteObjects of a thousand keys reads the
// bucket's policy once, and each sub-bucket its keys lie in once - never
// the bucket's whole list of them (ADR-0043).
type requestScope struct {
	mu       sync.Mutex
	policies map[string]*iam.BucketPolicy
	// policySums are the SHA-256 of the policy document - of none, when
	// a bucket has none - each bucket's policy in policies was read as, by
	// a ports.BucketAccessReader. A sub-bucket read later in the scope
	// comes with the bucket's policy as that read saw it; when that is
	// another document, the two are not paired (subBucketPolicy).
	policySums map[string][sha256.Size]byte
	// subBuckets are what the scope knows of the sub-buckets of buckets -
	// those it read or was told of, and those it read and found not
	// registered - by bucket. In a scope that walks the policies of all
	// buckets, those of one bucket at a time.
	subBuckets map[string]*subBucketsOf
	// reads numbers the reads of sub-buckets the scope has made, the last
	// first: what subBucketsOf.readAt is counted in.
	reads uint64
	// walk, when given, is where this request takes the policies of all
	// buckets from, page by page. The authorizer's own source is then not
	// asked, and policies stays empty: the request keeps one page.
	walk *policyWalk
}

// policyWalk is one request's way through the policies of all buckets, in
// name order. It keeps the page it has read last and nothing of the pages
// before: what a search needs to keep of a bucket is its decision, a bit.
type policyWalk struct {
	all ports.BucketPolicies
	// The buckets from the name from up to, not including, next have been
	// read, and page holds the policy of each of them that has one. When
	// done, there is no bucket from next on.
	started    bool
	from, next string
	done       bool
	page       map[string]readPolicy
	// began numbers the walk for the authorizer's memory of policies;
	// whole says that it began at the first bucket, and remembered how
	// many policies it found in that memory or put there.
	began      uint64
	whole      bool
	remembered int
}

// readPolicy is the policy of one bucket of a page, or why it cannot be
// read: the stored document is damaged.
type readPolicy struct {
	policy *iam.BucketPolicy
	err    error
}

// WithRequestScope returns a context for the handling of one request. The
// authorizer reads the policy of a bucket once per such context. It must not
// outlive the request.
func WithRequestScope(ctx context.Context) context.Context {
	return context.WithValue(ctx, requestScopeKey{}, newRequestScope())
}

// newRequestScope returns a request scope that knows nothing yet.
func newRequestScope() *requestScope {
	return &requestScope{
		policies: map[string]*iam.BucketPolicy{}, policySums: map[string][sha256.Size]byte{}, subBuckets: map[string]*subBucketsOf{},
	}
}

// knownOf returns what the scope knows of the sub-buckets of a bucket,
// made empty when it knows nothing yet. A scope that walks the policies of
// all buckets keeps what it knows of one bucket only, as it keeps one page
// of their policies. The lock is held.
func (s *requestScope) knownOf(bucketName string) *subBucketsOf {
	if known := s.subBuckets[bucketName]; known != nil {
		return known
	}
	if s.walk != nil {
		clear(s.subBuckets)
	}
	known := newSubBucketsOf(nil, false)
	s.subBuckets[bucketName] = known
	return known
}

// learnSubBucket keeps what the read numbered at of the one sub-bucket path
// of a bucket found, and returns what the scope now knows of that bucket.
// The lock is held.
func (s *requestScope) learnSubBucket(bucketName, path string, subs []bucket.SubBucket, at uint64) *subBucketsOf {
	known := s.knownOf(bucketName)
	known.learn(path, subs, at)
	return known
}

// learnChain keeps what the read numbered at of the sub-buckets chain - each
// inside the one before - found: subs are those registered, from the first,
// down to the first that is not, which is learnt as absent; the levels past
// it were not read and stay as the scope knew them. It returns what the
// scope now knows of the bucket. The lock is held.
func (s *requestScope) learnChain(bucketName string, chain []string, subs []bucket.SubBucket, at uint64) *subBucketsOf {
	known := s.knownOf(bucketName)
	for i, path := range chain {
		if i < len(subs) {
			known.learn(path, subs[i:i+1], at)
			continue
		}
		known.learn(path, nil, at)
		break
	}
	return known
}

// primeSubBuckets tells the request scope of ctx of the sub-buckets of a
// bucket the caller has just read - one page of them, of one level: those
// inside parent, or of the first level when parent is "" - so that the
// authorizer decides the requests of this scope about those sub-buckets
// from that reading instead of reading each itself. That is how a search,
// which reads them from this node's state as it reads the policies of
// buckets, asks about every sub-bucket of a page without a question to the
// leader for each. What the scope knew of the bucket before is replaced - a
// scope keeps one page - but what it knew of parent and the sub-buckets
// parent is in, the chain every sub-bucket of the page is in.
//
// complete says that subs are every sub-bucket of the first level the
// bucket has - a first page of the first level, of no prefix, with nothing
// after it. Only then does the authorizer take a key in a sub-bucket of the
// first level the page does not hold to be in none; from any other page it
// reads that sub-bucket (ADR-0043): one the page did not hold could carry a
// Deny. It changes where the authorizer finds the sub-buckets and nothing
// of how it decides. Without a request scope it does nothing.
func primeSubBuckets(ctx context.Context, bucketName, parent string, subs []bucket.SubBucket, complete bool) {
	scope, _ := ctx.Value(requestScopeKey{}).(*requestScope)
	if scope == nil {
		return
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	before := scope.subBuckets[bucketName]
	if scope.walk != nil {
		clear(scope.subBuckets)
	}
	known := newSubBucketsOf(subs, complete && parent == "")
	if parent != "" {
		// The page was read inside parent, so parent and every sub-bucket
		// it is in were registered then: what the scope read of them is
		// kept, but never that one is absent - that would stop the walk
		// above the children's policies. Such a level is read again.
		for _, path := range bucket.SubBucketChain(parent + "/") {
			if _, registered, ok := before.lookup(path); ok && !registered {
				continue
			}
			known.keep(before, path)
		}
	}
	scope.subBuckets[bucketName] = known
}

// primeBucketPolicies tells the request scope of ctx where the policies of
// all buckets are read page by page, so that the authorizer decides the
// requests of this scope from those pages instead of reading bucket by
// bucket. That is how one request gets a decision about every bucket there
// is - a search - without a question to the leader for each. The first page
// is read when the first request that a bucket policy binds is decided:
// whoever is bound by none causes no reading. The scope expects to be asked
// about buckets in name order, as a search asks; asked about a bucket before
// the page it holds, it begins again at that bucket.
//
// It changes where the authorizer finds a policy and nothing of how it
// decides: who is bound by a policy, how a document is read and what follows
// from it stay in scopedPolicy and decide. It stays inside this package: a
// use case names a store, never an adapter what a caller sent. Without a
// request scope it does nothing.
func primeBucketPolicies(ctx context.Context, all ports.BucketPolicies) {
	scope, _ := ctx.Value(requestScopeKey{}).(*requestScope)
	if scope == nil {
		return
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	scope.walk = &policyWalk{all: all}
	// What was read before is older than what will be read now.
	clear(scope.policies)
	clear(scope.policySums)
	clear(scope.subBuckets)
}

// scopedPolicy returns the policy of the bucket a request is about, read
// once per request scope - or, when the scope was told where the policies of
// all buckets are, taken from the walk of them all. An authorizer given a
// ports.BucketAccessReader reads, in the same read, the one sub-bucket the
// request is in, unless the scope knows it already, and keeps what it found
// in the scope for subBucketPolicy: a request about one key costs one
// consistent read, whatever the number of sub-buckets (ADR-0043).
func (a *Authorizer) scopedPolicy(ctx context.Context, scope *requestScope, req iam.Request) (*iam.BucketPolicy, error) {
	if !a.bound(req) {
		return nil, nil
	}
	bucketName := req.Resource.Bucket
	scope.mu.Lock()
	defer scope.mu.Unlock()
	if scope.walk != nil {
		return a.walkedPolicy(ctx, scope.walk, bucketName)
	}
	if policy, ok := scope.policies[bucketName]; ok {
		return policy, nil
	}
	var policy *iam.BucketPolicy
	if source := a.access.Load(); source != nil {
		// The sub-buckets the request is in, read with the policy unless
		// the scope knows the first of them: every level of the chain
		// down to the first that is not registered, in the same read
		// (ADR-0047); none for a request in none.
		var asked []string
		if chain := subBucketChainOf(req); len(chain) > 0 {
			if _, _, known := scope.subBuckets[bucketName].lookupFor(chain[0], req.Action); !known {
				asked = chain
			}
		}
		access, err := a.readChainAccess(ctx, *source, bucketName, asked)
		if err != nil {
			return nil, err
		}
		if policy, err = storedBucketPolicy(access.Policy, bucketName); err != nil {
			return nil, err
		}
		if len(asked) > 0 {
			scope.reads++
			scope.learnChain(bucketName, asked, access.SubBuckets, scope.reads)
		}
		scope.policySums[bucketName] = sha256.Sum256(access.Policy)
	} else {
		var err error
		if policy, err = a.bucketPolicy(ctx, req); err != nil {
			return nil, err
		}
	}
	scope.policies[bucketName] = policy
	return policy, nil
}

// walkedPolicy returns the policy of a bucket from a walk of the policies of
// all buckets, reading on until the walk has come to that bucket. A bucket
// the walk has passed without being shown a policy has none.
//
// The error wraps domain.ErrIntegrity when the stored policy of this one
// bucket is damaged, and never otherwise: a page that cannot be read - be it
// for damage - says nothing of any bucket, and is domain.ErrUnavailable.
func (a *Authorizer) walkedPolicy(ctx context.Context, w *policyWalk, bucketName string) (*iam.BucketPolicy, error) {
	if !w.started || bucketName < w.from {
		// The first question begins at the first bucket. One about a
		// bucket the walk has left behind begins another walk there, which
		// is no longer one of all buckets.
		begin := ""
		if w.started {
			begin = bucketName
		}
		*w = policyWalk{all: w.all, started: true, from: begin, next: begin, began: a.parsed.begin(), whole: begin == ""}
	}
	for !w.done && bucketName >= w.next {
		if err := a.readPolicies(ctx, w); err != nil {
			return nil, err
		}
	}
	read := w.page[bucketName]
	return read.policy, read.err
}

// walkedSummary returns the summary of the policy of a bucket, nil when it
// has none, from the walk of the policies of all buckets that the request
// scope of ctx was primed with: the walk the requests of that scope are
// decided by. For a bucket that was just decided the policy is on the page
// the walk holds, and nothing is read; for a caller whom no bucket policy
// binds, who caused no reading, the walk is made here. Either way the policy
// is the one readPolicies parsed, or remembered under the hash of the
// document it had just read - never what an older document said - and it is
// not parsed again for its summary.
//
// readable is false when the stored policy of this one bucket is damaged;
// the error says that a page of the policies could not be read, which says
// nothing of any bucket, or that ctx carries no such walk. It decides
// nothing: it classifies a document for whoever was allowed to read it.
func (a *Authorizer) walkedSummary(ctx context.Context, bucketName string) (summary *iam.BucketPolicySummary, readable bool, err error) {
	scope, _ := ctx.Value(requestScopeKey{}).(*requestScope)
	if scope == nil {
		return nil, false, fmt.Errorf("bucket policies: %w: the request was not told where they are", domain.ErrUnavailable)
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	if scope.walk == nil {
		return nil, false, fmt.Errorf("bucket policies: %w: the request was not told where they are", domain.ErrUnavailable)
	}
	policy, err := a.walkedPolicy(ctx, scope.walk, bucketName)
	switch {
	case errors.Is(err, domain.ErrIntegrity):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	case policy == nil:
		return nil, true, nil
	}
	made := policy.Summary()
	return &made, true, nil
}

// readPolicies reads the next page of a walk. Each document is hashed, and
// parsed unless the authorizer remembers what a document of that hash, of
// that bucket, was parsed to. Nothing of a document is kept.
func (a *Authorizer) readPolicies(ctx context.Context, w *policyWalk) error {
	page := make(map[string]readPolicy, len(w.page))
	remembered := 0
	next, err := w.all.BucketPolicies(ctx, w.next, func(bucketName string, document []byte) error {
		sum := sha256.Sum256(document)
		policy, known := a.parsed.get(bucketName, sum)
		if !known {
			var err error
			if policy, err = storedBucketPolicy(document, bucketName); err != nil {
				// This bucket's, and no reason to stop reading the others.
				page[bucketName] = readPolicy{err: err}
				return nil
			}
			known = a.parsed.put(bucketName, sum, len(document), policy)
		}
		if known {
			remembered++
		}
		page[bucketName] = readPolicy{policy: policy}
		return nil
	})
	switch {
	case err != nil && ctx.Err() != nil:
		// The request is gone; that is what its failure is.
		return fmt.Errorf("bucket policies: %w", ctx.Err())
	case errors.Is(err, domain.ErrIntegrity):
		// The store could not be read. That is not the damaged policy of
		// one bucket, which leaves the others decided.
		return fmt.Errorf("%w: the policies of the buckets cannot be read: %s", domain.ErrUnavailable, err.Error())
	case err != nil:
		return fmt.Errorf("bucket policies: %w", err)
	case next != "" && next <= w.next:
		return fmt.Errorf("%w: the walk of the bucket policies went back from %q to %q", domain.ErrUnavailable, w.next, next)
	}
	w.from, w.next, w.done, w.page = w.next, next, next == "", page
	w.remembered += remembered
	if w.done && w.whole {
		a.parsed.end(w.began, w.remembered)
	}
	return nil
}

var _ ports.Authorizer = (*Authorizer)(nil)

// NewAuthorizer returns an Authorizer. The clock gives the time that
// conditions on time are tested against. auditor may be nil, in which case
// refusals are logged only.
func NewAuthorizer(logger *slog.Logger, clock ports.Clock, auditor *Auditor) *Authorizer {
	return &Authorizer{
		logger: logger, clock: clock, auditor: auditor,
		parsed: policyCache{maxEntries: maxParsedPolicies, maxBytes: maxParsedPolicyBytes},
	}
}

// decide is the one decision behind Authorize, Allowed and the explainer. It
// returns the request as it was judged - with the time, the policy of its
// bucket and that of its sub-bucket - where the answer came from, and the
// refusal, which is nil when the request is allowed. The error says that no
// decision could be made: a policy could not be read.
//
// With explanation nil, the decision is iam.Evaluate's, and a policy that
// cannot be read is logged. With explanation set, it is iam.Explain's - the
// same evaluation, which also says why - stored there, and nothing is
// logged: an explanation leaves no trace.
func (a *Authorizer) decide(ctx context.Context, req iam.Request, explanation *iam.Explanation) (judged iam.Request, source iam.Source, refusal, err error) {
	judged, source, refusal, err = a.decideOne(ctx, req, explanation)
	if err != nil || refusal == nil || source != iam.SourceNone || req.Follows == nil {
		return judged, source, refusal, err
	}
	// Nothing allowed it, and no Deny refused it: a request that follows
	// another (ADR-0038) is decided as that one is. An error of that
	// decision is no answer to this request, which stays refused.
	follows := *req.Follows
	follows.Follows = nil
	var followed iam.Explanation
	var into *iam.Explanation
	if explanation != nil {
		into = &followed
	}
	_, followedSource, followedRefusal, followedErr := a.decideOne(ctx, follows, into)
	if followedErr != nil || followedRefusal != nil {
		return judged, source, refusal, nil
	}
	if explanation != nil {
		*explanation = followed
	}
	return judged, followedSource, nil, nil
}

// decideOne is decide for one request, without what it follows.
func (a *Authorizer) decideOne(ctx context.Context, req iam.Request, explanation *iam.Explanation) (judged iam.Request, source iam.Source, refusal, err error) {
	// The time of the decision is this node's, never the caller's.
	req.Now = a.clock.Now()
	if req.Principal.LockedSession {
		// What a locked session is refused, the domain refuses before any
		// policy has a say (ADR-0027): asked without the policy of the
		// bucket, it answers that already, and no policy is read for it.
		// The decision is the domain's; this only spares the reading.
		if source, refusal := iam.Evaluate(req); errors.Is(refusal, domain.ErrSessionLocked) {
			if explanation != nil {
				*explanation = iam.Explain(req)
			}
			return req, source, refusal, nil
		}
	}
	scope, _ := ctx.Value(requestScopeKey{}).(*requestScope)
	if scope == nil && a.bound(req) {
		// A decision outside a request scope is one of its own: it is
		// decided against one reading of the policies, as a scope's are.
		scope = newRequestScope()
	}
	policy, err := a.scopedPolicy(ctx, scope, req)
	if err != nil {
		if explanation == nil {
			a.logger.ErrorContext(ctx, "the policy of a bucket cannot be read; the request is refused",
				slog.String("bucket", req.Resource.Bucket), slog.Any("error", err))
		}
		return req, "", nil, err
	}
	req.BucketPolicy = policy
	sub, inside, err := a.subBucketPolicies(ctx, scope, req)
	if err != nil {
		if explanation == nil {
			// What the policies say is not logged, only that one of the
			// chain cannot be read.
			name, _ := subBucketOf(req)
			a.logger.ErrorContext(ctx, "the policy of a sub-bucket cannot be read; the request is refused",
				slog.String("bucket", req.Resource.Bucket), slog.String("sub_bucket", name),
				slog.Any("sub_bucket_chain", subBucketChainOf(req)), slog.Any("error", err))
		}
		return req, "", nil, err
	}
	req.SubBucketPolicy, req.SubBucketPolicies = sub, inside
	if explanation != nil {
		*explanation = iam.Explain(req)
		return req, explanation.Source, explanation.Err(), nil
	}
	source, refusal = iam.Evaluate(req)
	return req, source, refusal, nil
}

// Allowed implements ports.Authorizer: the decision of Authorize without
// its record. A refusal is neither audited nor logged, so this is for
// filtering what a caller is shown and never the gate of an operation.
//
// The refusal of a locked session is no "no": it is returned as the error,
// which wraps domain.ErrSessionLocked. What is left out of a list for it
// would read as "there is nothing", and a locked session is to be told that
// it is locked. Because that error ends the operation that asked - it is
// its refusal, and for a search the only one - it is recorded as Authorize
// records it; the auditor counts the repeats of one caller, so a filter that
// asks a hundred times writes one record.
func (a *Authorizer) Allowed(ctx context.Context, req iam.Request) (bool, error) {
	req, source, refusal, err := a.decide(ctx, req, nil)
	if err != nil {
		return false, fmt.Errorf("authorize: %w", err)
	}
	if errors.Is(refusal, domain.ErrSessionLocked) {
		a.refused(ctx, req, source, refusal)
		return false, fmt.Errorf("authorize: %w", refusal)
	}
	return refusal == nil, nil
}

// refused writes a refusal to the log and to the audit trail, with the
// source of the decision: which of the policies denied it, or that none
// allowed it (ADR-0017).
func (a *Authorizer) refused(ctx context.Context, req iam.Request, source iam.Source, refusal error) {
	message, reason := "authorization denied", "not allowed by policy"
	if errors.Is(refusal, domain.ErrSessionLocked) {
		message, reason = "refused: the session is locked", "the session is locked"
	}
	a.logger.WarnContext(ctx, message,
		slog.String("principal", req.Principal.Name()),
		slog.String("action", string(req.Action)),
		slog.String("resource", req.Resource.String()),
		slog.String("source", string(source)),
	)
	if a.auditor != nil {
		details := map[string]string{"reason": reason, "source": string(source)}
		if req.Action == iam.ActionListSubBuckets && req.Follows != nil && req.Follows.ListPrefix != "" {
			// A level of nested sub-buckets (ADR-0039): the record names
			// the parent asked about, a path the use case validated.
			details["parent"] = strings.TrimSuffix(req.Follows.ListPrefix, "/")
		}
		a.auditor.denied(ctx, req, details)
	}
}

// Authorize implements ports.Authorizer.
func (a *Authorizer) Authorize(ctx context.Context, req iam.Request) error {
	req, source, refusal, err := a.decide(ctx, req, nil)
	if err != nil {
		return fmt.Errorf("authorize: %w", err)
	}
	if refusal != nil {
		a.refused(ctx, req, source, refusal)
	}
	return refusal
}
