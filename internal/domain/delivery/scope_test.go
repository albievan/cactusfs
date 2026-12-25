package delivery_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/delivery"
)

// slowGlob reports whether s fits pattern, in which '*' stands for any run of
// characters, the slow way that is obviously right.
func slowGlob(p, s string) bool {
	if p == "" {
		return s == ""
	}
	if p[0] == '*' {
		for i := 0; i <= len(s); i++ {
			if slowGlob(p[1:], s[i:]) {
				return true
			}
		}
		return false
	}
	return s != "" && p[0] == s[0] && slowGlob(p[1:], s[1:])
}

// scopeRule is the rule of an entry of a sub-bucket as the tests state it:
// a slash, before it a bucket of 1 to 63 of the characters of a bucket name,
// after it a path bucket.ValidateDeepSubBucketPath takes, at most 1023 bytes.
func scopeRule(entry string) (bucketName, path string, ok bool) {
	bucketName, path, found := strings.Cut(entry, "/")
	if !found || len(entry) > delivery.MaxScopeEntryBytes || bucketName == "" || len(bucketName) > 63 {
		return "", "", false
	}
	for _, c := range []byte(bucketName) {
		if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyz0123456789.-", rune(c)) {
			return "", "", false
		}
	}
	return bucketName, path, bucket.ValidateDeepSubBucketPath(path) == nil
}

func TestParseScopeEntry(t *testing.T) {
	t.Parallel()
	longPath := strings.TrimSuffix(strings.Repeat(strings.Repeat("p", 63)+"/", 15), "/")
	tests := []struct {
		name  string
		entry string
		want  delivery.ScopeEntry
		valid bool
	}{
		{"a name", "photos", delivery.ScopeEntry{Bucket: "photos"}, true},
		{"a pattern", "logs-*", delivery.ScopeEntry{Bucket: "logs-*"}, true},
		{"every bucket", "*", delivery.ScopeEntry{Bucket: "*"}, true},
		{"a sub-bucket", "photos/2026", delivery.ScopeEntry{Bucket: "photos", Path: "2026", Sub: true}, true},
		{"a nested sub-bucket", "photos/2026/raw-x", delivery.ScopeEntry{Bucket: "photos", Path: "2026/raw-x", Sub: true}, true},
		{"a dotted bucket", "a.b/c", delivery.ScopeEntry{Bucket: "a.b", Path: "c", Sub: true}, true},
		{"the longest", strings.Repeat("b", 63) + "/" + longPath, delivery.ScopeEntry{Bucket: strings.Repeat("b", 63), Path: longPath, Sub: true}, true},
		{"one byte past the longest", strings.Repeat("b", 63) + "/" + longPath + "x", delivery.ScopeEntry{}, false},
		{"a pattern of buckets with a path", "photos-*/2026", delivery.ScopeEntry{}, false},
		{"a star in the path", "photos/20*", delivery.ScopeEntry{}, false},
		{"a star for the path", "photos/*", delivery.ScopeEntry{}, false},
		{"no path", "photos/", delivery.ScopeEntry{}, false},
		{"no bucket", "/2026", delivery.ScopeEntry{}, false},
		{"an empty segment", "photos/a//b", delivery.ScopeEntry{}, false},
		{"a trailing slash", "photos/a/", delivery.ScopeEntry{}, false},
		{"a dot segment", "photos/../x", delivery.ScopeEntry{}, false},
		{"a hyphen first", "photos/-a", delivery.ScopeEntry{}, false},
		{"a hyphen last", "photos/a-", delivery.ScopeEntry{}, false},
		{"upper case", "photos/A", delivery.ScopeEntry{}, false},
		{"upper-case bucket", "Photos/a", delivery.ScopeEntry{}, false},
		{"a bucket too long", strings.Repeat("b", 64) + "/a", delivery.ScopeEntry{}, false},
		{"a segment too long", "photos/" + strings.Repeat("s", 64), delivery.ScopeEntry{}, false},
		{"a space", "photos/a b", delivery.ScopeEntry{}, false},
		{"empty", "", delivery.ScopeEntry{}, false},
		{"a name too long", strings.Repeat("b", 64), delivery.ScopeEntry{}, false},
		{"not UTF-8", "photos/\xff", delivery.ScopeEntry{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := delivery.ParseScopeEntry(tt.entry)
			if (err == nil) != tt.valid || (err != nil && !errors.Is(err, domain.ErrInvalidArgument)) {
				t.Fatalf("ParseScopeEntry = %v, valid wanted: %v", err, tt.valid)
			}
			if got != tt.want {
				t.Fatalf("ParseScopeEntry = %+v, want %+v", got, tt.want)
			}
			if err != nil && len(tt.entry) > 3 && strings.Contains(err.Error(), tt.entry) {
				t.Errorf("the refusal repeats the entry: %v", err)
			}
			if err == nil && got.String() != tt.entry {
				t.Errorf("String() = %q, want %q", got.String(), tt.entry)
			}
		})
	}
	if p := (delivery.ScopeEntry{Bucket: "photos", Path: "a/b", Sub: true}).Prefix(); p != "a/b/" {
		t.Errorf("Prefix() = %q", p)
	}
	if p := (delivery.ScopeEntry{Bucket: "photos"}).Prefix(); p != "" {
		t.Errorf("the prefix of whole buckets = %q", p)
	}
}

// TestScopeEntryPathIsTheRuleOfSubBuckets ties the rule of the path of an
// entry, written out in this package, to that of the bucket package, which
// this package cannot import.
func TestScopeEntryPathIsTheRuleOfSubBuckets(t *testing.T) {
	t.Parallel()
	if delivery.MaxScopeEntryBytes != 63+1+bucket.MaxSubBucketPathBytes {
		t.Fatalf("MaxScopeEntryBytes = %d, a bucket of 63 bytes, a slash and the longest path are %d",
			delivery.MaxScopeEntryBytes, 63+1+bucket.MaxSubBucketPathBytes)
	}
	seg := strings.Repeat("s", 63)
	paths := []string{
		"a", "0", "a-b", "a--b", "a/b", "a/b/c", seg, seg + "x", "-a", "a-", "A", "a_b", "a.b", "a b", "", "/", "a/", "/a", "a//b",
		"..", ".", "naïve", "a\x00", "*", "a*",
		strings.TrimSuffix(strings.Repeat(seg+"/", 15), "/"),
		strings.Repeat(seg+"/", 15) + "a",
		strings.TrimSuffix(strings.Repeat("a/", bucket.MaxUnlimitedSubBucketDepth), "/"),
		strings.Repeat("a/", bucket.MaxUnlimitedSubBucketDepth) + "a",
	}
	for _, path := range paths {
		for _, bucketName := range []string{"b", strings.Repeat("b", 63)} {
			entry := bucketName + "/" + path
			_, err := delivery.ParseScopeEntry(entry)
			want := bucket.ValidateDeepSubBucketPath(path) == nil && len(entry) <= delivery.MaxScopeEntryBytes
			if (err == nil) != want {
				t.Errorf("%q: ParseScopeEntry = %v, the rule of sub-buckets says valid: %v", entry, err, want)
			}
		}
	}
}

// TestValidateTakesSubBucketScope: from entry schema 18 (ADR-0056 item 9) a
// webhook or NATS target may list sub-buckets beside names and patterns; a
// target of kind s3 may not, for the replicator asks Admits alone; an entry
// with a slash that names no sub-bucket, one there twice, and a list of
// more than MaxTargetBucketsBytes are refused.
func TestValidateTakesSubBucketScope(t *testing.T) {
	t.Parallel()
	deep := "photos/" + strings.Repeat(strings.Repeat("a", 63)+"/", 14) + strings.Repeat("b", 63)
	many := func(n int, entry func(i int) string) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = entry(i)
		}
		return out
	}
	long := func(i int) string {
		return fmt.Sprintf("b%02d/%s", i%100, strings.Repeat("x", 59)+fmt.Sprintf("%04d", i))
	}
	tests := []struct {
		name    string
		target  delivery.Target
		buckets []string
		ok      bool
	}{
		{"a webhook of a sub-bucket", webhook(), []string{"photos/2026"}, true},
		{"a NATS target of a sub-bucket", natsTarget(), []string{"photos/2026/june"}, true},
		{"names, patterns and sub-buckets", webhook(), []string{"logs", "img-*", "photos/2026", "photos/2025"}, true},
		{"the bucket and a sub-bucket of it", webhook(), []string{"photos", "photos/2026"}, true},
		{"the deepest path", webhook(), []string{deep}, true},
		{"a thousand short sub-buckets", webhook(), many(delivery.MaxTargetBuckets, func(i int) string { return fmt.Sprintf("b/s%d", i) }), true},
		{"another deployment and a sub-bucket", site(), []string{"photos/2026"}, false},
		{"another deployment and an entry with a slash that names nothing", site(), []string{"photos/"}, false},
		{"a pattern in the bucket of a sub-bucket", webhook(), []string{"pho*/2026"}, false},
		{"a pattern in the path", webhook(), []string{"photos/20*"}, false},
		{"a trailing slash", webhook(), []string{"photos/2026/"}, false},
		{"an empty segment", webhook(), []string{"photos//2026"}, false},
		{"no bucket", webhook(), []string{"/2026"}, false},
		{"a capital in the path", webhook(), []string{"photos/June"}, false},
		{"a path too deep", webhook(), []string{deep + "/c"}, false},
		{"a sub-bucket there twice", webhook(), []string{"photos/2026", "photos/2026"}, false},
		{"a list of more than 64 KiB", webhook(), many(delivery.MaxTargetBuckets, long), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			target := tt.target
			target.Buckets = tt.buckets
			err := target.Validate()
			if tt.ok && err != nil || !tt.ok && !errors.Is(err, domain.ErrInvalidArgument) {
				t.Fatalf("Validate = %v, want ok %v", err, tt.ok)
			}
			if err != nil && strings.Contains(err.Error(), "2026") {
				t.Errorf("the refusal repeats the entry: %v", err)
			}
		})
	}
	if total := len(strings.Join(many(delivery.MaxTargetBuckets, long), "")); total <= delivery.MaxTargetBucketsBytes {
		t.Fatalf("the long list is %d bytes: no test of the bound", total)
	}
	// A thousand names or patterns of the longest are within the bound: no
	// list that was kept before schema 18 is refused by it.
	whole := webhook()
	whole.Buckets = many(delivery.MaxTargetBuckets, func(i int) string { return fmt.Sprintf("%04d", i) + strings.Repeat("a", 59) })
	if err := whole.Validate(); err != nil {
		t.Errorf("a thousand names of 63 bytes = %v", err)
	}
	scoped := webhook()
	scoped.Buckets = []string{"photos/2026"}
	if !scoped.HasSubBucketScope() {
		t.Error("HasSubBucketScope = false")
	}
	if webhook().HasSubBucketScope() || (delivery.Target{}).HasSubBucketScope() {
		t.Error("a target of whole buckets is said to be scoped to sub-buckets")
	}
	// An entry with a slash that names nothing counts, so that whoever asks
	// fails closed.
	if !(delivery.Target{Buckets: []string{"photos", "a/"}}).HasSubBucketScope() {
		t.Error("an invalid entry with a slash is not counted")
	}
}

func TestTargetAdmitsKey(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		buckets []string
		bucket  string
		key     string
		admits  bool // Admits(bucket)
		want    bool // AdmitsKey(bucket, key)
	}{
		{"none", nil, "photos", "a", false, false},
		{"a name", []string{"photos"}, "photos", "anything/at/all", true, true},
		{"a pattern", []string{"logs-*"}, "logs-1", "k", true, true},
		{"another bucket", []string{"photos"}, "logs", "k", false, false},
		{"a key of the sub-bucket", []string{"photos/2026"}, "photos", "2026/a.jpg", true, true},
		{"a key of a sub-bucket within it", []string{"photos/2026"}, "photos", "2026/raw/a.jpg", true, true},
		{"the sub-bucket's name as a key", []string{"photos/2026"}, "photos", "2026", true, false},
		{"a neighbour that begins alike", []string{"photos/2026"}, "photos", "2026-old/a.jpg", true, false},
		{"another sub-bucket", []string{"photos/2026"}, "photos", "2025/a.jpg", true, false},
		{"a key outside", []string{"photos/2026"}, "photos", "a.jpg", true, false},
		{"the path in another bucket", []string{"photos/2026"}, "other", "2026/a.jpg", false, false},
		{"a nested entry", []string{"photos/2026/raw"}, "photos", "2026/raw/a", true, true},
		{"above a nested entry", []string{"photos/2026/raw"}, "photos", "2026/a", true, false},
		{"two entries", []string{"photos/a", "photos/b"}, "photos", "b/k", true, true},
		{"a whole bucket and a sub-bucket", []string{"logs-*", "photos/a"}, "logs-x", "z", true, true},
		{"a pattern does not reach a path", []string{"photo*/2026"}, "photos", "2026/a", false, false},
		{"a star path admits nothing", []string{"photos/*"}, "photos", "*/a", false, false},
		{"an invalid entry admits nothing", []string{"photos/A"}, "photos", "A/k", false, false},
		{"an entry with no path admits nothing", []string{"photos/"}, "photos", "/k", false, false},
		{"an entry is no pattern", []string{"photos/2026"}, "photos/2026", "k", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			target := delivery.Target{Buckets: tt.buckets}
			if got := target.Admits(tt.bucket); got != tt.admits {
				t.Errorf("Admits(%q) = %v, want %v", tt.bucket, got, tt.admits)
			}
			if got := target.AdmitsKey(tt.bucket, tt.key); got != tt.want {
				t.Errorf("AdmitsKey(%q, %q) = %v, want %v", tt.bucket, tt.key, got, tt.want)
			}
		})
	}
}

// FuzzScopeEntry: an entry with a slash is valid exactly when the rule of
// sub-buckets says so, reads back as it was written, and admits the keys
// below its path in its bucket.
func FuzzScopeEntry(f *testing.F) {
	for _, seed := range []string{"photos/2026", "photos", "a*/b", "b/a-b/c", "b//c", "b/-a", "/", "", "b/a/", strings.Repeat("b", 63) + "/a"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, entry string) {
		got, err := delivery.ParseScopeEntry(entry)
		if !strings.Contains(entry, "/") {
			if err == nil && (got.Sub || got.Bucket != entry || got.Path != "") {
				t.Fatalf("an entry without a slash read as %+v", got)
			}
			return
		}
		bucketName, path, ok := scopeRule(entry)
		if (err == nil) != ok {
			t.Fatalf("%q: ParseScopeEntry = %v, the rule says valid: %v", entry, err, ok)
		}
		target := delivery.Target{Buckets: []string{entry}}
		if !target.HasSubBucketScope() {
			t.Fatal("an entry with a slash is not counted as a scope")
		}
		if err != nil {
			if target.Admits(bucketName) || target.AdmitsKey(bucketName, path+"/k") {
				t.Fatalf("%q is refused and admits", entry)
			}
			return
		}
		if got.String() != entry || got.Bucket != bucketName || got.Path != path || !got.Sub || strings.Contains(entry, "*") {
			t.Fatalf("%q read as %+v", entry, got)
		}
		if !target.Admits(bucketName) || !target.AdmitsKey(bucketName, got.Prefix()+"k") || target.AdmitsKey(bucketName, path) {
			t.Fatalf("%q does not admit what it names, or admits its own name as a key", entry)
		}
	})
}

// FuzzAdmitsKey checks AdmitsKey and Admits against the rule stated in the
// slow way: AdmitsKey implies Admits; an entry of a sub-bucket never admits a
// key outside its path nor another bucket; without one AdmitsKey is the
// Admits of before; a star never reaches a sub-bucket.
func FuzzAdmitsKey(f *testing.F) {
	f.Add("photos/2026,logs-*", "photos", "2026/a")
	f.Add("photos/2026", "photos", "2026-x/a")
	f.Add("p*/a", "photos", "a/b")
	f.Add("*", "", "")
	f.Add("b/a/b,b/a", "b", "a/b/c")
	f.Fuzz(func(t *testing.T, list, bucketName, key string) {
		if len(list) > 256 || len(bucketName) > 64 || len(key) > 256 || strings.Count(list, "*") > 6 {
			return
		}
		entries := strings.Split(list, ",")
		target := delivery.Target{Buckets: entries}
		admits, admitsKey := target.Admits(bucketName), target.AdmitsKey(bucketName, key)
		if admitsKey && !admits {
			t.Fatalf("%q admits the key %q but not the bucket %q", entries, key, bucketName)
		}
		wantAdmits, wantKey := false, false
		for _, entry := range entries {
			if !strings.Contains(entry, "/") {
				match := slowGlob(entry, bucketName)
				wantAdmits, wantKey = wantAdmits || match, wantKey || match
				continue
			}
			one := delivery.Target{Buckets: []string{entry}}
			b, path, ok := scopeRule(entry)
			if strings.Contains(entry, "*") && (ok || one.Admits(bucketName) || one.AdmitsKey(bucketName, key)) {
				t.Fatalf("a star reaches a sub-bucket: %q", entry)
			}
			if one.AdmitsKey(bucketName, key) && (!ok || b != bucketName || !strings.HasPrefix(key, path+"/")) {
				t.Fatalf("%q admits %q in %q", entry, key, bucketName)
			}
			wantAdmits = wantAdmits || (ok && b == bucketName)
			wantKey = wantKey || (ok && b == bucketName && strings.HasPrefix(key, path+"/"))
		}
		if admits != wantAdmits || admitsKey != wantKey {
			t.Fatalf("%q, %q, %q: Admits = %v (want %v), AdmitsKey = %v (want %v)", entries, bucketName, key, admits, wantAdmits, admitsKey, wantKey)
		}
		if !target.HasSubBucketScope() && admitsKey != admits {
			t.Fatalf("without a sub-bucket, AdmitsKey = %v and Admits = %v", admitsKey, admits)
		}
	})
}
