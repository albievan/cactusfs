package app_test

import (
	"errors"
	"testing"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
)

// TestASubBucketFollowsItsBucket (PLAN Goal AB, ADR-0038): who holds the
// built-in read-write role - and no sub-bucket action - may list a bucket's
// sub-buckets, make one without a policy and remove an empty one, as they
// may list, write and delete its keys; they may not give one a policy, nor
// read one; and an explicit Deny of a sub-bucket action holds whatever the
// bucket allows.
func TestASubBucketFollowsItsBucket(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newSubBucketFixture(t)
	writer := iam.Principal{AccessKeyID: "W", User: "cactuscd", Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleReadWrite]}}

	made, err := f.subs.Create(ctx, writer, "site", "reports", nil)
	if err != nil || made.Name != "reports" {
		t.Fatalf("Create without a policy by read-write = %+v, %v", made, err)
	}
	listed, err := f.subs.List(ctx, writer, "site")
	if err != nil || len(listed) != 1 || listed[0].Name != "reports" {
		t.Errorf("List by read-write = %+v, %v", listed, err)
	}
	policy := []byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam:::user/bob"},"Action":"s3:GetObject","Resource":"arn:aws:s3:::site/drafts/*"}]}`)
	if _, err := f.subs.Create(ctx, writer, "site", "drafts", policy); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("Create with a policy by read-write = %v, want access denied: a policy gives others access", err)
	}
	if _, err := f.subs.Put(ctx, writer, "site", "reports", nil); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("Put of a sub-bucket's policy by read-write = %v, want access denied", err)
	}
	if _, err := f.subs.Get(ctx, writer, "site", "reports"); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("Get of a policy by read-write, who may not read the bucket's = %v", err)
	}
	if err := f.subs.Delete(ctx, writer, "site", "reports"); err != nil {
		t.Errorf("Delete of an empty sub-bucket by read-write = %v", err)
	}
	// The change is recorded as the sub-bucket's action, by its caller.
	var made1, deleted int
	for _, r := range f.records(t) {
		if r.Actor == "user/cactuscd" && r.Outcome == audit.Succeeded {
			switch r.Action {
			case string(iam.ActionPutSubBucket):
				made1++
			case string(iam.ActionDeleteSubBucket):
				deleted++
			}
		}
	}
	if made1 != 1 || deleted != 1 {
		t.Errorf("recorded %d creations and %d deletions, want one each", made1, deleted)
	}

	// An explicit Deny of making sub-buckets holds though the keys may be written.
	denied := writer
	denied.User = "nosubs"
	denied.Policies = append(append([]iam.Document(nil), writer.Policies...), iam.Document{Version: iam.PolicyVersion, Statements: []iam.Statement{
		{Effect: iam.Deny, Actions: []string{"s3:PutSubBucket", "s3:DeleteSubBucket", "s3:ListSubBuckets"}, Resources: []string{"*"}},
	}})
	if _, err := f.subs.Create(ctx, denied, "site", "other", nil); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("Create under an explicit Deny = %v", err)
	}
	if _, err := f.subs.Create(ctx, writer, "site", "kept", nil); err != nil {
		t.Fatal(err)
	}
	if got, err := f.subs.List(ctx, denied, "site"); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("List under an explicit Deny of s3:ListSubBuckets = %+v, %v, want access denied", got, err)
	}
	// The explanation agrees with the gate.
	followsList := iam.Request{Principal: denied, Action: iam.ActionListBucket, Resource: iam.Resource{Bucket: "site"}}
	listAsked := iam.Request{Principal: denied, Action: iam.ActionListSubBuckets, Resource: iam.Resource{Bucket: "site"}, Follows: &followsList}
	if e, err := app.NewExplainer(f.authz).Explain(ctx, listAsked); err != nil || e.Err() == nil {
		t.Errorf("the explanation of a denied listing = %+v, %v, want refused", e, err)
	}
	// Who may not write the keys may not make one: read-only.
	reader := iam.Principal{AccessKeyID: "RO", User: "ro", Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleReadOnly]}}
	if _, err := f.subs.Create(ctx, reader, "site", "mine", nil); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("Create by read-only = %v", err)
	}
	// "Who may do this?" says the same as the gate: the explanation follows too.
	explain := app.NewExplainer(f.authz)
	follows := iam.Request{Principal: writer, Action: iam.ActionPutObject, Resource: iam.Resource{Bucket: "site", Key: "x/"}}
	asked := iam.Request{Principal: writer, Action: iam.ActionPutSubBucket, Resource: iam.Resource{Bucket: "site"}, Follows: &follows}
	if e, err := explain.Explain(ctx, asked); err != nil || e.Err() != nil {
		t.Errorf("the explanation of a request that follows an allowed one = %+v, %v", e, err)
	}
}

// TestWhoMayDoThisFollowsASubBucketsBucket (ADR-0038): "Who may do this?"
// answers listing a bucket's sub-buckets and reading a sub-bucket's policy as
// the gate decides them - by the bucket's actions when nothing names them.
func TestWhoMayDoThisFollowsASubBucketsBucket(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newExplainFixture(t)
	// rita holds read-only: she may list "site", and no sub-bucket action.
	for _, c := range []struct {
		action iam.Action
		want   bool
	}{
		{iam.ActionListSubBuckets, true},
		{iam.ActionGetSubBucketPolicy, false},
	} {
		got, err := f.explain.Explain(ctx, f.ops, app.ExplainRequest{User: "rita", Action: c.action, Bucket: "site"})
		if err != nil || got.Allowed != c.want {
			t.Errorf("Who may %s for rita = %+v, %v; want allowed %v", c.action, got, err, c.want)
		}
	}
}

// TestFollowingNeverRemovesAPolicy (ADR-0038, after its review): a sub-bucket
// whose own policy denies a read-write user cannot be removed by that user -
// that would remove the Deny - but by who holds s3:DeleteSubBucket; and an
// API key whose bound does not allow writing makes no sub-bucket, however
// its owner may write.
func TestFollowingNeverRemovesAPolicy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newSubBucketFixture(t)
	writer := iam.Principal{AccessKeyID: "W", User: "cactuscd", Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleReadWrite]}}
	f.register(t, "site", map[string]string{
		"incoming": `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"AWS":"arn:aws:iam:::user/cactuscd"},"Action":"s3:PutObject","Resource":"arn:aws:s3:::site/incoming/*"}]}`,
	})
	if err := f.subs.Delete(ctx, writer, "site", "incoming"); !errors.Is(err, domain.ErrConflict) {
		t.Errorf("Delete of a sub-bucket with a policy by read-write = %v, want a conflict", err)
	}
	refusedForItsPolicy := 0
	for _, r := range f.records(t) {
		if r.Actor == "user/cactuscd" && r.Action == string(iam.ActionDeleteSubBucket) && r.Outcome == audit.Failed {
			refusedForItsPolicy++
		}
	}
	if refusedForItsPolicy != 1 {
		t.Errorf("%d failed records of the refused removal, want 1", refusedForItsPolicy)
	}
	if _, err := f.subs.Get(ctx, subAdmin, "site", "incoming"); err != nil {
		t.Errorf("the sub-bucket is gone after a refused removal: %v", err)
	}
	if err := f.subs.Delete(ctx, subAdmin, "site", "incoming"); err != nil {
		t.Errorf("Delete by who holds s3:DeleteSubBucket = %v", err)
	}

	readOnlyBound := iam.BuiltInPolicies()[iam.RoleReadOnly]
	bound := writer
	bound.AccessKeyID, bound.Boundary = "WB", &readOnlyBound
	if _, err := f.subs.Create(ctx, bound, "site", "mine", nil); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("Create by a key bound to reading = %v, want access denied", err)
	}
}
