package app_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// TestListShowsWhatTheCallerMayList (PLAN Goal R, ADR-0034): who may list the
// buckets sees them all; anybody else sees the buckets they may list, or
// list a sub-bucket of, and is refused - once, audited - only when there are
// none. What is left out leaves no record.
func TestListShowsWhatTheCallerMayList(t *testing.T) {
	t.Parallel()
	statement := func(effect iam.Effect, action string, resources ...string) iam.Statement {
		return iam.Statement{Effect: effect, Actions: []string{action}, Resources: resources}
	}
	with := func(name string, statements ...iam.Statement) iam.Principal {
		return iam.Principal{AccessKeyID: "K" + name, User: name, Policies: []iam.Document{{Version: iam.PolicyVersion, Statements: statements}}}
	}
	everything := []string{"alpha", "beta", "delta", "gamma"}
	// gamma's policy lets pia list it; a sub-bucket of beta lets quinn list it.
	const gammaPolicy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam:::user/pia"},` +
		`"Action":"s3:ListBucket","Resource":"arn:aws:s3:::gamma"}]}`
	const quinnLists = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam:::user/quinn"},` +
		`"Action":"s3:ListBucket","Resource":"arn:aws:s3:::beta"}]}`

	tests := []struct {
		name      string
		principal iam.Principal
		want      []string
		wantErr   error
	}{
		{name: "root", principal: porttest.Root(), want: everything},
		{name: "a cluster admin", principal: roleUser("carol", iam.RoleClusterAdmin), want: everything},
		{name: "a bucket admin", principal: roleUser("dave", iam.RoleBucketAdmin), want: everything},
		{name: "a read-write user", principal: roleUser("erin", iam.RoleReadWrite), want: everything},
		{name: "a read-only user", principal: roleUser("frank", iam.RoleReadOnly), want: everything},
		// The case that started Goal R: a policy for one bucket, no s3:ListAllMyBuckets.
		{
			name: "who may list one bucket",
			principal: with("citydeep", statement(iam.Allow, "s3:ListBucket", "arn:aws:s3:::alpha"),
				statement(iam.Allow, "s3:GetObject", "arn:aws:s3:::alpha/*"), statement(iam.Allow, "s3:PutObject", "arn:aws:s3:::alpha/*")),
			want: []string{"alpha"},
		},
		{name: "whom the policy of a bucket lets list it", principal: with("pia"), want: []string{"gamma"}},
		{name: "who may list a sub-bucket of a bucket", principal: with("quinn"), want: []string{"beta"}},
		// delta's own policy denies scoped the listing: the bucket is not theirs to see.
		{name: "whom the policy of a bucket denies its listing", principal: with("scoped", statement(iam.Allow, "s3:ListBucket", "*")), want: []string{"alpha", "beta", "gamma"}},
		// A Deny of the list of buckets hides the names of the others; the
		// bucket they may list is shown, as a search shows it (ADR-0034).
		{
			name:      "who is denied the list of buckets and may list one",
			principal: with("rita", statement(iam.Deny, "s3:ListAllMyBuckets", "*"), statement(iam.Allow, "s3:ListBucket", "arn:aws:s3:::alpha")),
			want:      []string{"alpha"},
		},
		{name: "who may list no bucket", principal: stranger(), wantErr: domain.ErrAccessDenied},
		{name: "who may read objects and list none", principal: with("sam", statement(iam.Allow, "s3:GetObject", "*")), wantErr: domain.ErrAccessDenied},
		{name: "nobody", principal: anonymous(), wantErr: domain.ErrAccessDenied},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := newDetailsFixture(ctx, t)
			f.populate(ctx, t)
			if err := f.buckets.SetPolicy(ctx, porttest.Root(), "gamma", []byte(gammaPolicy)); err != nil {
				t.Fatal(err)
			}
			if err := f.base.meta.PutSubBucket(ctx, "beta", bucket.SubBucket{Name: "reports", Policy: []byte(quinnLists), CreatedAt: testNow}, audit.Record{}); err != nil {
				t.Fatal(err)
			}
			f.authz.WithSubBuckets(f.base.meta)
			// The sub-buckets the list decides by are this node's own;
			// the consistent store is not read for them.
			consistent, local := &countingSubBucketLister{meta: f.base.meta}, &countingSubBucketLister{meta: f.base.meta}
			f.buckets.WithUndo(f.base.meta, consistent, nil).WithLocalSubBuckets(local)
			f.policies.all.Store(0)
			f.policies.one.Store(0)

			got, err := f.buckets.List(ctx, tt.principal)
			if n := consistent.reads.Load(); n != 0 {
				t.Errorf("the list read the sub-buckets of the consistent store %d times, want none", n)
			}
			// Who may list every bucket, and who has no credentials, cause no reading of the policies.
			if listAll := slices.Equal(tt.want, everything); (listAll || tt.principal.Anonymous()) && f.policies.all.Load()+f.policies.one.Load() != 0 {
				t.Errorf("the policies were read %d pages and %d times, want none", f.policies.all.Load(), f.policies.one.Load())
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("List = %v, want %v", err, tt.wantErr)
			}
			denied := f.denials(ctx, t)
			if tt.wantErr != nil {
				if len(denied) != 1 || denied[0].Action != string(iam.ActionListAllMyBuckets) {
					t.Errorf("a refusal left the audit records %+v, want one of s3:ListAllMyBuckets", denied)
				}
				return
			}
			names := make([]string, len(got))
			for i, b := range got {
				names[i] = b.Name
			}
			if !slices.Equal(names, tt.want) {
				t.Errorf("List = %v, want %v", names, tt.want)
			}
			if len(denied) != 0 {
				t.Errorf("buckets left out are in the audit trail: %+v", denied)
			}
			// The list with details carries the same buckets.
			detailed, err := f.buckets.ListDetailed(ctx, tt.principal)
			if err != nil {
				t.Fatalf("ListDetailed: %v", err)
			}
			if len(detailed) != len(tt.want) {
				t.Errorf("ListDetailed has %d buckets, want %d", len(detailed), len(tt.want))
			}
			for i, d := range detailed {
				if i < len(tt.want) && d.Bucket.Name != tt.want[i] {
					t.Errorf("ListDetailed[%d] = %s, want %s", i, d.Bucket.Name, tt.want[i])
				}
			}
		})
	}
}

// TestListOfBucketsRefusesWhoHasNoCredentials: a bucket whose policy lets
// anyone list it is open to anyone; the names of the buckets are not, and a
// caller without credentials is refused the list - audited - as before
// (ADR-0034), though every caller with credentials now sees that bucket.
func TestListOfBucketsRefusesWhoHasNoCredentials(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newDetailsFixture(ctx, t)
	f.populate(ctx, t)
	open := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:ListBucket","Resource":"arn:aws:s3:::gamma"}]}`
	if err := f.buckets.SetPolicy(ctx, porttest.Root(), "gamma", []byte(open)); err != nil {
		t.Fatal(err)
	}
	f.policies.all.Store(0)
	if _, err := f.buckets.List(ctx, anonymous()); !errors.Is(err, domain.ErrAccessDenied) {
		t.Fatalf("List without credentials = %v, want access denied", err)
	}
	if denied := f.denials(ctx, t); len(denied) != 1 || denied[0].Action != string(iam.ActionListAllMyBuckets) {
		t.Errorf("the refusal left the audit records %+v, want one of s3:ListAllMyBuckets", denied)
	}
	if n := f.policies.all.Load(); n != 0 {
		t.Errorf("a caller without credentials caused %d pages of policies to be read, want none", n)
	}
	// Who has credentials and no policy of their own sees the open bucket.
	got, err := f.buckets.List(ctx, iam.Principal{AccessKeyID: "Kuma", User: "uma"})
	if err != nil || len(got) != 1 || got[0].Name != "gamma" {
		t.Errorf("List by a user with no policy = %v, %v; want gamma", got, err)
	}
}

// TestListOfBucketsIsBoundedInTime: deciding the buckets of who may not list
// them all is given the time of a call, as a search is; beyond it the list
// fails as unavailable, naming no bucket.
func TestListOfBucketsIsBoundedInTime(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newDetailsFixture(ctx, t)
	f.populate(ctx, t)
	// Every decision takes a second: the decisions run out of time.
	timed := &countingAuthorizer{Authorizer: f.authz, clock: f.base.clock}
	timed.takes.Store(int64(time.Second))
	slow := app.NewBucketService(f.base.meta, timed, f.base.clock)
	one := iam.Principal{AccessKeyID: "Kone", User: "one", Policies: []iam.Document{{Version: iam.PolicyVersion, Statements: []iam.Statement{
		{Effect: iam.Allow, Actions: []string{"s3:ListBucket"}, Resources: []string{"arn:aws:s3:::delta"}},
	}}}}
	_, err := slow.List(ctx, one)
	if !errors.Is(err, domain.ErrUnavailable) || !errors.Is(err, domain.ErrTooManyBuckets) {
		t.Fatalf("List = %v, want ErrUnavailable and ErrTooManyBuckets", err)
	}
	if want := "the buckets could not be decided in the time of a list of buckets"; !strings.Contains(err.Error(), want) {
		t.Errorf("List = %q, want it to say %q", err, want)
	}
	// Who may list them all is not decided bucket by bucket, and is not bounded.
	if _, err := slow.List(ctx, porttest.Root()); err != nil {
		t.Errorf("root: %v", err)
	}
}
