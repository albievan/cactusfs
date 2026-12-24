package bucket_test

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/iotest"
	"testing/quick"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/object"
)

// albie is the pattern of Albie's example: an item of six digits, a
// sequence of one, and an extension.
var albie = bucket.NamePattern{ItemLength: 6, ItemClass: bucket.ItemDigits, SequenceLength: 1, Extension: bucket.ExtensionRequired}

const ruleID = "0123456789abcdef0123456789abcdef"

func TestNamePatternMatch(t *testing.T) {
	t.Parallel()
	alnum := bucket.NamePattern{ItemLength: 3, ItemClass: bucket.ItemAlnum, SequenceLength: 2, Extension: bucket.ExtensionOptional}
	none := bucket.NamePattern{ItemLength: 4, ItemClass: bucket.ItemDigits, Extension: bucket.ExtensionNone}
	tests := []struct {
		name           string
		pattern        bucket.NamePattern
		file           string
		item, seq, ext string
		ok             bool
	}{
		{"Albie's example", albie, "0231231.jpg", "023123", "1", "jpg", true},
		{"the extension as it was written", albie, "0231239.JPEG", "023123", "9", "JPEG", true},
		{"no extension where one is required", albie, "0231231", "", "", "", false},
		{"a short stem", albie, "023123.jpg", "", "", "", false},
		{"a long stem", albie, "02312311.jpg", "", "", "", false},
		{"a letter in a digit item", albie, "02312a1.jpg", "", "", "", false},
		{"a letter in the sequence", albie, "023123x.jpg", "", "", "", false},
		{"two extensions", albie, "0231231.tar.gz", "", "", "", false},
		{"an empty extension", albie, "0231231.", "", "", "", false},
		{"an extension too long", albie, "0231231." + strings.Repeat("x", 17), "", "", "", false},
		{"the longest extension", albie, "0231231." + strings.Repeat("x", 16), "023123", "1", strings.Repeat("x", 16), true},
		{"an extension of another character", albie, "0231231.j_g", "", "", "", false},
		{"an extension not of ASCII", albie, "0231231.jpé", "", "", "", false},
		{"nothing", albie, "", "", "", "", false},
		{"only an extension", albie, ".jpg", "", "", "", false},
		{"letters lower-cased", alnum, "AbC12.png", "abc", "12", "png", true},
		{"no extension where it is optional", alnum, "x9z01", "x9z", "01", "", true},
		{"a hyphen in an alnum item", alnum, "a-c12", "", "", "", false},
		{"a multi-byte character", alnum, "aé12", "", "", "", false},
		{"no sequence, no dot", none, "1234", "1234", "", "", true},
		{"a dot where none may be", none, "1234.txt", "", "", "", false},
		{"a pattern that is not valid matches nothing", bucket.NamePattern{ItemLength: 0, ItemClass: bucket.ItemDigits, Extension: bucket.ExtensionNone}, "", "", "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			item, seq, ext, ok := tt.pattern.Match(tt.file)
			if item != tt.item || seq != tt.seq || ext != tt.ext || ok != tt.ok {
				t.Errorf("Match(%q) = %q, %q, %q, %v; want %q, %q, %q, %v", tt.file, item, seq, ext, ok, tt.item, tt.seq, tt.ext, tt.ok)
			}
		})
	}
}

func TestNamePatternValidate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		pattern bucket.NamePattern
		ok      bool
	}{
		{"Albie's example", albie, true},
		{"the shortest item", bucket.NamePattern{ItemLength: 1, ItemClass: bucket.ItemAlnum, Extension: bucket.ExtensionNone}, true},
		{"the longest item and sequence", bucket.NamePattern{ItemLength: 63, ItemClass: bucket.ItemDigits, SequenceLength: 9, Extension: bucket.ExtensionOptional}, true},
		{"no item", bucket.NamePattern{ItemLength: 0, ItemClass: bucket.ItemDigits, Extension: bucket.ExtensionNone}, false},
		{"an item too long", bucket.NamePattern{ItemLength: 64, ItemClass: bucket.ItemDigits, Extension: bucket.ExtensionNone}, false},
		{"no class", bucket.NamePattern{ItemLength: 1, Extension: bucket.ExtensionNone}, false},
		{"a class there is not", bucket.NamePattern{ItemLength: 1, ItemClass: "letters", Extension: bucket.ExtensionNone}, false},
		{"a sequence below nothing", bucket.NamePattern{ItemLength: 1, ItemClass: bucket.ItemDigits, SequenceLength: -1, Extension: bucket.ExtensionNone}, false},
		{"a sequence too long", bucket.NamePattern{ItemLength: 1, ItemClass: bucket.ItemDigits, SequenceLength: 10, Extension: bucket.ExtensionNone}, false},
		{"no extension rule", bucket.NamePattern{ItemLength: 1, ItemClass: bucket.ItemDigits}, false},
	}
	for _, tt := range tests {
		err := tt.pattern.Validate()
		if (err == nil) != tt.ok || (err != nil && !errors.Is(err, domain.ErrInvalidArgument)) {
			t.Errorf("%s: Validate = %v, want ok %v", tt.name, err, tt.ok)
		}
	}
}

func TestFileName(t *testing.T) {
	t.Parallel()
	for key, want := range map[string]string{
		"0231231.jpg": "0231231.jpg", "in/0231231.jpg": "0231231.jpg", "a/b/c.png": "c.png", "dir/": "", "": "",
	} {
		if got := bucket.FileName(key); got != want {
			t.Errorf("FileName(%q) = %q, want %q", key, got, want)
		}
	}
}

func TestTransformRuleMatchKey(t *testing.T) {
	t.Parallel()
	rule := bucket.TransformRule{ID: ruleID, Enabled: true, Prefix: "incoming/", Pattern: albie, TargetBucket: "items"}
	tests := []struct {
		key  string
		item string
		ok   bool
	}{
		{"incoming/0231231.jpg", "023123", true},
		{"incoming/deeper/0231231.jpg", "023123", true},
		{"elsewhere/0231231.jpg", "", false},
		{"incoming/0231231.jpg/", "", false},
		{"incoming/abc.jpg", "", false},
	}
	for _, tt := range tests {
		item, _, _, ok := rule.MatchKey(tt.key)
		if item != tt.item || ok != tt.ok {
			t.Errorf("MatchKey(%q) = %q, %v; want %q, %v", tt.key, item, ok, tt.item, tt.ok)
		}
	}
}

// uuidOf returns the UUID of a target key, and checks its form.
func uuidOf(t *testing.T, key, item, ext string) string {
	t.Helper()
	rest, found := strings.CutPrefix(key, item+"/")
	if !found {
		t.Fatalf("%q is not in the sub-bucket %q", key, item)
	}
	if ext != "" {
		if rest, found = strings.CutSuffix(rest, "."+ext); !found {
			t.Fatalf("%q does not keep the extension %q", key, ext)
		}
	}
	if len(rest) != 36 || rest[8] != '-' || rest[13] != '-' || rest[18] != '-' || rest[23] != '-' {
		t.Fatalf("%q is not a UUID of the form 8-4-4-4-12", rest)
	}
	for i, c := range rest {
		if c != '-' && (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			t.Fatalf("%q has %q at %d: not lower-case hex", rest, c, i)
		}
	}
	if rest[14] != '8' {
		t.Fatalf("%q is not of version 8", rest)
	}
	if !strings.ContainsRune("89ab", rune(rest[19])) {
		t.Fatalf("%q is not of the variant 10", rest)
	}
	return rest
}

func TestTargetKey(t *testing.T) {
	t.Parallel()
	rule := bucket.TransformRule{ID: ruleID, Enabled: true, Pattern: albie, TargetBucket: "items"}
	item, _, ext, ok := rule.MatchKey("0231231.jpg")
	if !ok {
		t.Fatal("Albie's example is not matched")
	}
	key := rule.TargetKey(item, ext, "uploads", "0231231.jpg", "v1")
	id := uuidOf(t, key, "023123", "jpg")
	// The same version under the same rule: the same copy.
	if again := rule.TargetKey(item, ext, "uploads", "0231231.jpg", "v1"); again != key {
		t.Errorf("TargetKey is not stable: %q, then %q", key, again)
	}
	// Anything else: another.
	other := rule
	other.ID = strings.Repeat("f", 32)
	for name, got := range map[string]string{
		"another rule":   other.TargetKey(item, ext, "uploads", "0231231.jpg", "v1"),
		"another write":  rule.TargetKey(item, ext, "uploads", "0231231.jpg", "v2"),
		"another bucket": rule.TargetKey(item, ext, "uploads2", "0231231.jpg", "v1"),
		"another key":    rule.TargetKey(item, ext, "uploads", "0231232.jpg", "v1"),
		"fields run on":  rule.TargetKey(item, ext, "upload", "s0231231.jpg", "v1"),
		"no data ID":     rule.TargetKey(item, ext, "uploads", "0231231.jpg", ""),
	} {
		if uuidOf(t, got, "023123", "jpg") == id {
			t.Errorf("%s has the same UUID %s", name, id)
		}
	}
	if got := rule.TargetKey("023123", "", "uploads", "0231231", "v1"); strings.Contains(got, ".") {
		t.Errorf("a name without an extension was given one: %q", got)
	} else {
		uuidOf(t, got, "023123", "")
	}
}

// TestTargetKeyProperties: for any rule ID, bucket, key and data ID, the
// UUID is stable, of version 8 and variant 10, and differs when the rule ID
// or the data ID does.
func TestTargetKeyProperties(t *testing.T) {
	t.Parallel()
	property := func(idA, idB [16]byte, sourceBucket, key, versionA, versionB string) bool {
		ruleA := bucket.TransformRule{ID: hexOf(idA[:])}
		ruleB := bucket.TransformRule{ID: hexOf(idB[:])}
		a := ruleA.TargetKey("item", "bin", sourceBucket, key, versionA)
		if a != ruleA.TargetKey("item", "bin", sourceBucket, key, versionA) {
			return false
		}
		uuidA := uuidOf(t, a, "item", "bin")
		if idA != idB && uuidA == uuidOf(t, ruleB.TargetKey("item", "bin", sourceBucket, key, versionA), "item", "bin") {
			return false
		}
		if versionA != versionB && uuidA == uuidOf(t, ruleA.TargetKey("item", "bin", sourceBucket, key, versionB), "item", "bin") {
			return false
		}
		return true
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 500}); err != nil {
		t.Error(err)
	}
}

// TestTargetKeyFitsAKey: any valid rule's key, under the deepest target
// sub-bucket with the longest item and extension, is a valid object key of
// at most 1024 bytes, whose chain of sub-buckets ends at the item's
// (ADR-0045): no check is needed when a copy is made.
func TestTargetKeyFitsAKey(t *testing.T) {
	t.Parallel()
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789-"
	property := func(shape [3]uint8, segments [bucket.MaxSubBucketDepth - 1][bucket.MaxItemLength]byte, item [bucket.MaxItemLength]byte, extBytes [bucket.MaxExtensionLength]byte, key, dataID string) bool {
		segment := func(from []byte) string {
			b := make([]byte, len(from))
			for i, c := range from {
				b[i] = chars[int(c)%(len(chars)-1)] // never a hyphen
			}
			return string(b)
		}
		depth := 1 + int(shape[0])%(bucket.MaxSubBucketDepth-1)
		var parts []string
		for i, from := range segments[:depth] {
			parts = append(parts, segment(from[:1+(int(shape[1])+i)%bucket.MaxItemLength]))
		}
		rule := bucket.TransformRule{ID: ruleID, Pattern: albie, TargetBucket: "items", TargetSubBucket: strings.Join(parts, "/")}
		if rule.Validate() != nil {
			return false
		}
		ext := segment(extBytes[:1+int(shape[2])%bucket.MaxExtensionLength])
		name := segment(item[:])
		got := rule.TargetKey(name, ext, "uploads", key, dataID)
		chain := bucket.SubBucketChain(got)
		return len(got) <= 1024 && object.ValidateKey(got) == nil &&
			len(chain) == depth+1 && chain[depth] == rule.TargetSubBucketPath(name)
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 500}); err != nil {
		t.Error(err)
	}
	// The longest there can be: 14 segments of 63, an item of 63, an
	// extension of 16.
	longest := bucket.TransformRule{
		ID: ruleID, Pattern: albie, TargetBucket: "items",
		TargetSubBucket: strings.TrimSuffix(strings.Repeat(strings.Repeat("s", 63)+"/", bucket.MaxSubBucketDepth-1), "/"),
	}
	if err := longest.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := longest.TargetKey(strings.Repeat("i", 63), strings.Repeat("e", 16), "uploads", "k", "d"); len(got) != 1013 {
		t.Errorf("the longest key is %d bytes, want 1013", len(got))
	}
}

func hexOf(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, 2*len(b))
	for _, c := range b {
		out = append(out, digits[c>>4], digits[c&0x0f])
	}
	return string(out)
}

// TestNamesBuiltFromAPatternMatch: a name made of an item, a sequence and an
// extension that fit a pattern is matched, and gives back its parts.
func TestNamesBuiltFromAPatternMatch(t *testing.T) {
	t.Parallel()
	const alnum = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	// The parts are drawn by testing/quick: each byte picks a character.
	property := func(shape [5]uint8, itemBytes [bucket.MaxItemLength]byte, seqBytes [bucket.MaxSequenceLength]byte, extBytes [bucket.MaxExtensionLength]byte) bool {
		p := bucket.NamePattern{
			ItemLength:     1 + int(shape[0])%bucket.MaxItemLength,
			ItemClass:      []bucket.ItemClass{bucket.ItemDigits, bucket.ItemAlnum}[shape[1]%2],
			SequenceLength: int(shape[2]) % (bucket.MaxSequenceLength + 1),
			Extension:      []bucket.ExtensionRule{bucket.ExtensionRequired, bucket.ExtensionOptional, bucket.ExtensionNone}[shape[3]%3],
		}
		classChars := alnum[:10]
		if p.ItemClass == bucket.ItemAlnum {
			classChars = alnum
		}
		pick := func(chars string, from []byte) string {
			b := make([]byte, len(from))
			for i, c := range from {
				b[i] = chars[int(c)%len(chars)]
			}
			return string(b)
		}
		item, seq := pick(classChars, itemBytes[:p.ItemLength]), pick(alnum[:10], seqBytes[:p.SequenceLength])
		ext := ""
		if p.Extension == bucket.ExtensionRequired || (p.Extension == bucket.ExtensionOptional && shape[4]%2 == 0) {
			ext = pick(alnum, extBytes[:1+int(shape[4]/2)%bucket.MaxExtensionLength])
		}
		name := item + seq
		if ext != "" {
			name += "." + ext
		}
		gotItem, gotSeq, gotExt, ok := p.Match(name)
		return ok && gotItem == strings.ToLower(item) && gotSeq == seq && gotExt == ext && bucket.ValidateSubBucketName(gotItem) == nil
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 2000}); err != nil {
		t.Error(err)
	}
}

func FuzzNamePattern(f *testing.F) {
	f.Add(6, "digits", 1, "required", "0231231.jpg")
	f.Add(3, "alnum", 2, "optional", "AbC12")
	f.Add(4, "digits", 0, "none", "1234.txt")
	f.Add(0, "", -1, "", "")
	f.Fuzz(func(t *testing.T, itemLength int, class string, seqLength int, extension, name string) {
		p := bucket.NamePattern{ItemLength: itemLength, ItemClass: bucket.ItemClass(class), SequenceLength: seqLength, Extension: bucket.ExtensionRule(extension)}
		item, seq, ext, ok := p.Match(name)
		if !ok {
			if item != "" || seq != "" || ext != "" {
				t.Fatalf("Match(%q) failed with parts %q, %q, %q", name, item, seq, ext)
			}
			return
		}
		if err := p.Validate(); err != nil {
			t.Fatalf("a pattern that is not valid matched %q: %v", name, err)
		}
		if bucket.ValidateSubBucketName(item) != nil || len(item) != p.ItemLength || len(seq) != p.SequenceLength {
			t.Fatalf("Match(%q) = %q, %q: not the parts of the pattern", name, item, seq)
		}
		// The parts are the name again, but for the case of the item.
		rebuilt := item + seq
		if ext != "" {
			rebuilt += "." + ext
		}
		if !strings.EqualFold(rebuilt, name) || !strings.HasSuffix(name, seq+suffix(ext)) {
			t.Fatalf("Match(%q) = %q, %q, %q", name, item, seq, ext)
		}
	})
}

func suffix(ext string) string {
	if ext == "" {
		return ""
	}
	return "." + ext
}

// sample returns transformations that can be kept.
func sample() bucket.Transformations {
	return bucket.Transformations{
		Version: bucket.TransformationsVersion,
		Owner:   activity.Initiator{User: "alice", UserCreatedAt: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), AccessKeyID: "AKIAALICE", Via: activity.ViaAPIKey},
		SetAt:   time.Date(2026, 12, 14, 10, 30, 0, 0, time.UTC),
		Rules: []bucket.TransformRule{
			{ID: ruleID, Label: "Items by number", Enabled: true, Prefix: "incoming/", Pattern: albie, TargetBucket: "items"},
		},
	}
}

func TestTransformationsValidate(t *testing.T) {
	t.Parallel()
	change := func(edit func(*bucket.Transformations)) bucket.Transformations {
		out := sample()
		out.Rules = append([]bucket.TransformRule(nil), out.Rules...)
		edit(&out)
		return out
	}
	many := func(n int) func(*bucket.Transformations) {
		return func(tr *bucket.Transformations) {
			tr.Rules = nil
			for i := range n {
				id := []byte(ruleID)
				id[0], id[1] = "0123456789abcdef"[i/16], "0123456789abcdef"[i%16]
				tr.Rules = append(tr.Rules, bucket.TransformRule{ID: string(id), Pattern: albie, TargetBucket: "items"})
			}
		}
	}
	tests := []struct {
		name string
		doc  bucket.Transformations
		ok   bool
	}{
		{"a rule", sample(), true},
		{"by the console", change(func(tr *bucket.Transformations) {
			tr.Owner = activity.Initiator{User: "bob", Via: activity.ViaConsole}
		}), true},
		{"by the root key", change(func(tr *bucket.Transformations) {
			tr.Owner = activity.Initiator{AccessKeyID: "ROOT", Via: activity.ViaRoot}
		}), true},
		{"the most rules", change(many(bucket.MaxTransformRules)), true},
		{"a disabled rule is still a rule", change(func(tr *bucket.Transformations) { tr.Rules[0].Enabled = false }), true},
		{"the longest label and prefix", change(func(tr *bucket.Transformations) {
			tr.Rules[0].Label, tr.Rules[0].Prefix = strings.Repeat("l", 128), strings.Repeat("p", 1024)
		}), true},
		{"another version", change(func(tr *bucket.Transformations) { tr.Version = 2 }), false},
		// A target sub-bucket (ADR-0045): version 2, and only then.
		{"into a sub-bucket, version 2", change(func(tr *bucket.Transformations) {
			tr.Version, tr.Rules[0].TargetSubBucket = bucket.TransformationsVersion2, "catalogue/2026"
		}), true},
		{"into the deepest a target can be", change(func(tr *bucket.Transformations) {
			tr.Version, tr.Rules[0].TargetSubBucket = bucket.TransformationsVersion2, strings.TrimSuffix(strings.Repeat("a/", bucket.MaxSubBucketDepth-1), "/")
		}), true},
		{"one rule of two into a sub-bucket", change(func(tr *bucket.Transformations) {
			other := tr.Rules[0]
			other.ID, other.TargetSubBucket = strings.Repeat("e", 32), "c"
			tr.Version, tr.Rules = bucket.TransformationsVersion2, append(tr.Rules, other)
		}), true},
		{"into a sub-bucket, version 1", change(func(tr *bucket.Transformations) { tr.Rules[0].TargetSubBucket = "catalogue" }), false},
		{"version 2 without a sub-bucket", change(func(tr *bucket.Transformations) { tr.Version = bucket.TransformationsVersion2 }), false},
		{"a target as deep as a sub-bucket can be", change(func(tr *bucket.Transformations) {
			tr.Version, tr.Rules[0].TargetSubBucket = bucket.TransformationsVersion2, strings.TrimSuffix(strings.Repeat("a/", bucket.MaxSubBucketDepth), "/")
		}), false},
		{"a target sub-bucket with an empty segment", change(func(tr *bucket.Transformations) {
			tr.Version, tr.Rules[0].TargetSubBucket = bucket.TransformationsVersion2, "a//b"
		}), false},
		{"a target sub-bucket ending in a slash", change(func(tr *bucket.Transformations) {
			tr.Version, tr.Rules[0].TargetSubBucket = bucket.TransformationsVersion2, "a/"
		}), false},
		{"a target sub-bucket in capitals", change(func(tr *bucket.Transformations) {
			tr.Version, tr.Rules[0].TargetSubBucket = bucket.TransformationsVersion2, "Catalogue"
		}), false},
		{"no owner", change(func(tr *bucket.Transformations) { tr.Owner = activity.Initiator{} }), false},
		{"the node itself", change(func(tr *bucket.Transformations) {
			tr.Owner = activity.Initiator{Via: activity.ViaService, Service: "transform"}
		}), false},
		{"a console user with a key", change(func(tr *bucket.Transformations) { tr.Owner.Via = activity.ViaConsole }), false},
		{"an API key of nobody", change(func(tr *bucket.Transformations) { tr.Owner.User = "" }), false},
		{"an API key without its ID", change(func(tr *bucket.Transformations) { tr.Owner.AccessKeyID = "" }), false},
		{"the root key as a user", change(func(tr *bucket.Transformations) { tr.Owner.Via = activity.ViaRoot }), false},
		{"a service named", change(func(tr *bucket.Transformations) { tr.Owner.Service = "x" }), false},
		{"a user name without end", change(func(tr *bucket.Transformations) { tr.Owner.User = strings.Repeat("u", 257) }), false},
		{"no time", change(func(tr *bucket.Transformations) { tr.SetAt = time.Time{} }), false},
		{"no rules", change(func(tr *bucket.Transformations) { tr.Rules = nil }), false},
		{"too many rules", change(many(bucket.MaxTransformRules + 1)), false},
		{"an ID twice", change(func(tr *bucket.Transformations) { tr.Rules = append(tr.Rules, tr.Rules[0]) }), false},
		{"no ID", change(func(tr *bucket.Transformations) { tr.Rules[0].ID = "" }), false},
		{"an ID in upper case", change(func(tr *bucket.Transformations) { tr.Rules[0].ID = strings.ToUpper(ruleID) }), false},
		{"an ID too short", change(func(tr *bucket.Transformations) { tr.Rules[0].ID = ruleID[1:] }), false},
		{"a label too long", change(func(tr *bucket.Transformations) { tr.Rules[0].Label = strings.Repeat("l", 129) }), false},
		{"a label with a control character", change(func(tr *bucket.Transformations) { tr.Rules[0].Label = "a\nb" }), false},
		{"a label not of UTF-8", change(func(tr *bucket.Transformations) { tr.Rules[0].Label = "\xff" }), false},
		{"a prefix too long", change(func(tr *bucket.Transformations) { tr.Rules[0].Prefix = strings.Repeat("p", 1025) }), false},
		{"a prefix not of UTF-8", change(func(tr *bucket.Transformations) { tr.Rules[0].Prefix = "\xff" }), false},
		{"no target", change(func(tr *bucket.Transformations) { tr.Rules[0].TargetBucket = "" }), false},
		{"a target that is no bucket name", change(func(tr *bucket.Transformations) { tr.Rules[0].TargetBucket = "Items" }), false},
		{"a pattern that is not valid", change(func(tr *bucket.Transformations) { tr.Rules[0].Pattern.SequenceLength = 10 }), false},
	}
	for _, tt := range tests {
		err := tt.doc.Validate()
		if (err == nil) != tt.ok || (err != nil && !errors.Is(err, domain.ErrInvalidArgument)) {
			t.Errorf("%s: Validate = %v, want ok %v", tt.name, err, tt.ok)
		}
		if err != nil && strings.Contains(err.Error(), "Items by number") {
			t.Errorf("%s: the error repeats a label: %v", tt.name, err)
		}
	}
}

func TestTransformationsDocument(t *testing.T) {
	t.Parallel()
	doc, err := sample().Document()
	if err != nil {
		t.Fatalf("Document: %v", err)
	}
	got, err := bucket.ParseTransformations(doc)
	if err != nil {
		t.Fatalf("ParseTransformations: %v", err)
	}
	want := sample()
	if got.Version != want.Version || got.Owner != want.Owner || !got.SetAt.Equal(want.SetAt) || len(got.Rules) != 1 || got.Rules[0] != want.Rules[0] {
		t.Errorf("round trip = %+v, want %+v", got, want)
	}
	if rule, ok := got.Rule(ruleID); !ok || rule != want.Rules[0] {
		t.Errorf("Rule(%s) = %+v, %v", ruleID, rule, ok)
	}
	if _, ok := got.Rule(strings.Repeat("0", 32)); ok {
		t.Error("a rule there is not was found")
	}
	if strings.Contains(string(doc), "secret") {
		t.Errorf("the document holds more than names: %s", doc)
	}
	if empty, err := bucket.ParseTransformations(nil); err != nil || len(empty.Rules) != 0 {
		t.Errorf("ParseTransformations(nil) = %+v, %v", empty, err)
	}

	bad := sample()
	bad.Rules = nil
	if _, err := bad.Document(); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("Document of no rules = %v", err)
	}
	// A hundred rules with the longest prefixes do not fit in a document.
	huge := sample()
	huge.Rules = nil
	for i := range bucket.MaxTransformRules {
		id := []byte(ruleID)
		id[0], id[1] = "0123456789abcdef"[i/16], "0123456789abcdef"[i%16]
		huge.Rules = append(huge.Rules, bucket.TransformRule{ID: string(id), Prefix: strings.Repeat("p", 1024), Pattern: albie, TargetBucket: "items"})
	}
	if _, err := huge.Document(); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("Document of %d bytes of prefixes = %v", 100*1024, err)
	}

	for name, tt := range map[string]struct {
		text string
		want error
	}{
		"too long":                          {strings.Repeat(" ", bucket.MaxConfigBytes+1), domain.ErrInvalidArgument},
		"not JSON":                          {"{", domain.ErrInvalidArgument},
		"an unknown field":                  {strings.Replace(string(doc), `"version":1`, `"version":1,"x":1`, 1), domain.ErrInvalidArgument},
		"something follows":                 {string(doc) + "{}", domain.ErrInvalidArgument},
		"version 2 of rules of version 1":   {strings.Replace(string(doc), `"version":1`, `"version":2`, 1), domain.ErrInvalidArgument},
		"version 1 of a target sub-bucket":  {strings.Replace(string(doc), `"target_bucket":"items"`, `"target_bucket":"items","target_sub_bucket":"a"`, 1), domain.ErrInvalidArgument},
		"a version this code does not know": {strings.Replace(string(doc), `"version":1`, `"version":5`, 1), domain.ErrUnsupportedFormat},
		"no rules":                          {`{"version":1,"owner":{"user":"a","via":"console"},"set_at":"2026-12-14T00:00:00Z","rules":[]}`, domain.ErrInvalidArgument},
	} {
		if _, err := bucket.ParseTransformations([]byte(tt.text)); !errors.Is(err, tt.want) {
			t.Errorf("%s: ParseTransformations = %v, want %v", name, err, tt.want)
		}
	}
}

// sampleInto returns transformations whose rule copies into the sub-bucket
// path of its target: a document of version 2 (ADR-0045).
func sampleInto(path string) bucket.Transformations {
	out := sample()
	out.Version = bucket.TransformationsVersion2
	out.Rules = []bucket.TransformRule{out.Rules[0]}
	out.Rules[0].TargetSubBucket = path
	return out
}

// TestTransformationsDocumentVersions: a document is of version 1 while no
// rule has a target sub-bucket - the bytes entry schema 11 stores, without
// the field - and of version 2 when one has; each reads back as it was, and
// its version is told without a caller parsing it.
func TestTransformationsDocumentVersions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		doc     bucket.Transformations
		version int
	}{
		{"into the bucket", sample(), bucket.TransformationsVersion},
		{"into a sub-bucket", sampleInto("catalogue"), bucket.TransformationsVersion2},
		{"into a nested sub-bucket", sampleInto("catalogue/2026/q4"), bucket.TransformationsVersion2},
	}
	for _, tt := range tests {
		if got := tt.doc.DocumentVersion(); got != tt.version {
			t.Errorf("%s: DocumentVersion = %d, want %d", tt.name, got, tt.version)
		}
		document, err := tt.doc.Document()
		if err != nil {
			t.Fatalf("%s: Document: %v", tt.name, err)
		}
		if strings.Contains(string(document), "target_sub_bucket") != (tt.version == bucket.TransformationsVersion2) {
			t.Errorf("%s: the document is %s", tt.name, document)
		}
		if !strings.HasPrefix(string(document), fmt.Sprintf(`{"version":%d,`, tt.version)) {
			t.Errorf("%s: the document does not begin with its version: %s", tt.name, document)
		}
		got, err := bucket.ParseTransformations(document)
		if err != nil || got.Version != tt.version || got.Rules[0] != tt.doc.Rules[0] {
			t.Errorf("%s: read back as %+v, %v", tt.name, got, err)
		}
		if version, err := bucket.TransformationsDocumentVersion(document); err != nil || version != tt.version {
			t.Errorf("%s: TransformationsDocumentVersion = %d, %v; want %d", tt.name, version, err, tt.version)
		}
	}
	// Version 1 is what it was: the document of sample() before ADR-0045.
	const before = `{"version":1,"owner":{"user":"alice","user_created_at":"2026-12-01T09:00:00Z","access_key_id":"AKIAALICE","via":"api-key"},` +
		`"set_at":"2026-12-14T10:30:00Z","rules":[{"id":"` + ruleID + `","label":"Items by number","enabled":true,"prefix":"incoming/",` +
		`"pattern":{"item_length":6,"item_class":"digits","sequence_length":1,"extension":"required"},"target_bucket":"items"}]}`
	if document, err := sample().Document(); err != nil || string(document) != before {
		t.Errorf("a document of version 1 changed:\n%s\nwant\n%s (%v)", document, before, err)
	}
	if version, err := bucket.TransformationsDocumentVersion(nil); err != nil || version != 0 {
		t.Errorf("TransformationsDocumentVersion of none = %d, %v", version, err)
	}
	if _, err := bucket.TransformationsDocumentVersion([]byte(`{"version":5}`)); !errors.Is(err, domain.ErrUnsupportedFormat) {
		t.Errorf("TransformationsDocumentVersion of version 5 = %v", err)
	}
}

// TestTargetKeyUnderASubBucket: with a target sub-bucket the key is under
// it, the item's sub-bucket is nested in it, and the UUID is the one the
// rule makes without it (ADR-0045).
func TestTargetKeyUnderASubBucket(t *testing.T) {
	t.Parallel()
	plain := bucket.TransformRule{ID: ruleID, Enabled: true, Pattern: albie, TargetBucket: "items"}
	into := plain
	into.TargetSubBucket = "catalogue/2026"
	key := into.TargetKey("023123", "jpg", "uploads", "0231231.jpg", "v1")
	rest, found := strings.CutPrefix(key, "catalogue/2026/")
	if !found || rest != plain.TargetKey("023123", "jpg", "uploads", "0231231.jpg", "v1") {
		t.Errorf("TargetKey = %q, want the plain key under catalogue/2026/", key)
	}
	if got := into.TargetSubBucketPath("023123"); got != "catalogue/2026/023123" {
		t.Errorf("TargetSubBucketPath = %q", got)
	}
	if got := plain.TargetSubBucketPath("023123"); got != "023123" {
		t.Errorf("TargetSubBucketPath without a target sub-bucket = %q", got)
	}
	if chain := bucket.SubBucketChain(key); len(chain) != 3 || chain[2] != into.TargetSubBucketPath("023123") {
		t.Errorf("the chain of the copy is %q", chain)
	}
}

func TestNewTransformRuleID(t *testing.T) {
	t.Parallel()
	id, err := bucket.NewTransformRuleID(bytes.NewReader(bytes.Repeat([]byte{0xab}, 16)))
	if err != nil || id != strings.Repeat("ab", 16) {
		t.Errorf("NewTransformRuleID = %q, %v", id, err)
	}
	rule := bucket.TransformRule{ID: id, Pattern: albie, TargetBucket: "items"}
	if err := rule.Validate(); err != nil {
		t.Errorf("a new ID is not valid: %v", err)
	}
	if _, err := bucket.NewTransformRuleID(iotest.ErrReader(errors.New("no entropy"))); err == nil {
		t.Error("an ID was made without entropy")
	}
}

func TestIsTransformOutput(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		meta map[string]string
		want bool
	}{
		"nothing":              {nil, false},
		"other metadata":       {map[string]string{"author": "a", bucket.MetaSourceName: "x"}, false},
		"a copy":               {map[string]string{bucket.MetaTransformRule: ruleID, bucket.MetaSourceVersion: "v", bucket.MetaSequence: "1"}, true},
		"a copy, any case":     {map[string]string{"Cactusfs-Transform-Rule": ruleID}, true},
		"an empty rule is one": {map[string]string{bucket.MetaTransformRule: ""}, true},
	} {
		if got := bucket.IsTransformOutput(tt.meta); got != tt.want {
			t.Errorf("%s: IsTransformOutput = %v, want %v", name, got, tt.want)
		}
	}
}

func FuzzTransformations(f *testing.F) {
	doc, err := sample().Document()
	if err != nil {
		f.Fatal(err)
	}
	f.Add(doc)
	v2, err := sampleInto("catalogue/2026").Document()
	if err != nil {
		f.Fatal(err)
	}
	f.Add(v2)
	f.Add([]byte(strings.Replace(string(v2), `"version":2`, `"version":1`, 1)))
	f.Add([]byte(strings.Replace(string(v2), `"catalogue/2026"`, `"catalogue//2026"`, 1)))
	// Documents of version 4 (PLAN AS.3): a name builder from the folder
	// with a numbered template, and a pattern with nested sub-buckets left
	// out; and the same claiming a lower version.
	folder := sample()
	folder.Rules[0].Pattern = bucket.NamePattern{}
	folder.Rules[0].Name = &bucket.NameBuilder{
		Parts:     []bucket.NamePart{{Rest: true, Class: bucket.CharAny, Role: bucket.RoleIgnore}},
		Extension: bucket.ExtensionOptional, ItemFrom: bucket.ItemFromFolder,
	}
	folder.Rules[0].TargetTemplate, folder.Rules[0].TargetSubBucket = "{item}/{item}_{n:4}.{ext}", "out"
	folder.Version = bucket.TransformationsVersion4
	v4, err := folder.Document()
	if err != nil {
		f.Fatal(err)
	}
	f.Add(v4)
	f.Add([]byte(strings.Replace(string(v4), `"version":4`, `"version":3`, 1)))
	f.Add([]byte(strings.Replace(string(doc), `"version":1`, `"version":4`, 1)))
	f.Add([]byte(strings.Replace(strings.Replace(string(doc), `"version":1`, `"version":4`, 1), `"prefix":"incoming/"`, `"prefix":"incoming/","exclude_nested":true`, 1)))
	f.Add([]byte(`{"version":2}`))
	f.Add([]byte(`{"version":1}`))
	f.Add([]byte(""))
	f.Fuzz(func(t *testing.T, document []byte) {
		parsed, err := bucket.ParseTransformations(document)
		if err != nil {
			if !errors.Is(err, domain.ErrInvalidArgument) && !errors.Is(err, domain.ErrUnsupportedFormat) {
				t.Fatalf("ParseTransformations: an untyped error %v", err)
			}
			return
		}
		if len(document) == 0 {
			return
		}
		// What is read is valid, and is written and read again alike.
		if err := parsed.Validate(); err != nil {
			t.Fatalf("a document read is not valid: %v", err)
		}
		written, err := parsed.Document()
		if err != nil {
			t.Fatalf("Document of what was read: %v", err)
		}
		again, err := bucket.ParseTransformations(written)
		if err != nil {
			t.Fatalf("ParseTransformations of what was written: %v", err)
		}
		rewritten, err := again.Document()
		if err != nil || !bytes.Equal(written, rewritten) {
			t.Fatalf("the document changes as it is read and written: %s, then %s (%v)", written, rewritten, err)
		}
		// Its version is the one its rules make (ADR-0045).
		if version, err := bucket.TransformationsDocumentVersion(document); err != nil || version != parsed.DocumentVersion() {
			t.Fatalf("TransformationsDocumentVersion = %d, %v; the rules make %d", version, err, parsed.DocumentVersion())
		}
	})
}

// FuzzTransformConsumer holds the row's form of a bucket's transformations
// to the names of buckets: every name a bucket can have can be the target
// of a consumer "t:<bucket>".
func FuzzTransformConsumer(f *testing.F) {
	for _, seed := range []string{"photos", "a.b.c", "my-bucket", "ab", "Photos", "192.168.1.1"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, name string) {
		if bucket.ValidateName(name) != nil {
			return
		}
		consumer, err := delivery.ParseConsumer("t:" + name)
		if err != nil || consumer.Kind != delivery.ConsumerTransform || consumer.Target != name {
			t.Fatalf("ParseConsumer(t:%s) = %+v, %v", name, consumer, err)
		}
	})
}

// TestOriginalFilenameTag: the tag of a copy is the file name of its
// source, with what no tag may hold made '_' and cut at 256 characters
// (PLAN Goal AW).
func TestOriginalFilenameTag(t *testing.T) {
	t.Parallel()
	tests := []struct{ key, want string }{
		{"CD26980001.webp", "CD26980001.webp"},
		{"in/box-1/CD26980001.webp", "CD26980001.webp"},
		{"in/IMG (1)#2.jpg", "IMG _1__2.jpg"},
		{"Grüße 写真+a=b:c@d.png", "Grüße 写真+a=b:c@d.png"},
		{"tab\there.jpg", "tab_here.jpg"},
		{"a/" + strings.Repeat("é", 300), strings.Repeat("é", 256)},
		{"folder/", ""},
		// Spaces other than ' ' are kept, as an upload's original_filename
		// keeps them (object.TagValueOf, one rule for both).
		{"in/a\u00a0b\u3000c.txt", "a\u00a0b\u3000c.txt"},
		// A backslash is a character of a key, not a separator.
		{`in\box\x.jpg`, "in_box_x.jpg"},
	}
	for _, tt := range tests {
		got := bucket.OriginalFilenameTag(tt.key)
		// The same name, given as the path of an upload, makes the same
		// tag.
		if name := bucket.FileName(tt.key); name != "" && !strings.Contains(name, `\`) {
			if upload, _ := object.OriginalFilenameTag(name); upload != got {
				t.Errorf("OriginalFilenameTag(%q) = %q, but an upload of that name gets %q", tt.key, got, upload)
			}
		}
		if got != tt.want {
			t.Errorf("OriginalFilenameTag(%q) = %q, want %q", tt.key, got, tt.want)
		}
		if err := object.ValidateTagValue(got); err != nil {
			t.Errorf("OriginalFilenameTag(%q) = %q, not a tag value: %v", tt.key, got, err)
		}
	}
}

// FuzzOriginalFilenameTag: whatever the key, the value is one a tag may hold.
func FuzzOriginalFilenameTag(f *testing.F) {
	for _, seed := range []string{"CD26980001.webp", "a/b (1).jpg", "\x00\xff", strings.Repeat("x", 400)} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, key string) {
		if err := object.ValidateTagValue(bucket.OriginalFilenameTag(key)); err != nil {
			t.Fatalf("OriginalFilenameTag(%q): %v", key, err)
		}
	})
}
