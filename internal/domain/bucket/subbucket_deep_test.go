package bucket_test

import (
	"errors"
	"strings"
	"testing"
	"testing/quick"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
)

// Sub-buckets without a limit of depth (ADR-0047, entry schema 14): a path
// bounded by its bytes only.

// deepPath is a path of levels segments of one byte.
func deepPath(levels int) string {
	return strings.TrimSuffix(strings.Repeat("a/", levels), "/")
}

func TestTheBoundsOfNoLimit(t *testing.T) {
	t.Parallel()
	if bucket.MaxSubBucketPathBytes != 959 || bucket.MaxSubBucketParentBytes != 957 {
		t.Errorf("the bounds are %d and %d bytes, want 959 and 957", bucket.MaxSubBucketPathBytes, bucket.MaxSubBucketParentBytes)
	}
	if bucket.MaxUnlimitedSubBucketDepth != (bucket.MaxSubBucketPathBytes+1)/2 {
		t.Errorf("MaxUnlimitedSubBucketDepth = %d, want (959+1)/2", bucket.MaxUnlimitedSubBucketDepth)
	}
	if bucket.MaxUnlimitedSubBucketDepth != 480 {
		t.Errorf("MaxUnlimitedSubBucketDepth = %d, want 480", bucket.MaxUnlimitedSubBucketDepth)
	}
	if got := len(deepPath(bucket.MaxUnlimitedSubBucketDepth)); got != bucket.MaxSubBucketPathBytes {
		t.Errorf("the deepest path of one-byte segments is %d bytes", got)
	}
	// 1024 - 959 - 1: the slash after the path leaves 64 bytes for an
	// object's own name, as ADR-0039 does.
	if left := 1024 - bucket.MaxSubBucketPathBytes - 1; left != 64 {
		t.Errorf("a key in the deepest sub-bucket has %d bytes left for its name", left)
	}
}

func TestValidateDeepSubBucketPath(t *testing.T) {
	t.Parallel()
	longest := strings.TrimSuffix(strings.Repeat(strings.Repeat("s", 63)+"/", bucket.MaxSubBucketDepth), "/")
	tests := []struct {
		name string
		path string
		want error
	}{
		{"one level", "reports", nil},
		{"fifteen levels", deepPath(15), nil},
		{"sixteen levels", deepPath(16), nil},
		{"480 levels, 959 bytes", deepPath(480), nil},
		{"481 levels, 961 bytes", deepPath(481), domain.ErrSubBucketTooDeep},
		{"15 longest segments, 959 bytes", longest, nil},
		{"960 bytes", longest[:957] + "/ab", domain.ErrSubBucketTooDeep},
		{"empty", "", domain.ErrInvalidArgument},
		{"an empty segment", "a//b", domain.ErrInvalidArgument},
		{"a trailing slash", "a/", domain.ErrInvalidArgument},
		{"capitals deep down", deepPath(30) + "/B", domain.ErrInvalidArgument},
		{"a dot segment", "a/../b", domain.ErrInvalidArgument},
		{"a bad segment past the bound", deepPath(481) + "/B", domain.ErrInvalidArgument},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := bucket.ValidateDeepSubBucketPath(tt.path)
			if tt.want == nil && err != nil || tt.want != nil && !errors.Is(err, tt.want) {
				t.Errorf("ValidateDeepSubBucketPath(%d bytes) = %v, want %v", len(tt.path), err, tt.want)
			}
			if errors.Is(err, domain.ErrSubBucketTooDeep) && errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("a path too long is told apart from an invalid one: %v", err)
			}
		})
	}
}

func TestValidateSubBucketParentPath(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		parent string
		valid  bool
	}{
		"one level":          {"a", true},
		"fourteen levels":    {deepPath(14), true},
		"forty levels":       {deepPath(40), true},
		"957 bytes":          {deepPath(479), true},
		"959 bytes":          {deepPath(480), false},
		"a bad segment":      {"a/B", false},
		"empty":              {"", false},
		"a trailing slash":   {"a/", false},
		"a segment too long": {"a/" + strings.Repeat("r", 64), false},
	} {
		err := bucket.ValidateSubBucketParentPath(test.parent)
		if (err == nil) != test.valid || err != nil && !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("%s: ValidateSubBucketParentPath = %v, want valid %v", name, err, test.valid)
		}
	}
}

func TestSettingsWithoutALimit(t *testing.T) {
	t.Parallel()
	for depth, test := range map[int]struct{ unlimited, valid, validBelow14 bool }{
		0: {true, true, false}, 1: {false, true, true}, 15: {false, true, true},
		16: {false, false, false}, -1: {false, false, false}, 480: {false, false, false},
	} {
		s := bucket.SubBucketSettings{MaxDepth: depth}
		if s.Unlimited() != test.unlimited {
			t.Errorf("MaxDepth %d: Unlimited = %v", depth, s.Unlimited())
		}
		err := s.ValidateAllowingNoLimit()
		if (err == nil) != test.valid || err != nil && !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("MaxDepth %d: ValidateAllowingNoLimit = %v, want valid %v", depth, err, test.valid)
		}
		// The rule of schemas 12 and 13 is unchanged: 0 is not a setting.
		if err := s.Validate(); (err == nil) != test.validBelow14 {
			t.Errorf("MaxDepth %d: Validate = %v, want valid %v", depth, err, test.validBelow14)
		}
	}
	if bucket.DefaultSubBucketSettings().Unlimited() {
		t.Error("the default settings set no limit")
	}
}

// TestBothValidatorsAgreeUpTo15Levels: every path of 15 or fewer levels is
// accepted alike by the rule of schemas 12 and 13 at its deepest and by that
// of 14, and refused alike for a bad segment.
func TestBothValidatorsAgreeUpTo15Levels(t *testing.T) {
	t.Parallel()
	property := func(picks []uint8) bool {
		names := []string{"a", "reports", "team-a", "2026", strings.Repeat("x", 63), "B", "", "-a"}
		var segments []string
		for _, p := range picks {
			segments = append(segments, names[int(p)%len(names)])
		}
		if len(segments) == 0 || len(segments) > bucket.MaxSubBucketDepth {
			return true
		}
		path := strings.Join(segments, "/")
		old := bucket.ValidateSubBucketPath(path, bucket.MaxSubBucketDepth)
		deep := bucket.ValidateDeepSubBucketPath(path)
		return (old == nil) == (deep == nil) && errors.Is(old, domain.ErrInvalidArgument) == errors.Is(deep, domain.ErrInvalidArgument)
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 2000}); err != nil {
		t.Error(err)
	}
}

// FuzzValidateDeepSubBucketPath: a path is accepted only when every segment
// can name a sub-bucket and it is at most MaxSubBucketPathBytes long; one
// of 15 or fewer levels is judged as the rule of schemas 12 and 13 judges it.
func FuzzValidateDeepSubBucketPath(f *testing.F) {
	for _, path := range []string{"a", "a/b", "a//b", "/a", "a/", "A/b", deepPath(16), deepPath(480), deepPath(481), "a/../b"} {
		f.Add(path)
	}
	f.Fuzz(func(t *testing.T, path string) {
		err := bucket.ValidateDeepSubBucketPath(path)
		segments := strings.Split(path, "/")
		valid := true
		for _, segment := range segments {
			valid = valid && bucket.ValidateSubBucketName(segment) == nil
		}
		switch {
		case !valid:
			if !errors.Is(err, domain.ErrInvalidArgument) {
				t.Fatalf("ValidateDeepSubBucketPath(%q) = %v, want an invalid argument", path, err)
			}
		case len(path) > bucket.MaxSubBucketPathBytes:
			if !errors.Is(err, domain.ErrSubBucketTooDeep) {
				t.Fatalf("ValidateDeepSubBucketPath(%d bytes) = %v, want too deep", len(path), err)
			}
		case err != nil:
			t.Fatalf("ValidateDeepSubBucketPath(%q) = %v", path, err)
		}
		if len(segments) <= bucket.MaxSubBucketDepth && (err == nil) != (bucket.ValidateSubBucketPath(path, bucket.MaxSubBucketDepth) == nil) {
			t.Fatalf("%q of %d levels is judged otherwise than by the rule of schema 13", path, len(segments))
		}
	})
}

// FuzzSubBucketChain: whatever the key, every path of its chain is a path a
// sub-bucket can have without a limit of depth, each inside the one before
// it and a prefix of the key followed by a slash; and the chain is cut only
// at a segment no sub-bucket can have or at the bound of 959 bytes.
func FuzzSubBucketChain(f *testing.F) {
	for _, key := range []string{"a/k", "a/b/c/k", "a//b/k", "A/b", deepPath(20) + "/k", deepPath(480) + "/k", deepPath(490) + "/k", "a/b/"} {
		f.Add(key)
	}
	f.Fuzz(func(t *testing.T, key string) {
		chain := bucket.SubBucketChain(key)
		for i, path := range chain {
			if err := bucket.ValidateDeepSubBucketPath(path); err != nil {
				t.Fatalf("%q is in the chain of %q: %v", path, key, err)
			}
			if !strings.HasPrefix(key, path+"/") {
				t.Fatalf("%q is in the chain of %q, which does not begin with it", path, key)
			}
			if i > 0 && bucket.Parent(path) != chain[i-1] {
				t.Fatalf("%q follows %q in the chain of %q", path, chain[i-1], key)
			}
		}
		if len(chain) > bucket.MaxUnlimitedSubBucketDepth {
			t.Fatalf("a chain of %d levels", len(chain))
		}
		// Where it ends: the next segment cannot name a sub-bucket, the key
		// has no further slash, or the next path is longer than the bound.
		end := 0
		if len(chain) > 0 {
			end = len(chain[len(chain)-1]) + 1
		}
		rest := key[end:]
		slash := strings.IndexByte(rest, '/')
		if slash >= 0 && bucket.ValidateSubBucketName(rest[:slash]) == nil && end+slash <= bucket.MaxSubBucketPathBytes {
			t.Fatalf("the chain of %q ends at %d levels, before %q", key, len(chain), rest[:slash])
		}
	})
}
