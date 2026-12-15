package app_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// accessReads stands for the consistent reader of the authorizer and counts
// what it is asked: the policy and one sub-bucket (one), or the policy and
// every sub-bucket of a bucket (whole), which the authorizer must never ask
// once a bucket may have any number (ADR-0043).
type accessReads struct {
	meta  *porttest.MemMetadata
	one   atomic.Int64
	whole atomic.Int64
	// asked are the sub-buckets one was asked for, in order.
	mu    chan struct{}
	asked []string
}

func newAccessReads(meta *porttest.MemMetadata) *accessReads {
	return &accessReads{meta: meta, mu: make(chan struct{}, 1)}
}

func (c *accessReads) GetBucketAccess(ctx context.Context, bucketName string) (ports.BucketAccess, error) {
	c.whole.Add(1)
	return c.meta.GetBucketAccess(ctx, bucketName)
}

func (c *accessReads) GetSubBucketAccess(ctx context.Context, bucketName, sub string) (ports.BucketAccess, error) {
	c.one.Add(1)
	c.mu <- struct{}{}
	c.asked = append(c.asked, sub)
	<-c.mu
	return c.meta.GetSubBucketAccess(ctx, bucketName, sub)
}

// manySubBuckets registers n sub-buckets s00001 to s<n> of the bucket
// "site", each without a policy but those given.
func manySubBuckets(t *testing.T, meta *porttest.MemMetadata, n int, policies map[string]string) {
	t.Helper()
	ctx := t.Context()
	for i := 1; i <= n; i++ {
		name := fmt.Sprintf("s%05d", i)
		if err := meta.PutSubBucket(ctx, "site", bucket.SubBucket{Name: name, Policy: []byte(policies[name]), CreatedAt: testNow}, audit.Record{}); err != nil {
			t.Fatalf("PutSubBucket(%s): %v", name, err)
		}
	}
}

// denyBobIn is the policy of a sub-bucket that denies bob its keys and
// lets carol list them. A Deny cannot name a listing (iam.ParseSubBucketPolicy:
// a listing of the whole bucket would still show the keys), so what a
// sub-bucket's policy says of listings is its Allow.
func denyBobIn(name string) string {
	return `{"Version":"2012-10-17","Statement":[` +
		`{"Effect":"Deny","Principal":{"AWS":"arn:aws:iam:::user/bob"},"Action":["s3:PutObject","s3:GetObject"],"Resource":"arn:aws:s3:::site/` + name + `/*"},` +
		`{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam:::user/carol"},"Action":"s3:ListBucket","Resource":"arn:aws:s3:::site"}]}`
}

// listForBobIn is the policy of a sub-bucket that lets bob list its keys.
func listForBobIn() string {
	return `{"Version":"2012-10-17","Statement":[` +
		`{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam:::user/bob"},"Action":"s3:ListBucket","Resource":"arn:aws:s3:::site"}]}`
}

// bobMayAll may do anything with the objects of every bucket, by his own
// policy: only a Deny can stop him.
var bobMayAll = iam.Principal{AccessKeyID: "B", User: "bob", Policies: []iam.Document{{
	Version: iam.PolicyVersion, Statements: []iam.Statement{{Effect: iam.Allow, Actions: []string{"s3:*"}, Resources: []string{"*"}}},
}}}

// TestADenyInSubBucket15000Holds: a bucket with 15 000 sub-buckets - which
// a cluster at metadata level 11 may have (ADR-0043) - and a Deny in the
// policy of the last of them: an S3 put, get and listing under it are
// refused, those under its neighbours are not - and a listing under it is
// allowed to whom its policy allows it - and each request costs the
// authorizer exactly one consistent read, of the bucket's policy and that
// one sub-bucket, never the bucket's list of them.
func TestADenyInSubBucket15000Holds(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	f.createBucket(t, "site")
	manySubBuckets(t, f.meta, 15000, map[string]string{"s15000": denyBobIn("s15000")})
	// Objects to get, put by root before the authorizer is in place.
	for _, key := range []string{"s15000/a.txt", "s14999/a.txt", "s00001/a.txt", "top.txt"} {
		f.put(t, "site", key, []byte("data of "+key))
	}
	reads := newAccessReads(f.meta)
	authz := app.NewAuthorizer(slog.New(slog.DiscardHandler), f.clock, nil).WithSubBuckets(reads)
	objects := f.objectServiceWith(t, func(cfg *app.ObjectServiceConfig) { cfg.Authz = authz })

	carol := iam.Principal{AccessKeyID: "C", User: "carol"}
	tests := map[string]struct {
		do     func(ctx context.Context) error
		denied bool
		// sub is the sub-bucket the one read asks for; "" for none.
		sub string
	}{
		"put under the Deny": {sub: "s15000", denied: true, do: func(ctx context.Context) error {
			_, err := objects.Put(ctx, bobMayAll, app.PutInput{Bucket: "site", Key: "s15000/new.txt", Body: bytes.NewReader([]byte("x")), Size: 1})
			return err
		}},
		"get under the Deny": {sub: "s15000", denied: true, do: func(ctx context.Context) error {
			return getAll(ctx, objects, bobMayAll, "s15000/a.txt")
		}},
		// A Deny cannot name a listing; the policy of the 15000th has its
		// say on listings by its Allow: carol, who may list nothing of her
		// own, lists its keys and not those of its neighbour.
		"list under it, by whom it allows": {sub: "s15000", do: func(ctx context.Context) error {
			_, err := objects.List(ctx, carol, "site", object.ListOptions{Prefix: "s15000/", MaxKeys: 100})
			return err
		}},
		"list in the one before, by whom the 15000th allows": {sub: "s14999", denied: true, do: func(ctx context.Context) error {
			_, err := objects.List(ctx, carol, "site", object.ListOptions{Prefix: "s14999/", MaxKeys: 100})
			return err
		}},
		"put in the one before": {sub: "s14999", do: func(ctx context.Context) error {
			_, err := objects.Put(ctx, bobMayAll, app.PutInput{Bucket: "site", Key: "s14999/new.txt", Body: bytes.NewReader([]byte("x")), Size: 1})
			return err
		}},
		"get in the one before": {sub: "s14999", do: func(ctx context.Context) error {
			return getAll(ctx, objects, bobMayAll, "s14999/a.txt")
		}},
		"get in the first": {sub: "s00001", do: func(ctx context.Context) error {
			return getAll(ctx, objects, bobMayAll, "s00001/a.txt")
		}},
		"list in the one before": {sub: "s14999", do: func(ctx context.Context) error {
			_, err := objects.List(ctx, bobMayAll, "site", object.ListOptions{Prefix: "s14999/", MaxKeys: 100})
			return err
		}},
		"get at the top": {do: func(ctx context.Context) error {
			return getAll(ctx, objects, bobMayAll, "top.txt")
		}},
	}
	// Not in parallel: each counts the reads of its own request.
	for _, name := range slices.Sorted(func(yield func(string) bool) {
		for name := range tests {
			if !yield(name) {
				return
			}
		}
	}) {
		tt := tests[name]
		before, asked := reads.one.Load(), len(reads.asked)
		err := tt.do(app.WithRequestScope(ctx))
		if tt.denied != errors.Is(err, domain.ErrAccessDenied) || (!tt.denied && err != nil) {
			t.Errorf("%s = %v, want denied %v", name, err, tt.denied)
		}
		if got := reads.one.Load() - before; got != 1 {
			t.Errorf("%s read the access %d times, want once", name, got)
		} else if reads.asked[asked] != tt.sub {
			t.Errorf("%s read the sub-bucket %q, want %q", name, reads.asked[asked], tt.sub)
		}
	}
	if whole := reads.whole.Load(); whole != 0 {
		t.Errorf("the authorizer read every sub-bucket of a bucket %d times", whole)
	}
}

// getAll gets an object and reads it to the end.
func getAll(ctx context.Context, objects *app.ObjectService, principal iam.Principal, key string) error {
	out, err := objects.Get(ctx, principal, app.GetInput{Bucket: "site", Key: key})
	if err != nil {
		return err
	}
	defer func() { _ = out.Body.Close() }()
	_, err = io.Copy(io.Discard, out.Body)
	return err
}

// TestAPartialListNeverSkipsASubBucketPolicy: a request scope that was told
// a page of the sub-buckets of a bucket - not all of them - decides a key
// in a sub-bucket the page does not hold by reading that sub-bucket, and
// never as a key in no sub-bucket: its Deny holds. Only a list that is all
// the bucket has lets a key outside it go unread.
func TestAPartialListNeverSkipsASubBucketPolicy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	meta := porttest.NewMemMetadata()
	if err := meta.CreateBucket(ctx, bucket.Bucket{Name: "site", CreatedAt: testNow}); err != nil {
		t.Fatal(err)
	}
	manySubBuckets(t, meta, 1500, map[string]string{"s01400": denyBobIn("s01400"), "s00002": denyBobIn("s00002")})
	page := func(startAfter, prefix string, limit int) ([]bucket.SubBucket, string) {
		subs, next, err := meta.ListSubBucketsPage(ctx, "site", startAfter, prefix, limit)
		if err != nil {
			t.Fatal(err)
		}
		return subs, next
	}
	first, _ := page("", "", 1000)
	second, _ := page("s01000", "", 1000)
	filtered, _ := page("", "s000", 1000)
	small, _ := page("", "", 10)
	tests := map[string]struct {
		subs     []bucket.SubBucket
		complete bool
		key      string
		denied   bool
		reads    int64
	}{
		"the first page, a key after it":                  {subs: first, key: "s01400/a", denied: true, reads: 1},
		"the second page, a key before it":                {subs: second, key: "s00002/a", denied: true, reads: 1},
		"a page of a prefix, a key outside it":            {subs: filtered, key: "s01400/a", denied: true, reads: 1},
		"a page of ten, a key after it":                   {subs: small, key: "s01400/a", denied: true, reads: 1},
		"the first page, a key on it":                     {subs: first, key: "s00002/a", denied: true},
		"the first page, an allowed key on it":            {subs: first, key: "s00003/a"},
		"the second page, the key on it":                  {subs: second, key: "s01400/a", denied: true},
		"the first page, an allowed key after it":         {subs: first, key: "s01401/a", reads: 1},
		"the first page, a sub-bucket nobody registered":  {subs: first, key: "s99999/a", reads: 1},
		"nothing told, a key in a sub-bucket":             {key: "s01400/a", denied: true, reads: 1},
		"all there is of a bucket with none, a key of it": {complete: true, key: "s01400/a"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reads := newAccessReads(meta)
			authz := app.NewAuthorizer(slog.New(slog.DiscardHandler), porttest.NewClock(testNow), nil).WithSubBuckets(reads)
			scope := app.WithRequestScope(ctx)
			// The policy of the bucket is read first, at the top: no
			// sub-bucket is read with it.
			if err := authz.Authorize(scope, iam.Request{Principal: bobMayAll, Action: iam.ActionGetObject, Resource: iam.Resource{Bucket: "site", Key: "top.txt"}}); err != nil {
				t.Fatal(err)
			}
			if tt.subs != nil || tt.complete {
				app.PrimeSubBuckets(scope, "site", tt.subs, tt.complete)
			}
			before := reads.one.Load()
			for _, action := range []iam.Action{iam.ActionGetObject, iam.ActionPutObject} {
				err := authz.Authorize(scope, iam.Request{Principal: bobMayAll, Action: action, Resource: iam.Resource{Bucket: "site", Key: tt.key}})
				if tt.denied != errors.Is(err, domain.ErrAccessDenied) || (!tt.denied && err != nil) {
					t.Errorf("%s %s = %v, want denied %v", action, tt.key, err, tt.denied)
				}
			}
			if got := reads.one.Load() - before; got != tt.reads {
				t.Errorf("the scope read %d sub-buckets, want %d", got, tt.reads)
			}
			if reads.whole.Load() != 0 {
				t.Error("the authorizer read every sub-bucket of the bucket")
			}
		})
	}
}

// TestSubBucketPolicyMemoryIsBounded: the authorizer remembers the parsed
// policies of at most half its bound of sub-buckets, forgetting the one
// asked about least recently - never a count of a bucket's sub-buckets -
// and every policy decides all the same, remembered or not.
func TestSubBucketPolicyMemoryIsBounded(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	meta := porttest.NewMemMetadata()
	if err := meta.CreateBucket(ctx, bucket.Bucket{Name: "site", CreatedAt: testNow}); err != nil {
		t.Fatal(err)
	}
	policies := map[string]string{}
	for i := 1; i <= 40; i++ {
		name := fmt.Sprintf("s%05d", i)
		policies[name] = denyBobIn(name)
	}
	manySubBuckets(t, meta, 40, policies)
	size := len(denyBobIn("s00001"))
	tests := map[string]struct {
		entries, bytes int
		// remembered is how many the memory holds after all 40 were asked
		// about.
		remembered int
	}{
		"by entries":         {entries: 20, bytes: 1 << 20, remembered: 10},
		"by bytes":           {entries: 1000, bytes: 2*3*size + 1, remembered: 3},
		"room for all":       {entries: 1000, bytes: 1 << 20, remembered: 40},
		"room for none":      {entries: 1, bytes: 1 << 20},
		"a document too big": {entries: 1000, bytes: size},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			authz := app.NewAuthorizer(slog.New(slog.DiscardHandler), porttest.NewClock(testNow), nil).WithSubBuckets(meta).
				WithParsedPolicyBounds(tt.entries, tt.bytes)
			for round := range 2 {
				for i := 1; i <= 40; i++ {
					key := fmt.Sprintf("s%05d/a", i)
					err := authz.Authorize(ctx, iam.Request{Principal: bobMayAll, Action: iam.ActionGetObject, Resource: iam.Resource{Bucket: "site", Key: key}})
					if !errors.Is(err, domain.ErrAccessDenied) {
						t.Fatalf("round %d, %s = %v, want its Deny", round, key, err)
					}
				}
			}
			entries, bytes := authz.ParsedSubBucketPolicies()
			if entries != tt.remembered || bytes != tt.remembered*size {
				t.Errorf("the memory holds %d policies of %d bytes, want %d of %d", entries, bytes, tt.remembered, tt.remembered*size)
			}
			// The ones asked about last are those remembered.
			if tt.remembered > 0 && authz.ParsedSubBucketPolicy("site", "s00040") == nil {
				t.Error("the policy asked about last is not remembered")
			}
			if tt.remembered < 40 && authz.ParsedSubBucketPolicy("site", "s00001") != nil {
				t.Error("the policy asked about least recently is still remembered")
			}
		})
	}
}

// TestSubBucketServiceListPage: the sub-buckets of a bucket are listed a
// page at a time, after a name and of a prefix, every one for whoever may
// list them or the bucket, and for anybody else those whose keys they may
// list - a continuation then names only a sub-bucket they were shown. Who
// sees nothing of the bucket is refused, from any page, and audited; who
// sees some is given an empty page where a page has none of them.
func TestSubBucketServiceListPage(t *testing.T) {
	t.Parallel()
	policies := map[string]string{}
	var bobs []string
	for i := 100; i <= 2500; i += 100 {
		name := fmt.Sprintf("s%05d", i)
		policies[name] = listForBobIn()
		bobs = append(bobs, name)
	}
	all := make([]string, 0, 2500)
	for i := 1; i <= 2500; i++ {
		all = append(all, fmt.Sprintf("s%05d", i))
	}
	tests := map[string]struct {
		principal  iam.Principal
		startAfter string
		prefix     string
		limit      int
		// want are the names of every page, from the first to the last.
		want   []string
		pages  int
		err    error
		denied bool
	}{
		"root, pages of the most":         {principal: porttest.Root(), want: all, pages: 3},
		"a page of less than one":         {principal: porttest.Root(), limit: -1, err: domain.ErrInvalidArgument},
		"too many to a page":              {principal: porttest.Root(), limit: ports.MaxSubBucketPage + 1, err: domain.ErrInvalidArgument},
		"who may list them, pages of 700": {principal: subViewer, limit: 700, want: all, pages: 4},
		"who may list the bucket":         {principal: subReader, limit: 1000, want: all, pages: 3},
		"after a name, of a prefix":       {principal: subAdmin, startAfter: "s00150", prefix: "s001", limit: 20, want: all[150:199], pages: 3},
		"bob, pages of ten":               {principal: subBob, limit: 10, want: bobs, pages: 3},
		"bob, of a prefix":                {principal: subBob, prefix: "s02", limit: 10, want: bobs[19:], pages: 1},
		"bob, after the last of his":      {principal: subBob, startAfter: "s02500", limit: 10, want: []string{}, pages: 1},
		"bob, of a prefix he sees none of": {
			principal: subBob, prefix: "s0005", limit: 10, want: []string{}, pages: 1,
		},
		"who sees nothing":              {principal: subNobody, limit: 10, err: domain.ErrAccessDenied, denied: true},
		"who sees nothing, from a name": {principal: subNobody, startAfter: "s01000", limit: 10, err: domain.ErrAccessDenied, denied: true},
		"who sees nothing, of a prefix": {principal: subNobody, prefix: "s01", limit: 10, err: domain.ErrAccessDenied, denied: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := newSubBucketFixture(t)
			manySubBuckets(t, f.meta, 2500, policies)
			limit := tt.limit
			if limit == 0 {
				limit = ports.MaxSubBucketPage
			}
			var got []string
			after, pages := tt.startAfter, 0
			for {
				page, err := f.subs.ListPage(ctx, tt.principal, "site", after, tt.prefix, limit)
				if tt.err != nil {
					if !errors.Is(err, tt.err) {
						t.Fatalf("ListPage = %+v, %v; want %v", page, err, tt.err)
					}
					break
				}
				if err != nil {
					t.Fatalf("ListPage after %q: %v", after, err)
				}
				pages++
				if page.SubBuckets == nil || len(page.SubBuckets) > limit {
					t.Fatalf("a page of %d, limit %d", len(page.SubBuckets), limit)
				}
				for _, sub := range page.SubBuckets {
					got = append(got, sub.Name)
					if sub.Policy != nil {
						t.Errorf("a page shows the policy of %s", sub.Name)
					}
				}
				if page.Next == "" {
					break
				}
				// A continuation names a sub-bucket of the page.
				if !slices.ContainsFunc(page.SubBuckets, func(s bucket.SubBucket) bool { return s.Name == page.Next }) {
					t.Fatalf("the continuation %q is not on the page", page.Next)
				}
				after = page.Next
			}
			if tt.err == nil {
				if got == nil {
					got = []string{}
				}
				if !slices.Equal(got, tt.want) || pages != tt.pages {
					t.Errorf("ListPage gave %d pages of %d names (%v...), want %d of %d", pages, len(got), head(got), tt.pages, len(tt.want))
				}
			}
			records := f.records(t)
			if tt.denied {
				wantRecord(t, records, iam.ActionListSubBuckets, audit.Denied)
			} else if len(records) != 0 {
				t.Errorf("listing left audit records: %+v", records)
			}
		})
	}
}

// head returns the first few names, for a message.
func head(names []string) []string {
	return names[:min(len(names), 5)]
}

// TestSubBucketServiceListIsTheFirstTen: the listing of old answers the
// first ListedSubBuckets the caller is shown, however many the bucket has.
func TestSubBucketServiceListIsTheFirstTen(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		principal iam.Principal
		want      []string
	}{
		"root": {principal: porttest.Root(), want: []string{"s00001", "s00002", "s00003", "s00004", "s00005", "s00006", "s00007", "s00008", "s00009", "s00010"}},
		"bob":  {principal: subBob, want: []string{"s00500", "s01000"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSubBucketFixture(t)
			manySubBuckets(t, f.meta, 1200, map[string]string{"s00500": listForBobIn(), "s01000": listForBobIn()})
			got, err := f.subs.List(t.Context(), tt.principal, "site")
			if err != nil {
				t.Fatal(err)
			}
			names := []string{}
			for _, sub := range got {
				names = append(names, sub.Name)
			}
			if !slices.Equal(names, tt.want) || app.ListedSubBuckets != 10 {
				t.Errorf("List = %v, want %v", names, tt.want)
			}
		})
	}
}

// TestVisibilityWalksThePagesOfSubBuckets: a bucket that a caller sees only
// through one sub-bucket, beyond the first page of them, is in the
// caller's list of buckets and searched by them; a Deny of a sub-bucket on
// a later page holds there as well.
func TestVisibilityWalksThePagesOfSubBuckets(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		policies map[string]string
		want     []string
	}{
		"seen through the last":           {policies: map[string]string{"s02400": listForBobIn()}, want: []string{"site"}},
		"seen through the first":          {policies: map[string]string{"s00001": listForBobIn()}, want: []string{"site"}},
		"seen through none":               {policies: map[string]string{"s02400": denyBobIn("s02400")}},
		"one shown, one denied, on pages": {policies: map[string]string{"s00005": listForBobIn(), "s02400": denyBobIn("s02400")}, want: []string{"site"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := newFixture(t)
			f.createBucket(t, "site")
			f.createBucket(t, "other")
			manySubBuckets(t, f.meta, 2500, tt.policies)
			reads := newAccessReads(f.meta)
			authz := app.NewAuthorizer(slog.New(slog.DiscardHandler), f.clock, nil).WithSubBuckets(reads)
			buckets := app.NewBucketService(f.meta, authz, f.clock).WithUndo(f.meta, f.meta, slog.New(slog.DiscardHandler))
			got, err := buckets.List(ctx, subBob)
			if tt.want == nil {
				if !errors.Is(err, domain.ErrAccessDenied) {
					t.Fatalf("List = %v, %v; want it refused", got, err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				names := []string{}
				for _, b := range got {
					names = append(names, b.Name)
				}
				if !slices.Equal(names, tt.want) {
					t.Errorf("List = %v, want %v", names, tt.want)
				}
			}
			if reads.whole.Load() != 0 {
				t.Error("the authorizer read every sub-bucket of a bucket")
			}
			// Decided from the pages the walk read: the sub-buckets on them
			// are not read again one by one.
			if one := reads.one.Load(); one > 2 {
				t.Errorf("the sub-buckets were read one by one: %d reads", one)
			}
			for _, sub := range reads.asked {
				if strings.HasPrefix(sub, "s") {
					t.Errorf("a sub-bucket the walk had read was read again: %s", sub)
				}
			}
		})
	}
}
