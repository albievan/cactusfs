package porttest_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// Nested sub-buckets in the fake (ADR-0039, PLAN AC.3): a sub-bucket is a
// path, made inside one that is there and no deeper than the settings;
// pages are read a level at a time; there is no count.

func pathsOf(subs []bucket.SubBucket) []string {
	out := []string{}
	for _, s := range subs {
		out = append(out, s.Name)
	}
	return out
}

func TestMemNestedSubBuckets(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m := porttest.NewMemMetadata()
	// The rules of schemas 12 and 13; from 14 a depth of 0 and a parent of
	// 15 levels are no longer refused (ADR-0047, Schema14Contract).
	m.Level = ports.Level13
	if err := m.CreateBucket(ctx, bucket.Bucket{Name: "b"}); err != nil {
		t.Fatal(err)
	}
	if err := m.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: 3}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	deepest := strings.Repeat("a/", bucket.MaxSubBucketDepth-1) + "a"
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
		{"another first level", "z", nil},
		{"an empty segment", "a//b", domain.ErrInvalidArgument},
		{"a segment in capitals", "a/B", domain.ErrInvalidArgument},
		{"deeper than there can be", deepest + "/a", domain.ErrSubBucketTooDeep},
	}
	for _, step := range steps {
		err := m.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: step.path}, audit.Record{})
		if step.want == nil && err != nil || step.want != nil && !errors.Is(err, step.want) {
			t.Errorf("%s: CreateSubBucket(%q) = %v, want %v", step.name, step.path, err, step.want)
		}
	}
	// Lowering the depth keeps what is there: its policy can be replaced.
	if err := m.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: 1}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := m.PutSubBucket(ctx, "b", bucket.SubBucket{Name: "a/b/c", Policy: []byte("{}")}, audit.Record{}); err != nil {
		t.Errorf("a sub-bucket deeper than the lowered setting cannot be changed: %v", err)
	}
	if err := m.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: "a/d"}, audit.Record{}); !errors.Is(err, domain.ErrSubBucketTooDeep) {
		t.Errorf("a new one below the lowered setting = %v", err)
	}
	if got, err := m.GetSubBucketSettings(ctx); err != nil || got.MaxDepth != 1 {
		t.Errorf("GetSubBucketSettings = %+v, %v", got, err)
	}
	for depth, want := range map[int]error{0: domain.ErrUnavailable, 16: domain.ErrInvalidArgument, -1: domain.ErrInvalidArgument} {
		if err := m.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: depth}, audit.Record{}); !errors.Is(err, want) {
			t.Errorf("a depth of %d = %v, want %v", depth, err, want)
		}
	}

	// A page is one level.
	pages := []struct {
		name                string
		parent, after, pfix string
		limit               int
		want                []string
		next                string
		err                 error
	}{
		{name: "the first level", limit: 10, want: []string{"a", "z"}},
		{name: "inside a", parent: "a", limit: 10, want: []string{"a/b", "a/c"}},
		{name: "inside a, a page of one", parent: "a", limit: 1, want: []string{"a/b"}, next: "a/b"},
		{name: "inside a, after its first", parent: "a", after: "a/b", limit: 1, want: []string{"a/c"}},
		{name: "inside a, by the name's prefix", parent: "a", pfix: "c", limit: 10, want: []string{"a/c"}},
		{name: "inside the deepest", parent: "a/b/c", limit: 10, want: []string{}},
		{name: "a parent that is not there", parent: "q", limit: 10, err: domain.ErrSubBucketNotFound},
		{name: "a parent that cannot be", parent: "a//b", limit: 10, err: domain.ErrInvalidArgument},
		{name: "a parent that cannot hold one", parent: deepest, limit: 10, err: domain.ErrInvalidArgument},
	}
	for _, p := range pages {
		page, next, err := m.ListSubBucketsPage(ctx, "b", p.parent, p.after, p.pfix, p.limit)
		if p.err != nil {
			if !errors.Is(err, p.err) {
				t.Errorf("%s: %v, want %v", p.name, err, p.err)
			}
			continue
		}
		if err != nil || !slices.Equal(pathsOf(page), p.want) || next != p.next {
			t.Errorf("%s: %q, %q, %v; want %q, %q", p.name, pathsOf(page), next, err, p.want, p.next)
		}
	}

	// A sub-bucket with one inside it is not empty.
	if err := m.DeleteSubBucket(ctx, "b", "a/b", audit.Record{}); !errors.Is(err, domain.ErrSubBucketNotEmpty) {
		t.Errorf("deleting a/b while a/b/c is there = %v", err)
	}
	for _, path := range []string{"a/b/c", "a/b"} {
		if err := m.DeleteSubBucket(ctx, "b", path, audit.Record{}); err != nil {
			t.Errorf("deleting %s: %v", path, err)
		}
	}
	// A look-alike is no child: a-x is not inside a.
	if err := m.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: "a-x"}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteSubBucket(ctx, "b", "a/c", audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteSubBucket(ctx, "b", "a", audit.Record{}); err != nil {
		t.Errorf("deleting a beside a-x: %v", err)
	}
}

// TestMemNoCountAtAnyDepth: a parent holds as many sub-buckets as are made
// in it (ADR-0043), and every page reaches them.
func TestMemNoCountAtAnyDepth(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m := porttest.NewMemMetadata()
	if err := m.CreateBucket(ctx, bucket.Bucket{Name: "b"}); err != nil {
		t.Fatal(err)
	}
	if err := m.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: "p"}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	const many = 250
	for i := range many {
		name := "p/i" + fmt.Sprintf("%03d", i)
		if err := m.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: name}, audit.Record{}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	seen, after := 0, ""
	for {
		page, next, err := m.ListSubBucketsPage(ctx, "b", "p", after, "", 100)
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
}

// TestMemBelowLevel12: a fake of a cluster at level 11 makes no nested
// sub-bucket, lists no level but the first and has no settings of
// sub-buckets - each domain.ErrUnavailable - and changes nothing.
func TestMemBelowLevel12(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m := porttest.NewMemMetadata()
	m.Level = ports.Level11
	if err := m.CreateBucket(ctx, bucket.Bucket{Name: "b"}); err != nil {
		t.Fatal(err)
	}
	if err := m.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: "a"}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := m.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: "a/b"}, audit.Record{}); !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("a nested sub-bucket at level 11 = %v, want %v", err, domain.ErrUnavailable)
	}
	if err := m.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: "a//b"}, audit.Record{}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("a name no schema takes at level 11 = %v, want %v", err, domain.ErrInvalidArgument)
	}
	if _, _, err := m.ListSubBucketsPage(ctx, "b", "a", "", "", 10); !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("a page inside a at level 11 = %v, want %v", err, domain.ErrUnavailable)
	}
	if _, err := m.GetSubBucketSettings(ctx); !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("the settings at level 11 = %v, want %v", err, domain.ErrUnavailable)
	}
	if err := m.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: 2}, audit.Record{}); !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("a change of the settings at level 11 = %v, want %v", err, domain.ErrUnavailable)
	}
	if subs, err := m.ListSubBuckets(ctx, "b"); err != nil || !slices.Equal(pathsOf(subs), []string{"a"}) {
		t.Errorf("after the refusals: %q, %v", pathsOf(subs), err)
	}
}
