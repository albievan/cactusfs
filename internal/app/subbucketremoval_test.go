package app_test

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// removalTree is the tree of sub-buckets of "site" the removals are tried on.
var removalTree = []string{"a", "a/b", "a/b/c", "a/d", "e"}

// left returns the sub-buckets of "site" that are still there, in order.
func (f *subBucketFixture) left(t *testing.T) []string {
	t.Helper()
	subs, err := f.meta.ListSubBuckets(t.Context(), "site")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, sub := range subs {
		out = append(out, sub.Name)
	}
	return out
}

// TestRemoveTrees (PLAN Goal AW): the sub-buckets asked for are removed with
// every one inside them, the deepest first; one that holds a key, a version
// or a delete marker stays, and so does every one above it; a caller who may
// not remove a tree is refused once, audited, and is told no name of a
// sub-bucket they may not list.
func TestRemoveTrees(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		setup     func(t *testing.T, f *subBucketFixture)
		principal iam.Principal
		paths     []string
		all       bool
		want      app.SubBucketRemoval
		left      []string
		denials   int
	}{
		"a tree": {
			principal: subAdmin, paths: []string{"a"},
			want: app.SubBucketRemoval{Results: []app.RemovalResult{{Path: "a", Outcome: app.RemovalRemoved, Removed: 4}}, Removed: 4},
			left: []string{"e"},
		},
		"a path inside another is part of its tree": {
			principal: subAdmin, paths: []string{"a/b", "a", "a/b"},
			want: app.SubBucketRemoval{Results: []app.RemovalResult{{Path: "a", Outcome: app.RemovalRemoved, Removed: 4}}, Removed: 4},
			left: []string{"e"},
		},
		"a nested one and a top one": {
			principal: subAdmin, paths: []string{"a/b", "e"},
			want: app.SubBucketRemoval{Results: []app.RemovalResult{
				{Path: "a/b", Outcome: app.RemovalRemoved, Removed: 2}, {Path: "e", Outcome: app.RemovalRemoved, Removed: 1},
			}, Removed: 3},
			left: []string{"a", "a/d"},
		},
		"an object deep inside keeps the sub-buckets above it": {
			setup:     func(t *testing.T, f *subBucketFixture) { f.put(t, "site", "a/b/c/q1.csv", []byte("figures")) },
			principal: subAdmin, paths: []string{"a"},
			want: app.SubBucketRemoval{Results: []app.RemovalResult{
				{Path: "a", Outcome: app.RemovalKept, Reason: app.RemovalInnerKept, Removed: 1},
			}, Removed: 1, Kept: 1},
			left: []string{"a", "a/b", "a/b/c", "e"},
		},
		"a delete marker of a bucket that keeps versions": {
			setup: func(t *testing.T, f *subBucketFixture) {
				if err := f.buckets.SetVersioning(t.Context(), porttest.Root(), "site", bucket.VersioningEnabled); err != nil {
					t.Fatal(err)
				}
				f.put(t, "site", "e/q1.csv", []byte("figures"))
				if _, err := f.objects.Delete(t.Context(), porttest.Root(), app.DeleteInput{Bucket: "site", Key: "e/q1.csv"}); err != nil {
					t.Fatal(err)
				}
			},
			principal: subAdmin, paths: []string{"e"},
			want: app.SubBucketRemoval{Results: []app.RemovalResult{{Path: "e", Outcome: app.RemovalKept, Reason: app.RemovalNotEmpty}}, Kept: 1},
			left: removalTree,
		},
		"one that is not there": {
			principal: subAdmin, paths: []string{"absent"},
			want: app.SubBucketRemoval{Results: []app.RemovalResult{{Path: "absent", Outcome: app.RemovalNotFound}}},
			left: removalTree,
		},
		"all of them": {
			principal: subAdmin, all: true,
			want: app.SubBucketRemoval{Results: []app.RemovalResult{
				{Path: "a", Outcome: app.RemovalRemoved, Removed: 4}, {Path: "e", Outcome: app.RemovalRemoved, Removed: 1},
			}, Removed: 5},
		},
		"all of them by root": {
			principal: porttest.Root(), all: true,
			want: app.SubBucketRemoval{Results: []app.RemovalResult{
				{Path: "a", Outcome: app.RemovalRemoved, Removed: 4}, {Path: "e", Outcome: app.RemovalRemoved, Removed: 1},
			}, Removed: 5},
		},
		"refused once a tree, named to who may list the bucket": {
			principal: subReader, all: true,
			want: app.SubBucketRemoval{Results: []app.RemovalResult{
				{Path: "a", Outcome: app.RemovalKept, Reason: app.RemovalAccessDenied},
				{Path: "e", Outcome: app.RemovalKept, Reason: app.RemovalAccessDenied},
			}, Kept: 2},
			left: removalTree, denials: 2,
		},
		"every one by s3:DeleteSubBucket, told no name it may not list": {
			principal: subRemover, all: true,
			want: app.SubBucketRemoval{Results: []app.RemovalResult{}, Removed: 5},
		},
		"the deepest sub-bucket a bucket can hold": {
			setup: func(t *testing.T, f *subBucketFixture) {
				t.Helper()
				for _, path := range deepestChain() {
					f.register(t, "site", map[string]string{path: ""})
				}
			},
			principal: subAdmin, paths: []string{deepestChain()[len(deepestChain())-1], "e"},
			want: app.SubBucketRemoval{Results: []app.RemovalResult{
				{Path: deepestChain()[len(deepestChain())-1], Outcome: app.RemovalRemoved, Removed: 1},
				{Path: "e", Outcome: app.RemovalRemoved, Removed: 1},
			}, Removed: 2},
			left: append(slices.Clone(removalTree[:4]), deepestChain()[:len(deepestChain())-1]...),
		},
		"refused a tree asked for by name": {
			principal: subViewer, paths: []string{"a"},
			want: app.SubBucketRemoval{Results: []app.RemovalResult{
				{Path: "a", Outcome: app.RemovalKept, Reason: app.RemovalAccessDenied},
			}, Kept: 1},
			left: removalTree, denials: 1,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSubBucketFixture(t)
			for _, path := range removalTree {
				f.register(t, "site", map[string]string{path: ""})
			}
			if tt.setup != nil {
				tt.setup(t, f)
			}
			got, err := f.subs.RemoveTrees(t.Context(), tt.principal, "site", tt.paths, tt.all)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("RemoveTrees = %+v, want %+v", got, tt.want)
			}
			if left := f.left(t); !slices.Equal(left, tt.left) {
				t.Errorf("left = %q, want %q", left, tt.left)
			}
			denials := 0
			for _, r := range f.records(t) {
				if r.Outcome == audit.Denied {
					denials++
				}
			}
			if denials != tt.denials {
				t.Errorf("%d denials audited, want %d", denials, tt.denials)
			}
		})
	}
}

// subRemover may remove sub-buckets by s3:DeleteSubBucket, and list nothing.
var subRemover = iam.Principal{AccessKeyID: "D", User: "dan", Policies: []iam.Document{{
	Version: iam.PolicyVersion, Statements: []iam.Statement{{Effect: iam.Allow, Actions: []string{"s3:DeleteSubBucket"}, Resources: []string{"arn:aws:s3:::site"}}},
}}}

// deepestChain is a chain of sub-buckets "x...x/x...x/..." whose last is the
// longest path a sub-bucket may have: too long to hold one more inside it.
func deepestChain() []string {
	out := make([]string, 0, bucket.MaxSubBucketDepth)
	path := ""
	for range bucket.MaxSubBucketDepth {
		if path != "" {
			path += "/"
		}
		path += strings.Repeat("x", 63)
		out = append(out, path)
	}
	return out
}

// TestRemoveTreesTellsAnOutsiderNothing: with all, a caller who may neither
// list the sub-buckets nor remove them is refused once, audited once, and
// told neither how many there are nor whether the bucket is there.
func TestRemoveTreesTellsAnOutsiderNothing(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"site", "absent"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSubBucketFixture(t)
			for _, path := range removalTree {
				f.register(t, "site", map[string]string{path: ""})
			}
			got, err := f.subs.RemoveTrees(t.Context(), subNobody, name, nil, true)
			if !errors.Is(err, domain.ErrAccessDenied) {
				t.Fatalf("RemoveTrees = %+v, %v, want ErrAccessDenied", got, err)
			}
			denials := 0
			for _, r := range f.records(t) {
				if r.Outcome == audit.Denied {
					denials++
				}
			}
			if denials != 1 {
				t.Errorf("%d denials audited, want 1", denials)
			}
			if left := f.left(t); !slices.Equal(left, removalTree) {
				t.Errorf("left = %q", left)
			}
		})
	}
}

// TestRemoveTreesRefusesWhatIsNotAsked: neither paths nor all, both, too
// many paths, or a path no sub-bucket can have.
func TestRemoveTreesRefusesWhatIsNotAsked(t *testing.T) {
	t.Parallel()
	many := make([]string, app.MaxSubBucketRemovals+1)
	for i := range many {
		many[i] = fmt.Sprintf("s%d", i)
	}
	tests := map[string]struct {
		paths []string
		all   bool
	}{
		"nothing":       {},
		"both":          {paths: []string{"a"}, all: true},
		"too many":      {paths: many},
		"not a path":    {paths: []string{"A/../b"}},
		"an empty step": {paths: []string{"a//b"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSubBucketFixture(t)
			if _, err := f.subs.RemoveTrees(t.Context(), subAdmin, "site", tt.paths, tt.all); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("RemoveTrees = %v, want ErrInvalidArgument", err)
			}
		})
	}
}

// TestRemoveTreesGoesOnWhereItStopped: a tree of more sub-buckets than one
// call removes is removed by calls that each say whether they are done.
func TestRemoveTreesGoesOnWhereItStopped(t *testing.T) {
	t.Parallel()
	f := newSubBucketFixture(t)
	f.register(t, "site", map[string]string{"t": ""})
	for i := range app.MaxSubBucketRemovals + 1 {
		f.register(t, "site", map[string]string{fmt.Sprintf("t/%04d", i): ""})
	}
	first, err := f.subs.RemoveTrees(t.Context(), subAdmin, "site", []string{"t"}, false)
	if err != nil {
		t.Fatal(err)
	}
	want := app.SubBucketRemoval{Results: []app.RemovalResult{
		{Path: "t", Outcome: app.RemovalKept, Reason: app.RemovalNotReached, Removed: app.MaxSubBucketRemovals},
	}, Removed: app.MaxSubBucketRemovals, Kept: 1, Truncated: true}
	if !reflect.DeepEqual(first, want) {
		t.Fatalf("the first call = %+v, want %+v", first, want)
	}
	second, err := f.subs.RemoveTrees(t.Context(), subAdmin, "site", []string{"t"}, false)
	if err != nil {
		t.Fatal(err)
	}
	want = app.SubBucketRemoval{Results: []app.RemovalResult{{Path: "t", Outcome: app.RemovalRemoved, Removed: 2}}, Removed: 2}
	if !reflect.DeepEqual(second, want) {
		t.Fatalf("the second call = %+v, want %+v", second, want)
	}
	if left := f.left(t); len(left) != 0 {
		t.Errorf("left = %q", left)
	}
}

// TestRemoveTreesWalksNoMoreOnceStopped: a tree after the one that used up
// the call is not walked - nothing of it is removed - and is told as not
// reached; the call after it goes on.
func TestRemoveTreesWalksNoMoreOnceStopped(t *testing.T) {
	t.Parallel()
	f := newSubBucketFixture(t)
	// Parents first: a map has no order.
	f.register(t, "site", map[string]string{"t": "", "u": ""})
	f.register(t, "site", map[string]string{"u/v": ""})
	for i := range app.MaxSubBucketRemovals {
		f.register(t, "site", map[string]string{fmt.Sprintf("t/%04d", i): ""})
	}
	got, err := f.subs.RemoveTrees(t.Context(), subAdmin, "site", []string{"t", "u"}, false)
	if err != nil {
		t.Fatal(err)
	}
	want := app.SubBucketRemoval{Results: []app.RemovalResult{
		{Path: "t", Outcome: app.RemovalKept, Reason: app.RemovalNotReached, Removed: app.MaxSubBucketRemovals},
		{Path: "u", Outcome: app.RemovalKept, Reason: app.RemovalNotReached},
	}, Removed: app.MaxSubBucketRemovals, Kept: 2, Truncated: true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("RemoveTrees = %+v, want %+v", got, want)
	}
	if left := f.left(t); !slices.Equal(left, []string{"t", "u", "u/v"}) {
		t.Errorf("left = %q", left)
	}
}

// TestRemoveTreesSaysWhatStaysForItsOwnReason: a tree whose inner sub-bucket
// stays because it holds a key is inner_kept, not not_reached, even when the
// call stops in another tree.
func TestRemoveTreesSaysWhatStaysForItsOwnReason(t *testing.T) {
	t.Parallel()
	f := newSubBucketFixture(t)
	f.register(t, "site", map[string]string{"k": "", "t": ""})
	f.register(t, "site", map[string]string{"k/full": ""})
	f.put(t, "site", "k/full/a.txt", []byte("figures"))
	for i := range app.MaxSubBucketRemovals {
		f.register(t, "site", map[string]string{fmt.Sprintf("t/%04d", i): ""})
	}
	got, err := f.subs.RemoveTrees(t.Context(), subAdmin, "site", []string{"k", "t"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.Results[0].Reason != app.RemovalInnerKept || got.Results[1].Reason != app.RemovalNotReached || !got.Truncated {
		t.Errorf("RemoveTrees = %+v", got)
	}
}
