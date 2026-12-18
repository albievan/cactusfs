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
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

// GetSubBucketChainAccess is one read too, of the levels of a chain
// (ADR-0047): each is asked, and "" for a chain of none - the policy alone,
// as GetSubBucketAccess of "" is.
func (c *accessReads) GetSubBucketChainAccess(ctx context.Context, bucketName string, chain []string) (ports.BucketAccess, error) {
	c.one.Add(1)
	c.mu <- struct{}{}
	if len(chain) == 0 {
		c.asked = append(c.asked, "")
	}
	c.asked = append(c.asked, chain...)
	<-c.mu
	return c.meta.GetSubBucketChainAccess(ctx, bucketName, chain)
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
// a page of the sub-buckets of a bucket - not all of them - decides a
// listing in a sub-bucket the page does not hold by reading that
// sub-bucket, and never as a listing in no sub-bucket; only a list that is
// all the bucket has lets one outside it go unread. A read or a write is
// never decided from a page at all (review of 488b2c0): the sub-bucket is
// read, once a scope, and its Deny holds - even after a page that claimed to
// be all there is.
func TestAPartialListNeverSkipsASubBucketPolicy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	meta := porttest.NewMemMetadata()
	if err := meta.CreateBucket(ctx, bucket.Bucket{Name: "site", CreatedAt: testNow}); err != nil {
		t.Fatal(err)
	}
	manySubBuckets(t, meta, 1500, map[string]string{"s01400": denyBobIn("s01400"), "s00002": denyBobIn("s00002")})
	page := func(startAfter, prefix string, limit int) ([]bucket.SubBucket, string) {
		subs, next, err := meta.ListSubBucketsPage(ctx, "site", "", startAfter, prefix, limit)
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
		// denied is what the store's policies say of a get and a put;
		// listReads the reads a listing of the key's sub-bucket costs
		// after the page.
		denied    bool
		listReads int64
	}{
		"the first page, a key after it":                  {subs: first, key: "s01400/a", denied: true, listReads: 1},
		"the second page, a key before it":                {subs: second, key: "s00002/a", denied: true, listReads: 1},
		"a page of a prefix, a key outside it":            {subs: filtered, key: "s01400/a", denied: true, listReads: 1},
		"a page of ten, a key after it":                   {subs: small, key: "s01400/a", denied: true, listReads: 1},
		"the first page, a key on it":                     {subs: first, key: "s00002/a", denied: true},
		"the first page, an allowed key on it":            {subs: first, key: "s00003/a"},
		"the second page, the key on it":                  {subs: second, key: "s01400/a", denied: true},
		"the first page, an allowed key after it":         {subs: first, key: "s01401/a", listReads: 1},
		"the first page, a sub-bucket nobody registered":  {subs: first, key: "s99999/a", listReads: 1},
		"nothing told, a key in a sub-bucket":             {key: "s01400/a", denied: true, listReads: 1},
		"all there is of a bucket with none, a key of it": {complete: true, key: "s01400/a", denied: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reads := newAccessReads(meta)
			authz := app.NewAuthorizer(slog.New(slog.DiscardHandler), porttest.NewClock(testNow), nil).WithSubBuckets(reads)
			prime := func(scope context.Context) {
				// The policy of the bucket is read first, at the top: no
				// sub-bucket is read with it.
				if err := authz.Authorize(scope, iam.Request{Principal: bobMayAll, Action: iam.ActionGetObject, Resource: iam.Resource{Bucket: "site", Key: "top.txt"}}); err != nil {
					t.Fatal(err)
				}
				if tt.subs != nil || tt.complete {
					app.PrimeSubBuckets(scope, "site", tt.subs, tt.complete)
				}
			}

			// A listing is decided from the page where the page knows.
			scope := app.WithRequestScope(ctx)
			prime(scope)
			before := reads.one.Load()
			sub, _, _ := strings.Cut(tt.key, "/")
			listing := iam.Request{Principal: bobMayAll, Action: iam.ActionListBucket, Resource: iam.Resource{Bucket: "site"}, ListPrefix: sub + "/"}
			if err := authz.Authorize(scope, listing); err != nil {
				t.Errorf("a listing of %s/ = %v", sub, err)
			}
			if got := reads.one.Load() - before; got != tt.listReads {
				t.Errorf("a listing read %d sub-buckets, want %d", got, tt.listReads)
			}

			// A get and a put read the sub-bucket themselves, once.
			scope = app.WithRequestScope(ctx)
			prime(scope)
			before = reads.one.Load()
			for _, action := range []iam.Action{iam.ActionGetObject, iam.ActionPutObject} {
				err := authz.Authorize(scope, iam.Request{Principal: bobMayAll, Action: action, Resource: iam.Resource{Bucket: "site", Key: tt.key}})
				if tt.denied != errors.Is(err, domain.ErrAccessDenied) || (!tt.denied && err != nil) {
					t.Errorf("%s %s = %v, want denied %v", action, tt.key, err, tt.denied)
				}
			}
			if got := reads.one.Load() - before; got != 1 {
				t.Errorf("a get and a put read %d sub-buckets, want 1", got)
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
		"root, pages of the most":   {principal: porttest.Root(), limit: ports.MaxSubBucketPage, want: all, pages: 3},
		"root, the most by default": {principal: porttest.Root(), want: all, pages: 3},
		"bob, the most by default":  {principal: subBob, want: bobs, pages: 1},
		// The tenth of his under s01 is followed by hidden ones only: no
		// continuation says that some follow.
		"bob, his last on a full page":    {principal: subBob, prefix: "s01", limit: 10, want: bobs[9:19], pages: 1},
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
				page, err := f.subs.ListPage(ctx, tt.principal, "site", "", after, tt.prefix, tt.limit)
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

// stepClock is a clock that moves on by step every time it is read, so that
// the time of a call runs out after a number of pages.
type stepClock struct {
	mu   sync.Mutex
	now  time.Time
	step time.Duration
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now
	c.now = now.Add(c.step)
	return now
}

// TestVisibilityWalksThePagesOfSubBuckets: a bucket that a caller sees only
// through one sub-bucket, beyond the first page of them, is in the caller's
// list of buckets and searched by them - all buckets, or that one named; a
// Deny of a sub-bucket on a later page holds there as well. The sub-buckets
// on the pages are decided from the pages, not read again one by one. When
// the time of the call runs out before the sub-bucket is come to, the list
// of buckets fails, and a search of the bucket named is refused through the
// gate and audited - never told that the bucket is there.
func TestVisibilityWalksThePagesOfSubBuckets(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		policies map[string]string
		// step, when set, is how far the clock of the call moves at every
		// reading: the time runs out on the third page.
		step time.Duration
		// want are the buckets listed; nil is refused.
		want []string
		// found are what a search of the bucket site finds; nil is
		// refused.
		found []string
		// listErr is what the list of buckets fails with, when it does
		// for want of time.
		listErr error
	}{
		"seen through the last": {
			policies: map[string]string{"s02400": listForBobIn()}, want: []string{"site"}, found: []string{"o:site/s02400/report.txt"},
		},
		"seen through the first": {
			policies: map[string]string{"s00001": listForBobIn()}, want: []string{"site"}, found: []string{"o:site/s00001/report.txt"},
		},
		"seen through none": {policies: map[string]string{"s02400": denyBobIn("s02400")}},
		"one shown, one denied, on pages": {
			policies: map[string]string{"s00005": listForBobIn(), "s02400": denyBobIn("s02400")},
			want:     []string{"site"}, found: []string{"o:site/s00005/report.txt"},
		},
		"the time runs out before the one seen": {
			policies: map[string]string{"s02400": listForBobIn()}, step: 600 * time.Millisecond, listErr: domain.ErrUnavailable,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := newFixture(t)
			f.createBucket(t, "site")
			f.createBucket(t, "other")
			manySubBuckets(t, f.meta, 2500, tt.policies)
			for _, sub := range []string{"s00001", "s00005", "s02400"} {
				f.put(t, "site", sub+"/report.txt", []byte("r"))
			}
			reads := newAccessReads(f.meta)
			trail := porttest.NewMemIAM()
			logger := slog.New(slog.DiscardHandler)
			auditor := app.NewAuditor(trail, f.clock, logger)
			authz := app.NewAuthorizer(logger, f.clock, auditor).WithSubBuckets(reads)
			var clock ports.Clock = f.clock
			if tt.step != 0 {
				clock = &stepClock{now: testNow, step: tt.step}
			}

			buckets := app.NewBucketService(f.meta, authz, clock).WithUndo(f.meta, f.meta, logger)
			got, err := buckets.List(ctx, subBob)
			switch {
			case tt.listErr != nil:
				if !errors.Is(err, tt.listErr) {
					t.Errorf("List = %v, %v; want %v", got, err, tt.listErr)
				}
			case tt.want == nil:
				if !errors.Is(err, domain.ErrAccessDenied) {
					t.Errorf("List = %v, %v; want it refused", got, err)
				}
			case err != nil:
				t.Errorf("List: %v", err)
			default:
				names := []string{}
				for _, b := range got {
					names = append(names, b.Name)
				}
				if !slices.Equal(names, tt.want) {
					t.Errorf("List = %v, want %v", names, tt.want)
				}
			}

			search, err := app.NewSearchService(app.SearchServiceConfig{
				Buckets: f.meta, Index: f.meta, Policies: f.meta, SubBuckets: f.meta, Authz: authz, Clock: clock, Logger: logger,
			})
			if err != nil {
				t.Fatal(err)
			}
			if tt.step != 0 {
				// The search's own time: the third page of sub-buckets is not
				// begun.
				search.WithSearchBounds(app.MaxSearchExamined, app.MaxSearchBuckets, app.SearchChunk, tt.step*3/2)
			}
			for _, in := range []app.SearchInput{{Query: "report", Bucket: "site"}, {Query: "report"}} {
				if in.Bucket == "" && tt.step != 0 {
					// Of all buckets the call fails, as the list does.
					continue
				}
				out, err := search.Search(ctx, subBob, in)
				if tt.found == nil {
					if !errors.Is(err, domain.ErrAccessDenied) {
						t.Errorf("Search(%+v) = %+v, %v; want it refused", in, out, err)
					}
					continue
				}
				if err != nil {
					t.Errorf("Search(%+v): %v", in, err)
					continue
				}
				if names := found(out.Results); !slices.Equal(names, tt.found) {
					t.Errorf("Search(%+v) found %v, want %v", in, names, tt.found)
				}
			}
			auditor.Flush(ctx)
			records, err := trail.ListAudit(ctx, 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			if tt.found == nil && !slices.ContainsFunc(records, func(r audit.Record) bool {
				return r.Outcome == audit.Denied && r.Action == string(iam.ActionListBucket) && r.Resource == "arn:aws:s3:::site"
			}) {
				t.Errorf("the refusal of the search is not audited: %+v", records)
			}

			if reads.whole.Load() != 0 {
				t.Error("the authorizer read every sub-bucket of a bucket")
			}
			for _, sub := range reads.asked {
				if strings.HasPrefix(sub, "s0") {
					t.Errorf("a sub-bucket the walk had read was read again: %s", sub)
				}
			}
		})
	}
}

// TestSubBucketServiceListPageInTheTimeOfACall: ListPage begins no page of
// the store after MaxSearchTime. What it found by then is a page with a
// continuation after it; when that is nothing, whoever may not list the
// bucket is refused - audited, and not told that the bucket is there - and
// so is an empty page after a name whose look for anything shown runs out.
func TestSubBucketServiceListPageInTheTimeOfACall(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		policies   map[string]string
		startAfter string
		want       []string
		next       string
		denied     bool
	}{
		"found before the time ran out": {
			policies: map[string]string{"s00100": listForBobIn(), "s02400": listForBobIn()}, want: []string{"s00100"}, next: "s00100",
		},
		"nothing found by then": {policies: map[string]string{"s02400": listForBobIn()}, denied: true},
		"after his last, nothing found by then": {
			policies: map[string]string{"s02400": listForBobIn()}, startAfter: "s02400", denied: true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := newSubBucketFixture(t)
			manySubBuckets(t, f.meta, 2500, tt.policies)
			// A second a reading: the third page is not begun.
			subs := app.NewSubBucketService(f.meta, f.authz, f.auditor, &stepClock{now: testNow, step: time.Second}, slog.New(slog.DiscardHandler))
			page, err := subs.ListPage(ctx, subBob, "site", "", tt.startAfter, "", 10)
			if tt.denied {
				if !errors.Is(err, domain.ErrAccessDenied) || errors.Is(err, domain.ErrUnavailable) {
					t.Fatalf("ListPage = %+v, %v; want it refused", page, err)
				}
				wantRecord(t, f.records(t), iam.ActionListSubBuckets, audit.Denied)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			names := []string{}
			for _, sub := range page.SubBuckets {
				names = append(names, sub.Name)
			}
			if !slices.Equal(names, tt.want) || page.Next != tt.next {
				t.Errorf("ListPage = %v next %q, want %v next %q", names, page.Next, tt.want, tt.next)
			}
		})
	}
}

// TestASubBucketIsNotPairedWithAnotherBucketPolicy: a request scope decides
// every request about a bucket from the policy of the bucket it read first.
// A sub-bucket read later comes with the bucket's policy as that read saw
// it; when that is another document - a Deny moved from the sub-bucket into
// the bucket's policy in between - the request is refused with
// domain.ErrUnavailable and never allowed by a pair of policies no state
// ever had.
func TestASubBucketIsNotPairedWithAnotherBucketPolicy(t *testing.T) {
	t.Parallel()
	bucketDeny := `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"AWS":"arn:aws:iam:::user/bob"},"Action":"s3:GetObject","Resource":"arn:aws:s3:::site/s00002/*"}]}`
	tests := map[string]struct {
		// move moves the Deny from sub-bucket s00002 into the bucket's
		// policy between the two requests.
		move bool
		// second is the key of the second request.
		second string
		want   error
	}{
		"the Deny moved, a key of its sub-bucket":   {move: true, second: "s00002/x", want: domain.ErrUnavailable},
		"nothing moved, a key of its sub-bucket":    {second: "s00002/x", want: domain.ErrAccessDenied},
		"the Deny moved, a key in no sub-bucket":    {move: true, second: "top.txt"},
		"the Deny moved, a sub-bucket read already": {move: true, second: "s00001/y"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			meta := porttest.NewMemMetadata()
			if err := meta.CreateBucket(ctx, bucket.Bucket{Name: "site", CreatedAt: testNow}); err != nil {
				t.Fatal(err)
			}
			manySubBuckets(t, meta, 3, map[string]string{"s00002": denyBobIn("s00002")})
			authz := app.NewAuthorizer(slog.New(slog.DiscardHandler), porttest.NewClock(testNow), nil).WithSubBuckets(meta)
			get := func(ctx context.Context, key string) error {
				return authz.Authorize(ctx, iam.Request{Principal: bobMayAll, Action: iam.ActionGetObject, Resource: iam.Resource{Bucket: "site", Key: key}})
			}
			scope := app.WithRequestScope(ctx)
			if err := get(scope, "s00001/x"); err != nil {
				t.Fatalf("the first request: %v", err)
			}
			if tt.move {
				if err := meta.SetBucketConfig(ctx, "site", bucket.ConfigPolicy, []byte(bucketDeny)); err != nil {
					t.Fatal(err)
				}
				if err := meta.PutSubBucket(ctx, "site", bucket.SubBucket{Name: "s00002", CreatedAt: testNow}, audit.Record{}); err != nil {
					t.Fatal(err)
				}
			}
			err := get(scope, tt.second)
			if (tt.want == nil) != (err == nil) || (tt.want != nil && !errors.Is(err, tt.want)) {
				t.Fatalf("the second request = %v, want %v", err, tt.want)
			}
			// A new scope reads the state as it is now: the Deny holds.
			if tt.move && tt.second == "s00002/x" {
				if err := get(app.WithRequestScope(ctx), tt.second); !errors.Is(err, domain.ErrAccessDenied) {
					t.Errorf("in a new scope = %v, want the bucket's Deny", err)
				}
			}
		})
	}
}
