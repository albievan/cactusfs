package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// Bounds of one call of PrefixCountService.Count (PLAN BC.1). A count walks
// the index under each prefix, and a walk holds the metadata store's read
// lock (see MaxUsageScan): so a call looks at a bounded number of keys, in
// chunks between which the lock is let go, for a bounded time, and says of
// each prefix whether it got to the end.
const (
	// MaxCountPrefixes is the most prefixes one call counts under.
	MaxCountPrefixes = 1000
	// MaxCountPrefix is the longest prefix, in bytes: that of the longest
	// key there is.
	MaxCountPrefix = object.MaxKeyLength
	// MaxCountExamined is the most keys and sub-buckets, together, a call
	// looks at.
	MaxCountExamined = 200_000
	// MaxCountTime is how long a call goes on beginning new work.
	MaxCountTime = 2 * time.Second

	// countChunk is the most keys one walk of the index visits, as for a
	// search (searchChunk).
	countChunk = 5_000
)

// PrefixCount is what is under one prefix of a bucket.
type PrefixCount struct {
	// Prefix is the prefix, as it was asked.
	Prefix string
	// Objects is how many current objects have a key that begins with
	// Prefix; a key whose current version is a delete marker is none.
	Objects int64
	// SubBuckets is how many sub-buckets, of every level, have a path
	// under Prefix - whose path and a slash begin with it and are longer -
	// that the caller is shown, as the pages of sub-buckets of each level
	// show them (SubBucketService.ListPage), walked from the level of
	// Prefix down through those shown.
	SubBuckets int64
	// Complete is false when a bound stopped the call before it had
	// counted everything under Prefix, or what is stored of its
	// sub-buckets could not be read: the counts are then at least what
	// they say. A prefix that was refused is not complete.
	Complete bool
	// Refused says that the caller may not list Prefix: nothing of it is
	// counted.
	Refused bool
}

// PrefixCountServiceConfig lists what a PrefixCountService depends on.
type PrefixCountServiceConfig struct {
	Buckets ports.BucketStore
	Index   ports.ObjectIndex
	// SubBuckets lists the sub-buckets of a bucket, a level a page at a
	// time. Without it no sub-bucket is counted.
	SubBuckets ports.SubBucketLister
	Authz      ports.Authorizer
	// Auditor records a call that asked for prefixes the caller may not
	// list (PLAN BC.1).
	Auditor *Auditor
	Clock   ports.Clock
}

// countBounds are the bounds of a call; a test makes them small.
type countBounds struct {
	examined int
	chunk    int
	time     time.Duration
}

// PrefixCountService counts what is under prefixes of a bucket - its
// objects and its sub-buckets - for the rows of the object browser of the
// console (PLAN Goal BC). Nothing is kept: every call counts from the index
// and the sub-buckets, within bounds.
//
// A count is a read, like a listing, and counts nothing a listing would not
// show: each prefix is decided by the authorizer as a listing of the bucket
// with that prefix is (ObjectService.List), and one the caller may not list
// is refused and not counted. The objects under a prefix the caller may
// list are those a listing of it without a delimiter shows - every key
// under it, whatever sub-bucket it is in, as ObjectService.List decides on
// the prefix alone; the sub-buckets are those the pages of each level show.
//
// A call that asks for a prefix the caller may not list leaves one denial
// in the audit trail, naming the bucket, how many were refused and the
// first of them; who may list none of the prefixes asked is refused through
// the gate, which audits it.
type PrefixCountService struct {
	buckets    ports.BucketStore
	index      ports.ObjectIndex
	subBuckets ports.SubBucketLister
	authz      ports.Authorizer
	auditor    *Auditor
	clock      ports.Clock
	bounds     countBounds
}

// NewPrefixCountService returns a PrefixCountService.
func NewPrefixCountService(cfg PrefixCountServiceConfig) (*PrefixCountService, error) {
	if cfg.Buckets == nil || cfg.Index == nil || cfg.Authz == nil || cfg.Auditor == nil || cfg.Clock == nil {
		return nil, fmt.Errorf("counts.New: %w: a dependency is missing", domain.ErrInvalidArgument)
	}
	return &PrefixCountService{
		buckets: cfg.Buckets, index: cfg.Index, subBuckets: cfg.SubBuckets, authz: cfg.Authz, auditor: cfg.Auditor, clock: cfg.Clock,
		bounds: countBounds{examined: MaxCountExamined, chunk: countChunk, time: MaxCountTime},
	}, nil
}

// Count returns, for each prefix in the order given, how many current
// objects and sub-buckets of the bucket are under it.
//
// The time of the call begins before the prefixes are decided: deciding
// them - which may read sub-buckets the authorizer does not know - stops
// when it runs out, and the prefixes not decided by then are not complete,
// with nothing counted. Each prefix decided is counted to its end or until
// a bound of the call - keys and sub-buckets looked at, time - stops it:
// that prefix is then not complete, with what was counted, and those after
// it are not complete with nothing.
//
// The error wraps domain.ErrInvalidArgument for no prefix, more than
// MaxCountPrefixes, or a prefix longer than MaxCountPrefix or not UTF-8;
// domain.ErrAccessDenied - audited - when the caller may list none of the
// prefixes decided, before anything says whether the bucket is there; and
// domain.ErrBucketNotFound, to who may list one.
func (s *PrefixCountService) Count(ctx context.Context, principal iam.Principal, bucketName string, prefixes []string) ([]PrefixCount, error) {
	if len(prefixes) == 0 || len(prefixes) > MaxCountPrefixes {
		return nil, fmt.Errorf("counts.Count: %w: 1 to %d prefixes", domain.ErrInvalidArgument, MaxCountPrefixes)
	}
	for _, prefix := range prefixes {
		if len(prefix) > MaxCountPrefix || !utf8.ValidString(prefix) {
			return nil, fmt.Errorf("counts.Count: %w: a prefix is text of at most %d bytes", domain.ErrInvalidArgument, MaxCountPrefix)
		}
	}
	// One reading of the bucket's policy, and of the first level of its
	// sub-buckets, serves the whole call.
	ctx = withScope(ctx)
	c := &prefixCounting{s: s, bucket: bucketName, principal: principal, started: s.clock.Now()}
	if err := c.primeFirstLevel(ctx); err != nil {
		return nil, fmt.Errorf("counts.Count: %w", err)
	}
	out := make([]PrefixCount, len(prefixes))
	decided, allowed, refused, firstRefused := 0, 0, 0, -1
	for i, prefix := range prefixes {
		out[i].Prefix = prefix
	}
	for i, prefix := range prefixes {
		if i > 0 && c.late() {
			// Out of time: the rest is not decided, nor counted.
			break
		}
		req := listRequest(principal, bucketName)
		req.ListPrefix = prefix
		may, err := allowedOrDamaged(ctx, s.authz, req)
		if err != nil {
			return nil, fmt.Errorf("counts.Count: %w", err)
		}
		decided++
		out[i].Refused = !may
		switch {
		case may:
			allowed++
		case firstRefused < 0:
			firstRefused = i
			refused++
		default:
			refused++
		}
	}
	if allowed == 0 {
		// Nothing is the caller's to count: refused through the gate, as a
		// listing of the first prefix refused is, and audited.
		req := listRequest(principal, bucketName)
		req.ListPrefix = prefixes[firstRefused]
		if err := s.authz.Authorize(ctx, req); err != nil {
			return nil, fmt.Errorf("counts.Count: %w", err)
		}
		// Allowed after all - the store changed between the two questions:
		// the rest refused is recorded as for a call that counts some.
		out[firstRefused].Refused = false
		allowed++
		refused--
		firstRefused = slices.IndexFunc(out[:decided], func(c PrefixCount) bool { return c.Refused })
	}
	if refused > 0 && allowed > 0 {
		// The stricter reading (PLAN BC.1): a refusal is recorded even when
		// the rest is counted - once for the call, not once a prefix.
		req := listRequest(principal, bucketName)
		req.ListPrefix = prefixes[firstRefused]
		s.auditor.denied(ctx, req, map[string]string{
			"reason":  "a count under prefixes the caller may not list; those are not counted",
			"refused": strconv.Itoa(refused),
			"asked":   strconv.Itoa(len(prefixes)),
			"prefix":  prefixes[firstRefused],
		})
	}
	if _, err := s.buckets.GetBucket(ctx, bucketName); err != nil {
		return nil, fmt.Errorf("counts.Count: %w", err)
	}
	for i := range out[:decided] {
		if out[i].Refused {
			continue
		}
		if err := c.count(ctx, &out[i]); err != nil {
			return nil, fmt.Errorf("counts.Count: %w", err)
		}
	}
	return out, nil
}

// prefixCounting is one call of Count on its way through the prefixes.
type prefixCounting struct {
	s         *PrefixCountService
	bucket    string
	principal iam.Principal
	started   time.Time
	// examined counts the keys and sub-buckets looked at, reads the walks
	// of the index and the pages of sub-buckets.
	examined int
	reads    int
}

// stopped reports whether a bound stops the call: the keys and sub-buckets
// it may look at are looked at, or its time is up.
func (c *prefixCounting) stopped() bool {
	return c.examined >= c.s.bounds.examined || c.late()
}

// late reports whether the time of the call is up.
func (c *prefixCounting) late() bool {
	return c.s.clock.Now().Sub(c.started) >= c.s.bounds.time
}

// primeFirstLevel tells the authorizer the first page of the first level of
// the bucket's sub-buckets, as the list of buckets and a search do
// (bucketVisibility), so that deciding the prefixes reads none of them one
// at a time. The page is this node's state, which may be behind the
// leader: it is never taken for all there is (ADR-0043). Whatever keeps it
// from being read - the bucket not there, its sub-buckets damaged or not
// to be read now - is for the decisions and the count to meet.
func (c *prefixCounting) primeFirstLevel(ctx context.Context) error {
	if c.s.subBuckets == nil {
		return nil
	}
	subs, _, err := c.s.subBuckets.ListSubBucketsPage(ctx, c.bucket, "", "", "", ports.MaxSubBucketPage)
	switch {
	case errors.Is(err, domain.ErrBucketNotFound), errors.Is(err, domain.ErrIntegrity), errors.Is(err, domain.ErrUnavailable):
		return nil
	case err != nil:
		return err
	}
	primeSubBuckets(ctx, c.bucket, "", subs, false)
	return nil
}

// count counts under one prefix: its objects, then its sub-buckets.
func (c *prefixCounting) count(ctx context.Context, into *PrefixCount) error {
	done, err := c.objects(ctx, into)
	if err != nil || !done {
		return err
	}
	done, err = c.subBuckets(ctx, into)
	if err != nil {
		return err
	}
	into.Complete = done
	return nil
}

// objects counts the current objects under the prefix, a chunk of the index
// at a time. It reports whether it got to the end of them.
func (c *prefixCounting) objects(ctx context.Context, into *PrefixCount) (bool, error) {
	prefix := into.Prefix
	last := ""
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if c.stopped() {
			return false, nil
		}
		room := min(c.s.bounds.chunk, c.s.bounds.examined-c.examined)
		start := prefix
		if last != "" {
			// The first key after the last one looked at.
			start = last + "\x00"
		}
		seen, more := 0, false
		err := c.s.index.ScanObjects(ctx, c.bucket, start, func(v object.Version) ports.ScanControl {
			if !strings.HasPrefix(v.Key, prefix) {
				// Keys are ordered: past the prefix nothing is under it.
				return ports.ScanControl{Stop: true}
			}
			if seen == room {
				more = true
				return ports.ScanControl{Stop: true}
			}
			seen++
			last = v.Key
			if !v.DeleteMarker {
				into.Objects++
			}
			return ports.ScanControl{}
		})
		c.reads++
		c.examined += seen
		if errors.Is(err, domain.ErrBucketNotFound) {
			// Deleted since it was looked at: nothing more under it.
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if !more {
			return true, nil
		}
	}
}

// subBuckets counts the sub-buckets under the prefix that the caller is
// shown: those of the level the prefix is in whose last segment begins
// with what follows that level in it, and those inside each one shown, a
// page of one level at a time. What the caller is shown of a level is
// decided as a page of it decides (decideLevelSight): a Deny of
// s3:ListSubBuckets shows none of it to who may list its keys. A level that
// is not there has none. It reports whether it got to the end of them.
func (c *prefixCounting) subBuckets(ctx context.Context, into *PrefixCount) (bool, error) {
	if c.s.subBuckets == nil {
		return true, nil
	}
	// "a/b/x" is about the sub-buckets inside a/b whose name begins with
	// x; "a/b/" about those inside a/b; "x" about those of the first level
	// whose name begins with x.
	parent, namePrefix := "", into.Prefix
	if slash := strings.LastIndexByte(into.Prefix, '/'); slash >= 0 {
		parent, namePrefix = into.Prefix[:slash], into.Prefix[slash+1:]
		if bucket.ValidateSubBucketParentPath(parent) != nil {
			// No sub-bucket has such a path, nor is inside one.
			return true, nil
		}
	}
	if !validNameStart(namePrefix) {
		// No sub-bucket's name begins so.
		return true, nil
	}
	type level struct {
		parent, namePrefix, after, next string
		begun                           bool
		left, read                      []bucket.SubBucket
		sight                           levelSight
	}
	levels := []level{{parent: parent, namePrefix: namePrefix}}
	primed := "\x00"
	for len(levels) > 0 {
		top := &levels[len(levels)-1]
		if len(top.left) == 0 {
			if top.begun && top.next == "" {
				levels = levels[:len(levels)-1]
				continue
			}
			if err := ctx.Err(); err != nil {
				return false, err
			}
			if c.stopped() {
				return false, nil
			}
			if !top.begun {
				sight, err := decideLevelSight(ctx, c.s.authz, c.principal, c.bucket, top.parent)
				if err != nil {
					return false, err
				}
				if sight.refused {
					// The caller may list the keys of the level and is
					// denied its sub-buckets: none of it is shown.
					levels = levels[:len(levels)-1]
					continue
				}
				top.sight = sight
			}
			room := min(ports.MaxSubBucketPage, c.s.bounds.examined-c.examined)
			subs, more, err := c.s.subBuckets.ListSubBucketsPage(ctx, c.bucket, top.parent, top.after, top.namePrefix, room)
			c.reads++
			switch {
			case errors.Is(err, domain.ErrBucketNotFound):
				return true, nil
			case top.parent != "" && (errors.Is(err, domain.ErrSubBucketNotFound) || errors.Is(err, domain.ErrInvalidArgument) || errors.Is(err, domain.ErrUnavailable)):
				// Not there, too deep to hold any at the metadata level of
				// the deployment, or below the level at which sub-buckets
				// nest (12): none inside it, as a search takes it.
				levels = levels[:len(levels)-1]
				continue
			case errors.Is(err, domain.ErrIntegrity), errors.Is(err, domain.ErrUnavailable):
				// What is stored of them is damaged, or the first level
				// cannot be read now: what was counted stands, and the
				// prefix is not complete.
				return false, nil
			case err != nil:
				return false, err
			}
			top.left, top.read, top.next, top.begun = subs, subs, more, true
			primeSubBuckets(ctx, c.bucket, top.parent, subs, false)
			primed = top.parent
			continue
		}
		// Deciding whether a sub-bucket is shown may read it: within the
		// bounds, as a search decides each one.
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if c.stopped() {
			return false, nil
		}
		sub := top.left[0]
		top.left, top.after = top.left[1:], sub.Name
		c.examined++
		if primed != top.parent {
			// Back from a deeper level: the authorizer is told this
			// level's page again.
			primeSubBuckets(ctx, c.bucket, top.parent, top.read, false)
			primed = top.parent
		}
		shown, err := top.sight.shows(ctx, c.s.authz, c.principal, c.bucket, sub)
		if err != nil {
			return false, err
		}
		if !shown {
			// Neither it nor what is inside it is shown on the pages that
			// lead to it.
			continue
		}
		into.SubBuckets++
		if bucket.ValidateSubBucketParentPath(sub.Name) == nil {
			levels = append(levels, level{parent: sub.Name})
		}
	}
	return true, nil
}

// validNameStart reports whether text can begin the name of a sub-bucket:
// at most 63 lower-case letters, digits and hyphens, the first not a
// hyphen. Nothing begins every name.
func validNameStart(text string) bool {
	if len(text) > 63 {
		return false
	}
	for i := 0; i < len(text); i++ {
		ch := text[i]
		switch {
		case ch >= 'a' && ch <= 'z', ch >= '0' && ch <= '9':
		case ch == '-' && i > 0:
		default:
			return false
		}
	}
	return true
}
