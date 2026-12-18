package porttest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/ports"
)

// Leveled is a store that says the metadata level of its cluster: the
// newest entry schema every member understands. A contract whose cases
// depend on the level asks it.
type Leveled interface {
	MetadataLevel() (int, error)
}

// levelOf returns the metadata level of a store's cluster.
func levelOf(t *testing.T, s Leveled) int {
	t.Helper()
	level, err := s.MetadataLevel()
	if err != nil {
		t.Fatalf("MetadataLevel: %v", err)
	}
	return level
}

// Schema12 is everything the contract of entry schema 12 exercises: the
// metadata ports, what ADR-0039 and ADR-0045 added to them, and the level.
type Schema12 interface {
	Schema11
	ports.SubBucketSettingsStore
	Leveled
}

// sampleTransformationsInto returns SampleTransformations whose rule copies
// into the sub-bucket path of target: a document of version 2.
func sampleTransformationsInto(t *testing.T, target, path string) []byte {
	t.Helper()
	into := SampleTransformations(target)
	into.Version, into.Rules[0].TargetSubBucket = bucket.TransformationsVersion2, path
	document, err := into.Document()
	if err != nil {
		t.Fatal(err)
	}
	return document
}

// pathsIn returns the paths of sub-buckets, never nil.
func pathsIn(subs []bucket.SubBucket) []string {
	out := []string{}
	for _, s := range subs {
		out = append(out, s.Name)
	}
	return out
}

// definitelyUnavailable reports whether err is domain.ErrUnavailable with
// nothing logged: never an outcome that is not known.
func definitelyUnavailable(err error) bool {
	return errors.Is(err, domain.ErrUnavailable) && !errors.Is(err, domain.ErrOutcomeUnknown)
}

// Schema12Contract is the behaviour every store of entry schema 12 must
// have. open returns a new, empty store every member of whose cluster knows
// entry schema 12.
func Schema12Contract(t *testing.T, open func(t *testing.T) Schema12) {
	t.Helper()
	ctx := context.Background()
	noAudit := audit.Record{}

	withBucket := func(t *testing.T, names ...string) Schema12 {
		t.Helper()
		s := open(t)
		if level := levelOf(t, s); level < ports.Level12 {
			t.Fatalf("the store is at metadata level %d: this contract is of level %d", level, ports.Level12)
		}
		for _, name := range names {
			if err := s.CreateBucket(ctx, bucket.Bucket{Name: name, CreatedAt: contractTime}); err != nil {
				t.Fatalf("CreateBucket %s: %v", name, err)
			}
		}
		return s
	}
	create := func(t *testing.T, s Schema12, paths ...string) {
		t.Helper()
		for _, path := range paths {
			if err := s.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: path, CreatedAt: contractTime}, noAudit); err != nil {
				t.Fatalf("CreateSubBucket %s: %v", path, err)
			}
		}
	}
	deepest := strings.Repeat("a/", bucket.MaxSubBucketDepth-1) + "a"

	t.Run("sub-buckets nest inside their parent, no deeper than the settings", func(t *testing.T) {
		t.Parallel()
		s := withBucket(t, "b")
		if got, err := s.GetSubBucketSettings(ctx); err != nil || got != bucket.DefaultSubBucketSettings() {
			t.Fatalf("the settings before any were kept = %+v, %v; want %+v", got, err, bucket.DefaultSubBucketSettings())
		}
		if err := s.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: 3}, noAudit); err != nil {
			t.Fatal(err)
		}
		steps := []struct {
			name string
			path string
			want error
		}{
			{"the first level", "a", nil},
			{"inside it", "a/b", nil},
			{"as deep as the setting", "a/b/c", nil},
			{"deeper than the setting", "a/b/c/d", domain.ErrSubBucketTooDeep},
			{"too deep before its missing parent", "x/y/z/w", domain.ErrSubBucketTooDeep},
			{"a parent that is not there", "x/y", domain.ErrNoSuchParentSubBucket},
			{"a sibling", "a/c", nil},
			{"again", "a/c", domain.ErrSubBucketExists},
			{"another first level", "z", nil},
			{"an empty segment", "a//b", domain.ErrInvalidArgument},
			{"a segment in capitals", "a/B", domain.ErrInvalidArgument},
			{"a trailing slash", "a/", domain.ErrInvalidArgument},
			{"deeper than there can be", deepest + "/a", domain.ErrSubBucketTooDeep},
		}
		for _, step := range steps {
			err := s.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: step.path, CreatedAt: contractTime}, noAudit)
			if step.want == nil && err != nil || step.want != nil && !errors.Is(err, step.want) {
				t.Errorf("%s: CreateSubBucket(%q) = %v, want %v", step.name, step.path, err, step.want)
			}
		}
		// A put of one that is not there is a creation, judged alike.
		if err := s.PutSubBucket(ctx, "b", bucket.SubBucket{Name: "q/r", CreatedAt: contractTime}, noAudit); !errors.Is(err, domain.ErrNoSuchParentSubBucket) {
			t.Errorf("PutSubBucket of a new one without its parent = %v, want %v", err, domain.ErrNoSuchParentSubBucket)
		}
		if got, err := s.GetSubBucket(ctx, "b", "a/b/c"); err != nil || got.Name != "a/b/c" || !got.CreatedAt.Equal(contractTime) {
			t.Errorf("GetSubBucket(a/b/c) = %+v, %v", got, err)
		}
		// Lowering the depth keeps what is there: its policy can be
		// replaced, and it keeps the time it was created.
		if err := s.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: 1}, noAudit); err != nil {
			t.Fatal(err)
		}
		if err := s.PutSubBucket(ctx, "b", bucket.SubBucket{Name: "a/b/c", Policy: []byte("{}"), CreatedAt: contractTime.Add(1)}, noAudit); err != nil {
			t.Errorf("a sub-bucket deeper than the lowered setting cannot be changed: %v", err)
		}
		if got, err := s.GetSubBucket(ctx, "b", "a/b/c"); err != nil || string(got.Policy) != "{}" || !got.CreatedAt.Equal(contractTime) {
			t.Errorf("after its policy was replaced: %+v, %v", got, err)
		}
		if err := s.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: "a/d", CreatedAt: contractTime}, noAudit); !errors.Is(err, domain.ErrSubBucketTooDeep) {
			t.Errorf("a new one below the lowered setting = %v, want %v", err, domain.ErrSubBucketTooDeep)
		}
		if err := s.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: "first", CreatedAt: contractTime}, noAudit); err != nil {
			t.Errorf("a first-level one at depth 1 = %v", err)
		}
		if got, err := s.GetSubBucketSettings(ctx); err != nil || got.MaxDepth != 1 {
			t.Errorf("GetSubBucketSettings = %+v, %v", got, err)
		}
		// 0 is no limit from level 14 (ADR-0047), Schema14Contract's to
		// judge; below it, it is refused as out of range, or as
		// unavailable by a store of this release.
		refused := []int{-1, bucket.MaxSubBucketDepth + 1}
		for _, depth := range refused {
			if err := s.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: depth}, noAudit); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("a depth of %d = %v, want %v", depth, err, domain.ErrInvalidArgument)
			}
		}
		if levelOf(t, s) < ports.Level14 {
			err := s.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: bucket.UnlimitedSubBucketDepth}, noAudit)
			if !errors.Is(err, domain.ErrInvalidArgument) && !definitelyUnavailable(err) {
				t.Errorf("a depth of 0 below level 14 = %v, want it refused", err)
			}
		}
		if got, err := s.GetSubBucketSettings(ctx); err != nil || got.MaxDepth != 1 {
			t.Errorf("after the refusals GetSubBucketSettings = %+v, %v", got, err)
		}
	})

	t.Run("a page is one level", func(t *testing.T) {
		t.Parallel()
		s := withBucket(t, "b", "empty")
		// a-x sorts between a and a/b, and a-x/y among a's children: a
		// level is no range of the paths.
		create(t, s, "a", "a-x", "a/b", "a-x/y", "a/b/c", "a/c", "z", "z/q")
		// A path of 15 levels holds none below level 14; from it (ADR-0047)
		// it may, and the bucket has none of that path.
		fifteen := domain.ErrInvalidArgument
		if levelOf(t, s) >= ports.Level14 {
			fifteen = domain.ErrSubBucketNotFound
		}
		pages := []struct {
			name                string
			bucket              string
			parent, after, pfix string
			limit               int
			want                []string
			next                string
			err                 error
		}{
			{name: "the first level", limit: 10, want: []string{"a", "a-x", "z"}},
			{name: "the first level, a page of two", limit: 2, want: []string{"a", "a-x"}, next: "a-x"},
			{name: "the first level, after a-x", after: "a-x", limit: 2, want: []string{"z"}},
			{name: "the first level, by the prefix", pfix: "a", limit: 10, want: []string{"a", "a-x"}},
			{name: "inside a", parent: "a", limit: 10, want: []string{"a/b", "a/c"}},
			{name: "inside a, a page of one", parent: "a", limit: 1, want: []string{"a/b"}, next: "a/b"},
			{name: "inside a, after its first", parent: "a", after: "a/b", limit: 1, want: []string{"a/c"}},
			{name: "inside a, by the name's prefix", parent: "a", pfix: "c", limit: 10, want: []string{"a/c"}},
			{name: "inside a/b", parent: "a/b", limit: 10, want: []string{"a/b/c"}},
			{name: "inside the deepest made", parent: "a/b/c", limit: 10, want: []string{}},
			{name: "inside a-x", parent: "a-x", limit: 10, want: []string{"a-x/y"}},
			{name: "a bucket with none", bucket: "empty", limit: 10, want: []string{}},
			{name: "a parent that is not there", parent: "q", limit: 10, err: domain.ErrSubBucketNotFound},
			{name: "a parent in a bucket with none", bucket: "empty", parent: "a", limit: 10, err: domain.ErrSubBucketNotFound},
			{name: "a parent that cannot be", parent: "a//b", limit: 10, err: domain.ErrInvalidArgument},
			{name: "a parent of 15 levels", parent: deepest, limit: 10, err: fifteen},
			{name: "a parent that cannot hold one", parent: strings.Repeat("a/", bucket.MaxUnlimitedSubBucketDepth-1) + "a", limit: 10, err: domain.ErrInvalidArgument},
			{name: "a bucket that is not", bucket: "missing", limit: 10, err: domain.ErrBucketNotFound},
			{name: "a page of none", limit: 0, err: domain.ErrInvalidArgument},
		}
		for _, p := range pages {
			name := p.bucket
			if name == "" {
				name = "b"
			}
			page, next, err := s.ListSubBucketsPage(ctx, name, p.parent, p.after, p.pfix, p.limit)
			if p.err != nil {
				if !errors.Is(err, p.err) {
					t.Errorf("%s: %v, want %v", p.name, err, p.err)
				}
				continue
			}
			if err != nil || !slices.Equal(pathsIn(page), p.want) || next != p.next {
				t.Errorf("%s: %q, %q, %v; want %q, %q", p.name, pathsIn(page), next, err, p.want, p.next)
			}
		}
	})

	t.Run("a sub-bucket with one inside it is not deleted", func(t *testing.T) {
		t.Parallel()
		s := withBucket(t, "b")
		create(t, s, "a", "a/b", "a/b/c", "a-x")
		for _, del := range []func(context.Context, string, string, audit.Record) error{s.DeleteSubBucket, s.DeleteSubBucketWithoutPolicy} {
			if err := del(ctx, "b", "a/b", noAudit); !errors.Is(err, domain.ErrSubBucketNotEmpty) {
				t.Errorf("deleting a/b while a/b/c is there = %v, want %v", err, domain.ErrSubBucketNotEmpty)
			}
		}
		// A key under the nested one keeps it, as it keeps any.
		if _, err := s.PutVersion(ctx, SampleVersion("b", "a/b/c/k.txt", 1)); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteSubBucket(ctx, "b", "a/b/c", noAudit); !errors.Is(err, domain.ErrSubBucketNotEmpty) {
			t.Errorf("deleting a/b/c that holds a key = %v, want %v", err, domain.ErrSubBucketNotEmpty)
		}
		if _, err := s.DeleteObject(ctx, "b", "a/b/c/k.txt", ports.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"a/b/c", "a/b"} {
			if err := s.DeleteSubBucket(ctx, "b", path, noAudit); err != nil {
				t.Errorf("deleting %s: %v", path, err)
			}
		}
		// A look-alike is no child: a-x is not inside a.
		if err := s.DeleteSubBucket(ctx, "b", "a", noAudit); err != nil {
			t.Errorf("deleting a beside a-x: %v", err)
		}
		if subs, err := s.ListSubBuckets(ctx, "b"); err != nil || !slices.Equal(pathsIn(subs), []string{"a-x"}) {
			t.Errorf("after the deletions: %q, %v", pathsIn(subs), err)
		}
		// The parent may be made again, and a child in it.
		create(t, s, "a", "a/b")
	})

	t.Run("the access of a nested sub-bucket is read with its bucket's policy", func(t *testing.T) {
		t.Parallel()
		s := withBucket(t, "b")
		create(t, s, "a")
		if err := s.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: "a/b", Policy: []byte(`{"x":1}`), CreatedAt: contractTime}, noAudit); err != nil {
			t.Fatal(err)
		}
		access, err := s.GetSubBucketAccess(ctx, "b", "a/b")
		if err != nil || len(access.SubBuckets) != 1 || access.SubBuckets[0].Name != "a/b" || string(access.SubBuckets[0].Policy) != `{"x":1}` {
			t.Errorf("GetSubBucketAccess(a/b) = %+v, %v", access, err)
		}
	})

	t.Run("a parent holds as many as are made in it", func(t *testing.T) {
		t.Parallel()
		s := withBucket(t, "b")
		create(t, s, "p")
		const many = 120
		for i := range many {
			create(t, s, fmt.Sprintf("p/i%03d", i))
		}
		seen, after := 0, ""
		for {
			page, next, err := s.ListSubBucketsPage(ctx, "b", "p", after, "", 50)
			if err != nil {
				t.Fatal(err)
			}
			seen += len(page)
			if next == "" {
				break
			}
			after = next
		}
		if seen != many {
			t.Errorf("the pages reach %d of %d", seen, many)
		}
	})

	t.Run("a rule into a sub-bucket is kept", func(t *testing.T) {
		t.Parallel()
		s := withBucket(t, "photos", "items")
		document := sampleTransformationsInto(t, "items", "catalogue/2026")
		if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, document); err != nil {
			t.Fatalf("a document of version 2 = %v", err)
		}
		if got, err := s.GetBucketConfig(ctx, "photos", bucket.ConfigTransformations); err != nil || !bytes.Equal(got, document) {
			t.Errorf("GetBucketConfig = %s, %v", got, err)
		}
		// And back to version 1.
		back := mustDocument(t, "items")
		if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, back); err != nil {
			t.Fatalf("a document of version 1 after one of 2 = %v", err)
		}
		if got, err := s.GetBucketConfig(ctx, "photos", bucket.ConfigTransformations); err != nil || !bytes.Equal(got, back) {
			t.Errorf("GetBucketConfig = %s, %v", got, err)
		}
	})
}

// SubBucketsBelowLevel12Contract is what a store answers while a member of
// its cluster does not know entry schema 12 (ADR-0039, ADR-0045): a nested
// sub-bucket, a page inside a sub-bucket, the settings of sub-buckets and a
// rule into a sub-bucket are each domain.ErrUnavailable, definitely, and
// change nothing; the first level and version 1 are as they were. open
// returns a new, empty store of a cluster at metadata level 11.
func SubBucketsBelowLevel12Contract(t *testing.T, open func(t *testing.T) Schema12) {
	t.Helper()
	ctx := context.Background()
	noAudit := audit.Record{}
	t.Run("nothing of schema 12 below level 12", func(t *testing.T) {
		t.Parallel()
		s := open(t)
		if level := levelOf(t, s); level != ports.Level11 {
			t.Fatalf("the store is at metadata level %d, want %d", level, ports.Level11)
		}
		for _, name := range []string{"photos", "items"} {
			if err := s.CreateBucket(ctx, bucket.Bucket{Name: name, CreatedAt: contractTime}); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.CreateSubBucket(ctx, "items", bucket.SubBucket{Name: "a", CreatedAt: contractTime}, noAudit); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateSubBucket(ctx, "items", bucket.SubBucket{Name: "a/b", CreatedAt: contractTime}, noAudit); !definitelyUnavailable(err) {
			t.Errorf("a nested sub-bucket = %v, want a definite %v", err, domain.ErrUnavailable)
		}
		if err := s.PutSubBucket(ctx, "items", bucket.SubBucket{Name: "a/b", CreatedAt: contractTime}, noAudit); !definitelyUnavailable(err) {
			t.Errorf("a nested sub-bucket put = %v, want a definite %v", err, domain.ErrUnavailable)
		}
		if err := s.CreateSubBucket(ctx, "items", bucket.SubBucket{Name: "a//b", CreatedAt: contractTime}, noAudit); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("a name no schema takes = %v, want %v", err, domain.ErrInvalidArgument)
		}
		if _, _, err := s.ListSubBucketsPage(ctx, "items", "a", "", "", 10); !definitelyUnavailable(err) {
			t.Errorf("a page inside a = %v, want a definite %v", err, domain.ErrUnavailable)
		}
		if page, next, err := s.ListSubBucketsPage(ctx, "items", "", "", "", 10); err != nil || !slices.Equal(pathsIn(page), []string{"a"}) || next != "" {
			t.Errorf("the first level = %q, %q, %v", pathsIn(page), next, err)
		}
		if _, err := s.GetSubBucketSettings(ctx); !definitelyUnavailable(err) {
			t.Errorf("the settings = %v, want a definite %v", err, domain.ErrUnavailable)
		}
		if err := s.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: 2}, noAudit); !definitelyUnavailable(err) {
			t.Errorf("a change of the settings = %v, want a definite %v", err, domain.ErrUnavailable)
		}
		v1 := mustDocument(t, "items")
		if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, v1); err != nil {
			t.Fatalf("a document of version 1 = %v", err)
		}
		if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, sampleTransformationsInto(t, "items", "a")); !definitelyUnavailable(err) {
			t.Errorf("a document of version 2 = %v, want a definite %v", err, domain.ErrUnavailable)
		}
		if got, err := s.GetBucketConfig(ctx, "photos", bucket.ConfigTransformations); err != nil || !bytes.Equal(got, v1) {
			t.Errorf("after a document of version 2: %s, %v", got, err)
		}
		if subs, err := s.ListSubBuckets(ctx, "items"); err != nil || !slices.Equal(pathsIn(subs), []string{"a"}) {
			t.Errorf("after the refusals: %q, %v", pathsIn(subs), err)
		}
		if level := levelOf(t, s); level != ports.Level11 {
			t.Errorf("after the refusals the store is at metadata level %d", level)
		}
	})
}
