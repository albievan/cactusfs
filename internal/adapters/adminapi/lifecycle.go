package adminapi

import (
	"context"
	"fmt"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/albievan/cactusfs/internal/adapters/adminapi/api"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
)

// The lifecycle rules of a bucket (ADR-0013, PLAN AJ.1): the document S3's
// ?lifecycle reads and writes, through the same use case. The handlers
// translate; BucketService authorizes, validates and audits.

// bucketLifecycleOf maps the rules of a bucket to the contract, in their
// order; none is an empty list. A field that does nothing is left out.
func bucketLifecycleOf(rules *bucket.Lifecycle) api.BucketLifecycle {
	out := api.BucketLifecycle{Rules: []api.LifecycleRule{}}
	if rules == nil {
		return out
	}
	for _, r := range rules.Rules {
		rule := api.LifecycleRule{
			Id: stringOrNil(r.ID), Enabled: r.Enabled, Prefix: stringOrNil(r.Prefix),
			ExpirationDays: daysOrNil(r.ExpirationDays), NoncurrentDays: daysOrNil(r.NoncurrentDays),
			AbortIncompleteDays: daysOrNil(r.AbortIncompleteDays),
		}
		if !r.ExpirationDate.IsZero() {
			rule.ExpirationDate = &openapi_types.Date{Time: r.ExpirationDate.UTC()}
		}
		if r.ExpiredObjectDeleteMarker {
			marker := true
			rule.ExpiredObjectDeleteMarker = &marker
		}
		out.Rules = append(out.Rules, rule)
	}
	return out
}

// daysOrNil is a number of days as the contract gives it: left out when it
// is none.
func daysOrNil(days int) *int {
	if days == 0 {
		return nil
	}
	return &days
}

// lifecycleOf maps the rules of a request to the domain's. Whether they can
// be kept is the use case's to judge (bucket.Lifecycle.Validate); a date is
// midnight UTC of its day, as the decoder reads it. A number of days the
// contract's minimum refuses (0 or less), or the zero date, would read as
// "not set" in the domain's rule and be dropped without a word: it is
// refused here, as the contract says it is.
func lifecycleOf(body api.BucketLifecyclePut) (*bucket.Lifecycle, error) {
	rules := &bucket.Lifecycle{Rules: make([]bucket.LifecycleRule, 0, len(body.Rules))}
	for i, r := range body.Rules {
		for _, days := range []*int{r.ExpirationDays, r.NoncurrentDays, r.AbortIncompleteDays} {
			if days != nil && *days < 1 {
				return nil, fmt.Errorf("%w: lifecycle: rule %d: a number of days is at least 1", domain.ErrInvalidArgument, i)
			}
		}
		if r.ExpirationDate != nil && r.ExpirationDate.IsZero() {
			return nil, fmt.Errorf("%w: lifecycle: rule %d: the expiration date is not a day", domain.ErrInvalidArgument, i)
		}
		rule := bucket.LifecycleRule{
			ID: optional(r.Id), Enabled: r.Enabled, Prefix: optional(r.Prefix),
			ExpirationDays: optional(r.ExpirationDays), ExpiredObjectDeleteMarker: optional(r.ExpiredObjectDeleteMarker),
			NoncurrentDays: optional(r.NoncurrentDays), AbortIncompleteDays: optional(r.AbortIncompleteDays),
		}
		if r.ExpirationDate != nil {
			rule.ExpirationDate = r.ExpirationDate.UTC()
		}
		rules.Rules = append(rules.Rules, rule)
	}
	return rules, nil
}

// GetBucketLifecycle implements api.StrictServerInterface. A bucket without
// rules is answered with none.
func (o *operations) GetBucketLifecycle(ctx context.Context, request api.GetBucketLifecycleRequestObject) (api.GetBucketLifecycleResponseObject, error) {
	rules, err := o.h.cfg.Buckets.Lifecycle(ctx, who(ctx), request.Bucket)
	if err != nil {
		return nil, err
	}
	return api.GetBucketLifecycle200JSONResponse(bucketLifecycleOf(rules)), nil
}

// PutBucketLifecycle implements api.StrictServerInterface. It answers the
// rules as they are kept.
func (o *operations) PutBucketLifecycle(ctx context.Context, request api.PutBucketLifecycleRequestObject) (api.PutBucketLifecycleResponseObject, error) {
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	rules, err := lifecycleOf(*request.Body)
	if err != nil {
		return nil, err
	}
	if err := o.h.cfg.Buckets.SetLifecycle(ctx, who(ctx), request.Bucket, rules); err != nil {
		return nil, err
	}
	return api.PutBucketLifecycle200JSONResponse(bucketLifecycleOf(rules)), nil
}

// DeleteBucketLifecycle implements api.StrictServerInterface: setting no
// rules, as S3's DeleteBucketLifecycle is.
func (o *operations) DeleteBucketLifecycle(ctx context.Context, request api.DeleteBucketLifecycleRequestObject) (api.DeleteBucketLifecycleResponseObject, error) {
	if err := o.h.cfg.Buckets.SetLifecycle(ctx, who(ctx), request.Bucket, nil); err != nil {
		return nil, err
	}
	return api.DeleteBucketLifecycle204Response{}, nil
}
