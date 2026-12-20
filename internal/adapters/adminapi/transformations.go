package adminapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/albievan/cactusfs/internal/adapters/adminapi/api"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/ports"
)

// --- name transformations and pages of sub-buckets (PLAN Goal AJ) ---
//
// The name transformations of a bucket (ADR-0044, PLAN AJ.10): the handlers
// translate between the contract and the use cases. TransformService
// authorizes, validates and audits the rules; ActivityService starts a run
// of them over the objects there are. Nothing here decides who may do what.

// transforms is the use case of name transformations, or the answer of a
// node that was not given it.
func (o *operations) transforms() (*app.TransformService, error) {
	if o.h.cfg.Transforms == nil {
		return nil, notYet("transformations")
	}
	return o.h.cfg.Transforms, nil
}

// bucketTransformationsOf maps the transformations of a bucket to the
// contract, in their order; none is an empty list without an owner. The
// owner is named as the contract says - a user, the public ID of a key, how
// they signed in - and never with anything secret.
func bucketTransformationsOf(t bucket.Transformations) api.BucketTransformations {
	out := api.BucketTransformations{Rules: make([]api.TransformRule, 0, len(t.Rules))}
	for _, r := range t.Rules {
		id := r.ID
		out.Rules = append(out.Rules, api.TransformRule{
			Id: &id, Label: stringOrNil(r.Label), Enabled: r.Enabled, Prefix: stringOrNil(r.Prefix), TargetBucket: r.TargetBucket,
			TargetSubBucket: stringOrNil(r.TargetSubBucket), TargetPrefix: stringOrNil(r.TargetPrefix), TargetSuffix: stringOrNil(r.TargetSuffix),
			Pattern: api.NamePattern{
				ItemLength: r.Pattern.ItemLength, ItemClass: api.NamePatternItemClass(r.Pattern.ItemClass),
				SequenceLength: r.Pattern.SequenceLength, Extension: api.NamePatternExtension(r.Pattern.Extension),
			},
		})
	}
	if len(t.Rules) == 0 {
		return out
	}
	out.Owner = &api.TransformOwner{
		User: stringOrNil(t.Owner.User), AccessKeyId: stringOrNil(t.Owner.AccessKeyID), Via: string(t.Owner.Via),
	}
	if !t.SetAt.IsZero() {
		at := t.SetAt.UTC()
		out.SetAt = &at
	}
	return out
}

// transformRulesOf maps the rules of a request to the domain's, in their
// order. Whether they can be kept is the use case's to judge. A target
// prefix or suffix sent empty is none, as if it were left out (PLAN Goal
// AQ: "if the prefix or suffix is empty then ignore").
func transformRulesOf(body api.BucketTransformationsPut) []bucket.TransformRule {
	rules := make([]bucket.TransformRule, 0, len(body.Rules))
	for _, r := range body.Rules {
		rules = append(rules, bucket.TransformRule{
			ID: optional(r.Id), Label: optional(r.Label), Enabled: r.Enabled, Prefix: optional(r.Prefix), TargetBucket: r.TargetBucket,
			TargetSubBucket: optional(r.TargetSubBucket), TargetPrefix: optional(r.TargetPrefix), TargetSuffix: optional(r.TargetSuffix),
			Pattern: bucket.NamePattern{
				ItemLength: r.Pattern.ItemLength, ItemClass: bucket.ItemClass(r.Pattern.ItemClass),
				SequenceLength: r.Pattern.SequenceLength, Extension: bucket.ExtensionRule(r.Pattern.Extension),
			},
		})
	}
	return rules
}

// GetBucketTransformations implements api.StrictServerInterface. A bucket
// without rules is answered with none.
func (o *operations) GetBucketTransformations(ctx context.Context, request api.GetBucketTransformationsRequestObject) (api.GetBucketTransformationsResponseObject, error) {
	transforms, err := o.transforms()
	if err != nil {
		return nil, err
	}
	current, err := transforms.GetLegacy(ctx, who(ctx), request.Bucket)
	if err != nil {
		return nil, err
	}
	return api.GetBucketTransformations200JSONResponse(bucketTransformationsOf(current)), nil
}

// PutBucketTransformations implements api.StrictServerInterface. It answers
// the rules as they are kept, each with its ID.
func (o *operations) PutBucketTransformations(ctx context.Context, request api.PutBucketTransformationsRequestObject) (api.PutBucketTransformationsResponseObject, error) {
	transforms, err := o.transforms()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	for _, r := range request.Body.Rules {
		if r.TargetSubBucket != nil && *r.TargetSubBucket == "" {
			// Absent is the bucket itself; given, it names a sub-bucket
			// (ADR-0045), and "" names none.
			return nil, fmt.Errorf("%w: target_sub_bucket is a path of 1 to %d segments", domain.ErrInvalidArgument, bucket.MaxSubBucketDepth-1)
		}
	}
	kept, err := transforms.PutLegacy(ctx, who(ctx), request.Bucket, transformRulesOf(*request.Body))
	if err != nil {
		return nil, err
	}
	return api.PutBucketTransformations200JSONResponse(bucketTransformationsOf(kept)), nil
}

// DeleteBucketTransformations implements api.StrictServerInterface.
func (o *operations) DeleteBucketTransformations(ctx context.Context, request api.DeleteBucketTransformationsRequestObject) (api.DeleteBucketTransformationsResponseObject, error) {
	transforms, err := o.transforms()
	if err != nil {
		return nil, err
	}
	if err := transforms.Delete(ctx, who(ctx), request.Bucket); err != nil {
		return nil, err
	}
	return api.DeleteBucketTransformations204Response{}, nil
}

// TestBucketTransformations implements api.StrictServerInterface: what each
// enabled rule makes of a name. Its Idempotency-Key is accepted and has no
// effect (keyIgnored): nothing is changed.
func (o *operations) TestBucketTransformations(ctx context.Context, request api.TestBucketTransformationsRequestObject) (api.TestBucketTransformationsResponseObject, error) {
	transforms, err := o.transforms()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	tests, err := transforms.Test(ctx, who(ctx), request.Bucket, request.Body.Name)
	if err != nil {
		return nil, err
	}
	out := api.TestBucketTransformations200JSONResponse{Results: make([]api.TransformTest, 0, len(tests))}
	for _, test := range tests {
		result := api.TransformTest{
			RuleId: test.RuleID, Label: stringOrNil(test.Label), TargetBucket: test.TargetBucket, Matched: test.Matched,
			Reason: stringOrNil(test.Reason), TargetSubBucket: stringOrNil(test.TargetSubBucket),
			TargetPrefix: stringOrNil(test.TargetPrefix), TargetSuffix: stringOrNil(test.TargetSuffix),
		}
		if test.Matched {
			// Present when it matched, empty or not: an empty sequence or
			// extension says the name has none.
			item, sequence, extension, key := test.Item, test.Sequence, test.Extension, test.TargetKey
			result.Item, result.Sequence, result.Extension, result.TargetKey = &item, &sequence, &extension, &key
		}
		out.Results = append(out.Results, result)
	}
	return out, nil
}

// GetBucketTransformationStatus implements api.StrictServerInterface: how
// the transformations stand, as the node that leads says. The reasons are
// a list in reason order.
func (o *operations) GetBucketTransformationStatus(ctx context.Context, request api.GetBucketTransformationStatusRequestObject) (api.GetBucketTransformationStatusResponseObject, error) {
	transforms, err := o.transforms()
	if err != nil {
		return nil, err
	}
	st, err := transforms.Status(ctx, who(ctx), request.Bucket)
	if err != nil {
		return nil, err
	}
	return api.GetBucketTransformationStatus200JSONResponse(transformStatusOf(st)), nil
}

// transformStatusOf maps how the transformations of a bucket stand to the
// contract.
func transformStatusOf(st ports.TransformStatus) api.TransformStatus {
	out := api.TransformStatus{
		State: st.State, Pending: clampInt64(st.Pending), Copied: clampInt64(st.Copied), Already: clampInt64(st.Already),
		Failed: clampInt64(st.Failed), Lost: clampInt64(st.Lost), LastErrorClass: stringOrNil(st.LastErrorClass),
		Skipped: make([]api.TransformSkip, 0, len(st.Skipped)),
	}
	for _, reason := range slices.Sorted(maps.Keys(st.Skipped)) {
		out.Skipped = append(out.Skipped, api.TransformSkip{Reason: reason, Count: clampInt64(st.Skipped[reason])})
	}
	if !st.OldestPendingAt.IsZero() {
		at := st.OldestPendingAt.UTC()
		out.OldestPendingAt = &at
	}
	if !st.LastSuccessAt.IsZero() {
		at := st.LastSuccessAt.UTC()
		out.LastSuccessAt = &at
	}
	return out
}

// clampInt64 is a count as the contract carries it: an int64, never below
// zero.
func clampInt64(n uint64) int64 {
	return int64(min(n, math.MaxInt64))
}

// StartBucketTransformationRun implements api.StrictServerInterface: Run
// now, an activity that is followed at its Location.
func (o *operations) StartBucketTransformationRun(ctx context.Context, request api.StartBucketTransformationRunRequestObject) (api.StartBucketTransformationRunResponseObject, error) {
	if o.h.cfg.Activities == nil {
		return nil, notYet("activities")
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: the request has no body", domain.ErrInvalidArgument)
	}
	in := app.TransformRunInput{Bucket: request.Bucket, RuleID: optional(request.Body.RuleId), Prefix: optional(request.Body.Prefix)}
	a, err := o.h.cfg.Activities.StartTransformRun(ctx, who(ctx), in)
	if err != nil {
		if in.RuleID != "" && errors.Is(err, domain.ErrEntityNotFound) {
			// The contract answers a rule the bucket does not have as a
			// bad request, as one that is not enabled is (400).
			return nil, fmt.Errorf("%w: the bucket has no rule of that ID", domain.ErrInvalidArgument)
		}
		return nil, err
	}
	location := "/api/v1/activities/" + a.ID
	return api.StartBucketTransformationRun202JSONResponse{
		Body:    activityOf(a),
		Headers: api.StartBucketTransformationRun202ResponseHeaders{Location: &location},
	}, nil
}

// ListSubBucketPages implements api.StrictServerInterface: one page of the
// sub-buckets of a bucket (ADR-0043). A limit left out is the most a page
// holds; the use case decides what the caller is shown.
func (o *operations) ListSubBucketPages(ctx context.Context, request api.ListSubBucketPagesRequestObject) (api.ListSubBucketPagesResponseObject, error) {
	subBuckets, err := o.subBuckets()
	if err != nil {
		return nil, err
	}
	var startAfter, prefix, parent string
	limit := 0
	if request.Params.StartAfter != nil {
		startAfter = *request.Params.StartAfter
	}
	if request.Params.Prefix != nil {
		prefix = *request.Params.Prefix
	}
	if request.Params.Parent != nil {
		// Whether the path can hold sub-buckets is the use case's to judge:
		// "" is not one, and is not taken for the first level.
		parent = *request.Params.Parent
		if parent == "" {
			return nil, fmt.Errorf("%w: a parent of sub-buckets is a path of segments joined by '/', at most %d bytes", domain.ErrInvalidArgument, bucket.MaxSubBucketParentBytes)
		}
	}
	// start_after and prefix are about the last segment under the parent
	// (ADR-0039); the use case continues after a whole path.
	if strings.Contains(startAfter, "/") || strings.Contains(prefix, "/") {
		return nil, fmt.Errorf("%w: start_after and prefix are about one segment and hold no /", domain.ErrInvalidArgument)
	}
	if l := request.Params.Limit; l != nil {
		// Zero is the use case's word for "not said"; here it was said.
		if *l < 1 || *l > ports.MaxSubBucketPage {
			return nil, fmt.Errorf("%w: limit must be 1 to %d", domain.ErrInvalidArgument, ports.MaxSubBucketPage)
		}
		limit = *l
	}
	page, err := subBuckets.ListPage(ctx, who(ctx), request.Bucket, parent, underParent(parent, startAfter), prefix, limit)
	if err != nil {
		return nil, err
	}
	out := api.ListSubBucketPages200JSONResponse{Items: make([]api.SubBucketSummary, len(page.SubBuckets))}
	for i, sub := range page.SubBuckets {
		out.Items[i] = api.SubBucketSummary{Name: lastSegment(sub.Name), Path: sub.Name, CreatedAt: sub.CreatedAt}
	}
	if page.Next != "" {
		next := lastSegment(page.Next)
		out.NextStartAfter = &next
	}
	return out, nil
}
