package app_test

import (
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// subPolicy is the policy of the sub-bucket path of "site" with one
// statement: effect, for the principal ("*" or a user), of actions on the
// sub-bucket's keys - or, for s3:ListBucket, on the bucket.
func subPolicy(path, effect, principal string, actions ...string) string {
	who := `"*"`
	if principal != "*" {
		who = `{"AWS":"arn:aws:iam:::user/` + principal + `"}`
	}
	resource := "arn:aws:s3:::site/" + path + "/*"
	if slices.Equal(actions, []string{"s3:ListBucket"}) {
		resource = "arn:aws:s3:::site"
	}
	return `{"Version":"2012-10-17","Statement":[{"Effect":"` + effect + `","Principal":` + who +
		`,"Action":["` + strings.Join(actions, `","`) + `"],"Resource":"` + resource + `"}]}`
}

// TestTheChainOfSubBucketsDecides (PLAN AC.5, ADR-0039 item 6): a key is
// judged by the policy of every registered sub-bucket on its chain,
// outermost first: a Deny in any refuses, an Allow in any allows, and the
// explanation cites the sub-bucket of each statement.
func TestTheChainOfSubBucketsDecides(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// subs are the sub-buckets of "site", made in order, with their
		// policies.
		subs      [][2]string
		principal iam.Principal
		action    iam.Action
		key       string
		prefix    string
		allowed   bool
		// cites are the sub-buckets the explanation's statements name.
		cites []string
	}{
		{
			name: "a Deny in a nested sub-bucket holds", principal: bobMayAll, action: iam.ActionGetObject, key: "reports/secret/x",
			subs:  [][2]string{{"reports", ""}, {"reports/secret", subPolicy("reports/secret", "Deny", "*", "s3:GetObject")}},
			cites: []string{"reports/secret"},
		},
		{
			name: "beside it, its parent's keys are not denied", principal: bobMayAll, action: iam.ActionGetObject, key: "reports/x", allowed: true,
			subs: [][2]string{{"reports", ""}, {"reports/secret", subPolicy("reports/secret", "Deny", "*", "s3:GetObject")}},
		},
		{
			name: "a Deny in a parent holds for its child's keys", principal: bobMayAll, action: iam.ActionGetObject, key: "a/b/c/k",
			subs: [][2]string{
				{"a", subPolicy("a", "Deny", "bob", "s3:GetObject")},
				{"a/b", subPolicy("a/b", "Allow", "bob", "s3:GetObject")},
				{"a/b/c", ""},
			},
			cites: []string{"a", "a/b"},
		},
		{
			name: "an Allow in a child grants what the parent is silent about", principal: subBob, action: iam.ActionGetObject, key: "a/b/k", allowed: true,
			subs:  [][2]string{{"a", ""}, {"a/b", subPolicy("a/b", "Allow", "bob", "s3:GetObject")}},
			cites: []string{"a/b"},
		},
		{
			name: "and nothing of its parent", principal: subBob, action: iam.ActionGetObject, key: "a/k",
			subs: [][2]string{{"a", ""}, {"a/b", subPolicy("a/b", "Allow", "bob", "s3:GetObject")}},
		},
		{
			name: "a Deny deep down holds whatever is allowed above", principal: subBob, action: iam.ActionPutObject, key: "a/b/c/d/k",
			subs: [][2]string{
				{"a", subPolicy("a", "Allow", "bob", "s3:PutObject")},
				{"a/b", ""},
				{"a/b/c", ""},
				{"a/b/c/d", subPolicy("a/b/c/d", "Deny", "bob", "s3:PutObject")},
			},
			cites: []string{"a", "a/b/c/d"},
		},
		{
			name: "a listing inside a child is allowed by the child", principal: subBob, action: iam.ActionListBucket, prefix: "a/b/", allowed: true,
			subs:  [][2]string{{"a", ""}, {"a/b", subPolicy("a/b", "Allow", "bob", "s3:ListBucket")}},
			cites: []string{"a/b"},
		},
		{
			name: "an anonymous caller is refused by a Deny in a child", principal: anonymous(), action: iam.ActionGetObject, key: "a/b/k",
			subs:  [][2]string{{"a", ""}, {"a/b", subPolicy("a/b", "Deny", "*", "s3:GetObject")}},
			cites: []string{"a/b"},
		},
		{
			name: "a folder that is no sub-bucket is its parent's", principal: bobMayAll, action: iam.ActionGetObject, key: "a/notsub/k",
			subs:  [][2]string{{"a", subPolicy("a", "Deny", "*", "s3:GetObject")}},
			cites: []string{"a"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := newSubBucketFixture(t)
			for _, sub := range tt.subs {
				if _, err := f.subs.Create(ctx, porttest.Root(), "site", sub[0], []byte(sub[1])); err != nil {
					t.Fatalf("Create(%s): %v", sub[0], err)
				}
			}
			req := iam.Request{Principal: tt.principal, Action: tt.action, Resource: iam.Resource{Bucket: "site", Key: tt.key}, ListPrefix: tt.prefix}
			err := f.authz.Authorize(app.WithRequestScope(ctx), req)
			if tt.allowed != (err == nil) || (err != nil && !errors.Is(err, domain.ErrAccessDenied)) {
				t.Fatalf("Authorize = %v, want allowed %v", err, tt.allowed)
			}
			explained, err := app.NewExplainer(f.authz).Explain(ctx, req)
			if err != nil || explained.Allowed != tt.allowed {
				t.Fatalf("Explain = %+v, %v", explained, err)
			}
			var cited []string
			for _, statement := range explained.Statements {
				if statement.Source == iam.SourceSubBucket {
					cited = append(cited, statement.SubBucket)
				}
			}
			if !slices.Equal(cited, tt.cites) {
				t.Errorf("the explanation cites %v, want %v", cited, tt.cites)
			}
		})
	}
}

// TestAPolicyPutOnAPathHolds is the regression of the review of 201bf00: the
// policy of a nested sub-bucket, put with a Deny through the use case, is
// judged on a GET under it by a user every other policy allows, and the
// path is validated alike with a policy and without one.
func TestAPolicyPutOnAPathHolds(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newSubBucketFixture(t)
	if _, err := f.subs.Put(ctx, subAdmin, "site", "reports", nil); err != nil {
		t.Fatal(err)
	}
	deny := subPolicy("reports/secret", "Deny", "*", "s3:GetObject")
	if _, err := f.subs.Put(ctx, subAdmin, "site", "reports/secret", []byte(deny)); err != nil {
		t.Fatal(err)
	}
	f.put(t, "site", "reports/secret/x", []byte("secret"))
	f.put(t, "site", "reports/open", []byte("open"))
	objects := f.objectServiceWith(t, func(cfg *app.ObjectServiceConfig) { cfg.Authz = f.authz })
	if err := getAll(app.WithRequestScope(ctx), objects, bobMayAll, "reports/secret/x"); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("GET under the Deny = %v, want refused", err)
	}
	if err := getAll(app.WithRequestScope(ctx), objects, bobMayAll, "reports/open"); err != nil {
		t.Errorf("GET beside it = %v", err)
	}
	// One path, judged alike whatever comes with it.
	for _, name := range []string{"reports//secret", "Reports/secret", "reports/secret/", strings.Repeat("a/", bucket.MaxUnlimitedSubBucketDepth) + "a"} {
		_, withoutPolicy := f.subs.Put(ctx, subAdmin, "site", name, nil)
		_, withPolicy := f.subs.Put(ctx, subAdmin, "site", name, []byte(deny))
		if withoutPolicy == nil || withPolicy == nil || !errors.Is(withPolicy, errors.Unwrap(errors.Unwrap(withoutPolicy))) {
			t.Errorf("Put(%q) = %v without a policy and %v with one", name, withoutPolicy, withPolicy)
		}
	}
}

// TestTheChainIsDecidedAsOneState: the sub-buckets of a chain read at
// different moments of one request are decided together only when the
// older reads are found the same again; a Deny moved from "a/b" into "a"
// between two reads is not missed by both, and an unchanged chain is not
// read again for the next key.
func TestTheChainIsDecidedAsOneState(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newSubBucketFixture(t)
	f.register(t, "site", map[string]string{"a": ""})
	f.register(t, "site", map[string]string{"a/b": subPolicy("a/b", "Deny", "bob", "s3:GetObject"), "a/c": ""})
	reads := newAccessReads(f.meta)
	authz := app.NewAuthorizer(slog.New(slog.DiscardHandler), f.clock, nil).WithSubBuckets(reads)
	get := func(key string) iam.Request {
		return iam.Request{Principal: bobMayAll, Action: iam.ActionGetObject, Resource: iam.Resource{Bucket: "site", Key: key}}
	}

	// One request: "a" is read for its first key, then the Deny moves.
	scope := app.WithRequestScope(ctx)
	if err := authz.Authorize(scope, get("a/k")); err != nil {
		t.Fatal(err)
	}
	f.register(t, "site", map[string]string{"a": subPolicy("a", "Deny", "bob", "s3:GetObject"), "a/b": ""})
	err := authz.Authorize(scope, get("a/b/k"))
	if !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("a key of a/b after the Deny moved into a = %v, want unavailable", err)
	}

	// Another request, the Deny in a: an unchanged chain is read once.
	scope = app.WithRequestScope(ctx)
	before := reads.one.Load()
	for _, key := range []string{"a/c/1", "a/c/2", "a/c/3"} {
		if err := authz.Authorize(scope, get(key)); !errors.Is(err, domain.ErrAccessDenied) {
			t.Errorf("%s = %v, want refused by the Deny in a", key, err)
		}
	}
	if got := reads.one.Load() - before; got != 1 {
		t.Errorf("three keys of a/c read the store %d times, want 1 (a and a/c with the policy, ADR-0047), then nothing", got)
	}
	// A key below a level that is not registered reads no deeper.
	before = reads.one.Load()
	if err := authz.Authorize(app.WithRequestScope(ctx), get("x/y/z/k")); err != nil {
		t.Fatal(err)
	}
	if got := reads.one.Load() - before; got != 1 {
		t.Errorf("a key of no sub-bucket read the store %d times, want once", got)
	}
	// A level read after another of the same request makes the older one
	// read again, and it is decided when found the same.
	scope = app.WithRequestScope(ctx)
	if err := authz.Authorize(scope, get("a/k")); !errors.Is(err, domain.ErrAccessDenied) {
		t.Fatal(err)
	}
	before = reads.one.Load()
	if err := authz.Authorize(scope, get("a/b/k")); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("a/b/k = %v, want refused", err)
	}
	if got := reads.one.Load() - before; got != 2 {
		t.Errorf("a/b read with a read again: %d reads, want 2", got)
	}
}

// TestAPageOfChildrenKeepsTheirParents: a scope told of a page of the
// sub-buckets inside a parent keeps what it read of that parent and its
// own parents, decides a listing of a child the page held without reading
// it, and still reads a child the page did not hold - and any child at all
// for a request that is not a listing (review of 488b2c0).
func TestAPageOfChildrenKeepsTheirParents(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newSubBucketFixture(t)
	f.register(t, "site", map[string]string{"a": ""})
	f.register(t, "site", map[string]string{"a/b": "", "a/c": subPolicy("a/c", "Deny", "bob", "s3:GetObject")})
	reads := newAccessReads(f.meta)
	authz := app.NewAuthorizer(slog.New(slog.DiscardHandler), f.clock, nil).WithSubBuckets(reads)
	scope := app.WithRequestScope(ctx)
	get := func(key string) iam.Request {
		return iam.Request{Principal: bobMayAll, Action: iam.ActionGetObject, Resource: iam.Resource{Bucket: "site", Key: key}}
	}
	if err := authz.Authorize(scope, get("a/k")); err != nil {
		t.Fatal(err)
	}
	app.PrimeSubBucketsIn(scope, "site", "a", []bucket.SubBucket{{Name: "a/b"}})
	before := reads.one.Load()
	listing := iam.Request{Principal: bobMayAll, Action: iam.ActionListBucket, Resource: iam.Resource{Bucket: "site"}, ListPrefix: "a/b/"}
	if err := authz.Authorize(scope, listing); err != nil {
		t.Fatal(err)
	}
	if got := reads.one.Load() - before; got != 0 {
		t.Errorf("a listing of a primed child read the store %d times", got)
	}
	if err := authz.Authorize(scope, get("a/b/k")); err != nil {
		t.Fatal(err)
	}
	if got := reads.one.Load() - before; got == 0 {
		t.Error("a read of a key of a primed child was decided from the page")
	}
	if err := authz.Authorize(scope, get("a/c/k")); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("a child the page did not hold = %v, want its Deny", err)
	}
}

// TestAPageNeverHidesADenyThatMoved (review of 488b2c0, finding 1a): a
// scope told of a first-level page while the Deny was in a/b decides a read
// of a/b/k after the Deny moved into a from what it reads itself, never
// from the page's stale a: the Deny holds.
func TestAPageNeverHidesADenyThatMoved(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newSubBucketFixture(t)
	f.register(t, "site", map[string]string{"a": ""})
	f.register(t, "site", map[string]string{"a/b": subPolicy("a/b", "Deny", "bob", "s3:GetObject")})
	authz := app.NewAuthorizer(slog.New(slog.DiscardHandler), f.clock, nil).WithSubBuckets(newAccessReads(f.meta))
	scope := app.WithRequestScope(ctx)
	if err := authz.Authorize(scope, iam.Request{Principal: bobMayAll, Action: iam.ActionGetObject, Resource: iam.Resource{Bucket: "site", Key: "top.txt"}}); err != nil {
		t.Fatal(err)
	}
	page, _, err := f.meta.ListSubBucketsPage(ctx, "site", "", "", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	app.PrimeSubBuckets(scope, "site", page, false)
	// The Deny moves from a/b into a.
	f.register(t, "site", map[string]string{"a": subPolicy("a", "Deny", "bob", "s3:GetObject"), "a/b": ""})
	err = authz.Authorize(scope, iam.Request{Principal: bobMayAll, Action: iam.ActionGetObject, Resource: iam.Resource{Bucket: "site", Key: "a/b/k"}})
	if !errors.Is(err, domain.ErrAccessDenied) && !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("a read of a/b/k after the Deny moved = %v, want refused", err)
	}
}

// TestAStaleAbsenceNeverStopsTheChain (review of 488b2c0, finding 1b): a
// scope that read a as absent, then is told of a page inside a made since -
// a and a/b with a Deny - never stops the chain at its stale a: the Deny of
// a/b holds. (A sub-bucket's policy cannot deny a listing, so a read is the
// request a stale absence could let through.) The page keeps no absence of
// its parent, and a walk that finds a level absent below which a path is
// known reads that level again.
func TestAStaleAbsenceNeverStopsTheChain(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newSubBucketFixture(t)
	f.register(t, "site", map[string]string{"z": ""})
	reads := newAccessReads(f.meta)
	authz := app.NewAuthorizer(slog.New(slog.DiscardHandler), f.clock, nil).WithSubBuckets(reads)
	scope := app.WithRequestScope(ctx)
	get := func(key string) iam.Request {
		return iam.Request{Principal: bobMayAll, Action: iam.ActionGetObject, Resource: iam.Resource{Bucket: "site", Key: key}}
	}
	if err := authz.Authorize(scope, get("a/k")); err != nil {
		t.Fatal(err)
	}
	f.register(t, "site", map[string]string{"a": ""})
	f.register(t, "site", map[string]string{"a/b": subPolicy("a/b", "Deny", "bob", "s3:GetObject")})
	page, _, err := f.meta.ListSubBucketsPage(ctx, "site", "a", "", "", 10)
	if err != nil || len(page) != 1 {
		t.Fatalf("the page inside a = %+v, %v", page, err)
	}
	app.PrimeSubBucketsIn(scope, "site", "a", page)
	if err := authz.Authorize(scope, get("a/b/k")); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("a read in a/b after a stale absence of a = %v, want its Deny", err)
	}

	// A page told of a/b, and the scope then read a as absent: the two
	// disagree. The level is read again; gone for good, the request is not
	// decided.
	if err := f.meta.DeleteSubBucket(ctx, "site", "a/b", audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := f.meta.DeleteSubBucket(ctx, "site", "a", audit.Record{}); err != nil {
		t.Fatal(err)
	}
	scope = app.WithRequestScope(ctx)
	app.PrimeSubBucketsIn(scope, "site", "a", page)
	if err := authz.Authorize(scope, get("a/k")); err != nil {
		t.Fatalf("a read in a, gone = %v", err)
	}
	before := reads.one.Load()
	if err := authz.Authorize(scope, get("a/b/y")); !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("a read in a/b known from a page while a is read absent = %v, want unavailable", err)
	}
	if got := reads.one.Load() - before; got == 0 {
		t.Error("a was not read again")
	}
}

// TestSubBucketServiceNested (PLAN AC.5): sub-buckets made by path, listed a
// level at a time, the deprecated list keeping to the first level; a child
// follows its parent - who may list the parent's keys sees its children -
// and whoever sees nothing of a level is refused, audited, whether or not
// the parent is there.
func TestSubBucketServiceNested(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newSubBucketFixture(t)
	for _, path := range []string{"a", "a/b", "a/c", "a/c/d", "z"} {
		if _, err := f.subs.Create(ctx, subAdmin, "site", path, nil); err != nil {
			t.Fatalf("Create(%s): %v", path, err)
		}
	}
	// lee may list a's keys, by a's policy, and nothing else.
	listsA := iam.Principal{AccessKeyID: "L", User: "lee"}
	if _, err := f.subs.Put(ctx, subAdmin, "site", "a", []byte(subPolicy("a", "Allow", "lee", "s3:ListBucket"))); err != nil {
		t.Fatal(err)
	}
	if _, err := f.subs.Put(ctx, subAdmin, "site", "a/c", []byte(subPolicy("a/c", "Allow", "bob", "s3:ListBucket"))); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name      string
		principal iam.Principal
		parent    string
		want      []string
		wantErr   error
	}{
		{name: "the first level", principal: subAdmin, want: []string{"a", "z"}},
		{name: "inside a", principal: subAdmin, parent: "a", want: []string{"a/b", "a/c"}},
		{name: "inside a/c", principal: subAdmin, parent: "a/c", want: []string{"a/c/d"}},
		{name: "inside a sub-bucket without children", principal: subAdmin, parent: "a/b", want: []string{}},
		{name: "a parent that is not there", principal: subAdmin, parent: "nope", wantErr: domain.ErrSubBucketNotFound},
		{name: "a parent no sub-bucket can be", principal: subAdmin, parent: "a//b", wantErr: domain.ErrInvalidArgument},
		{name: "who may list a's keys sees its children", principal: listsA, parent: "a", want: []string{"a/b", "a/c"}},
		{name: "who may list only a/c sees it among a's", principal: subBob, parent: "a", want: []string{"a/c"}},
		{name: "and the children of a/c", principal: subBob, parent: "a/c", want: []string{"a/c/d"}},
		{name: "who sees nothing of a level is refused", principal: subBob, parent: "a/b", wantErr: domain.ErrAccessDenied},
		{name: "and not told a parent is missing", principal: subBob, parent: "nope", wantErr: domain.ErrAccessDenied},
		{name: "who may list nothing is refused", principal: subNobody, parent: "a", wantErr: domain.ErrAccessDenied},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			page, err := f.subs.ListPage(t.Context(), tt.principal, "site", tt.parent, "", "", 0)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("ListPage = %+v, %v, want %v", page, err, tt.wantErr)
				}
				if errors.Is(tt.wantErr, domain.ErrAccessDenied) {
					// The record names the parent asked about (review of
					// 488b2c0), and none for the first level.
					if records := f.records(t); records[len(records)-1].Outcome != audit.Denied || records[len(records)-1].Details["parent"] != tt.parent {
						t.Errorf("the refusal was not audited with its parent %q: %+v", tt.parent, records[len(records)-1])
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := []string{}
			for _, sub := range page.SubBuckets {
				got = append(got, sub.Name)
			}
			if !slices.Equal(got, tt.want) || page.Next != "" {
				t.Errorf("ListPage = %v next %q, want %v", got, page.Next, tt.want)
			}
		})
	}
	// The deprecated list is of the first level, whatever is nested.
	listed, err := f.subs.List(ctx, subAdmin, "site")
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 || listed[0].Name != "a" || listed[1].Name != "z" {
		t.Errorf("List = %+v, want a and z", listed)
	}
	// A page with a continuation inside a parent.
	page, err := f.subs.ListPage(ctx, subAdmin, "site", "a", "", "", 1)
	if err != nil || len(page.SubBuckets) != 1 || page.Next != "a/b" {
		t.Fatalf("a page of one inside a = %+v, %v", page, err)
	}
	page, err = f.subs.ListPage(ctx, subAdmin, "site", "a", page.Next, "", 1)
	if err != nil || len(page.SubBuckets) != 1 || page.SubBuckets[0].Name != "a/c" || page.Next != "" {
		t.Errorf("the next page = %+v, %v", page, err)
	}
	// A parent with a child is not removed; a child without one is.
	if err := f.subs.Delete(ctx, subAdmin, "site", "a/c"); !errors.Is(err, domain.ErrSubBucketNotEmpty) {
		t.Errorf("Delete of a/c, which holds a/c/d = %v", err)
	}
	if err := f.subs.Delete(ctx, subAdmin, "site", "a/c/d"); err != nil {
		t.Errorf("Delete of a/c/d = %v", err)
	}
	// Who may write a/b's keys may make a sub-bucket inside it.
	writer := iam.Principal{AccessKeyID: "W", User: "wes", Policies: []iam.Document{{
		Version: iam.PolicyVersion, Statements: []iam.Statement{{Effect: iam.Allow, Actions: []string{"s3:PutObject"}, Resources: []string{"arn:aws:s3:::site/a/b/*"}}},
	}}}
	if _, err := f.subs.Create(ctx, writer, "site", "a/b/w", nil); err != nil {
		t.Errorf("Create of a/b/w by who may write a/b's keys = %v", err)
	}
	if _, err := f.subs.Create(ctx, writer, "site", "a/w", nil); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("Create of a/w by who may not write a's keys = %v", err)
	}
	// A child needs its parent; the depth is the deployment's.
	if _, err := f.subs.Create(ctx, subAdmin, "site", "q/r", nil); !errors.Is(err, domain.ErrNoSuchParentSubBucket) {
		t.Errorf("Create of q/r = %v", err)
	}
	record := f.auditor.Record(porttest.Root(), iam.ActionPutSubBucketSettings, iam.Resource{Admin: "sub-bucket-settings"}, audit.Succeeded, nil)
	if err := f.meta.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: 2}, record); err != nil {
		t.Fatal(err)
	}
	if _, err := f.subs.Create(ctx, subAdmin, "site", "a/b/c", nil); !errors.Is(err, domain.ErrSubBucketTooDeep) {
		t.Errorf("Create of a/b/c at a depth of 2 = %v", err)
	}
}

// TestSubBucketSettingsService (PLAN AC.5): read and changed only by whom
// the policies let; refused below level 12; a change audited with its
// depth; settings that cannot be kept refused after the authorization.
func TestSubBucketSettingsService(t *testing.T) {
	t.Parallel()
	reader := iam.Principal{AccessKeyID: "G", User: "gus", Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleAuditor]}}
	admin := iam.Principal{AccessKeyID: "C", User: "cat", Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleClusterAdmin]}}
	bucketAdmin := iam.Principal{AccessKeyID: "B", User: "bea", Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleBucketAdmin]}}
	tests := []struct {
		name      string
		level     int
		principal iam.Principal
		put       *bucket.SubBucketSettings
		noAuditor bool
		want      bucket.SubBucketSettings
		wantErr   error
	}{
		{name: "the default", principal: reader, want: bucket.DefaultSubBucketSettings()},
		{name: "changed by a cluster admin", principal: admin, put: &bucket.SubBucketSettings{MaxDepth: 3}, want: bucket.SubBucketSettings{MaxDepth: 3}},
		{name: "the auditor may not change them", principal: reader, put: &bucket.SubBucketSettings{MaxDepth: 3}, wantErr: domain.ErrAccessDenied},
		{name: "a bucket admin may not read them", principal: bucketAdmin, wantErr: domain.ErrAccessDenied},
		{name: "no limit (ADR-0047)", principal: admin, put: &bucket.SubBucketSettings{}, want: bucket.SubBucketSettings{MaxDepth: bucket.UnlimitedSubBucketDepth}},
		{name: "no limit below level 14", level: 13, principal: admin, put: &bucket.SubBucketSettings{}, wantErr: domain.ErrUnavailable},
		{name: "a depth below 0", principal: admin, put: &bucket.SubBucketSettings{MaxDepth: -1}, wantErr: domain.ErrInvalidArgument},
		{name: "a depth of 16", principal: admin, put: &bucket.SubBucketSettings{MaxDepth: 16}, wantErr: domain.ErrInvalidArgument},
		{name: "a bad depth asked by whom may not", principal: reader, put: &bucket.SubBucketSettings{MaxDepth: 16}, wantErr: domain.ErrAccessDenied},
		{name: "read below level 12", level: 11, principal: reader, wantErr: domain.ErrUnavailable},
		{name: "changed below level 12", level: 11, principal: admin, put: &bucket.SubBucketSettings{MaxDepth: 3}, wantErr: domain.ErrUnavailable},
		{name: "without an audit trail", principal: admin, noAuditor: true, put: &bucket.SubBucketSettings{MaxDepth: 3}, wantErr: domain.ErrUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := newSubBucketFixture(t)
			f.meta.Level = tt.level
			auditor := f.auditor
			if tt.noAuditor {
				auditor = nil
			}
			svc := app.NewSubBucketSettingsService(f.meta, f.authz, auditor)
			var got bucket.SubBucketSettings
			var err error
			if tt.put != nil {
				got, err = svc.Put(ctx, tt.principal, *tt.put)
			} else {
				got, err = svc.Get(ctx, tt.principal)
			}
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("= %+v, %v, want %v", got, err, tt.wantErr)
				}
				if errors.Is(tt.wantErr, domain.ErrAccessDenied) {
					wantRecord(t, f.records(t), map[bool]iam.Action{true: iam.ActionPutSubBucketSettings, false: iam.ActionGetSubBucketSettings}[tt.put != nil], audit.Denied)
				}
				if tt.put != nil && tt.level == 0 {
					if kept, err := f.meta.GetSubBucketSettings(ctx); err != nil || kept != bucket.DefaultSubBucketSettings() {
						t.Errorf("a refused change kept %+v, %v", kept, err)
					}
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("= %+v, %v, want %+v", got, err, tt.want)
			}
			if tt.put == nil {
				return
			}
			if kept, err := svc.Get(ctx, admin); err != nil || kept != tt.want {
				t.Errorf("Get after Put = %+v, %v", kept, err)
			}
			record := wantRecord(t, f.records(t), iam.ActionPutSubBucketSettings, audit.Succeeded)
			if record.Details["max_depth"] != strconv.Itoa(tt.want.MaxDepth) || record.Resource != "arn:cactusfs:admin:::sub-bucket-settings" {
				t.Errorf("the record is %+v", record)
			}
		})
	}
}
