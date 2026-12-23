package app_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// countData is what the buckets of a count hold. docs/gone.txt is deleted
// once the bucket keeps versions: a delete marker is its current version.
func countData() map[string][]string {
	return map[string][]string{
		"alpha": {
			"Upper/u.txt", "a.txt", "docs/1.txt", "docs/2.txt", "docs/gone.txt",
			"inv/q1/a.txt", "inv/q1/b.txt", "inv/x.txt", "inventory/i.txt", "photos/p.jpg",
		},
		"delta": {"d/f.txt"},
		"empty": {},
	}
}

// countSubBuckets are the sub-buckets of countData, a parent before those
// inside it: bob may list inv, and what is inside it, and photos/y; the
// policy of inventory is damaged; delta's own policy denies him the bucket.
func countSubBuckets() []subSearchSub {
	return []subSearchSub{
		{"alpha", "inv", bobMayList("alpha")},
		{"alpha", "inv/q1", ""},
		{"alpha", "inv/q1/deep", ""},
		{"alpha", "inventory", `{"Version":`},
		{"alpha", "photos", ""},
		{"alpha", "photos/y", bobMayList("alpha")},
		{"delta", "d", bobMayList("delta")},
	}
}

// countFixture is a PrefixCountService over countData, behind the
// authorizer a node has.
type countFixture struct {
	f     *searchFixture
	index *countingIndex
	subs  ports.SubBucketLister
}

func newCountFixture(ctx context.Context, t *testing.T) *countFixture {
	t.Helper()
	c := &countFixture{}
	c.f = newSearchFixture(ctx, t, countData(), func(ix ports.ObjectIndex) ports.ObjectIndex {
		c.index = &countingIndex{ObjectIndex: ix}
		return c.index
	})
	meta := c.f.base.meta
	if err := meta.SetBucketVersioning(ctx, "alpha", bucket.VersioningEnabled); err != nil {
		t.Fatal(err)
	}
	if deleted, err := c.f.base.objects.Delete(ctx, porttest.Root(), app.DeleteInput{Bucket: "alpha", Key: "docs/gone.txt"}); err != nil || deleted.Marker == nil {
		t.Fatalf("Delete = %+v, %v", deleted, err)
	}
	for _, sub := range countSubBuckets() {
		if err := meta.PutSubBucket(ctx, sub.bucket, bucket.SubBucket{Name: sub.path, Policy: []byte(sub.policy), CreatedAt: testNow}, audit.Record{}); err != nil {
			t.Fatalf("PutSubBucket(%s/%s): %v", sub.bucket, sub.path, err)
		}
	}
	if err := meta.SetBucketConfig(ctx, "delta", bucket.ConfigPolicy, []byte(bobMayNotList("delta"))); err != nil {
		t.Fatal(err)
	}
	c.f.authz.WithSubBuckets(&countingSubBucketLister{meta: meta})
	c.subs = meta
	return c
}

// service returns the use case, with the sub-buckets read from subs.
func (c *countFixture) service(t *testing.T, subs ports.SubBucketLister) *app.PrefixCountService {
	t.Helper()
	s, err := app.NewPrefixCountService(app.PrefixCountServiceConfig{
		Buckets: c.f.base.meta, Index: c.index, SubBuckets: subs, Authz: c.f.asked, Auditor: c.f.auditor, Clock: c.f.base.clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// count is one expected PrefixCount, in short.
type count struct {
	objects, subs int64
	complete      bool
	refused       bool
}

func countsOf(got []app.PrefixCount) []count {
	out := make([]count, len(got))
	for i, c := range got {
		out[i] = count{objects: c.Objects, subs: c.SubBuckets, complete: c.Complete, refused: c.Refused}
	}
	return out
}

func sameCounts(got []app.PrefixCount, prefixes []string, want []count) bool {
	asked := make([]string, len(got))
	for i, c := range got {
		asked[i] = c.Prefix
	}
	return slices.Equal(countsOf(got), want) && slices.Equal(asked, prefixes)
}

// TestCountUnderPrefixes: the current objects under each prefix - a delete
// marker is none - and the sub-buckets of every level whose path is under
// it, in the order asked, for who may list each prefix as a listing of it
// decides; a prefix they may not list is refused and counts nothing. A call
// that asked for one leaves one denial, naming how many were refused and
// the first; a call refused nothing leaves none (PLAN BC.1).
func TestCountUnderPrefixes(t *testing.T) {
	t.Parallel()
	bob := iam.Principal{AccessKeyID: "B", User: "bob"}
	tests := map[string]struct {
		principal iam.Principal
		bucket    string
		prefixes  []string
		want      []count
		// denial is the details of the one denial the call leaves; none
		// when nil.
		denial map[string]string
	}{
		"the whole bucket": {
			principal: porttest.Root(), prefixes: []string{""}, want: []count{{9, 6, true, false}},
		},
		"the rows of a level": {
			principal: porttest.Root(),
			prefixes:  []string{"Upper/", "docs/", "inv/", "inventory/", "photos/"},
			want:      []count{{1, 0, true, false}, {2, 0, true, false}, {3, 2, true, false}, {1, 0, true, false}, {1, 1, true, false}},
		},
		"nested levels": {
			principal: porttest.Root(), prefixes: []string{"inv/q1/", "inv/q1/deep/", "photos/y/"},
			want: []count{{2, 1, true, false}, {0, 0, true, false}, {0, 0, true, false}},
		},
		"prefixes that end inside a name": {
			principal: porttest.Root(), prefixes: []string{"inv", "inv/q", "i", "p"},
			want: []count{{4, 4, true, false}, {2, 2, true, false}, {4, 4, true, false}, {1, 2, true, false}},
		},
		"nothing under them": {
			principal: porttest.Root(), prefixes: []string{"nothing/", "docs/gone", "zzz", "inv/q1/deep/x/", "-x"},
			want: []count{{0, 0, true, false}, {0, 0, true, false}, {0, 0, true, false}, {0, 0, true, false}, {0, 0, true, false}},
		},
		"asked twice, counted twice": {
			principal: porttest.Root(), prefixes: []string{"docs/", "docs/"},
			want: []count{{2, 0, true, false}, {2, 0, true, false}},
		},
		"an empty bucket": {
			principal: porttest.Root(), bucket: "empty", prefixes: []string{"", "x/"},
			want: []count{{0, 0, true, false}, {0, 0, true, false}},
		},
		"bob, what he may list": {
			principal: bob,
			prefixes:  []string{"", "inv/", "inv/q1/", "docs/", "photos/", "photos/y/", "inventory/"},
			want: []count{
				{0, 0, false, true},
				{3, 2, true, false},
				{2, 1, true, false},
				{0, 0, false, true},
				{0, 0, false, true},
				{0, 0, true, false},
				{0, 0, false, true},
			},
			denial: map[string]string{"refused": "4", "asked": "7", "prefix": ""},
		},
		"bob, the first refusal named": {
			principal: bob,
			prefixes:  []string{"inv/", "docs/", "photos/"},
			want:      []count{{3, 2, true, false}, {0, 0, false, true}, {0, 0, false, true}},
			denial:    map[string]string{"refused": "2", "asked": "3", "prefix": "docs/"},
		},
		"bob, nothing refused": {
			principal: bob, prefixes: []string{"inv/", "photos/y/"},
			want: []count{{3, 2, true, false}, {0, 0, true, false}},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			c := newCountFixture(ctx, t)
			bucketName := tt.bucket
			if bucketName == "" {
				bucketName = "alpha"
			}
			got, err := c.service(t, c.subs).Count(ctx, tt.principal, bucketName, tt.prefixes)
			if err != nil || !sameCounts(got, tt.prefixes, tt.want) {
				t.Errorf("Count = %+v, %v\nwant %+v", countsOf(got), err, tt.want)
			}
			denied := c.f.denials(ctx, t)
			if tt.denial == nil {
				if len(denied) != 0 {
					t.Errorf("a count that refused nothing left records: %+v", denied)
				}
				return
			}
			if len(denied) != 1 {
				t.Fatalf("the refusals left %d records, want 1: %+v", len(denied), denied)
			}
			record := denied[0]
			if record.Action != string(iam.ActionListBucket) || record.Resource != "arn:aws:s3:::alpha" || record.Actor != "user/bob" {
				t.Errorf("the denial = %+v", record)
			}
			for key, want := range tt.denial {
				if record.Details[key] != want {
					t.Errorf("the denial says %s = %q, want %q (%+v)", key, record.Details[key], want, record.Details)
				}
			}
		})
	}
}

// TestCountRefuses: what is no request is refused; who may list none of the
// prefixes is refused once, audited, whether the bucket is there or not -
// a Deny of the bucket wins over the Allow of its sub-bucket - and who may
// list one is told that a bucket is not there.
func TestCountRefuses(t *testing.T) {
	t.Parallel()
	bob := iam.Principal{AccessKeyID: "B", User: "bob"}
	tests := map[string]struct {
		principal iam.Principal
		bucket    string
		prefixes  []string
		want      error
		audited   int
	}{
		"no prefix":                        {principal: porttest.Root(), bucket: "alpha", want: domain.ErrInvalidArgument},
		"too many prefixes":                {principal: porttest.Root(), bucket: "alpha", prefixes: make([]string, app.MaxCountPrefixes+1), want: domain.ErrInvalidArgument},
		"a prefix too long":                {principal: porttest.Root(), bucket: "alpha", prefixes: []string{"a", strings.Repeat("a", app.MaxCountPrefix+1)}, want: domain.ErrInvalidArgument},
		"a prefix that is not text":        {principal: porttest.Root(), bucket: "alpha", prefixes: []string{"\xff"}, want: domain.ErrInvalidArgument},
		"bob may list none of them":        {principal: bob, bucket: "alpha", prefixes: []string{"", "docs/"}, want: domain.ErrAccessDenied, audited: 1},
		"the bucket denies its sub-bucket": {principal: bob, bucket: "delta", prefixes: []string{"d/"}, want: domain.ErrAccessDenied, audited: 1},
		"bob, a bucket that is not there":  {principal: bob, bucket: "zeta", prefixes: []string{"inv/"}, want: domain.ErrAccessDenied, audited: 1},
		"root, a bucket that is not there": {principal: porttest.Root(), bucket: "zeta", prefixes: []string{""}, want: domain.ErrBucketNotFound},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			c := newCountFixture(ctx, t)
			got, err := c.service(t, c.subs).Count(ctx, tt.principal, tt.bucket, tt.prefixes)
			if !errors.Is(err, tt.want) || got != nil {
				t.Errorf("Count = %+v, %v; want %v", got, err, tt.want)
			}
			if denied := c.f.denials(ctx, t); len(denied) != tt.audited {
				t.Errorf("the refusal left %d records, want %d: %+v", len(denied), tt.audited, denied)
			}
			if c.index.walks.Load() != 0 {
				t.Errorf("a refused count walked the index %d times", c.index.walks.Load())
			}
		})
	}
	if _, err := app.NewPrefixCountService(app.PrefixCountServiceConfig{}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("NewPrefixCountService of nothing = %v", err)
	}
}

// TestCountWithinItsBounds: a bound of keys and sub-buckets looked at, or of
// time, stops a count with what it has: that prefix is not complete, nor
// those after it, which count nothing. Walking the index a few keys at a
// time counts the same as all at once.
func TestCountWithinItsBounds(t *testing.T) {
	t.Parallel()
	prefixes := []string{"", "docs/", "inv/"}
	tests := map[string]struct {
		examined, chunk int
		// takes is how long each walk of the index takes; the time of a
		// call is two seconds.
		takes time.Duration
		want  []count
	}{
		"no bound reached, a key a walk": {
			examined: 1000, chunk: 1,
			want: []count{{9, 6, true, false}, {2, 0, true, false}, {3, 2, true, false}},
		},
		"the keys of the first prefix": {
			examined: 3, chunk: 1,
			want: []count{{3, 0, false, false}, {0, 0, false, false}, {0, 0, false, false}},
		},
		"inside the sub-buckets": {
			examined: 12, chunk: 5,
			want: []count{{9, 3, false, false}, {0, 0, false, false}, {0, 0, false, false}},
		},
		// Every key and sub-bucket is counted, and the last sub-bucket is
		// not yet known to hold none.
		"every one of the first prefix, not known to be all": {
			examined: 15, chunk: 1000,
			want: []count{{9, 6, false, false}, {0, 0, false, false}, {0, 0, false, false}},
		},
		"the first prefix to its end, and a key of the next": {
			examined: 16, chunk: 1000,
			want: []count{{9, 6, true, false}, {1, 0, false, false}, {0, 0, false, false}},
		},
		"out of time": {
			examined: 1000, chunk: 2, takes: time.Second,
			want: []count{{4, 0, false, false}, {0, 0, false, false}, {0, 0, false, false}},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			c := newCountFixture(ctx, t)
			c.index.clock, c.index.takes = c.f.base.clock, tt.takes
			s := c.service(t, c.subs).WithCountBounds(tt.examined, tt.chunk, 2*time.Second)
			got, err := s.Count(ctx, porttest.Root(), "alpha", prefixes)
			if err != nil || !sameCounts(got, prefixes, tt.want) {
				t.Errorf("Count = %+v, %v\nwant %+v", countsOf(got), err, tt.want)
			}
			if longest := c.index.longest.Load(); longest > int64(tt.chunk)+1 {
				t.Errorf("a walk of the index visited %d keys, the chunk is %d", longest, tt.chunk)
			}
		})
	}
}

// failingLister fails the pages of sub-buckets of one parent of alpha.
type failingLister struct {
	ports.SubBucketLister
	parent string
	err    error
}

func (f failingLister) ListSubBucketsPage(ctx context.Context, bucketName, parent, startAfter, namePrefix string, limit int) ([]bucket.SubBucket, string, error) {
	if parent == f.parent {
		return nil, "", f.err
	}
	return f.SubBucketLister.ListSubBucketsPage(ctx, bucketName, parent, startAfter, namePrefix, limit)
}

// TestCountWhenSubBucketsCannotBeRead: a level that is gone, cannot hold
// sub-buckets or is below the metadata level at which they nest has none
// inside it; damaged sub-buckets, or a first level that cannot be read now,
// leave the prefix not complete with what was counted; any other failure
// fails the count. Without a lister no sub-bucket is counted.
func TestCountWhenSubBucketsCannotBeRead(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		parent string
		err    error
		want   count
		fails  bool
	}{
		"a level removed since":    {parent: "inv", err: domain.ErrSubBucketNotFound, want: count{9, 4, true, false}},
		"a level too deep":         {parent: "inv/q1", err: domain.ErrInvalidArgument, want: count{9, 5, true, false}},
		"a level below nesting":    {parent: "photos", err: domain.ErrUnavailable, want: count{9, 5, true, false}},
		"the bucket deleted since": {parent: "", err: domain.ErrBucketNotFound, want: count{9, 0, true, false}},
		"damaged sub-buckets":      {parent: "inv", err: domain.ErrIntegrity, want: count{9, 1, false, false}},
		"the first level not now":  {parent: "", err: domain.ErrUnavailable, want: count{9, 0, false, false}},
		"the first level failing":  {parent: "", err: errors.New("disk on fire"), fails: true},
		"something else":           {parent: "inv", err: errors.New("disk on fire"), fails: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			c := newCountFixture(ctx, t)
			got, err := c.service(t, failingLister{SubBucketLister: c.subs, parent: tt.parent, err: tt.err}).Count(ctx, porttest.Root(), "alpha", []string{""})
			if tt.fails {
				if !errors.Is(err, tt.err) {
					t.Errorf("Count = %+v, %v; want %v", got, err, tt.err)
				}
				return
			}
			if err != nil || !sameCounts(got, []string{""}, []count{tt.want}) {
				t.Errorf("Count = %+v, %v; want %+v", countsOf(got), err, tt.want)
			}
		})
	}
	ctx := t.Context()
	c := newCountFixture(ctx, t)
	got, err := c.service(t, nil).Count(ctx, porttest.Root(), "alpha", []string{"inv/"})
	if err != nil || !sameCounts(got, []string{"inv/"}, []count{{3, 0, true, false}}) {
		t.Errorf("Count without sub-buckets = %+v, %v", countsOf(got), err)
	}
}

// TestCountLeavesOutDeleteMarkers: a key whose current version is a delete
// marker, as the index of a node shows it, is looked at and not counted.
func TestCountLeavesOutDeleteMarkers(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newCountFixture(ctx, t)
	s, err := app.NewPrefixCountService(app.PrefixCountServiceConfig{
		Buckets: c.f.base.meta, Index: markerIndex{ObjectIndex: c.index}, Authz: c.f.authz, Auditor: c.f.auditor, Clock: c.f.base.clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Ten keys, the marker one of them: nine objects counted, and the bound
	// of ten keys reached with all of them looked at.
	got, err := s.WithCountBounds(10, 1000, time.Hour).Count(ctx, porttest.Root(), "alpha", []string{"", "!"})
	if err != nil || !sameCounts(got, []string{"", "!"}, []count{{9, 0, true, false}, {0, 0, false, false}}) {
		t.Errorf("Count = %+v, %v", countsOf(got), err)
	}
}

// TestCountShowsTheSubBucketsAPageWould: the sub-buckets under a prefix are
// counted as the pages of sub-buckets of each level show them - a Deny of
// s3:ListSubBuckets shows none to who may list the keys, a nested level
// whose chain of policies cannot be read shows nothing of it - and the
// count is what walking the pages, level by level, finds (PLAN BC.1).
func TestCountShowsTheSubBucketsAPageWould(t *testing.T) {
	t.Parallel()
	bob := iam.Principal{AccessKeyID: "B", User: "bob"}
	// bob, denied the sub-buckets of alpha by a policy of his own.
	bobNoSubs := iam.Principal{AccessKeyID: "B3", User: "bob", Policies: []iam.Document{
		{Version: iam.PolicyVersion, Statements: []iam.Statement{{Effect: iam.Deny, Actions: []string{"s3:ListSubBuckets"}, Resources: []string{"arn:aws:s3:::alpha"}}}},
	}}
	// carol may list alpha and is denied its sub-buckets.
	carol := iam.Principal{AccessKeyID: "C", User: "carol", Policies: []iam.Document{
		policyOn("s3:ListBucket", "arn:aws:s3:::alpha"),
		{Version: iam.PolicyVersion, Statements: []iam.Statement{{Effect: iam.Deny, Actions: []string{"s3:ListSubBuckets"}, Resources: []string{"arn:aws:s3:::alpha"}}}},
	}}
	// erin may list alpha and its sub-buckets.
	erin := iam.Principal{AccessKeyID: "E", User: "erin", Policies: []iam.Document{policyOn("s3:ListBucket", "arn:aws:s3:::alpha")}}
	tests := map[string]struct {
		principal iam.Principal
		prefixes  []string
		want      []count
	}{
		// photos/y lets bob in, and so shows him photos/y/z; the policy of
		// photos/y/z is damaged, so nothing inside it is shown to him, nor
		// may he list it.
		"bob, a nested level he cannot be shown": {
			principal: bob, prefixes: []string{"inv/", "photos/y/", "photos/y/z/"},
			want: []count{{3, 2, true, false}, {0, 1, true, false}, {0, 0, false, true}},
		},
		"bob, denied the sub-buckets": {
			principal: bobNoSubs, prefixes: []string{"inv/", "inv/q1/", "photos/y/"},
			want: []count{{3, 0, true, false}, {2, 0, true, false}, {0, 0, true, false}},
		},
		"carol, denied the sub-buckets": {
			principal: carol, prefixes: []string{"", "inv/", "photos/"},
			want: []count{{9, 0, true, false}, {3, 0, true, false}, {1, 0, true, false}},
		},
		// Every level but the one inside photos/y/z, whose chain of
		// policies cannot be read.
		"erin, every level she may be shown": {
			principal: erin, prefixes: []string{"", "inv/", "photos/", "photos/y/"},
			want: []count{{9, 7, true, false}, {3, 2, true, false}, {1, 2, true, false}, {0, 1, true, false}},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			c := newNestedCountFixture(ctx, t)
			got, err := c.service(t, c.subs).Count(ctx, tt.principal, "alpha", tt.prefixes)
			if err != nil || !sameCounts(got, tt.prefixes, tt.want) {
				t.Fatalf("Count = %+v, %v\nwant %+v", countsOf(got), err, tt.want)
			}
			// What the pages show, walked level by level from each prefix.
			pages := app.NewSubBucketService(c.f.base.meta, c.f.authz, c.f.auditor, c.f.base.clock, slog.New(slog.NewJSONHandler(c.f.base.logs, nil)))
			for i, prefix := range tt.prefixes {
				if got[i].Refused {
					continue
				}
				if shown := walkPages(ctx, t, pages, tt.principal, strings.TrimSuffix(prefix, "/")); shown != got[i].SubBuckets {
					t.Errorf("under %q the pages show %d sub-buckets, the count %d", prefix, shown, got[i].SubBuckets)
				}
			}
		})
	}
}

// newNestedCountFixture is newCountFixture with photos/y/z, whose policy is
// damaged, inside photos/y, and photos/y/z/w inside it.
func newNestedCountFixture(ctx context.Context, t *testing.T) *countFixture {
	t.Helper()
	c := newCountFixture(ctx, t)
	for _, sub := range []subSearchSub{{"alpha", "photos/y/z", `{"Version":`}, {"alpha", "photos/y/z/w", ""}} {
		if err := c.f.base.meta.PutSubBucket(ctx, sub.bucket, bucket.SubBucket{Name: sub.path, Policy: []byte(sub.policy), CreatedAt: testNow}, audit.Record{}); err != nil {
			t.Fatalf("PutSubBucket(%s/%s): %v", sub.bucket, sub.path, err)
		}
	}
	return c
}

// walkPages counts the sub-buckets the pages of alpha show the principal
// inside parent and inside each one shown, level by level. A level the
// pages refuse, or cannot decide for a damaged policy, shows none.
func walkPages(ctx context.Context, t *testing.T, pages *app.SubBucketService, principal iam.Principal, parent string) int64 {
	t.Helper()
	page, err := pages.ListPage(ctx, principal, "alpha", parent, "", "", 0)
	switch {
	case errors.Is(err, domain.ErrAccessDenied), errors.Is(err, domain.ErrIntegrity), errors.Is(err, domain.ErrSubBucketNotFound):
		return 0
	case err != nil:
		t.Fatalf("ListPage(%q): %v", parent, err)
	}
	if page.Next != "" {
		t.Fatalf("ListPage(%q) has more than a page", parent)
	}
	shown := int64(0)
	for _, sub := range page.SubBuckets {
		shown++
		if bucket.ValidateSubBucketParentPath(sub.Name) == nil {
			shown += walkPages(ctx, t, pages, principal, sub.Name)
		}
	}
	return shown
}

// TestCountDecidesWithinItsTime: deciding the prefixes counts toward the
// time of a call; once it is up, the prefixes not decided are neither
// refused nor counted, and not complete (PLAN BC.1).
func TestCountDecidesWithinItsTime(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newCountFixture(ctx, t)
	// Each decision takes a second; the call has three.
	c.f.asked.takes.Store(int64(time.Second))
	prefixes := []string{"docs/", "inv/", "photos/", "Upper/"}
	got, err := c.service(t, c.subs).WithCountBounds(1000, 1000, 3*time.Second).Count(ctx, porttest.Root(), "alpha", prefixes)
	want := []count{{0, 0, false, false}, {0, 0, false, false}, {0, 0, false, false}, {0, 0, false, false}}
	if err != nil || !sameCounts(got, prefixes, want) {
		t.Errorf("Count = %+v, %v\nwant %+v", countsOf(got), err, want)
	}
	if asked := c.f.asked.filtered.Load(); asked != 3 {
		t.Errorf("%d prefixes were decided, the time had room for 3", asked)
	}
	if walks := c.index.walks.Load(); walks != 0 {
		t.Errorf("the index was walked %d times after the time was up", walks)
	}

	// With time for the four decisions and a little more: the first prefix
	// is counted - its keys, then what its level of sub-buckets shows,
	// which takes the fifth second - and what was decided and not counted
	// after that is not complete either.
	c = newCountFixture(ctx, t)
	c.f.asked.takes.Store(int64(time.Second))
	got, err = c.service(t, c.subs).WithCountBounds(1000, 1000, 4*time.Second+time.Nanosecond).Count(ctx, porttest.Root(), "alpha", prefixes)
	want = []count{{2, 0, true, false}, {0, 0, false, false}, {0, 0, false, false}, {0, 0, false, false}}
	if err != nil || !sameCounts(got, prefixes, want) || c.f.asked.filtered.Load() != 5 {
		t.Errorf("Count = %+v, %v after %d decisions\nwant %+v", countsOf(got), err, c.f.asked.filtered.Load(), want)
	}

	// The time runs out deciding what the first level of sub-buckets shows
	// (the second second): no sub-bucket of its page is decided after.
	c = newCountFixture(ctx, t)
	c.f.asked.takes.Store(int64(time.Second))
	got, err = c.service(t, c.subs).WithCountBounds(1000, 1000, 2*time.Second).Count(ctx, porttest.Root(), "alpha", []string{""})
	if err != nil || !sameCounts(got, []string{""}, []count{{9, 0, false, false}}) {
		t.Errorf("Count = %+v, %v; want nothing of the sub-buckets after the time", countsOf(got), err)
	}
}

// raceAuthorizer filters out every listing and lets the gate through: as
// when the policies changed between the two questions.
type raceAuthorizer struct{ ports.Authorizer }

func (raceAuthorizer) Allowed(context.Context, iam.Request) (bool, error) { return false, nil }
func (raceAuthorizer) Authorize(context.Context, iam.Request) error       { return nil }

// TestCountWhenTheGateLetsThrough: who was filtered out of every prefix
// and then let through by the gate has the first counted, and the rest
// refused is recorded once, as for a call that counts some (PLAN BC.1).
func TestCountWhenTheGateLetsThrough(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newCountFixture(ctx, t)
	s, err := app.NewPrefixCountService(app.PrefixCountServiceConfig{
		Buckets: c.f.base.meta, Index: c.index, Authz: raceAuthorizer{c.f.authz}, Auditor: c.f.auditor, Clock: c.f.base.clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	prefixes := []string{"docs/", "inv/", "photos/"}
	got, err := s.Count(ctx, porttest.Root(), "alpha", prefixes)
	if err != nil || !sameCounts(got, prefixes, []count{{2, 0, true, false}, {0, 0, false, true}, {0, 0, false, true}}) {
		t.Fatalf("Count = %+v, %v", countsOf(got), err)
	}
	denied := c.f.denials(ctx, t)
	if len(denied) != 1 || denied[0].Details["refused"] != "2" || denied[0].Details["prefix"] != "inv/" {
		t.Errorf("the refusals left %+v, want one of 2 prefixes, inv/ first", denied)
	}

	// One prefix, let through: nothing refused, nothing recorded.
	c = newCountFixture(ctx, t)
	s, err = app.NewPrefixCountService(app.PrefixCountServiceConfig{
		Buckets: c.f.base.meta, Index: c.index, Authz: raceAuthorizer{c.f.authz}, Auditor: c.f.auditor, Clock: c.f.base.clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Count(ctx, porttest.Root(), "alpha", []string{"docs/"}); err != nil || got[0].Refused {
		t.Errorf("Count = %+v, %v", got, err)
	}
	if denied := c.f.denials(ctx, t); len(denied) != 0 {
		t.Errorf("a call let through left %+v", denied)
	}
}
