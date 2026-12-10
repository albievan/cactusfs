package app_test

import (
	"context"
	"errors"
	"testing"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
)

// TestBucketLinks (PLAN Goal T): the policies that name a bucket, the roles
// that hold them, the groups and users that hold those roles - each part as
// far as the caller may list it; refused without admin:ListPolicies, and a
// bucket that is not there told after the gate.
func TestBucketLinks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newIAMFixture(t)
	for _, name := range []string{"citydeep", "other"} {
		if err := f.meta.CreateBucket(ctx, bucket.Bucket{Name: name, CreatedAt: testNow}); err != nil {
			t.Fatal(err)
		}
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(f.iam.PutPolicy(ctx, f.root, "citydeep-rw", []byte(`{"Version":"2012-10-17","Statement":[
		{"Sid":"List","Effect":"Allow","Action":"s3:ListBucket","Resource":"arn:aws:s3:::citydeep"},
		{"Effect":"Allow","Action":["s3:GetObject","s3:PutObject"],"Resource":"arn:aws:s3:::citydeep/*"},
		{"Effect":"Deny","Action":"s3:DeleteObject","Resource":"arn:aws:s3:::citydeep/*"},
		{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::other/*"}]}`), true))
	must(f.iam.PutPolicy(ctx, f.root, "city-wide", []byte(`{"Version":"2012-10-17","Statement":[
		{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::city*/reports/*"}]}`), true))
	must(f.iam.PutPolicy(ctx, f.root, "other-only", []byte(`{"Version":"2012-10-17","Statement":[
		{"Effect":"Allow","Action":"s3:*","Resource":["arn:aws:s3:::other","arn:aws:s3:::other/*"]}]}`), true))
	must(f.iam.PutRole(ctx, f.root, iam.Role{Name: "citydeep-role", Policies: []string{"citydeep-rw", "city-wide"}}, true))
	must(f.iam.PutRole(ctx, f.root, iam.Role{Name: "other-role", Policies: []string{"other-only"}}, true))
	must(f.iam.PutGroup(ctx, f.root, iam.Group{Name: "field", Roles: []string{"citydeep-role"}}, true))
	for _, u := range []app.UserInput{
		{Name: "direct", Roles: []string{"citydeep-role"}},
		{Name: "viagroup", Groups: []string{"field"}},
		{Name: "elsewhere", Roles: []string{"other-role"}},
		{Name: "ownpolicy", Policies: &[]string{"citydeep-rw"}},
	} {
		if _, err := f.iam.CreateUser(ctx, f.root, u); err != nil {
			t.Fatal(err)
		}
	}
	links := app.NewBucketLinksService(f.store, f.meta, f.authz)

	got, err := links.Links(ctx, f.root, "citydeep")
	if err != nil {
		t.Fatalf("Links: %v", err)
	}
	names := func(n int, at func(int) string) []string {
		out := make([]string, n)
		for i := range n {
			out[i] = at(i)
		}
		return out
	}
	policies := names(len(got.Policies), func(i int) string { return got.Policies[i].Name })
	// The built-in policies that reach every bucket are linked too; the auditor's, of administration only, is not.
	if !equalSet(policies, []string{"citydeep-rw", "city-wide", "cluster-admin", "bucket-admin", "read-only", "read-write"}) {
		t.Errorf("policies = %v", policies)
	}
	for _, p := range got.Policies {
		if p.Name == "citydeep-rw" && len(p.Statements) != 3 {
			t.Errorf("citydeep-rw links %d statements, want 3 (not the one of other): %+v", len(p.Statements), p.Statements)
		}
		if p.Name == "city-wide" && (len(p.Statements) != 1 || p.Statements[0].Objects != iam.ObjectsSome || p.Statements[0].Bucket) {
			t.Errorf("city-wide = %+v, want some keys and not the bucket", p.Statements)
		}
	}
	roles := names(len(got.Roles), func(i int) string { return got.Roles[i].Name })
	if !got.RolesIncluded || !equalSet(roles, []string{"citydeep-role", "cluster-admin", "bucket-admin", "read-only", "read-write"}) {
		t.Errorf("roles = %+v", got.Roles)
	}
	if !got.GroupsIncluded || len(got.Groups) != 1 || got.Groups[0].Name != "field" {
		t.Errorf("groups = %+v", got.Groups)
	}
	users := names(len(got.Users), func(i int) string { return got.Users[i].Name })
	for _, u := range got.Users {
		if u.Name == "ownpolicy" && (len(u.Policies) != 1 || u.Policies[0] != "citydeep-rw" || len(u.Roles) != 0) {
			t.Errorf("a user linked by a policy of their own = %+v", u)
		}
	}
	if !got.UsersIncluded || !equalSet(users, []string{"direct", "viagroup", "ownpolicy"}) {
		t.Errorf("users = %+v", got.Users)
	}

	// Who may list the policies, and list this bucket, and nothing else is
	// given the policies only, and nothing is recorded of the rest.
	reader := iam.Principal{AccessKeyID: "Kp", User: "pol", Policies: []iam.Document{{Version: iam.PolicyVersion, Statements: []iam.Statement{
		{Effect: iam.Allow, Actions: []string{"admin:ListPolicies"}, Resources: []string{"*"}},
		{Effect: iam.Allow, Actions: []string{"s3:ListBucket"}, Resources: []string{"arn:aws:s3:::citydeep"}},
	}}}}
	before := len(f.trail(t))
	part, err := links.Links(ctx, reader, "citydeep")
	if err != nil || len(part.Policies) != 6 || part.RolesIncluded || part.UsersIncluded || part.GroupsIncluded || len(part.Users) != 0 {
		t.Errorf("Links by who may list policies only = %+v, %v", part, err)
	}
	if after := f.trail(t); len(after) != before {
		t.Errorf("parts left out were recorded: %+v", after[before:])
	}

	// Who may list the policies but not the bucket is refused the same way
	// whether it is there or not: the answer finds out no bucket name.
	policiesOnly := iam.Principal{AccessKeyID: "Ko", User: "only", Policies: []iam.Document{{Version: iam.PolicyVersion, Statements: []iam.Statement{
		{Effect: iam.Allow, Actions: []string{"admin:ListPolicies"}, Resources: []string{"*"}},
	}}}}
	for _, name := range []string{"other", "no-such-bucket"} {
		if _, err := links.Links(ctx, policiesOnly, name); !errors.Is(err, domain.ErrAccessDenied) {
			t.Errorf("Links of %s by who may not list it = %v, want access denied", name, err)
		}
	}

	// Who may list users but not groups is told which users, and of their
	// groups nothing.
	noGroups := iam.Principal{AccessKeyID: "Ku", User: "users", Policies: []iam.Document{{Version: iam.PolicyVersion, Statements: []iam.Statement{
		{Effect: iam.Allow, Actions: []string{"admin:ListPolicies", "admin:ListUsers", "s3:ListAllMyBuckets"}, Resources: []string{"*"}},
	}}}}
	part, err = links.Links(ctx, noGroups, "citydeep")
	if err != nil || !part.UsersIncluded || part.GroupsIncluded || part.RolesIncluded {
		t.Fatalf("Links by who may list users only = %+v, %v", part, err)
	}
	if users := names(len(part.Users), func(i int) string { return part.Users[i].Name }); !equalSet(users, []string{"direct", "viagroup", "ownpolicy"}) {
		t.Errorf("users = %v", users)
	}
	for _, u := range part.Users {
		if len(u.Groups) != 0 {
			t.Errorf("user %s is shown with groups %v to who may not list groups", u.Name, u.Groups)
		}
	}

	// Without admin:ListPolicies: refused, recorded, nothing said of the bucket.
	stranger := iam.Principal{AccessKeyID: "Ks", User: "stranger"}
	for _, name := range []string{"citydeep", "no-such-bucket"} {
		if _, err := links.Links(ctx, stranger, name); !errors.Is(err, domain.ErrAccessDenied) {
			t.Errorf("Links of %s by a stranger = %v, want access denied", name, err)
		}
	}
	denied := 0
	for _, r := range f.trail(t) {
		if r.Outcome == audit.Denied && r.Action == "admin:ListPolicies" {
			denied++
		}
	}
	if denied < 1 {
		t.Errorf("the refusals were not recorded")
	}
	if _, err := links.Links(ctx, f.root, "no-such-bucket"); !errors.Is(err, domain.ErrBucketNotFound) {
		t.Errorf("Links of a bucket that is not there = %v, want %v", err, domain.ErrBucketNotFound)
	}
}

func equalSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[string]int{}
	for _, x := range a {
		seen[x]++
	}
	for _, x := range b {
		seen[x]--
	}
	for _, n := range seen {
		if n != 0 {
			return false
		}
	}
	return true
}
