package adminapi

import (
	"context"
	"fmt"

	"github.com/albievan/cactusfs/internal/adapters/adminapi/api"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
)

// --- name transformations of every version (PLAN AS.8, ADR-0049) ---
//
// /buckets/{bucket}/transformation-rules carries rules of every version: a
// pattern or a name builder, a scope, a target with a template. The handlers
// only translate between the contract and the use cases, which authorize,
// validate and audit; /transformations keeps its form and answers 409 for
// rules of version 4 (TransformService.GetLegacy, PutLegacy).

// transformationRulesOf maps the transformations of a bucket to the
// contract of every version, in their order; none is an empty list without
// an owner.
func transformationRulesOf(t bucket.Transformations) api.TransformationRules {
	version := max(t.Version, bucket.TransformationsVersion)
	out := api.TransformationRules{Version: &version, Rules: make([]api.TransformRuleV2, 0, len(t.Rules))}
	for _, r := range t.Rules {
		out.Rules = append(out.Rules, transformRuleV2Of(r))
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

// transformRuleV2Of maps one rule to the contract.
func transformRuleV2Of(r bucket.TransformRule) api.TransformRuleV2 {
	id, numbered := r.ID, r.Numbered()
	out := api.TransformRuleV2{
		Id: &id, Label: stringOrNil(r.Label), Enabled: r.Enabled, Numbered: &numbered,
		Scope: api.TransformScope{Prefix: stringOrNil(r.Prefix)},
		Target: api.TransformTarget{
			Bucket: r.TargetBucket, SubBucket: stringOrNil(r.TargetSubBucket), Prefix: stringOrNil(r.TargetPrefix),
			Suffix: stringOrNil(r.TargetSuffix), Template: stringOrNil(r.TargetTemplate),
		},
	}
	if r.ExcludeNested {
		out.Scope.ExcludeNested = &r.ExcludeNested
	}
	if r.Name != nil {
		out.Name = nameBuilderOf(*r.Name)
		return out
	}
	out.Pattern = &api.NamePattern{
		ItemLength: r.Pattern.ItemLength, ItemClass: api.NamePatternItemClass(r.Pattern.ItemClass),
		SequenceLength: r.Pattern.SequenceLength, Extension: api.NamePatternExtension(r.Pattern.Extension),
	}
	return out
}

// nameBuilderOf maps a name builder to the contract.
func nameBuilderOf(b bucket.NameBuilder) *api.NameBuilder {
	out := &api.NameBuilder{Extension: api.NameBuilderExtension(b.Extension), Parts: make([]api.NamePart, 0, len(b.Parts))}
	if b.ItemFrom != "" {
		from := api.NameBuilderItemFrom(b.ItemFrom)
		out.ItemFrom = &from
	}
	for _, p := range b.Parts {
		part := api.NamePart{Role: api.NamePartRole(p.Role), Text: stringOrNil(p.Text)}
		if p.Length != 0 {
			length := p.Length
			part.Length = &length
		}
		if p.Rest {
			rest := true
			part.Rest = &rest
		}
		if p.Class != "" {
			class := api.NamePartClass(p.Class)
			part.Class = &class
		}
		out.Parts = append(out.Parts, part)
	}
	return out
}

// transformRuleOf maps a rule of a request to the domain's. Whether it can
// be kept is the use case's to judge; a target prefix or suffix, or a
// template, sent empty is none, as if it were left out. A target sub-bucket
// sent empty names none and is refused, as /transformations refuses it.
func transformRuleOf(r api.TransformRuleV2) (bucket.TransformRule, error) {
	if r.Target.SubBucket != nil && *r.Target.SubBucket == "" {
		return bucket.TransformRule{}, fmt.Errorf("%w: target.sub_bucket is a path of 1 to %d segments", domain.ErrInvalidArgument, bucket.MaxSubBucketDepth-1)
	}
	rule := bucket.TransformRule{
		ID: optional(r.Id), Label: optional(r.Label), Enabled: r.Enabled,
		Prefix: optional(r.Scope.Prefix), ExcludeNested: optional(r.Scope.ExcludeNested),
		TargetBucket: r.Target.Bucket, TargetSubBucket: optional(r.Target.SubBucket), TargetPrefix: optional(r.Target.Prefix),
		TargetSuffix: optional(r.Target.Suffix), TargetTemplate: optional(r.Target.Template),
	}
	if p := r.Pattern; p != nil {
		rule.Pattern = bucket.NamePattern{
			ItemLength: p.ItemLength, ItemClass: bucket.ItemClass(p.ItemClass), SequenceLength: p.SequenceLength,
			Extension: bucket.ExtensionRule(p.Extension),
		}
	}
	if b := r.Name; b != nil {
		builder := bucket.NameBuilder{Extension: bucket.ExtensionRule(b.Extension), Parts: make([]bucket.NamePart, 0, len(b.Parts))}
		if b.ItemFrom != nil {
			builder.ItemFrom = bucket.ItemSource(*b.ItemFrom)
		}
		for _, p := range b.Parts {
			part := bucket.NamePart{Length: optional(p.Length), Rest: optional(p.Rest), Role: bucket.PartRole(p.Role), Text: optional(p.Text)}
			if p.Class != nil {
				part.Class = bucket.CharClass(*p.Class)
			}
			builder.Parts = append(builder.Parts, part)
		}
		rule.Name = &builder
	}
	return rule, nil
}

// GetBucketTransformationRules implements api.StrictServerInterface.
func (o *operations) GetBucketTransformationRules(ctx context.Context, request api.GetBucketTransformationRulesRequestObject) (api.GetBucketTransformationRulesResponseObject, error) {
	transforms, err := o.transforms()
	if err != nil {
		return nil, err
	}
	current, err := transforms.Get(ctx, who(ctx), request.Bucket)
	if err != nil {
		return nil, err
	}
	return api.GetBucketTransformationRules200JSONResponse(transformationRulesOf(current)), nil
}

// PutBucketTransformationRules implements api.StrictServerInterface. It
// answers the rules as they are kept, each with its ID.
func (o *operations) PutBucketTransformationRules(ctx context.Context, request api.PutBucketTransformationRulesRequestObject) (api.PutBucketTransformationRulesResponseObject, error) {
	transforms, err := o.transforms()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	rules := make([]bucket.TransformRule, 0, len(request.Body.Rules))
	for _, r := range request.Body.Rules {
		rule, err := transformRuleOf(r)
		if err != nil {
			return nil, err
		}
		rules = append(rules, rule)
	}
	kept, err := transforms.Put(ctx, who(ctx), request.Bucket, rules)
	if err != nil {
		return nil, err
	}
	return api.PutBucketTransformationRules200JSONResponse(transformationRulesOf(kept)), nil
}

// DeleteBucketTransformationRules implements api.StrictServerInterface.
func (o *operations) DeleteBucketTransformationRules(ctx context.Context, request api.DeleteBucketTransformationRulesRequestObject) (api.DeleteBucketTransformationRulesResponseObject, error) {
	transforms, err := o.transforms()
	if err != nil {
		return nil, err
	}
	if err := transforms.Delete(ctx, who(ctx), request.Bucket); err != nil {
		return nil, err
	}
	return api.DeleteBucketTransformationRules204Response{}, nil
}

// TestBucketTransformationRules implements api.StrictServerInterface: what
// each enabled rule of the bucket, or the draft rule given, makes of a name.
// Its Idempotency-Key is accepted and has no effect (keyIgnored): nothing
// is changed.
func (o *operations) TestBucketTransformationRules(ctx context.Context, request api.TestBucketTransformationRulesRequestObject) (api.TestBucketTransformationRulesResponseObject, error) {
	transforms, err := o.transforms()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	var tests []app.TransformTest
	if request.Body.Rule != nil {
		draft, err := transformRuleOf(*request.Body.Rule)
		if err != nil {
			return nil, err
		}
		test, err := transforms.TestDraft(ctx, who(ctx), request.Bucket, request.Body.Name, draft)
		if err != nil {
			return nil, err
		}
		tests = []app.TransformTest{test}
	} else if tests, err = transforms.Test(ctx, who(ctx), request.Bucket, request.Body.Name); err != nil {
		return nil, err
	}
	out := api.TestBucketTransformationRules200JSONResponse{Results: make([]api.TransformRuleTest, 0, len(tests))}
	for _, test := range tests {
		out.Results = append(out.Results, transformRuleTestOf(test))
	}
	return out, nil
}

// transformRuleTestOf maps what a rule made of a name to the contract.
func transformRuleTestOf(test app.TransformTest) api.TransformRuleTest {
	result := api.TransformRuleTest{
		Label: stringOrNil(test.Label), TargetBucket: test.TargetBucket, Matched: test.Matched, Numbered: test.Numbered,
		Reason: stringOrNil(test.Reason), TargetSubBucket: stringOrNil(test.TargetSubBucket), TargetTemplate: stringOrNil(test.TargetTemplate),
	}
	if test.RuleID != "" {
		id := test.RuleID
		result.RuleId = &id
	}
	if !test.Matched {
		return result
	}
	// Present when it matched, empty or not: an empty sequence or
	// extension says the name has none.
	item, sequence, extension, key := test.Item, test.Sequence, test.Extension, test.TargetKey
	result.Item, result.Sequence, result.Extension, result.TargetKey = &item, &sequence, &extension, &key
	if len(test.Subs) > 0 {
		subs := append([]string(nil), test.Subs...)
		result.Subs = &subs
	}
	if test.Numbered {
		n := clampInt64(test.Number)
		result.Number = &n
	}
	if len(test.Warnings) > 0 {
		warnings := append([]string(nil), test.Warnings...)
		result.Warnings = &warnings
	}
	return result
}
