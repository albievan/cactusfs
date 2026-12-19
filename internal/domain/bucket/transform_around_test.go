package bucket_test

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/quick"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/object"
)

// A target prefix and a target suffix (PLAN Goal AQ): sub-buckets around
// the item, "[p/][q/]<item>[/s]/<uuid>[.<ext>]", in a document of version 3.

// around returns Albie's rule into target sub-bucket p with prefix q and
// suffix s.
func around(p, q, s string) bucket.TransformRule {
	return bucket.TransformRule{
		ID: ruleID, Enabled: true, Pattern: albie, TargetBucket: "citydeep",
		TargetSubBucket: p, TargetPrefix: q, TargetSuffix: s,
	}
}

// sampleAround returns transformations whose rule has a target prefix and a
// target suffix: a document of version 3.
func sampleAround(p, q, s string) bucket.Transformations {
	out := sample()
	out.Version = bucket.TransformationsVersion3
	out.Rules = []bucket.TransformRule{around(p, q, s)}
	return out
}

// pathOfBytes returns a valid sub-bucket path of exactly n bytes (n >= 1):
// segments of at most 63 bytes, none empty.
func pathOfBytes(n int) string {
	var b strings.Builder
	for rest := n; rest > 0; {
		if b.Len() > 0 {
			b.WriteByte('/')
			rest--
		}
		segment := min(63, rest)
		if rest-segment == 1 {
			// A slash alone would be left: room for a slash and a byte.
			segment--
		}
		b.WriteString(strings.Repeat("s", segment))
		rest -= segment
	}
	return b.String()
}

func TestTargetKeyAroundTheItem(t *testing.T) {
	t.Parallel()
	const item, ext, source, key, data = "023123", "jpg", "uploads", "0231231.jpg", "v1"
	plainKey := around("", "", "").TargetKey(item, ext, source, key, data)
	uuid := strings.TrimPrefix(plainKey, item+"/")
	tests := []struct {
		name   string
		rule   bucket.TransformRule
		path   string
		levels []string
	}{
		{"none", around("", "", ""), "023123", []string{"023123"}},
		{"a target sub-bucket alone", around("inventory", "", ""), "inventory/023123", []string{"inventory/023123"}},
		{
			"Albie's example", around("inventory", "north", "photos/raw"), "inventory/north/023123/photos/raw",
			[]string{"inventory/north", "inventory/north/023123", "inventory/north/023123/photos", "inventory/north/023123/photos/raw"},
		},
		{"a prefix alone", around("", "north/aisle-2", ""), "north/aisle-2/023123", []string{"north", "north/aisle-2", "north/aisle-2/023123"}},
		{"a suffix alone", around("", "", "photos"), "023123/photos", []string{"023123", "023123/photos"}},
		{"a nested target and a prefix", around("a/b", "c", ""), "a/b/c/023123", []string{"a/b/c", "a/b/c/023123"}},
		{"a nested target and a suffix", around("a/b", "", "d/e"), "a/b/023123/d/e", []string{"a/b/023123", "a/b/023123/d", "a/b/023123/d/e"}},
	}
	for _, tt := range tests {
		if got := tt.rule.TargetSubBucketPath(item); got != tt.path {
			t.Errorf("%s: TargetSubBucketPath = %q, want %q", tt.name, got, tt.path)
		}
		if got := tt.rule.TargetSubBuckets(item); !slices.Equal(got, tt.levels) {
			t.Errorf("%s: TargetSubBuckets = %q, want %q", tt.name, got, tt.levels)
		}
		// The paths are a prefix of the key only: the UUID is the rule's,
		// with them or without them.
		if got, want := tt.rule.TargetKey(item, ext, source, key, data), tt.path+"/"+uuid; got != want {
			t.Errorf("%s: TargetKey = %q, want %q", tt.name, got, want)
		}
		if got, want := tt.rule.TargetKey(item, "", source, key, data), tt.path+"/"+strings.TrimSuffix(uuid, ".jpg"); got != want {
			t.Errorf("%s: TargetKey without an extension = %q, want %q", tt.name, got, want)
		}
		if err := tt.rule.Validate(); err != nil {
			t.Errorf("%s: Validate = %v", tt.name, err)
		}
		chain := bucket.SubBucketChain(tt.rule.TargetKey(item, ext, source, key, data))
		if !slices.Equal(chain[len(chain)-len(tt.levels):], tt.levels) {
			t.Errorf("%s: the chain of the copy is %q", tt.name, chain)
		}
	}
}

// TestEmptyPrefixAndSuffixChangeNothing: a rule with neither gives the key,
// the path and the document of a rule of before, byte for byte, for any
// target sub-bucket, item and write.
func TestEmptyPrefixAndSuffixChangeNothing(t *testing.T) {
	t.Parallel()
	property := func(depth uint8, item [6]byte, sourceBucket, key, dataID string) bool {
		digits := make([]byte, len(item))
		for i, c := range item {
			digits[i] = '0' + c%10
		}
		var target string
		if n := int(depth) % bucket.MaxSubBucketDepth; n > 0 {
			target = strings.TrimSuffix(strings.Repeat("cat/", n), "/")
		}
		before := bucket.TransformRule{ID: ruleID, Pattern: albie, TargetBucket: "items", TargetSubBucket: target}
		with := before
		with.TargetPrefix, with.TargetSuffix = "", ""
		name := string(digits)
		want := name
		if target != "" {
			want = target + "/" + name
		}
		return with.TargetSubBucketPath(name) == want &&
			with.TargetKey(name, "jpg", sourceBucket, key, dataID) == before.TargetKey(name, "jpg", sourceBucket, key, dataID) &&
			slices.Equal(with.TargetSubBuckets(name), []string{want})
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 300}); err != nil {
		t.Error(err)
	}
	// The documents of versions 1 and 2 keep their bytes and their version.
	for name, doc := range map[string]bucket.Transformations{"version 1": sample(), "version 2": sampleInto("catalogue/2026")} {
		document, err := doc.Document()
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(document, []byte("target_prefix")) || bytes.Contains(document, []byte("target_suffix")) || doc.DocumentVersion() == bucket.TransformationsVersion3 {
			t.Errorf("%s: %s", name, document)
		}
	}
}

func TestTargetPrefixAndSuffixValidate(t *testing.T) {
	t.Parallel()
	// The longest prefix a rule of Albie's pattern (an item of 6) can have
	// under no target sub-bucket: 959 - 7 bytes.
	longest := pathOfBytes(bucket.MaxSubBucketPathBytes - 7)
	// The deepest target sub-bucket: 14 segments of 63 bytes, 895 bytes.
	deepestTarget := strings.TrimSuffix(strings.Repeat(strings.Repeat("t", 63)+"/", bucket.MaxSubBucketDepth-1), "/")
	tests := []struct {
		name string
		rule bucket.TransformRule
		ok   bool
	}{
		{"a prefix", around("", "north", ""), true},
		{"a suffix", around("", "", "photos"), true},
		{"both, under a target", around("inventory", "north", "photos"), true},
		{"paths of many levels", around("a/b", "c/d/e", "f/g/h"), true},
		{"deeper than 15 levels in all", around(levels(14), levels(10), levels(10)), true},
		{"the longest prefix", around("", longest, ""), true},
		{"the longest suffix", around("", "", longest), true},
		{"split between the two", around("", longest[:63], longest[64:]), true},
		{"a prefix one byte too long", around("", pathOfBytes(bucket.MaxSubBucketPathBytes-6), ""), false},
		{"a suffix one byte too long", around("", "", pathOfBytes(bucket.MaxSubBucketPathBytes-6)), false},
		{"the deepest target and the longest prefix left", around(deepestTarget, strings.Repeat("p", 56), ""), true},
		{"a target and a prefix too long together", around(deepestTarget, strings.Repeat("p", 57), ""), false},
		{"an empty segment in a prefix", around("", "a//b", ""), false},
		{"a prefix that begins with a slash", around("", "/a", ""), false},
		{"a prefix that ends with a slash", around("", "a/", ""), false},
		{"a suffix that is a slash", around("", "", "/"), false},
		{"a prefix of a dot", around("", ".", ""), false},
		{"a prefix that climbs", around("", "..", ""), false},
		{"a suffix in capitals", around("", "", "Photos"), false},
		{"a suffix with a space", around("", "", "a b"), false},
		{"a prefix with a hyphen at the end", around("", "a-", ""), false},
		{"a segment of 64 bytes", around("", strings.Repeat("a", 64), ""), false},
		{"a suffix not of UTF-8", around("", "", "\xff"), false},
		{"a prefix with a control character", around("", "a\nb", ""), false},
	}
	for _, tt := range tests {
		err := tt.rule.Validate()
		if (err == nil) != tt.ok || (err != nil && !errors.Is(err, domain.ErrInvalidArgument)) {
			t.Errorf("%s: Validate = %v, want ok %v", tt.name, err, tt.ok)
		}
		if err == nil {
			key := tt.rule.TargetKey(strings.Repeat("0", albie.ItemLength), strings.Repeat("e", bucket.MaxExtensionLength), "uploads", "k", "d")
			if len(key) > 1024 || object.ValidateKey(key) != nil {
				t.Errorf("%s: the key of a valid rule is %d bytes: %v", tt.name, len(key), object.ValidateKey(key))
			}
		}
	}
	// The bound follows the item's length, which the pattern fixes.
	wide := around("", pathOfBytes(bucket.MaxSubBucketPathBytes-7), "")
	wide.Pattern.ItemLength = 7
	if err := wide.Validate(); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("a prefix that leaves no room for a longer item = %v", err)
	}
}

// levels is a path of n one-byte segments.
func levels(n int) string { return strings.TrimSuffix(strings.Repeat("a/", n), "/") }

func TestTransformationsVersion3(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		doc     bucket.Transformations
		version int
		ok      bool
	}{
		{"a prefix, version 3", sampleAround("", "north", ""), bucket.TransformationsVersion3, true},
		{"a suffix, version 3", sampleAround("", "", "photos"), bucket.TransformationsVersion3, true},
		{"all three, version 3", sampleAround("inventory", "north", "photos"), bucket.TransformationsVersion3, true},
		{"a prefix, version 2", func() bucket.Transformations {
			d := sampleAround("inventory", "north", "")
			d.Version = bucket.TransformationsVersion2
			return d
		}(), bucket.TransformationsVersion3, false},
		{"a suffix, version 1", func() bucket.Transformations {
			d := sampleAround("", "", "photos")
			d.Version = bucket.TransformationsVersion
			return d
		}(), bucket.TransformationsVersion3, false},
		{"version 3 without either", func() bucket.Transformations {
			d := sampleInto("catalogue")
			d.Version = bucket.TransformationsVersion3
			return d
		}(), bucket.TransformationsVersion2, false},
		{"one rule of two with a suffix", func() bucket.Transformations {
			d := sampleInto("catalogue")
			other := around("", "", "photos")
			other.ID = strings.Repeat("e", 32)
			d.Rules = append(d.Rules, other)
			d.Version = bucket.TransformationsVersion3
			return d
		}(), bucket.TransformationsVersion3, true},
		{"the rule with a suffix first", func() bucket.Transformations {
			d := sampleAround("", "", "photos")
			other := around("catalogue", "", "")
			other.ID = strings.Repeat("e", 32)
			d.Rules = append(d.Rules, other)
			return d
		}(), bucket.TransformationsVersion3, true},
	}
	for _, tt := range tests {
		if got := tt.doc.DocumentVersion(); got != tt.version {
			t.Errorf("%s: DocumentVersion = %d, want %d", tt.name, got, tt.version)
		}
		document, err := tt.doc.Document()
		if (err == nil) != tt.ok {
			t.Errorf("%s: Document = %v, want ok %v", tt.name, err, tt.ok)
		}
		if err != nil {
			if !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("%s: %v does not wrap %v", tt.name, err, domain.ErrInvalidArgument)
			}
			continue
		}
		if !bytes.HasPrefix(document, fmt.Appendf(nil, `{"version":%d,`, tt.version)) {
			t.Errorf("%s: the document is %s", tt.name, document)
		}
		got, err := bucket.ParseTransformations(document)
		if err != nil || got.Version != tt.version || !slices.Equal(got.Rules, tt.doc.Rules) {
			t.Errorf("%s: read back as %+v, %v", tt.name, got, err)
		}
		if version, err := bucket.TransformationsDocumentVersion(document); err != nil || version != tt.version {
			t.Errorf("%s: TransformationsDocumentVersion = %d, %v", tt.name, version, err)
		}
	}
	// The fields as they are stored, after the target sub-bucket.
	document, err := sampleAround("inventory", "north", "photos/raw").Document()
	if err != nil {
		t.Fatal(err)
	}
	if want := `"target_bucket":"citydeep","target_sub_bucket":"inventory","target_prefix":"north","target_suffix":"photos/raw"}]}`; !bytes.HasSuffix(document, []byte(want)) {
		t.Errorf("the document is %s", document)
	}
	// A stored document of version 3 whose prefix is empty is not in its
	// canonical form, and one of version 2 with a prefix is refused.
	for name, text := range map[string]string{
		"version 2 with a prefix": strings.Replace(string(document), `"version":3`, `"version":2`, 1),
		"a prefix of a slash":     strings.Replace(string(document), `"target_prefix":"north"`, `"target_prefix":"/"`, 1),
		"a suffix too deep":       strings.Replace(string(document), `"target_suffix":"photos/raw"`, `"target_suffix":"`+pathOfBytes(bucket.MaxSubBucketPathBytes)+`"`, 1),
	} {
		if _, err := bucket.ParseTransformations([]byte(text)); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("%s: ParseTransformations = %v", name, err)
		}
	}
	empty := strings.Replace(string(document), `"target_prefix":"north"`, `"target_prefix":""`, 1)
	if parsed, err := bucket.ParseTransformations([]byte(empty)); err == nil {
		if again, err := parsed.Document(); err != nil || string(again) == empty {
			t.Errorf("an empty prefix is written back as it was read: %s, %v", again, err)
		}
	}
}

// TestTheSubBucketsAroundAnItemFormAChain: for any valid target, prefix and
// suffix, the levels a copy needs are each a valid path, each inside the one
// before it, the first inside the target sub-bucket (or the bucket), the
// last the deepest; and the copy's key is a valid key of at most 1024 bytes
// whose chain ends with them.
func TestTheSubBucketsAroundAnItemFormAChain(t *testing.T) {
	t.Parallel()
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	path := func(n uint8, lengths []byte) string {
		var parts []string
		for i := 0; i < int(n)%20 && i < len(lengths); i++ {
			parts = append(parts, strings.Repeat(string(chars[i%len(chars)]), 1+int(lengths[i])%63))
		}
		return strings.Join(parts, "/")
	}
	property := func(shape [3]uint8, lengths [3][20]byte, item [6]byte, key, dataID string) bool {
		digits := make([]byte, len(item))
		for i, c := range item {
			digits[i] = '0' + c%10
		}
		target := path(shape[0]%bucket.MaxSubBucketDepth, lengths[0][:])
		rule := around(target, path(shape[1], lengths[1][:]), path(shape[2], lengths[2][:]))
		// Every segment is valid and the target at most 14 levels: the
		// bytes of the deepest path alone decide.
		err := rule.Validate()
		deepest := rule.TargetSubBucketPath(string(digits))
		if (err == nil) != (len(deepest) <= bucket.MaxSubBucketPathBytes) {
			return false
		}
		if err != nil {
			return errors.Is(err, domain.ErrInvalidArgument)
		}
		chain := rule.TargetSubBuckets(string(digits))
		if chain[len(chain)-1] != deepest || bucket.Parent(chain[0]) != target {
			return false
		}
		for i, level := range chain {
			if bucket.ValidateDeepSubBucketPath(level) != nil || i > 0 && bucket.Parent(level) != chain[i-1] {
				return false
			}
		}
		got := rule.TargetKey(string(digits), strings.Repeat("e", bucket.MaxExtensionLength), "uploads", key, dataID)
		keyChain := bucket.SubBucketChain(got)
		return len(got) <= 1024 && object.ValidateKey(got) == nil && slices.Equal(keyChain[len(keyChain)-len(chain):], chain)
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 500}); err != nil {
		t.Error(err)
	}
}

// FuzzTargetPrefixAndSuffix: whatever a prefix and a suffix are, a rule is
// either refused with domain.ErrInvalidArgument or makes a chain of valid
// sub-buckets and a valid key of at most 1024 bytes, and its document is
// of version 3, read back and written alike.
func FuzzTargetPrefixAndSuffix(f *testing.F) {
	for _, seed := range [][3]string{
		{"", "", ""},
		{"inventory", "north", "photos/raw"},
		{"", "a//b", ""},
		{"", "", "/"},
		{"a", "..", "."},
		{"", pathOfBytes(bucket.MaxSubBucketPathBytes - 7), ""},
		{"", "", pathOfBytes(bucket.MaxSubBucketPathBytes - 6)},
		{"", "A", ""},
		{"", "a-", "-a"},
		{"", "\xff", "\x00"},
	} {
		f.Add(seed[0], seed[1], seed[2])
	}
	f.Fuzz(func(t *testing.T, target, prefix, suffix string) {
		rule := around(target, prefix, suffix)
		if err := rule.Validate(); err != nil {
			if !errors.Is(err, domain.ErrInvalidArgument) {
				t.Fatalf("Validate: an untyped error %v", err)
			}
			return
		}
		chain := rule.TargetSubBuckets("023123")
		for i, level := range chain {
			if err := bucket.ValidateDeepSubBucketPath(level); err != nil || i > 0 && bucket.Parent(level) != chain[i-1] {
				t.Fatalf("level %d of %q: %v", i, chain, err)
			}
		}
		if bucket.Parent(chain[0]) != target {
			t.Fatalf("the first level %q is not inside %q", chain[0], target)
		}
		key := rule.TargetKey("023123", strings.Repeat("e", bucket.MaxExtensionLength), "uploads", "0231231.jpg", "d")
		if len(key) > 1024 || object.ValidateKey(key) != nil {
			t.Fatalf("the key %q of %d bytes: %v", key, len(key), object.ValidateKey(key))
		}
		doc := sampleAround(target, prefix, suffix)
		doc.Version = doc.DocumentVersion()
		document, err := doc.Document()
		if err != nil {
			t.Fatalf("Document: %v", err)
		}
		back, err := bucket.ParseTransformations(document)
		if err != nil || !slices.Equal(back.Rules, doc.Rules) {
			t.Fatalf("read back as %+v, %v", back, err)
		}
		if (prefix != "" || suffix != "") != (back.Version == bucket.TransformationsVersion3) {
			t.Fatalf("version %d for prefix %q and suffix %q", back.Version, prefix, suffix)
		}
	})
}
