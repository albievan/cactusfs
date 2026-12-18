package bucket_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/quick"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
)

// Nested sub-buckets (ADR-0039): a sub-bucket is a path.

func TestValidateSubBucketPath(t *testing.T) {
	t.Parallel()
	deepest := strings.Repeat("a/", bucket.MaxSubBucketDepth-1) + "a"
	tests := []struct {
		name     string
		path     string
		maxDepth int
		want     error
	}{
		{"one level", "reports", 15, nil},
		{"two levels", "reports/2026", 15, nil},
		{"the deepest there can be", deepest, 15, nil},
		{"one level past the deepest", deepest + "/a", 15, domain.ErrSubBucketTooDeep},
		{"as deep as the setting", "a/b/c", 3, nil},
		{"deeper than the setting", "a/b/c/d", 3, domain.ErrSubBucketTooDeep},
		{"the first level whatever the setting", "a", 1, nil},
		{"a setting below one is one", "a/b", 0, domain.ErrSubBucketTooDeep},
		{"a setting above the deepest is the deepest", deepest + "/a", 99, domain.ErrSubBucketTooDeep},
		{"longest segments", strings.Repeat("r", 63) + "/" + strings.Repeat("s", 63), 15, nil},
		{"empty", "", 15, domain.ErrInvalidArgument},
		{"an empty segment", "a//b", 15, domain.ErrInvalidArgument},
		{"a leading slash", "/a", 15, domain.ErrInvalidArgument},
		{"a trailing slash", "a/", 15, domain.ErrInvalidArgument},
		{"capitals", "a/B", 15, domain.ErrInvalidArgument},
		{"a segment too long", "a/" + strings.Repeat("r", 64), 15, domain.ErrInvalidArgument},
		{"a dot segment", "a/../b", 15, domain.ErrInvalidArgument},
		{"a hyphen at the end of a segment", "a-/b", 15, domain.ErrInvalidArgument},
		{"a backslash", `a\b`, 15, domain.ErrInvalidArgument},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := bucket.ValidateSubBucketPath(tt.path, tt.maxDepth)
			if tt.want == nil && err != nil || tt.want != nil && !errors.Is(err, tt.want) {
				t.Errorf("ValidateSubBucketPath(%q, %d) = %v, want %v", tt.path, tt.maxDepth, err, tt.want)
			}
			if errors.Is(err, domain.ErrSubBucketTooDeep) && errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("a path too deep is told apart from an invalid one: %v", err)
			}
		})
	}
}

func TestParentDepthAndChain(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]struct {
		parent string
		depth  int
	}{
		"a": {"", 1}, "a/b": {"a", 2}, "a/b/c": {"a/b", 3}, "": {"", 0},
	} {
		if got := bucket.Parent(path); got != want.parent {
			t.Errorf("Parent(%q) = %q, want %q", path, got, want.parent)
		}
		if got := bucket.Depth(path); got != want.depth {
			t.Errorf("Depth(%q) = %d, want %d", path, got, want.depth)
		}
	}
	deep := strings.Repeat("a/", 20) + "k"
	for key, want := range map[string][]string{
		"a/b/c/k":   {"a", "a/b", "a/b/c"},
		"a/b/":      {"a", "a/b"},
		"a/b":       {"a"},
		"top.txt":   nil,
		"/leading":  nil,
		"a/B/c/k":   {"a"},
		"a//b/k":    {"a"},
		"Reports/x": nil,
	} {
		if got := bucket.SubBucketChain(key); !slices.Equal(got, want) {
			t.Errorf("SubBucketChain(%q) = %q, want %q", key, got, want)
		}
	}
	// A chain goes past 15 levels (ADR-0047): a key under 20 levels is in
	// all 20.
	if got := bucket.SubBucketChain(deep); len(got) != 20 || got[len(got)-1] != strings.Repeat("a/", 19)+"a" {
		t.Errorf("the chain of a key of 20 levels is %q, want 20 levels", got)
	}
	// ...and ends at 959 bytes of path: 480 levels.
	deepest := strings.Repeat("a/", bucket.MaxUnlimitedSubBucketDepth+10) + "k"
	if got := bucket.SubBucketChain(deepest); len(got) != bucket.MaxUnlimitedSubBucketDepth || len(got[len(got)-1]) != bucket.MaxSubBucketPathBytes {
		t.Errorf("the chain of a key of 491 levels has %d levels, the last of %d bytes", len(got), len(got[len(got)-1]))
	}
	if (bucket.SubBucket{Name: "a/b"}).Prefix() != "a/b/" {
		t.Error("the prefix of a nested sub-bucket")
	}
}

func TestSubBucketSettings(t *testing.T) {
	t.Parallel()
	if got := bucket.DefaultSubBucketSettings(); got.MaxDepth != 15 || got.Validate() != nil {
		t.Errorf("the default settings are %+v: %v", got, got.Validate())
	}
	for depth, valid := range map[int]bool{0: false, 1: true, 7: true, 15: true, 16: false, -1: false} {
		err := bucket.SubBucketSettings{MaxDepth: depth}.Validate()
		if (err == nil) != valid || (err != nil && !errors.Is(err, domain.ErrInvalidArgument)) {
			t.Errorf("MaxDepth %d: %v, valid wanted: %v", depth, err, valid)
		}
	}
}

// TestPathsAreMadeOfNames: a path of segments the first level accepts is a
// path, as deep as the setting allows; its parent is a path too, or the
// bucket; and every member of the chain of a key under it is a path.
func TestPathsAreMadeOfNames(t *testing.T) {
	t.Parallel()
	property := func(picks []uint8, depth uint8) bool {
		names := []string{"a", "reports", "team-a", "2026", strings.Repeat("x", 63)}
		var segments []string
		for _, p := range picks {
			segments = append(segments, names[int(p)%len(names)])
		}
		if len(segments) == 0 || len(segments) > bucket.MaxSubBucketDepth {
			return true
		}
		path := strings.Join(segments, "/")
		maxDepth := int(depth)%bucket.MaxSubBucketDepth + 1
		err := bucket.ValidateSubBucketPath(path, maxDepth)
		if (len(segments) <= maxDepth) != (err == nil) {
			return false
		}
		if parent := bucket.Parent(path); parent != "" && bucket.ValidateSubBucketPath(parent, bucket.MaxSubBucketDepth) != nil {
			return false
		}
		chain := bucket.SubBucketChain(path + "/key")
		return len(chain) == len(segments) && chain[len(chain)-1] == path && bucket.Depth(path) == len(segments)
	}
	if err := quick.Check(property, nil); err != nil {
		t.Error(err)
	}
}

// FuzzSubBucketPath: whatever the path, it is accepted only when every
// segment can name a sub-bucket and there are at most MaxSubBucketDepth of
// them; a path accepted is the chain's last member for a key under it.
func FuzzSubBucketPath(f *testing.F) {
	for _, path := range []string{"a", "a/b", "a//b", "/a", "a/", "A/b", strings.Repeat("a/", 15) + "a", "a/../b"} {
		f.Add(path, 15)
	}
	f.Fuzz(func(t *testing.T, path string, maxDepth int) {
		err := bucket.ValidateSubBucketPath(path, maxDepth)
		segments := strings.Split(path, "/")
		valid := true
		for _, segment := range segments {
			valid = valid && bucket.ValidateSubBucketName(segment) == nil
		}
		limit := min(max(maxDepth, 1), bucket.MaxSubBucketDepth)
		switch {
		case !valid:
			if !errors.Is(err, domain.ErrInvalidArgument) {
				t.Fatalf("ValidateSubBucketPath(%q) = %v, want an invalid argument", path, err)
			}
		case len(segments) > limit:
			if !errors.Is(err, domain.ErrSubBucketTooDeep) {
				t.Fatalf("ValidateSubBucketPath(%q, %d) = %v, want too deep", path, maxDepth, err)
			}
		case err != nil:
			t.Fatalf("ValidateSubBucketPath(%q, %d) = %v", path, maxDepth, err)
		default:
			chain := bucket.SubBucketChain(path + "/k")
			if len(chain) == 0 || chain[len(chain)-1] != path || bucket.Parent(path) != strings.Join(segments[:len(segments)-1], "/") {
				t.Fatalf("the chain of a key in %q is %q", path, chain)
			}
		}
	})
}
