package delivery

import (
	"fmt"
	"strings"

	"github.com/albievan/cactusfs/internal/domain"
)

// Bounds of an entry of Target.Buckets that names a sub-bucket (ADR-0056).
const (
	// MaxScopeEntryBytes is how long an entry that names a sub-bucket can
	// be: a bucket of 63 bytes, a slash and a path of
	// maxScopePathBytes.
	MaxScopeEntryBytes = 1023
	// maxScopeBucket is how long the bucket of such an entry can be.
	maxScopeBucket = 63
	// maxScopePathBytes is how long its path can be: 15 segments of 63
	// bytes and 14 slashes. It is bucket.MaxSubBucketPathBytes, which this
	// package cannot import (bucket imports it); a test ties the two.
	maxScopePathBytes = 15*63 + 14
	// maxScopeSegment is how long one segment of the path can be.
	maxScopeSegment = 63
)

// ScopeEntry is one entry of Target.Buckets, read. An entry without a slash
// is a name or a pattern of buckets: Bucket is all of it and Sub is false. An
// entry with one names a sub-bucket of one bucket (ADR-0056): Bucket is what
// comes before the first slash, Path what comes after, and Sub is true; the
// target is told of the keys that begin with Path and a slash.
type ScopeEntry struct {
	// Bucket is the name or pattern of the buckets, or - for an entry of a
	// sub-bucket - the literal name of its bucket.
	Bucket string
	// Path is the path of the sub-bucket: segments joined by '/'. Empty
	// for an entry without a slash.
	Path string
	// Sub says that the entry names a sub-bucket.
	Sub bool
}

// String returns the entry as Target.Buckets holds it.
func (e ScopeEntry) String() string {
	if !e.Sub {
		return e.Bucket
	}
	return e.Bucket + "/" + e.Path
}

// Prefix returns what the keys of the sub-bucket an entry names begin with,
// and "" for an entry of whole buckets.
func (e ScopeEntry) Prefix() string {
	if !e.Sub {
		return ""
	}
	return e.Path + "/"
}

// cutScopeEntry reads an entry by bytes, at its first slash, and judges
// nothing.
func cutScopeEntry(entry string) ScopeEntry {
	if slash := strings.IndexByte(entry, '/'); slash >= 0 {
		return ScopeEntry{Bucket: entry[:slash], Path: entry[slash+1:], Sub: true}
	}
	return ScopeEntry{Bucket: entry}
}

// ParseScopeEntry reads an entry of Target.Buckets: a name or a pattern of
// buckets (validPattern), or a sub-bucket (validScopeEntry). The error wraps
// domain.ErrInvalidArgument and does not repeat the entry.
//
// Whether a target may hold an entry of a sub-bucket at all is for
// Target.Validate to say; this says only whether the entry is one.
func ParseScopeEntry(entry string) (ScopeEntry, error) {
	e := cutScopeEntry(entry)
	if e.Sub && !validScopeEntry(entry) {
		return ScopeEntry{}, fmt.Errorf("%w: a sub-bucket is named <bucket>/<path>: a bucket of 1 to %d lower-case letters, digits, dots and hyphens, then segments of 1 to %d lower-case letters, digits and inner hyphens joined by '/', at most %d bytes in all",
			domain.ErrInvalidArgument, maxScopeBucket, maxScopeSegment, MaxScopeEntryBytes)
	}
	if !e.Sub && !validPattern(entry) {
		return ScopeEntry{}, fmt.Errorf("%w: a bucket is named, or matched by a pattern with '*', with 1 to %d lower-case letters, digits, dots and hyphens",
			domain.ErrInvalidArgument, maxPattern)
	}
	return e, nil
}

// validScopeEntry reports whether entry names a sub-bucket of one bucket:
// at most MaxScopeEntryBytes; before the first slash a literal bucket of 1 to
// 63 lower-case letters, digits, dots and hyphens - no "*", for a pattern
// never reaches a sub-bucket; after it a path that
// bucket.ValidateDeepSubBucketPath accepts: segments of 1 to 63 lower-case
// letters, digits and hyphens, a hyphen neither first nor last, joined by
// '/', at most bucket.MaxSubBucketPathBytes in all.
//
// It will be part of the replicated format from entry schema 18 (PLAN BN.2):
// it looks at bytes only, so that every build decides alike.
func validScopeEntry(entry string) bool {
	if len(entry) > MaxScopeEntryBytes {
		return false
	}
	e := cutScopeEntry(entry)
	if !e.Sub || e.Bucket == "" || len(e.Bucket) > maxScopeBucket || len(e.Path) > maxScopePathBytes {
		return false
	}
	for i := range len(e.Bucket) {
		if c := e.Bucket[i]; (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '.' && c != '-' {
			return false
		}
	}
	for segment := range strings.SplitSeq(e.Path, "/") {
		if !validScopeSegment(segment) {
			return false
		}
	}
	return true
}

// validScopeSegment reports whether s can be one segment of the path of a
// sub-bucket: bucket.ValidateSubBucketName's rule, written out.
func validScopeSegment(s string) bool {
	if s == "" || len(s) > maxScopeSegment {
		return false
	}
	for i := range len(s) {
		c := s[i]
		letterOrDigit := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if !letterOrDigit && (c != '-' || i == 0 || i == len(s)-1) {
			return false
		}
	}
	return true
}

// HasSubBucketScope reports whether any entry of Buckets has a slash: whether
// the target is scoped to sub-buckets, which a member below entry schema 18
// cannot keep (PLAN BN.2). An entry with a slash that names no sub-bucket
// counts too, so that whoever asks fails closed.
func (t Target) HasSubBucketScope() bool {
	for _, entry := range t.Buckets {
		if strings.IndexByte(entry, '/') >= 0 {
			return true
		}
	}
	return false
}

// AdmitsKey reports whether a change of the object key in the bucket named
// is delivered to the target: whether an entry without a slash is the
// bucket's name or a pattern its name fits, or an entry of a sub-bucket names
// that bucket and the key begins with the sub-bucket's path and a slash. An
// entry with a slash that names no sub-bucket admits nothing.
//
// Whatever AdmitsKey admits, Admits admits the bucket of; for a target
// without an entry of a sub-bucket the two agree on every key.
func (t Target) AdmitsKey(bucketName, key string) bool {
	for _, entry := range t.Buckets {
		e := cutScopeEntry(entry)
		if !e.Sub {
			if globMatch(entry, bucketName) {
				return true
			}
			continue
		}
		if e.Bucket == bucketName && strings.HasPrefix(key, e.Path+"/") && validScopeEntry(entry) {
			return true
		}
	}
	return false
}
