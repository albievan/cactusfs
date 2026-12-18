package bucket

import (
	"fmt"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
)

// MaxSubBuckets is how many sub-buckets a bucket could have under entry
// schemas 3 to 10: the limit of those schemas, kept so that a member at one
// of them decides alike. From entry schema 11 there is none (ADR-0043).
const MaxSubBuckets = 10

// Depths of sub-buckets (ADR-0039). MaxSubBucketDepth is part of the
// replicated format: the state machine of every member refuses a sub-bucket
// deeper than it, and changing it needs a rise of the entry schema. There is
// no count of sub-buckets at any depth (ADR-0043).
const (
	// MaxSubBucketDepth is how many segments the path of a sub-bucket can
	// have, whatever the deployment's setting: 15 segments of 63 bytes and
	// their 15 slashes leave 64 bytes of S3's 1024-byte key.
	MaxSubBucketDepth = 15
	// DefaultSubBucketDepth is the deployment's maximum depth while it has
	// set none.
	DefaultSubBucketDepth = 15
)

// No limit of depth (ADR-0047, entry schema 14). A deployment whose setting
// is UnlimitedSubBucketDepth bounds a path by its bytes only: what
// MaxSubBucketDepth segments of 63 bytes and their slashes take, so that the
// 64 bytes of S3's 1024-byte key that ADR-0039 keeps for an object's own
// name stay kept. These are part of the replicated format from entry schema
// 14, as MaxSubBucketDepth is of 12 and 13.
const (
	// UnlimitedSubBucketDepth is the setting of a deployment without a
	// limit of depth.
	UnlimitedSubBucketDepth = 0
	// MaxSubBucketPathBytes is how long the path of a sub-bucket can be:
	// 15 segments of 63 bytes and 14 slashes.
	MaxSubBucketPathBytes = MaxSubBucketDepth*63 + MaxSubBucketDepth - 1
	// MaxSubBucketParentBytes is how long the path of a sub-bucket that
	// holds others can be: a child adds a slash and a segment of at least
	// one byte.
	MaxSubBucketParentBytes = MaxSubBucketPathBytes - 2
	// MaxUnlimitedSubBucketDepth is how many levels a path of
	// MaxSubBucketPathBytes can have: segments of one byte and their
	// slashes.
	MaxUnlimitedSubBucketDepth = (MaxSubBucketPathBytes + 1) / 2
)

// SubBucket is a named part of a bucket: the keys that begin with its
// path and a slash. It is a range of keys and nothing else - S3 clients
// address its objects as keys of the bucket - with a policy of its own
// (ADR-0017). Sub-buckets nest (ADR-0039): the path "a/b" names the
// sub-bucket b of the sub-bucket a, whose keys begin "a/b/" and are keys of
// a as well.
type SubBucket struct {
	// Name is the path of the sub-bucket: its segments joined by '/'. It
	// is what the keys that belong to it begin with, before a slash.
	Name string
	// Policy is the sub-bucket's policy document, as it was sent; empty
	// when it has none.
	Policy []byte
	// CreatedAt is when the sub-bucket was registered.
	CreatedAt time.Time
}

// Prefix returns what the keys of the sub-bucket begin with.
func (s SubBucket) Prefix() string { return s.Name + "/" }

// ValidateSubBucketName reports whether name can name a sub-bucket of the
// first level, or be one segment of the path of a nested one: 1 to 63
// lower-case letters, digits and hyphens, beginning and ending with a letter
// or digit. No slash. The error wraps domain.ErrInvalidArgument.
//
// It is part of the replicated format: the state machine of every member
// refuses a sub-bucket by it, and it looks at bytes only so that every build
// decides alike. Changing what it accepts needs a rise of the entry schema.
func ValidateSubBucketName(name string) error {
	valid := len(name) >= 1 && len(name) <= 63
	for i := 0; valid && i < len(name); i++ {
		c := name[i]
		letterOrDigit := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		valid = letterOrDigit || (c == '-' && i > 0 && i < len(name)-1)
	}
	if !valid {
		return fmt.Errorf("%w: a sub-bucket is named with 1 to 63 lower-case letters, digits and hyphens", domain.ErrInvalidArgument)
	}
	return nil
}

// SubBucketOf returns the name of the sub-bucket of the first level a key
// would belong to: its first segment, when the key has one that can name a
// sub-bucket. Whether such a sub-bucket is registered is for the caller to
// look up; SubBucketChain names every level.
func SubBucketOf(key string) (string, bool) {
	for i := 0; i < len(key) && i <= 63; i++ {
		if key[i] == '/' {
			name := key[:i]
			return name, ValidateSubBucketName(name) == nil
		}
	}
	return "", false
}

// ValidateSubBucketPath reports whether path can name a sub-bucket in a
// deployment whose maximum depth is maxDepth: 1 to maxDepth segments, each
// of which ValidateSubBucketName accepts, joined by '/'. A maxDepth outside
// 1..MaxSubBucketDepth is taken as the nearest of the two. A path with a
// segment no sub-bucket can have wraps domain.ErrInvalidArgument; one with
// more segments than maxDepth wraps domain.ErrSubBucketTooDeep.
//
// Like ValidateSubBucketName it is part of the replicated format, and looks
// at bytes only.
func ValidateSubBucketPath(path string, maxDepth int) error {
	maxDepth = min(max(maxDepth, 1), MaxSubBucketDepth)
	depth := 0
	for rest := path; ; depth++ {
		segment, after, nested := cut(rest)
		if err := ValidateSubBucketName(segment); err != nil {
			return fmt.Errorf("%w: a sub-bucket is a path of segments joined by '/', each named with 1 to 63 lower-case letters, digits and hyphens", domain.ErrInvalidArgument)
		}
		if !nested {
			break
		}
		rest = after
	}
	if depth+1 > maxDepth {
		return fmt.Errorf("%w: %d levels, and this deployment allows %d", domain.ErrSubBucketTooDeep, depth+1, maxDepth)
	}
	return nil
}

// ValidateDeepSubBucketPath reports whether path can name a sub-bucket in a
// deployment without a limit of depth (ADR-0047): segments that
// ValidateSubBucketName accepts, joined by '/', at most
// MaxSubBucketPathBytes in all - at most MaxUnlimitedSubBucketDepth levels.
// A path with a segment no sub-bucket can have wraps
// domain.ErrInvalidArgument; one longer than the bound wraps
// domain.ErrSubBucketTooDeep. Every path of MaxSubBucketDepth or fewer levels
// that ValidateSubBucketPath accepts, it accepts too.
//
// It is part of the replicated format from entry schema 14, and looks at
// bytes only.
func ValidateDeepSubBucketPath(path string) error {
	if err := validSegments(path); err != nil {
		return err
	}
	if len(path) > MaxSubBucketPathBytes {
		return fmt.Errorf("%w: a path of %d bytes, and a sub-bucket's is at most %d", domain.ErrSubBucketTooDeep, len(path), MaxSubBucketPathBytes)
	}
	return nil
}

// ValidateSubBucketParentPath reports whether parent can be the path of a
// sub-bucket that holds others in a deployment without a limit of depth
// (ADR-0047): segments that ValidateSubBucketName accepts, joined by '/', at
// most MaxSubBucketParentBytes in all. The error wraps
// domain.ErrInvalidArgument.
func ValidateSubBucketParentPath(parent string) error {
	if err := validSegments(parent); err != nil {
		return err
	}
	if len(parent) > MaxSubBucketParentBytes {
		return fmt.Errorf("%w: a parent of sub-buckets is a path of at most %d bytes, not %d", domain.ErrInvalidArgument, MaxSubBucketParentBytes, len(parent))
	}
	return nil
}

// validSegments refuses a path with a segment no sub-bucket can have.
func validSegments(path string) error {
	for rest := path; ; {
		segment, after, nested := cut(rest)
		if err := ValidateSubBucketName(segment); err != nil {
			return fmt.Errorf("%w: a sub-bucket is a path of segments joined by '/', each named with 1 to 63 lower-case letters, digits and hyphens", domain.ErrInvalidArgument)
		}
		if !nested {
			return nil
		}
		rest = after
	}
}

// cut splits a path at its first '/'.
func cut(path string) (segment, rest string, found bool) {
	for i := 0; i < len(path); i++ {
		if path[i] == '/' {
			return path[:i], path[i+1:], true
		}
	}
	return path, "", false
}

// Parent returns the path of the sub-bucket a sub-bucket is in: "a/b" for
// "a/b/c", and "" for one of the first level, whose parent is the bucket.
func Parent(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' {
			return path[:i]
		}
	}
	return ""
}

// Depth returns how many segments a path has: 1 for a sub-bucket of the
// first level, and 0 for "", the bucket.
func Depth(path string) int {
	if path == "" {
		return 0
	}
	depth := 1
	for i := 0; i < len(path); i++ {
		if path[i] == '/' {
			depth++
		}
	}
	return depth
}

// SubBucketChain returns the paths of every sub-bucket a key - or the
// prefix of a listing - would be in, outermost first: "a", "a/b" and
// "a/b/c" for "a/b/c/k", and for the listing "a/b/". A path is in it when
// the key goes on with a slash after it and every segment of it can name a
// sub-bucket; the chain ends at the first segment that cannot, and at the
// last path of at most MaxSubBucketPathBytes (ADR-0047): at most
// MaxUnlimitedSubBucketDepth levels, whatever the deployment's setting - a
// sub-bucket deeper than the setting may be there, made before it was
// lowered. Which of them are registered is for the caller to look up.
func SubBucketChain(key string) []string {
	var chain []string
	start := 0
	for i := 0; i < len(key) && i <= MaxSubBucketPathBytes; i++ {
		if key[i] != '/' {
			continue
		}
		if ValidateSubBucketName(key[start:i]) != nil {
			break
		}
		chain = append(chain, key[:i])
		start = i + 1
	}
	return chain
}

// SubBucketSettings are the deployment's settings of sub-buckets
// (ADR-0039), replicated with the rest of the metadata.
type SubBucketSettings struct {
	// MaxDepth is how many levels a sub-bucket may be made at: 1 to
	// MaxSubBucketDepth, or UnlimitedSubBucketDepth for no limit
	// (ADR-0047, entry schema 14) - a path of at most
	// MaxSubBucketPathBytes. Lowering it refuses new sub-buckets deeper than
	// it and leaves those that are there as they are.
	MaxDepth int
}

// Unlimited reports whether the settings set no limit of depth (ADR-0047).
func (s SubBucketSettings) Unlimited() bool { return s.MaxDepth == UnlimitedSubBucketDepth }

// ValidateAllowingNoLimit reports whether the settings can be kept at entry
// schema 14 (ADR-0047): MaxDepth is UnlimitedSubBucketDepth or 1 to
// MaxSubBucketDepth. The error wraps domain.ErrInvalidArgument.
func (s SubBucketSettings) ValidateAllowingNoLimit() error {
	if s.Unlimited() {
		return nil
	}
	if s.Validate() != nil {
		return fmt.Errorf("%w: the maximum depth of sub-buckets is 0 (no limit) or 1 to %d, not %d", domain.ErrInvalidArgument, MaxSubBucketDepth, s.MaxDepth)
	}
	return nil
}

// DefaultSubBucketSettings returns the settings of a deployment that has set
// none.
func DefaultSubBucketSettings() SubBucketSettings {
	return SubBucketSettings{MaxDepth: DefaultSubBucketDepth}
}

// Validate reports whether the settings can be kept below entry schema 14:
// MaxDepth is 1 to MaxSubBucketDepth. The error wraps
// domain.ErrInvalidArgument. It is the rule of schemas 12 and 13 and does
// not change; ValidateAllowingNoLimit is that of 14.
func (s SubBucketSettings) Validate() error {
	if s.MaxDepth < 1 || s.MaxDepth > MaxSubBucketDepth {
		return fmt.Errorf("%w: the maximum depth of sub-buckets is 1 to %d, not %d", domain.ErrInvalidArgument, MaxSubBucketDepth, s.MaxDepth)
	}
	return nil
}
