package app

import (
	"context"
	"errors"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// levelSight is what a caller is shown of one level of sub-buckets - the
// first level of a bucket, or those inside one sub-bucket - as a page of
// that level shows it (SubBucketService.listPage). A search (PLAN BB.2) and
// a count (PLAN BC.1) decide by it, so that neither shows nor counts a
// sub-bucket the pages would not show.
type levelSight struct {
	// everything: the caller may list the sub-buckets of the level, which
	// follows from listing its keys unless a Deny of s3:ListSubBuckets
	// says otherwise; every sub-bucket of it is shown.
	everything bool
	// refused: the caller may list the keys of the level and is denied its
	// sub-buckets; none is shown.
	refused bool
}

// decideLevelSight decides what the caller is shown of the level inside
// parent ("" for the first level) of a bucket. It filters and does not
// gate: nothing is audited. A damaged policy shows nothing it decides.
func decideLevelSight(ctx context.Context, authz ports.Authorizer, principal iam.Principal, bucketName, parent string) (levelSight, error) {
	asked := bucketRequest(principal, iam.ActionListSubBuckets, bucketName)
	whole := levelListing(principal, bucketName, parent)
	asked.Follows = &whole
	everything, err := allowedOrDamaged(ctx, authz, asked)
	if err != nil || everything {
		return levelSight{everything: everything}, err
	}
	listsLevel, err := allowedOrDamaged(ctx, authz, whole)
	return levelSight{refused: listsLevel}, err
}

// shows reports whether the caller is shown a sub-bucket of the level:
// every one when the level is theirs, none when it is refused them, and
// otherwise each whose keys they may list, as a listing with its prefix
// decides (the policies of the bucket and of the chain of sub-buckets it is
// in, a Deny in any of them winning).
func (l levelSight) shows(ctx context.Context, authz ports.Authorizer, principal iam.Principal, bucketName string, sub bucket.SubBucket) (bool, error) {
	switch {
	case l.everything:
		return true, nil
	case l.refused:
		return false, nil
	}
	listing := listRequest(principal, bucketName)
	listing.ListPrefix = sub.Prefix()
	return allowedOrDamaged(ctx, authz, listing)
}

// allowedOrDamaged asks the authorizer whether it would allow the request,
// taking a damaged policy - which the authorizer has logged - for a "no".
func allowedOrDamaged(ctx context.Context, authz ports.Authorizer, req iam.Request) (bool, error) {
	allowed, err := authz.Allowed(ctx, req)
	if errors.Is(err, domain.ErrIntegrity) {
		return false, nil
	}
	return allowed, err
}
