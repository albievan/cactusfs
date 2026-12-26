package app

import (
	"context"
	"time"

	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// CountObjects is the walk behind Usage, with a bound a test can reach.
func (s *ObjectService) CountObjects(ctx context.Context, bucketName string, limit int) (BucketUsage, error) {
	return s.countObjects(ctx, bucketName, limit)
}

// WithShardDeadlines gives the writes and heals of the service deadlines a
// test can reach: how long one shard may take to be created, to take one
// stripe and to be committed.
func (s *ObjectService) WithShardDeadlines(create, write, commit time.Duration) *ObjectService {
	s.storage.deadlines = shardDeadlines{create: create, write: write, commit: commit}
	return s
}

// WithImportReads lowers how many manifests one import reads, so that a
// test reaches the bound with a few backups.
func (s *BackupDestinationService) WithImportReads(n int) *BackupDestinationService {
	s.importReads = n
	return s
}

// SearchChunk is the most keys one walk of the index visits for a search.
const SearchChunk = searchChunk

// SearchesAtOnce is how many searches a node runs at a time.
const SearchesAtOnce = searchesAtOnce

// WithSearchBounds gives a search bounds a test can reach.
func (s *SearchService) WithSearchBounds(examined, buckets, chunk int, d time.Duration) *SearchService {
	s.bounds = searchBounds{examined: examined, buckets: buckets, chunk: chunk, time: d}
	return s
}

// WithCountBounds gives a count under prefixes bounds a test can reach.
func (s *PrefixCountService) WithCountBounds(examined, chunk int, d time.Duration) *PrefixCountService {
	s.bounds = countBounds{examined: examined, chunk: chunk, time: d}
	return s
}

// EncodeSearchToken makes the continuation a search gives out when it
// stopped at a bucket, having looked at its keys up to and including key -
// and so at all of its sub-buckets when key is not empty.
func EncodeSearchToken(query, bucketName, key string, named bool) (string, error) {
	return encodeSearchStop(query, searchStop{bucket: bucketName, key: key, named: named, subsDone: key != ""})
}

// EncodeSearchStop makes the continuation of a search that stopped among
// the sub-buckets of a bucket, after the one whose path is sub, or after
// them all.
func EncodeSearchStop(query, bucketName, sub string, subsDone bool) (string, error) {
	return encodeSearchStop(query, searchStop{bucket: bucketName, named: true, sub: sub, subsDone: subsDone})
}

// ParsedPolicies says how many parsed bucket policies the authorizer
// remembers, and of how many bytes of documents.
func (a *Authorizer) ParsedPolicies() (entries, size int) {
	a.parsed.mu.Lock()
	defer a.parsed.mu.Unlock()
	return len(a.parsed.entries), a.parsed.bytes
}

// ParsedPolicy returns the parsed policy the authorizer remembers of a
// bucket, or nil. Two calls return the same pointer for as long as the policy
// was not parsed again.
func (a *Authorizer) ParsedPolicy(bucketName string) *iam.BucketPolicy {
	a.parsed.mu.Lock()
	defer a.parsed.mu.Unlock()
	return a.parsed.entries[bucketName].policy
}

// ParsedSubBucketPolicy returns the parsed policy the authorizer remembers
// of a sub-bucket, or nil. Two calls return the same pointer for as long as
// the policy was not parsed again.
func (a *Authorizer) ParsedSubBucketPolicy(bucketName, name string) *iam.SubBucketPolicy {
	a.parsed.mu.Lock()
	defer a.parsed.mu.Unlock()
	element, ok := a.parsed.subBuckets[bucketName][name]
	if !ok {
		return nil
	}
	entry, _ := element.Value.(*parsedSubBucket)
	return entry.subBucket
}

// ParsedSubBucketPolicies says how many parsed policies of sub-buckets the
// authorizer remembers, and of how many bytes of documents.
func (a *Authorizer) ParsedSubBucketPolicies() (entries, size int) {
	a.parsed.mu.Lock()
	defer a.parsed.mu.Unlock()
	return a.parsed.recent.Len(), a.parsed.subBucketBytes
}

// WithParsedPolicyBounds gives the authorizer's memory of parsed bucket
// policies bounds a test can reach.
func (a *Authorizer) WithParsedPolicyBounds(entries, size int) *Authorizer {
	a.parsed.maxEntries, a.parsed.maxBytes = entries, size
	return a
}

// PrimeBucketPolicies tells the request scope of ctx where the policies of
// all buckets are walked, as a search does.
func PrimeBucketPolicies(ctx context.Context, all ports.BucketPolicies) {
	primeBucketPolicies(ctx, all)
}

// PrimeSubBuckets tells the request scope of ctx of a page of the
// sub-buckets of the first level of a bucket, as a listing of them does;
// complete says that the page is all the bucket has of that level.
func PrimeSubBuckets(ctx context.Context, bucketName string, subs []bucket.SubBucket, complete bool) {
	primeSubBuckets(ctx, bucketName, "", subs, complete)
}

// PrimeSubBucketsIn tells the request scope of ctx of a page of the
// sub-buckets inside parent, as a listing of them does.
func PrimeSubBucketsIn(ctx context.Context, bucketName, parent string, subs []bucket.SubBucket) {
	primeSubBuckets(ctx, bucketName, parent, subs, false)
}

// KeepUploadLeases is one pass of the keeper of upload leases as Run makes
// it at a tick.
func (s *SessionService) KeepUploadLeases(ctx context.Context) { s.keepLeases(ctx, true) }

// WokenUploadLeases is the pass Run makes when it is woken - and only when
// it was: it reports whether an upload that began asked for a lease now.
func (s *SessionService) WokenUploadLeases(ctx context.Context) bool {
	select {
	case <-s.leases.wake:
		s.keepLeases(ctx, false)
		return true
	default:
		return false
	}
}

// MadeSessions says how many sessions the node remembers having begun.
func (s *SessionService) MadeSessions() int {
	s.leases.mu.Lock()
	defer s.leases.mu.Unlock()
	return len(s.leases.made)
}

// UnlockFailuresCounted says for how many sessions wrong passwords are
// counted.
func (s *SessionService) UnlockFailuresCounted() int {
	s.unlocks.mu.Lock()
	defer s.unlocks.mu.Unlock()
	return len(s.unlocks.failed)
}

// PasswordChangeKey is the key the mark of a user's last change of password
// is stored under.
func PasswordChangeKey(user string) string { return passwordChangeKey(user) }

// KeptUploadLeases says for how many sessions the node keeps an upload
// lease.
func (s *SessionService) KeptUploadLeases() int {
	s.leases.mu.Lock()
	defer s.leases.mu.Unlock()
	return len(s.leases.kept)
}

// UploadLeaseKey is the key a session's upload lease is stored under.
func UploadLeaseKey(user string, createdAt time.Time) string { return uploadLeaseKey(user, createdAt) }

// HashToken is what a session is stored under: the hash of its token.
func HashToken(token string) string { return hashToken(token) }

// UnlockAttempts is how many wrong passwords end a session.
const UnlockAttempts = unlockAttempts

// SignInAttempts is how many failed sign-ins and unlocks an address may make
// before it has to wait.
const SignInAttempts = signInAttempts

// The budget of failed sign-ins of one user name, from every address, and
// its window; how many addresses a limiter remembers.
const (
	UserSignInAttempts = userSignInAttempts
	UserSignInWindow   = userSignInWindow
	SignInAddresses    = signInAddresses
)

// HeldTargetNames returns how many names of targets have a lock that is held
// or waited for.
func HeldTargetNames(s *TargetService) int {
	s.names.mu.Lock()
	defer s.names.mu.Unlock()
	return len(s.names.held)
}

// AttemptLimiter is the limiter of failed sign-ins, for a test of how it
// chooses what to forget.
type AttemptLimiter struct{ l attemptLimiter }

// NewAttemptLimiter returns a limiter of limit attempts per key in window
// that remembers capacity windows.
func NewAttemptLimiter(limit int, window time.Duration, capacity int) *AttemptLimiter {
	return &AttemptLimiter{l: newAttemptLimiterOf(limit, window, capacity)}
}

// Reserve counts an attempt of key.
func (a *AttemptLimiter) Reserve(key string, now time.Time) bool { return a.l.reserve(key, now) }

// Forgive takes an attempt of key back.
func (a *AttemptLimiter) Forgive(key string) { a.l.forgive(key) }

// Live returns the count of every window that has not ended at now.
func (a *AttemptLimiter) Live(now time.Time) map[string]int {
	a.l.mu.Lock()
	defer a.l.mu.Unlock()
	live := map[string]int{}
	for key, w := range a.l.failed {
		if now.Sub(w.since) < a.l.window {
			live[key] = w.count
		}
	}
	return live
}

// WithRememberedBounds lowers the bounds of what the replicator remembers of
// uploads in progress, so that a test reaches them.
func (r *Replicator) WithRememberedBounds(uploads, parts int) *Replicator {
	r.maxUploads, r.maxParts = uploads, parts
	return r
}

// PasswordChangeMarkKey is the key of the mark a change of password leaves
// among the sessions.
func PasswordChangeMarkKey(user string) string {
	return passwordChangeKey(user)
}

// SweepNow has the service look for stored deletions to take, as its
// sweeper does every few seconds.
func (s *ActivityService) SweepNow(ctx context.Context) {
	s.sweep(ctx, false)
}

// SearchScopeUnder narrows a search scope - the whole bucket, or the
// prefixes of sub-buckets - to a prefix, for the property test of it.
func SearchScopeUnder(whole bool, prefixes []string, prefix string) (bool, []string) {
	narrowed := searchScope{whole: whole, prefixes: prefixes}.under(prefix)
	return narrowed.whole, narrowed.prefixes
}

// Sweep is the sweep a prune or a deletion runs, for a test.
func (p *BackupPruner) Sweep(ctx context.Context, dest string) (int, error) {
	return p.sweep(ctx, dest)
}

// Named returns every object a manifest in a destination's repository
// names, as a sweep marks them.
func (p *BackupPruner) Named(ctx context.Context, dest string) (map[string]bool, error) {
	d, err := p.store.GetBackupDestination(ctx, dest)
	if err != nil {
		return nil, err
	}
	o, err := openBackupRepository(ctx, p.repos, p.kms, d)
	if err != nil {
		return nil, err
	}
	return p.mark(ctx, o)
}

// AfterMark has f called between a sweep's mark and its deletions.
func (p *BackupPruner) AfterMark(f func()) *BackupPruner {
	p.afterMark = f
	return p
}

// RestoreKeyAsks are the requests a restore makes of its initiator for one
// entry of a catalogue.
func RestoreKeyAsks(p iam.Principal, q backup.RestoreRequest, e repo.Entry, target string) []iam.Request {
	return restoreKeyAsks(p, q, e, target)
}

// InitiatorNow is how an activity and a transformation find their
// initiator again.
func InitiatorNow(ctx context.Context, identities ActivityIdentities, sessions ActivitySessions, now time.Time, initiator activity.Initiator) (iam.Principal, error) {
	return initiatorNow(ctx, identities, sessions, now, initiator, now, iam.Session{})
}
