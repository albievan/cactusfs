package app_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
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

// subSearchData is what the buckets of a search for sub-buckets hold.
func subSearchData() map[string][]string {
	return map[string][]string{
		"alpha":    {"inv-notes.txt", "inv/q1/a.txt", "inventory/list.csv", "photos/inv-2026/x.jpg", "readme.md"},
		"delta":    {"inv-d/f.txt"},
		"invoices": {"x/2026.pdf"},
		"zeta":     {"top.txt"},
	}
}

// subSearchSub is a sub-bucket of subSearchData, with its policy.
type subSearchSub struct {
	bucket, path, policy string
}

// bobMayList is a policy of a bucket or sub-bucket that lets bob list it.
func bobMayList(bucketName string) string {
	return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam:::user/bob"},` +
		`"Action":"s3:ListBucket","Resource":"arn:aws:s3:::` + bucketName + `"}]}`
}

// bobMayNotList is a bucket policy that denies him listing it.
func bobMayNotList(bucketName string) string {
	return `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"AWS":"arn:aws:iam:::user/bob"},` +
		`"Action":"s3:ListBucket","Resource":"arn:aws:s3:::` + bucketName + `"}]}`
}

// subSearchSubBuckets are the sub-buckets of subSearchData, a parent before
// the sub-buckets inside it. bob may list inv, and so what is inside it;
// the policy of inventory is damaged; photos says nothing of him and
// photos/inv-2026 lets him list it; delta lets him list inv-d, and the
// policy of delta denies him the bucket.
func subSearchSubBuckets() []subSearchSub {
	return []subSearchSub{
		{"alpha", "inv", bobMayList("alpha")},
		{"alpha", "inv/q1", ""},
		{"alpha", "inv/q1/deep", ""},
		{"alpha", "inventory", `{"Version":`},
		{"alpha", "photos", ""},
		{"alpha", "photos/inv-2026", bobMayList("alpha")},
		{"delta", "inv-d", bobMayList("delta")},
		{"invoices", "x", ""},
		{"zeta", "inv-z", bobMayList("zeta")},
	}
}

// subSearch is a search over subSearchData with its sub-buckets, the
// sub-buckets read from a lister that counts its reads, and the index from
// one that counts its walks.
type subSearch struct {
	f      *searchFixture
	s      *app.SearchService
	lister *countingSubBucketLister
	index  *countingIndex
}

func newSubSearch(ctx context.Context, t *testing.T) *subSearch {
	t.Helper()
	out := &subSearch{}
	out.f = newSearchFixture(ctx, t, subSearchData(), func(ix ports.ObjectIndex) ports.ObjectIndex {
		out.index = &countingIndex{ObjectIndex: ix}
		return out.index
	})
	for _, sub := range subSearchSubBuckets() {
		if err := out.f.base.meta.PutSubBucket(ctx, sub.bucket, bucket.SubBucket{Name: sub.path, Policy: []byte(sub.policy), CreatedAt: testNow}, audit.Record{}); err != nil {
			t.Fatalf("PutSubBucket(%s/%s): %v", sub.bucket, sub.path, err)
		}
	}
	if err := out.f.base.meta.SetBucketConfig(ctx, "delta", bucket.ConfigPolicy, []byte(bobMayNotList("delta"))); err != nil {
		t.Fatal(err)
	}
	out.f.authz.WithSubBuckets(&countingSubBucketLister{meta: out.f.base.meta})
	out.lister = &countingSubBucketLister{meta: out.f.base.meta}
	var err error
	out.s, err = app.NewSearchService(app.SearchServiceConfig{
		Buckets: out.f.base.meta, Index: out.index, Policies: out.f.policies, SubBuckets: out.lister,
		Authz: out.f.authz, Clock: out.f.base.clock, Logger: slog.New(slog.NewJSONHandler(out.f.base.logs, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// everythingInv is what root finds of "inv": each bucket, then its
// sub-buckets a parent before those inside it, then its objects.
var everythingInv = []string{
	"s:alpha/inv", "s:alpha/inv/q1", "s:alpha/inv/q1/deep", "s:alpha/inventory", "s:alpha/photos/inv-2026",
	"o:alpha/inv-notes.txt", "o:alpha/inv/q1/a.txt", "o:alpha/inventory/list.csv", "o:alpha/photos/inv-2026/x.jpg",
	"s:delta/inv-d", "o:delta/inv-d/f.txt",
	"b:invoices", "s:invoices/x",
	"s:zeta/inv-z",
}

// kinds keeps of found results those of the given kinds ("b", "s", "o").
func kinds(all []string, of ...string) []string {
	kept := []string{}
	for _, r := range all {
		if slices.Contains(of, r[:1]) {
			kept = append(kept, r)
		}
	}
	return kept
}

// TestSearchFindsSubBuckets: sub-buckets of every level are found by their
// bucket and path, a parent before those inside it and before the objects
// of its bucket, page by page as at once and within every bound; a scope
// leaves out the other kinds - "bucket:" reads no key, "obj:" no
// sub-bucket (PLAN BB.2).
func TestSearchFindsSubBuckets(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		query string
		limit int
		// bounds, when not zero, are those of WithSearchBounds: keys and
		// sub-buckets looked at, buckets, chunk.
		bounds [3]int
		want   []string
		// noKeys says that the index is not walked; noSubs that no
		// sub-bucket is read.
		noKeys, noSubs bool
	}{
		"everything":                       {query: "inv", want: everythingInv},
		"a result a page":                  {query: "inv", limit: 1, want: everythingInv},
		"two results a page":               {query: "inv", limit: 2, want: everythingInv},
		"one sub-bucket a page read":       {query: "inv", bounds: [3]int{1000, 200, 1}, want: everythingInv},
		"two looked at a call":             {query: "inv", bounds: [3]int{2, 200, 1}, want: everythingInv},
		"one bucket a call":                {query: "inv", bounds: [3]int{1000, 1, 1000}, want: everythingInv},
		"buckets and sub-buckets":          {query: "bucket:inv", want: kinds(everythingInv, "b", "s"), noKeys: true},
		"the same, a result a page":        {query: "bucket:inv", limit: 1, want: kinds(everythingInv, "b", "s"), noKeys: true},
		"the same, a sub-bucket a call":    {query: "BUCKET: inv", bounds: [3]int{1, 200, 1}, want: kinds(everythingInv, "b", "s"), noKeys: true},
		"objects":                          {query: "obj:inv", want: kinds(everythingInv, "o"), noSubs: true},
		"objects, a result a page":         {query: "obj: inv", limit: 1, want: kinds(everythingInv, "o"), noSubs: true},
		"a wildcard on bucket and path":    {query: "bucket:alpha/inv*", want: []string{"s:alpha/inv", "s:alpha/inv/q1", "s:alpha/inv/q1/deep", "s:alpha/inventory"}, noKeys: true},
		"a question mark is one character": {query: "bucket:*/inv/q?", want: []string{"s:alpha/inv/q1"}, noKeys: true},
		"a regular expression":             {query: `bucket:rx:/inv(/|$)`, want: []string{"s:alpha/inv", "s:alpha/inv/q1", "s:alpha/inv/q1/deep"}, noKeys: true},
		"the whole of a deep path":         {query: "bucket:alpha/inv/q1/deep", want: []string{"s:alpha/inv/q1/deep"}, noKeys: true},
		"no sub-bucket matches":            {query: "readme", want: []string{"o:alpha/readme.md"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			x := newSubSearch(ctx, t)
			if tt.bounds != [3]int{} {
				x.s.WithSearchBounds(tt.bounds[0], tt.bounds[1], tt.bounds[2], time.Hour)
			}
			got, pages := drain(ctx, t, x.s, porttest.Root(), app.SearchInput{Query: tt.query, Limit: tt.limit})
			if !slices.Equal(got, tt.want) {
				t.Errorf("found %v\nwant  %v", got, tt.want)
			}
			if tt.noKeys && x.index.walks.Load() != 0 {
				t.Errorf("a search of buckets walked the index %d times", x.index.walks.Load())
			}
			if tt.noSubs && x.lister.reads.Load() != 0 {
				t.Errorf("a search of objects read the sub-buckets %d times", x.lister.reads.Load())
			}
			examined := 0
			for _, page := range pages {
				examined += page.Examined
				if tt.bounds[0] != 0 && page.Examined > tt.bounds[0] {
					t.Errorf("a page examined %d keys, the bound is %d", page.Examined, tt.bounds[0])
				}
			}
			// Examined counts keys, never sub-buckets.
			if tt.noKeys && examined != 0 {
				t.Errorf("a search of buckets examined %d keys", examined)
			}
		})
	}
}

// TestSearchShowsTheSubBucketsAPageWould: a sub-bucket is found by who a
// page of the sub-buckets of its level shows it to (SubBucketService.ListPage)
// and by nobody else - every one of a level to who may list its keys or the
// sub-buckets of the bucket; to others, those they may list, at any level,
// a Deny of the bucket's policy winning over the Allow of the sub-bucket's,
// and none whose policy is damaged; none to who is denied
// s3:ListSubBuckets - page by page as at once, and what is left out leaves
// no record.
func TestSearchShowsTheSubBucketsAPageWould(t *testing.T) {
	t.Parallel()
	bob := iam.Principal{AccessKeyID: "B", User: "bob"}
	// carol may list alpha and is denied its sub-buckets.
	carol := iam.Principal{AccessKeyID: "C", User: "carol", Policies: []iam.Document{
		policyOn("s3:ListBucket", "arn:aws:s3:::alpha"),
		{Version: iam.PolicyVersion, Statements: []iam.Statement{{Effect: iam.Deny, Actions: []string{"s3:ListSubBuckets"}, Resources: []string{"arn:aws:s3:::alpha"}}}},
	}}
	// dave may list the sub-buckets of alpha, and no key.
	dave := iam.Principal{AccessKeyID: "D", User: "dave", Policies: []iam.Document{
		policyOn("s3:ListAllMyBuckets", "*"), policyOn("s3:ListSubBuckets", "arn:aws:s3:::alpha"),
	}}
	// bob, who may list the buckets too: delta is then his to see, and its
	// policy still denies him inv-d.
	bobLister := iam.Principal{AccessKeyID: "B2", User: "bob", Policies: []iam.Document{policyOn("s3:ListAllMyBuckets", "*")}}
	bobsInv := []string{
		// inv lets him list it, and so each inside it; inventory's policy
		// is damaged; photos/inv-2026 lets him list it, inside photos,
		// which does not and is not shown to him: nothing inside photos
		// is found, as the pages lead to nothing inside it.
		"s:alpha/inv", "s:alpha/inv/q1", "s:alpha/inv/q1/deep", "o:alpha/inv/q1/a.txt",
		"s:zeta/inv-z",
	}
	bobListersInv := slices.Insert(slices.Clone(bobsInv), 4, "b:invoices")
	tests := map[string]struct {
		principal iam.Principal
		query     string
		limit     int
		want      []string
	}{
		"bob":                           {principal: bob, query: "inv", want: bobsInv},
		"bob, a result a page":          {principal: bob, query: "inv", limit: 1, want: bobsInv},
		"bob's sub-buckets only":        {principal: bob, query: "bucket:inv", want: kinds(bobsInv, "s")},
		"bob's, a result a page":        {principal: bob, query: "bucket:inv", limit: 1, want: kinds(bobsInv, "s")},
		"bob, who may list the buckets": {principal: bobLister, query: "inv", want: bobListersInv},
		"the same, a result a page":     {principal: bobLister, query: "inv", limit: 1, want: bobListersInv},
		"carol is denied sub-buckets":   {principal: carol, query: "inv", want: kinds(everythingInv[:9], "o")},
		"dave sees every sub-bucket":    {principal: dave, query: "inv", want: []string{"s:alpha/inv", "s:alpha/inv/q1", "s:alpha/inv/q1/deep", "s:alpha/inventory", "s:alpha/photos/inv-2026", "b:invoices"}},
		"dave, a result a page":         {principal: dave, query: "bucket:inv", limit: 1, want: []string{"s:alpha/inv", "s:alpha/inv/q1", "s:alpha/inv/q1/deep", "s:alpha/inventory", "s:alpha/photos/inv-2026", "b:invoices"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			x := newSubSearch(ctx, t)
			got, _ := drain(ctx, t, x.s, tt.principal, app.SearchInput{Query: tt.query, Limit: tt.limit})
			if !slices.Equal(got, tt.want) {
				t.Errorf("found %v\nwant  %v", got, tt.want)
			}
			if denied := x.f.denials(ctx, t); len(denied) != 0 {
				t.Errorf("what was filtered out left records: %+v", denied)
			}
		})
	}

	// What each caller is shown agrees with the pages of sub-buckets,
	// walked from the first level down through those shown, and with what
	// a count under the bucket counts.
	ctx := t.Context()
	x := newSubSearch(ctx, t)
	pages := app.NewSubBucketService(x.f.base.meta, x.f.authz, x.f.auditor, x.f.base.clock, slog.New(slog.NewJSONHandler(x.f.base.logs, nil)))
	counts, err := app.NewPrefixCountService(app.PrefixCountServiceConfig{
		Buckets: x.f.base.meta, Index: x.f.base.meta, SubBuckets: x.f.base.meta, Authz: x.f.authz, Auditor: x.f.auditor, Clock: x.f.base.clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, principal := range map[string]iam.Principal{"bob": bob, "carol": carol, "dave": dave, "root": porttest.Root()} {
		found, _ := drain(ctx, t, x.s, principal, app.SearchInput{Query: "bucket:rx:^alpha/"})
		listed := []string{}
		for _, path := range pagesShow(ctx, t, pages, principal, "alpha", "") {
			listed = append(listed, "s:alpha/"+path)
		}
		slices.Sort(found)
		slices.Sort(listed)
		if !slices.Equal(found, listed) {
			t.Errorf("%s: the pages show %v, the search finds %v", name, listed, found)
		}
		counted, err := counts.Count(ctx, principal, "alpha", []string{""})
		if err == nil && !counted[0].Refused && counted[0].SubBuckets != int64(len(listed)) {
			t.Errorf("%s: the count says %d sub-buckets, the pages show %d", name, counted[0].SubBuckets, len(listed))
		}
	}
}

// pagesShow returns the paths of the sub-buckets the pages of a bucket show
// the principal inside parent and inside each one shown, level by level. A
// level the pages refuse, or cannot decide for a damaged policy, shows none.
func pagesShow(ctx context.Context, t *testing.T, pages *app.SubBucketService, principal iam.Principal, bucketName, parent string) []string {
	t.Helper()
	page, err := pages.ListPage(ctx, principal, bucketName, parent, "", "", 0)
	switch {
	case errors.Is(err, domain.ErrAccessDenied), errors.Is(err, domain.ErrIntegrity), errors.Is(err, domain.ErrSubBucketNotFound):
		return nil
	case err != nil:
		t.Fatalf("ListPage(%q): %v", parent, err)
	}
	var shown []string
	for _, sub := range page.SubBuckets {
		shown = append(shown, sub.Name)
		if bucket.ValidateSubBucketParentPath(sub.Name) == nil {
			shown = append(shown, pagesShow(ctx, t, pages, principal, bucketName, sub.Name)...)
		}
	}
	return shown
}

// TestSearchGoesOnAmongSubBuckets: a continuation says where the walk of
// the sub-buckets stopped, and one of an older node - version 1, which
// knew no sub-buckets - is still read: past a bucket's name it goes on with
// its sub-buckets, inside its keys after them. A token that is at no place
// of the walk is refused.
func TestSearchGoesOnAmongSubBuckets(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	x := newSubSearch(ctx, t)
	first, err := x.s.Search(ctx, porttest.Root(), app.SearchInput{Query: "inv", Limit: 2})
	if err != nil || first.Complete {
		t.Fatalf("the first page = %+v, %v", first, err)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(first.NextContinuation)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(decoded, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["v"] != float64(2) || fields["s"] != "inv/q1" || fields["b"] != "alpha" {
		t.Errorf("the token of a page that stopped among sub-buckets = %s", decoded)
	}
	hash, _ := fields["q"].(string)
	raw := func(document string) string { return base64.RawURLEncoding.EncodeToString([]byte(document)) }

	goesOn := map[string]struct {
		token string
		want  []string
	}{
		"version 1, past the name": {
			raw(`{"v":1,"q":"` + hash + `","b":"alpha","k":"","n":true}`), everythingInv,
		},
		"version 1, inside the keys": {
			raw(`{"v":1,"q":"` + hash + `","b":"alpha","k":"aW52LW5vdGVzLnR4dA==","n":true}`), everythingInv[6:],
		},
		"version 2, after a deep sub-bucket": {
			raw(`{"v":2,"q":"` + hash + `","b":"alpha","k":"","n":true,"s":"inv/q1/deep"}`), everythingInv[3:],
		},
		"version 2, after the last of a level": {
			raw(`{"v":2,"q":"` + hash + `","b":"alpha","k":"","n":true,"s":"photos"}`), everythingInv[4:],
		},
		"version 2, after one that is not there": {
			raw(`{"v":2,"q":"` + hash + `","b":"alpha","k":"","n":true,"s":"inv/a"}`), everythingInv[1:],
		},
		"version 2, the sub-buckets done": {
			raw(`{"v":2,"q":"` + hash + `","b":"alpha","k":"","n":true,"d":true}`), everythingInv[5:],
		},
	}
	for name, tt := range goesOn {
		t.Run(name, func(t *testing.T) {
			got, _ := drain(ctx, t, x.s, porttest.Root(), app.SearchInput{Query: "inv", Continuation: tt.token})
			if !slices.Equal(got, tt.want) {
				t.Errorf("found %v\nwant  %v", got, tt.want)
			}
		})
	}

	refused := map[string]string{
		"version 1 with a sub-bucket":           `{"v":1,"q":"` + hash + `","b":"alpha","k":"","n":true,"s":"inv"}`,
		"version 1 with the sub-buckets done":   `{"v":1,"q":"` + hash + `","b":"alpha","k":"","n":true,"d":true}`,
		"a sub-bucket and the sub-buckets done": `{"v":2,"q":"` + hash + `","b":"alpha","k":"","n":true,"s":"inv","d":true}`,
		"keys before the sub-buckets are done":  `{"v":2,"q":"` + hash + `","b":"alpha","k":"eA==","n":true}`,
		"a sub-bucket before the name":          `{"v":2,"q":"` + hash + `","b":"alpha","k":"","n":false,"s":"inv"}`,
		"done before the name":                  `{"v":2,"q":"` + hash + `","b":"alpha","k":"","n":false,"d":true}`,
		"no path a sub-bucket can have":         `{"v":2,"q":"` + hash + `","b":"alpha","k":"","n":true,"s":"Inv"}`,
		"a path with a slash at its end":        `{"v":2,"q":"` + hash + `","b":"alpha","k":"","n":true,"s":"inv/"}`,
	}
	for name, document := range refused {
		t.Run(name, func(t *testing.T) {
			_, err := x.s.Search(ctx, porttest.Root(), app.SearchInput{Query: "inv", Continuation: raw(document)})
			if !errors.Is(err, domain.ErrInvalidArgument) || !strings.Contains(err.Error(), "continuation") {
				t.Errorf("Search = %v, want the continuation refused", err)
			}
		})
	}
}

// TestSearchOfABucketFindsNoSubBucket: a search of one named bucket looks
// for its objects only; asked for buckets and sub-buckets it finds nothing
// and reads neither a key nor a sub-bucket.
func TestSearchOfABucketFindsNoSubBucket(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		query, prefix string
		want          []string
	}{
		"everything":                 {query: "inv", want: kinds(everythingInv[:9], "o")},
		"under a prefix":             {query: "q1", prefix: "inv/", want: []string{"o:alpha/inv/q1/a.txt"}},
		"objects":                    {query: "obj:inv", want: kinds(everythingInv[:9], "o")},
		"buckets and sub-buckets":    {query: "bucket:inv", want: []string{}},
		"the same, under a prefix":   {query: "bucket:inv", prefix: "inv/", want: []string{}},
		"the same, by its own name":  {query: "bucket:alpha", want: []string{}},
		"a sub-bucket by its path":   {query: "bucket:q1", want: []string{}},
		"objects, matched below it":  {query: "obj:q1/*", prefix: "inv/", want: []string{"o:alpha/inv/q1/a.txt"}},
		"nothing matches the prefix": {query: "obj:zzz", prefix: "inv/", want: []string{}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			x := newSubSearch(ctx, t)
			got, _ := drain(ctx, t, x.s, porttest.Root(), app.SearchInput{Query: tt.query, Bucket: "alpha", Prefix: tt.prefix})
			if !slices.Equal(got, tt.want) {
				t.Errorf("found %v\nwant  %v", got, tt.want)
			}
			if x.lister.reads.Load() != 0 {
				t.Errorf("a search of a bucket read its sub-buckets %d times", x.lister.reads.Load())
			}
			if strings.HasPrefix(tt.query, "bucket:") && x.index.walks.Load() != 0 {
				t.Errorf("a search of a bucket for sub-buckets walked the index %d times", x.index.walks.Load())
			}
		})
	}
}

// failingSubLister fails a page of sub-buckets of one parent.
type failingSubLister struct {
	*countingSubBucketLister
	parent string
	err    error
}

func (f failingSubLister) ListSubBucketsPage(ctx context.Context, bucketName, parent, startAfter, namePrefix string, limit int) ([]bucket.SubBucket, string, error) {
	if bucketName == "alpha" && parent == f.parent {
		return nil, "", f.err
	}
	return f.countingSubBucketLister.ListSubBucketsPage(ctx, bucketName, parent, startAfter, namePrefix, limit)
}

// TestSearchWhenSubBucketsCannotBeWalked: a level that is gone, cannot hold
// sub-buckets or does not nest at the deployment's metadata level has none
// inside it; damaged sub-buckets of a bucket are left out and logged; any
// other failure fails the search.
func TestSearchWhenSubBucketsCannotBeWalked(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		parent string
		err    error
		want   []string
		fails  bool
	}{
		"a parent removed since":         {parent: "inv", err: domain.ErrSubBucketNotFound, want: []string{"s:alpha/inv", "s:alpha/inventory", "s:alpha/photos/inv-2026", "s:delta/inv-d", "b:invoices", "s:invoices/x", "s:zeta/inv-z"}},
		"a parent too deep":              {parent: "inv/q1", err: domain.ErrInvalidArgument, want: []string{"s:alpha/inv", "s:alpha/inv/q1", "s:alpha/inventory", "s:alpha/photos/inv-2026", "s:delta/inv-d", "b:invoices", "s:invoices/x", "s:zeta/inv-z"}},
		"a level that does not nest":     {parent: "photos", err: domain.ErrUnavailable, want: []string{"s:alpha/inv", "s:alpha/inv/q1", "s:alpha/inv/q1/deep", "s:alpha/inventory", "s:delta/inv-d", "b:invoices", "s:invoices/x", "s:zeta/inv-z"}},
		"a bucket deleted since":         {parent: "", err: domain.ErrBucketNotFound, want: []string{"s:delta/inv-d", "b:invoices", "s:invoices/x", "s:zeta/inv-z"}},
		"damaged sub-buckets":            {parent: "", err: domain.ErrIntegrity, want: []string{"s:delta/inv-d", "b:invoices", "s:invoices/x", "s:zeta/inv-z"}},
		"the first level, not available": {parent: "", err: domain.ErrUnavailable, fails: true},
		"something else":                 {parent: "inv", err: errors.New("disk on fire"), fails: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			x := newSubSearch(ctx, t)
			s, err := app.NewSearchService(app.SearchServiceConfig{
				Buckets: x.f.base.meta, Index: x.index, Policies: x.f.policies,
				SubBuckets: failingSubLister{countingSubBucketLister: x.lister, parent: tt.parent, err: tt.err},
				Authz:      x.f.authz, Clock: x.f.base.clock, Logger: slog.New(slog.NewJSONHandler(x.f.base.logs, nil)),
			})
			if err != nil {
				t.Fatal(err)
			}
			in := app.SearchInput{Query: "bucket:inv"}
			if tt.fails {
				if _, err := s.Search(ctx, porttest.Root(), in); !errors.Is(err, tt.err) {
					t.Errorf("Search = %v, want %v", err, tt.err)
				}
				return
			}
			got, _ := drain(ctx, t, s, porttest.Root(), in)
			if !slices.Equal(got, tt.want) {
				t.Errorf("found %v\nwant  %v", got, tt.want)
			}
			if errors.Is(tt.err, domain.ErrIntegrity) && !strings.Contains(x.f.base.logs.String(), "the sub-buckets of a bucket cannot be read") {
				t.Error("damaged sub-buckets were not logged")
			}
		})
	}
}

// TestSearchTokenVersions: a stop that version 1 says as well - at a
// bucket's name, or among its keys once its sub-buckets are done - is given
// out as version 1, which an older node reads too; only a stop inside the
// walk of the sub-buckets, or right after it before the first key, is
// version 2 (PLAN BB.2).
func TestSearchTokenVersions(t *testing.T) {
	t.Parallel()
	fieldsOf := func(t *testing.T, token string) map[string]any {
		t.Helper()
		decoded, err := base64.RawURLEncoding.DecodeString(token)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(decoded, &fields); err != nil {
			t.Fatal(err)
		}
		return fields
	}
	tests := map[string]struct {
		make    func() (string, error)
		version float64
		sub     any
		done    any
	}{
		"before the name":                    {make: func() (string, error) { return app.EncodeSearchToken("inv", "alpha", "", false) }, version: 1},
		"past the name, before sub-buckets":  {make: func() (string, error) { return app.EncodeSearchToken("inv", "alpha", "", true) }, version: 1},
		"among the keys":                     {make: func() (string, error) { return app.EncodeSearchToken("inv", "alpha", "inv/q1/a.txt", true) }, version: 1},
		"among the sub-buckets":              {make: func() (string, error) { return app.EncodeSearchStop("inv", "alpha", "inv/q1", false) }, version: 2, sub: "inv/q1"},
		"after the sub-buckets, before keys": {make: func() (string, error) { return app.EncodeSearchStop("inv", "alpha", "", true) }, version: 2, done: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			token, err := tt.make()
			if err != nil {
				t.Fatal(err)
			}
			fields := fieldsOf(t, token)
			if fields["v"] != tt.version || fields["s"] != tt.sub || fields["d"] != tt.done {
				t.Errorf("token = %v; want version %v, s %v, d %v", fields, tt.version, tt.sub, tt.done)
			}
		})
	}

	// A search that stops among keys, past every sub-bucket, gives out a
	// token of version 1, and going on with it finds the rest.
	ctx := t.Context()
	x := newSubSearch(ctx, t)
	all, _ := drain(ctx, t, x.s, porttest.Root(), app.SearchInput{Query: "obj:inv"})
	first, err := x.s.Search(ctx, porttest.Root(), app.SearchInput{Query: "obj:inv", Limit: 1})
	if err != nil || first.Complete {
		t.Fatalf("the first page = %+v, %v", first, err)
	}
	if fields := fieldsOf(t, first.NextContinuation); fields["v"] != float64(1) {
		t.Errorf("a stop among the keys gave out %v", fields)
	}
	rest, _ := drain(ctx, t, x.s, porttest.Root(), app.SearchInput{Query: "obj:inv", Continuation: first.NextContinuation})
	if len(all) == 0 || len(rest) != len(all)-1 {
		t.Errorf("going on from version 1 found %v of %v", rest, all)
	}
}

// TestSearchGoesOnIntoNoHiddenSubBucket: a token that names a place inside
// a sub-bucket the caller is not shown does not take the search into it:
// it goes on beside it (PLAN BB.2, the rule of the pages).
func TestSearchGoesOnIntoNoHiddenSubBucket(t *testing.T) {
	t.Parallel()
	bob := iam.Principal{AccessKeyID: "B", User: "bob"}
	for _, inside := range []string{"photos", "photos/inv-2026"} {
		t.Run(inside, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			x := newSubSearch(ctx, t)
			token, err := app.EncodeSearchStop("inv", "alpha", inside, false)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := drain(ctx, t, x.s, bob, app.SearchInput{Query: "inv", Continuation: token})
			if slices.Contains(got, "s:alpha/photos/inv-2026") {
				t.Errorf("going on after %s found %v", inside, got)
			}
			if !slices.Contains(got, "s:zeta/inv-z") {
				t.Errorf("going on after %s did not go on beside it: %v", inside, got)
			}
		})
	}
}
