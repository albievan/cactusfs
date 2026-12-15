package iam_test

import (
	"errors"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/iam"
)

// Nested sub-buckets (ADR-0039): a key of "reports/2026/q1/k" is in
// "reports", "reports/2026" and "reports/2026/q1", and the policy of each
// that is registered has its say. Together they are one source: a Deny in
// any refuses, an Allow in any allows.

func TestNestedSubBucketPolicies(t *testing.T) {
	t.Parallel()
	statement := func(effect, principal, action, path string) string {
		return subDocument(subStatement(effect, principal, `"`+action+`"`, `"arn:aws:s3:::site/`+path+`/*"`))
	}
	outerAllows := mustSubBucketPolicy(t, statement("Allow", aliceARN, "s3:GetObject", "reports"), "site", "reports")
	outerDenies := mustSubBucketPolicy(t, statement("Deny", aliceARN, "s3:GetObject", "reports"), "site", "reports")
	innerAllows := mustSubBucketPolicy(t, statement("Allow", aliceARN, "s3:GetObject", "reports/2026"), "site", "reports/2026")
	innerDenies := mustSubBucketPolicy(t, statement("Deny", aliceARN, "s3:GetObject", "reports/2026"), "site", "reports/2026")
	innerDeniesAll := mustSubBucketPolicy(t, statement("Deny", `"*"`, "s3:GetObject", "reports/2026"), "site", "reports/2026")
	deepestAllows := mustSubBucketPolicy(t, statement("Allow", aliceARN, "s3:GetObject", "reports/2026/q1"), "site", "reports/2026/q1")
	public := mustBucketPolicy(t, publicRead, "site")

	alice := iam.Principal{AccessKeyID: "A", User: "alice"}
	nobody := iam.Principal{}
	deep := iam.Resource{Bucket: "site", Key: "reports/2026/q1/k.csv"}
	middle := iam.Resource{Bucket: "site", Key: "reports/2026/k.csv"}
	outer := iam.Resource{Bucket: "site", Key: "reports/k.csv"}

	tests := []struct {
		name      string
		principal iam.Principal
		bucket    *iam.BucketPolicy
		first     *iam.SubBucketPolicy
		others    []*iam.SubBucketPolicy
		resource  iam.Resource
		source    iam.Source
		allowed   bool
	}{
		{"the outermost allows a key two levels in", alice, nil, outerAllows, []*iam.SubBucketPolicy{innerAllows}, deep, iam.SourceSubBucket, true},
		{"only the innermost allows", alice, nil, nil, []*iam.SubBucketPolicy{deepestAllows}, deep, iam.SourceSubBucket, true},
		{"the outer denies what the inner allows", alice, nil, outerDenies, []*iam.SubBucketPolicy{innerAllows}, middle, iam.SourceSubBucket, false},
		{"the inner denies what the outer allows", alice, nil, outerAllows, []*iam.SubBucketPolicy{innerDenies}, middle, iam.SourceSubBucket, false},
		{"a Deny in the middle of three", alice, nil, outerAllows, []*iam.SubBucketPolicy{innerDenies, deepestAllows}, deep, iam.SourceSubBucket, false},
		{"an inner policy is silent outside it", alice, nil, outerAllows, []*iam.SubBucketPolicy{innerDenies}, outer, iam.SourceSubBucket, true},
		{"nothing allows", alice, nil, nil, []*iam.SubBucketPolicy{nil, innerDenies}, outer, iam.SourceNone, false},
		{"anonymous: no Allow of any level lets them in", nobody, nil, outerAllows, []*iam.SubBucketPolicy{innerAllows}, middle, iam.SourceRule, false},
		{"anonymous: a public bucket", nobody, public, outerAllows, nil, middle, iam.SourceBucket, true},
		{"anonymous: a private nested sub-bucket of a public bucket", nobody, public, nil, []*iam.SubBucketPolicy{innerDeniesAll}, deep, iam.SourceSubBucket, false},
	}
	for _, tt := range tests {
		req := iam.Request{
			Principal: tt.principal, Action: iam.ActionGetObject, Resource: tt.resource,
			BucketPolicy: tt.bucket, SubBucketPolicy: tt.first, SubBucketPolicies: tt.others, Now: policyNow,
		}
		source, err := iam.Evaluate(req)
		if (err == nil) != tt.allowed || source != tt.source {
			t.Errorf("%s: %s, %v; want %s, allowed %v", tt.name, source, err, tt.source, tt.allowed)
		}
		if err != nil && !errors.Is(err, domain.ErrAccessDenied) {
			t.Errorf("%s: %v is no denial", tt.name, err)
		}
		if decided := iam.Decide(req); (decided == nil) != (err == nil) {
			t.Errorf("%s: Decide says %v, Evaluate %v", tt.name, decided, err)
		}
	}

	// An explanation reads every level whole and names the sub-bucket of
	// each statement it cites.
	got := iam.Explain(iam.Request{
		Principal: alice, Action: iam.ActionGetObject, Resource: deep, Now: policyNow,
		SubBucketPolicy: outerAllows, SubBucketPolicies: []*iam.SubBucketPolicy{innerDenies, deepestAllows},
	})
	want := []iam.CitedStatement{
		citeIn("reports", 0, "", iam.Allow), citeIn("reports/2026", 0, "", iam.Deny), citeIn("reports/2026/q1", 0, "", iam.Allow),
	}
	if got.Allowed || len(got.Statements) != len(want) {
		t.Fatalf("explained as %+v, want a refusal citing %+v", got, want)
	}
	for i := range want {
		if got.Statements[i] != want[i] {
			t.Errorf("statement %d = %+v, want %+v", i, got.Statements[i], want[i])
		}
	}
}

// TestSubBucketSettingsActions: the settings of sub-buckets are the
// cluster-admin's to change and the auditor's to read; no role of buckets
// or objects touches them.
func TestSubBucketSettingsActions(t *testing.T) {
	t.Parallel()
	settings := iam.Resource{Admin: "sub-bucket-settings"}
	for role, want := range map[string][2]bool{
		iam.RoleClusterAdmin: {true, true},
		iam.RoleAuditor:      {true, false},
		iam.RoleBucketAdmin:  {false, false},
		iam.RoleReadWrite:    {false, false},
		iam.RoleReadOnly:     {false, false},
	} {
		p := iam.Principal{AccessKeyID: "A", User: "u", Policies: []iam.Document{iam.BuiltInPolicies()[role]}}
		for i, action := range []iam.Action{iam.ActionGetSubBucketSettings, iam.ActionPutSubBucketSettings} {
			err := iam.Decide(iam.Request{Principal: p, Action: action, Resource: settings, Now: policyNow})
			if (err == nil) != want[i] {
				t.Errorf("%s, %s: %v, want allowed %v", role, action, err, want[i])
			}
		}
	}
	found := map[iam.Action]bool{}
	for _, a := range iam.Catalogue() {
		found[a.Name] = true
	}
	if !found[iam.ActionGetSubBucketSettings] || !found[iam.ActionPutSubBucketSettings] {
		t.Error("the actions of the settings of sub-buckets are not in the catalogue")
	}
}
