package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// bucketVisibility decides which buckets are a caller's to see: the one
// place where that is decided, for the search and for the list of buckets
// (PLAN Goal R, ADR-0034), so that the two cannot come to see different
// buckets. A bucket is the caller's to see when they may list it, or list a
// sub-bucket of it - the question a listing asks (listRequest) - and every
// bucket is for who may list the buckets (s3:ListAllMyBuckets). It filters
// with Allowed and gates only when nothing is the caller's: a bucket left out
// leaves no record.
type bucketVisibility struct {
	buckets ports.BucketStore
	// policies, when set, is where the policies of all buckets are walked
	// page by page from this node's state; without it the authorizer reads
	// each bucket's policy as it decides.
	policies   ports.BucketPolicies
	subBuckets ports.SubBucketLister
	authz      ports.Authorizer
	clock      ports.Clock
	logger     *slog.Logger
	// limit is the time the decisions of one call may take.
	limit time.Duration
	// what names the call in what is said of it: "search", "list of
	// buckets".
	what string
	// scopes says that the call needs what of each bucket the caller may
	// list even when they may list the buckets (a search, which looks into
	// them); without it, who may list the buckets is given them all with no
	// decision of any one bucket and no reading of their policies.
	scopes bool
}

// visibleBuckets is what of the buckets a caller may see, as decided once
// for a call.
type visibleBuckets struct {
	// buckets are the caller's to see, in name order.
	buckets []bucket.Bucket
	// listAll says that the caller may list the buckets: every bucket is
	// then among them.
	listAll bool
	// may is what of each bucket there is the caller may list.
	may map[string]searchScope
}

// names returns the names of the buckets, in order.
func (v visibleBuckets) names() []string {
	names := make([]string, len(v.buckets))
	for i, b := range v.buckets {
		names[i] = b.Name
	}
	return names
}

// visible returns the buckets that are the caller's to see: those the
// caller may list and, for who may list the buckets, all of them. It
// refuses, through the gate, who may see none.
//
// Every bucket there is gets decided, whatever the caller brought: what this
// costs says nothing of which buckets are theirs. The buckets are listed in
// one consistent read; their policies are then taken from this node's own
// state, which is by then at least as new as the listing, page by page as
// the decisions come to them - not from the leader bucket by bucket - and
// every decision is the authorizer's, made from them. A call keeps a
// decision of every bucket and the policies of one page, never those of all
// buckets. Who is bound by no bucket policy, the root identity, causes no
// reading at all. The context must be a request scope (WithRequestScope).
func (v bucketVisibility) visible(ctx context.Context, principal iam.Principal) (visibleBuckets, error) {
	all, err := v.buckets.ListBuckets(ctx)
	if err != nil {
		return visibleBuckets{}, err
	}
	// The store lists in name order; the walk of the policies depends on it.
	sort.Slice(all, func(i, j int) bool { return all[i].Name < all[j].Name })
	out := visibleBuckets{may: make(map[string]searchScope, len(all))}
	// The names of buckets are for who may list the buckets.
	if out.listAll, err = v.authz.Allowed(ctx, iam.Request{Principal: principal, Action: iam.ActionListAllMyBuckets}); err != nil {
		return visibleBuckets{}, err
	}
	if out.listAll && !v.scopes {
		out.buckets = all
		return out, nil
	}
	// From here on the authorizer takes the policies of the buckets from a
	// walk of them all, begun after the listing above.
	if v.policies != nil {
		primeBucketPolicies(ctx, v.policies)
	}
	// Deciding is work in this node's memory, and still it is given no more
	// than the time of a call; the time is looked at before every bucket,
	// and a decision reads a page of policies at the most. When the time is
	// not enough the call fails. It cannot stop and say where: a place among
	// buckets that are not the caller's must not be told, and a call that
	// went on from such a place would have to decide every bucket again.
	// What the authorizer has parsed until then it remembers, so the same
	// call made again gets further - unless nothing was left to parse.
	deciding := v.clock.Now()
	out.buckets = make([]bucket.Bucket, 0, len(all))
	for _, b := range all {
		if err = ctx.Err(); err != nil {
			return visibleBuckets{}, err
		}
		if v.clock.Now().Sub(deciding) >= v.limit {
			return visibleBuckets{}, fmt.Errorf("%w: %w: the buckets could not be decided in the time of a %s", domain.ErrUnavailable, domain.ErrTooManyBuckets, v.what)
		}
		var into searchScope
		if into, err = v.mayList(ctx, principal, out.may, b.Name, deciding); err != nil {
			return visibleBuckets{}, err
		}
		if into.some() || out.listAll {
			out.buckets = append(out.buckets, b)
		}
	}
	if len(out.buckets) == 0 && !out.listAll {
		// Nothing is the caller's to see, and they are told so - once,
		// through the gate, which audits it - instead of being shown an
		// empty answer.
		if err = v.authz.Authorize(ctx, iam.Request{Principal: principal, Action: iam.ActionListAllMyBuckets}); err != nil {
			return visibleBuckets{}, err
		}
	}
	return out, nil
}

// mayList reports what of a bucket the caller may list: all of it, or the
// sub-buckets they may list, or nothing, and remembers it in may. This is
// the one place where it is decided. It filters and does not gate: a bucket
// or a sub-bucket that is left out leaves no record.
//
// In a call that walks the policies of all buckets the policy this decision
// reads is the one the walk of this node's state comes by, and so are the
// sub-buckets; nothing is asked of the leader. since is when the call began
// deciding: the time of the call is counted from it.
func (v bucketVisibility) mayList(ctx context.Context, principal iam.Principal, may map[string]searchScope, bucketName string, since time.Time) (searchScope, error) {
	if into, known := may[bucketName]; known {
		return into, nil
	}
	allowed, err := v.authz.Allowed(ctx, listRequest(principal, bucketName))
	damaged := false
	switch {
	case errors.Is(err, domain.ErrIntegrity):
		// The stored policy of this bucket is damaged, which the
		// authorizer has logged. A listing of the bucket is refused for
		// that; the call goes on without it rather than fail for every
		// bucket there is. Only a damaged document reads so: when the
		// policies cannot be read at all - damage to the store included -
		// the authorizer says domain.ErrUnavailable, and the call fails.
		// Its sub-buckets are not looked at: every decision about them
		// reads the same damaged policy.
		allowed, damaged = false, true
	case err != nil:
		return searchScope{}, err
	}
	into := searchScope{whole: allowed}
	if !allowed && !damaged {
		if into.prefixes, err = v.subBucketsMayList(ctx, principal, bucketName, since); err != nil {
			return searchScope{}, err
		}
	}
	may[bucketName] = into
	return into, nil
}

// subBucketsMayList returns, in order, the prefixes of the sub-buckets of a
// bucket the caller may list. Each is decided by the authorizer as a listing
// of the bucket with that prefix is (ObjectService.List), from the
// sub-buckets as they were read here: the bucket's policy and the
// sub-bucket's both have their say, and a Deny in either wins.
//
// A bucket may have any number of sub-buckets (ADR-0043): they are read a
// page of ports.MaxSubBucketPage at a time, and the authorizer is told each
// page as it was read, never as all there is. No page is begun once the
// time of the call, counted from since, is spent: the call then fails, as
// it does when the buckets cannot be decided in time - with an error that
// wraps errSubBucketsOutOfTime when nothing the caller may see was found by
// then, which a search of one named bucket takes for nothing seen.
func (v bucketVisibility) subBucketsMayList(ctx context.Context, principal iam.Principal, bucketName string, since time.Time) ([]string, error) {
	if v.subBuckets == nil {
		return nil, nil
	}
	var prefixes []string
	after := ""
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if after != "" && v.clock.Now().Sub(since) >= v.limit {
			if len(prefixes) == 0 {
				// Nothing found that the caller may see: a caller of one
				// named bucket is then refused (Search), never told that
				// the bucket is there.
				return nil, fmt.Errorf("%w: %w: %w in a %s", domain.ErrUnavailable, domain.ErrTooManyBuckets, errSubBucketsOutOfTime, v.what)
			}
			return nil, fmt.Errorf("%w: %w: the sub-buckets of a bucket could not be decided in the time of a %s", domain.ErrUnavailable, domain.ErrTooManyBuckets, v.what)
		}
		subs, more, err := v.subBuckets.ListSubBucketsPage(ctx, bucketName, "", after, "", ports.MaxSubBucketPage)
		switch {
		case errors.Is(err, domain.ErrBucketNotFound):
			// Deleted since the buckets were listed.
			return nil, nil
		case errors.Is(err, domain.ErrIntegrity):
			// The stored sub-buckets of this bucket are damaged: the call goes
			// on without them, as without a bucket whose policy is.
			if v.logger != nil {
				v.logger.ErrorContext(ctx, fmt.Sprintf("the sub-buckets of a bucket cannot be read; a %s leaves them out", v.what),
					slog.String("bucket", bucketName), slog.Any("error", err))
			}
			return nil, nil
		case err != nil:
			return nil, err
		}
		// The authorizer decides from the same reading. The lister may read
		// this node's own copy of the state, which can be behind the
		// leader: no page of it is taken for all there is, and a
		// sub-bucket it does not hold is read from the leader when asked
		// about (ADR-0043).
		primeSubBuckets(ctx, bucketName, "", subs, false)
		for _, sub := range subs {
			listing := listRequest(principal, bucketName)
			listing.ListPrefix = sub.Prefix()
			allowed, err := v.authz.Allowed(ctx, listing)
			switch {
			case errors.Is(err, domain.ErrIntegrity):
				// The stored policy of this sub-bucket is damaged, which the
				// authorizer has logged; a listing of it is refused.
				continue
			case err != nil:
				return nil, err
			case allowed:
				prefixes = append(prefixes, sub.Prefix())
			}
		}
		if more == "" {
			break
		}
		after = more
	}
	sort.Strings(prefixes)
	return prefixes, nil
}
