package bucket_test

import (
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
)

// The builders of Albie's needs (PLAN Goal AS): "the last 3 characters are a
// sub-bucket", "the last 3 characters are ignored", "the first 6 characters
// are the item", and an item and a sequence apart by a literal '_'.
var (
	lastThreeASub = bucket.NameBuilder{Parts: []bucket.NamePart{
		{Rest: true, Class: bucket.CharAlnum, Role: bucket.RoleItem},
		{Length: 3, Class: bucket.CharAlnum, Role: bucket.RoleSub},
	}, Extension: bucket.ExtensionRequired}
	lastThreeIgnored = bucket.NameBuilder{Parts: []bucket.NamePart{
		{Rest: true, Class: bucket.CharDigits, Role: bucket.RoleItem},
		{Length: 3, Class: bucket.CharAny, Role: bucket.RoleIgnore},
	}, Extension: bucket.ExtensionOptional, ItemFrom: bucket.ItemFromName}
	// sequenceThenItem is the name of the preset of PLAN Goal AV: the item
	// is the rest, letters and digits, and the last 3 characters are ignored.
	sequenceThenItem = bucket.NameBuilder{Parts: []bucket.NamePart{
		{Rest: true, Class: bucket.CharAlnum, Role: bucket.RoleItem},
		{Length: 3, Class: bucket.CharAny, Role: bucket.RoleIgnore},
	}, Extension: bucket.ExtensionRequired, ItemFrom: bucket.ItemFromName}
	firstSixTheItem = bucket.NameBuilder{Parts: []bucket.NamePart{
		{Length: 6, Class: bucket.CharDigits, Role: bucket.RoleItem},
		{Rest: true, Class: bucket.CharAny, Role: bucket.RoleIgnore},
	}, Extension: bucket.ExtensionRequired}
	itemUnderscoreSeq = bucket.NameBuilder{Parts: []bucket.NamePart{
		{Length: 6, Class: bucket.CharDigits, Role: bucket.RoleItem},
		{Role: bucket.RoleLiteral, Text: "_"},
		{Rest: true, Class: bucket.CharDigits, Role: bucket.RoleSequence},
	}, Extension: bucket.ExtensionRequired}
	fromTheFolder = bucket.NameBuilder{Parts: []bucket.NamePart{
		{Rest: true, Class: bucket.CharAny, Role: bucket.RoleIgnore},
	}, Extension: bucket.ExtensionOptional, ItemFrom: bucket.ItemFromFolder}
)

func TestNameBuilderMatch(t *testing.T) {
	t.Parallel()
	twoSubs := bucket.NameBuilder{Parts: []bucket.NamePart{
		{Length: 2, Class: bucket.CharAlnum, Role: bucket.RoleSub},
		{Role: bucket.RoleLiteral, Text: "-x", Length: 2},
		{Length: 4, Class: bucket.CharDigits, Role: bucket.RoleItem},
		{Length: 3, Class: bucket.CharDigits, Role: bucket.RoleSub},
	}, Extension: bucket.ExtensionNone}
	tests := []struct {
		name    string
		builder bucket.NameBuilder
		file    string
		want    bucket.NameMatch
		ok      bool
	}{
		{
			"the last 3 a sub-bucket", lastThreeASub, "023123ABC.jpg",
			bucket.NameMatch{Item: "023123", Subs: []string{"abc"}, Ext: "jpg", Parts: []string{"023123", "ABC"}},
			true,
		},
		{
			"the last 3 a sub-bucket, the rest one character", lastThreeASub, "Xabc.png",
			bucket.NameMatch{Item: "x", Subs: []string{"abc"}, Ext: "png", Parts: []string{"X", "abc"}},
			true,
		},
		{"nothing left for the rest", lastThreeASub, "abc.jpg", bucket.NameMatch{}, false},
		{"a rest longer than an item", lastThreeASub, strings.Repeat("a", 64) + "abc.jpg", bucket.NameMatch{}, false},
		{
			"the longest item", lastThreeASub, strings.Repeat("a", 63) + "abc.jpg",
			bucket.NameMatch{Item: strings.Repeat("a", 63), Subs: []string{"abc"}, Ext: "jpg", Parts: []string{strings.Repeat("a", 63), "abc"}},
			true,
		},
		{
			"the last 3 ignored", lastThreeIgnored, "023123_v2.jpg",
			bucket.NameMatch{Item: "023123", Ext: "jpg", Parts: []string{"023123", "_v2"}},
			true,
		},
		{
			"the last 3 ignored, any character", lastThreeIgnored, "17é ~",
			bucket.NameMatch{Item: "17", Parts: []string{"17", "é ~"}},
			true,
		},
		{"a control character is not any", lastThreeIgnored, "17a\tb", bucket.NameMatch{}, false},
		{
			"the first 6 the item", firstSixTheItem, "023123 holiday (2).jpg",
			bucket.NameMatch{Item: "023123", Ext: "jpg", Parts: []string{"023123", " holiday (2)"}},
			true,
		},
		{"the first 6, a letter", firstSixTheItem, "02312x rest.jpg", bucket.NameMatch{}, false},
		{"the first 6, nothing after", firstSixTheItem, "023123.jpg", bucket.NameMatch{}, false},
		{
			"a literal '_'", itemUnderscoreSeq, "023123_12.jpg",
			bucket.NameMatch{Item: "023123", Seq: "12", Ext: "jpg", Parts: []string{"023123", "_", "12"}},
			true,
		},
		{"the literal missing", itemUnderscoreSeq, "023123-12.jpg", bucket.NameMatch{}, false},
		{"a sequence longer than its bound", itemUnderscoreSeq, "023123_1234567890.jpg", bucket.NameMatch{}, false},
		{
			"the item from the folder", fromTheFolder, "IMG 0001.JPG",
			bucket.NameMatch{Ext: "JPG", Parts: []string{"IMG 0001"}},
			true,
		},
		{
			"the item from the folder, no extension", fromTheFolder, "notes",
			bucket.NameMatch{Parts: []string{"notes"}},
			true,
		},
		{
			"two sub-buckets and a literal", twoSubs, "AB-x0042007",
			bucket.NameMatch{Item: "0042", Subs: []string{"ab", "007"}, Parts: []string{"AB", "-x", "0042", "007"}},
			true,
		},
		{"a literal matched as it is written", twoSubs, "AB-X0042007", bucket.NameMatch{}, false},
		{"a dot where none may be", twoSubs, "AB-x0042007.txt", bucket.NameMatch{}, false},
		{"too short with no rest", twoSubs, "AB-x004200", bucket.NameMatch{}, false},
		{"no extension where one is required", lastThreeASub, "023123abc", bucket.NameMatch{}, false},
		{"an extension of another character", lastThreeASub, "023123abc.j_g", bucket.NameMatch{}, false},
		{"not UTF-8", lastThreeIgnored, "17\xffab", bucket.NameMatch{}, false},
		{"a builder that is not valid matches nothing", bucket.NameBuilder{Extension: bucket.ExtensionNone}, "", bucket.NameMatch{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := tt.builder.Match(tt.file)
			if ok != tt.ok {
				t.Fatalf("Match(%q) ok = %v, want %v", tt.file, ok, tt.ok)
			}
			if ok && (got.Item != tt.want.Item || got.Seq != tt.want.Seq || got.Ext != tt.want.Ext ||
				!slices.Equal(got.Subs, tt.want.Subs) || !slices.Equal(got.Parts, tt.want.Parts)) {
				t.Errorf("Match(%q) = %+v, want %+v", tt.file, got, tt.want)
			}
		})
	}
}

func TestNameBuilderValidate(t *testing.T) {
	t.Parallel()
	item := bucket.NamePart{Length: 6, Class: bucket.CharDigits, Role: bucket.RoleItem}
	rest := bucket.NamePart{Rest: true, Class: bucket.CharAny, Role: bucket.RoleIgnore}
	with := func(parts ...bucket.NamePart) bucket.NameBuilder {
		return bucket.NameBuilder{Parts: parts, Extension: bucket.ExtensionRequired}
	}
	sub := bucket.NamePart{Length: 1, Class: bucket.CharAlnum, Role: bucket.RoleSub}
	nine := []bucket.NamePart{item}
	for range 9 {
		nine = append(nine, sub)
	}
	thirteen := []bucket.NamePart{item}
	for range 12 {
		thirteen = append(thirteen, bucket.NamePart{Role: bucket.RoleLiteral, Text: "a"})
	}
	tests := []struct {
		name    string
		builder bucket.NameBuilder
		ok      bool
	}{
		{"the last 3 a sub-bucket", lastThreeASub, true},
		{"the last 3 ignored", lastThreeIgnored, true},
		{"the first 6 the item", firstSixTheItem, true},
		{"a literal", itemUnderscoreSeq, true},
		{"the item from the folder", fromTheFolder, true},
		{"eight sub-buckets", with(append(nine[:1:1], nine[1:9]...)...), true},
		{"the longest literal", with(item, bucket.NamePart{Role: bucket.RoleLiteral, Text: strings.Repeat("x", 16)}), true},
		{"a literal with its length", with(item, bucket.NamePart{Role: bucket.RoleLiteral, Text: "ab", Length: 2}), true},
		{"a fixed ignored part of 255", with(bucket.NamePart{Length: 1, Class: bucket.CharDigits, Role: bucket.RoleItem}, bucket.NamePart{Length: 254, Class: bucket.CharAny, Role: bucket.RoleIgnore}), true},
		{"no parts", with(), false},
		{"thirteen parts", with(thirteen...), false},
		{"nine sub-buckets", with(nine...), false},
		{"two rests", with(bucket.NamePart{Rest: true, Class: bucket.CharDigits, Role: bucket.RoleItem}, rest), false},
		{"no item", with(rest), false},
		{"two items", with(item, item), false},
		{"an item and the folder", bucket.NameBuilder{Parts: []bucket.NamePart{item}, Extension: bucket.ExtensionNone, ItemFrom: bucket.ItemFromFolder}, false},
		{"another source of the item", bucket.NameBuilder{Parts: []bucket.NamePart{item}, Extension: bucket.ExtensionNone, ItemFrom: "path"}, false},
		{"another extension rule", bucket.NameBuilder{Parts: []bucket.NamePart{item}, Extension: "maybe"}, false},
		{"two sequences", with(item, bucket.NamePart{Length: 1, Class: bucket.CharDigits, Role: bucket.RoleSequence}, bucket.NamePart{Length: 1, Class: bucket.CharDigits, Role: bucket.RoleSequence}), false},
		{"a sequence of letters", with(item, bucket.NamePart{Length: 1, Class: bucket.CharAlnum, Role: bucket.RoleSequence}), false},
		{"a sequence too long", with(item, bucket.NamePart{Length: 10, Class: bucket.CharDigits, Role: bucket.RoleSequence}), false},
		{"an item of any character", with(bucket.NamePart{Length: 3, Class: bucket.CharAny, Role: bucket.RoleItem}), false},
		{"a sub-bucket of any character", with(item, bucket.NamePart{Length: 3, Class: bucket.CharAny, Role: bucket.RoleSub}), false},
		{"another class", with(bucket.NamePart{Length: 3, Class: "hex", Role: bucket.RoleItem}), false},
		{"another role", with(item, bucket.NamePart{Length: 3, Class: bucket.CharDigits, Role: "skip"}), false},
		{"an item too long", with(bucket.NamePart{Length: 64, Class: bucket.CharDigits, Role: bucket.RoleItem}), false},
		{"a part of no length", with(item, bucket.NamePart{Class: bucket.CharAny, Role: bucket.RoleIgnore}), false},
		{"a rest with a length", with(item, bucket.NamePart{Rest: true, Length: 3, Class: bucket.CharAny, Role: bucket.RoleIgnore}), false},
		{"text on a part that is no literal", with(bucket.NamePart{Length: 6, Class: bucket.CharDigits, Role: bucket.RoleItem, Text: "x"}), false},
		{"an empty literal", with(item, bucket.NamePart{Role: bucket.RoleLiteral}), false},
		{"a literal too long", with(item, bucket.NamePart{Role: bucket.RoleLiteral, Text: strings.Repeat("x", 17)}), false},
		{"a literal with a dot", with(item, bucket.NamePart{Role: bucket.RoleLiteral, Text: "a.b"}), false},
		{"a literal with a slash", with(item, bucket.NamePart{Role: bucket.RoleLiteral, Text: "a/b"}), false},
		{"a literal with a class", with(item, bucket.NamePart{Role: bucket.RoleLiteral, Text: "_", Class: bucket.CharAny}), false},
		{"a literal with another length", with(item, bucket.NamePart{Role: bucket.RoleLiteral, Text: "_", Length: 2}), false},
		{"a literal that is the rest", with(item, bucket.NamePart{Role: bucket.RoleLiteral, Text: "_", Rest: true}), false},
		{"a stem longer than 255", with(item, bucket.NamePart{Length: 250, Class: bucket.CharAny, Role: bucket.RoleIgnore}), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.builder.Validate()
			if tt.ok && err != nil {
				t.Fatalf("Validate = %v", err)
			}
			if !tt.ok && !errors.Is(err, domain.ErrInvalidArgument) {
				t.Fatalf("Validate = %v, want ErrInvalidArgument", err)
			}
		})
	}
}

func TestNameBuilderCounts(t *testing.T) {
	t.Parallel()
	if lastThreeASub.Subs() != 1 || lastThreeASub.HasSequence() {
		t.Errorf("the last 3 a sub-bucket: %d subs, a sequence %v", lastThreeASub.Subs(), lastThreeASub.HasSequence())
	}
	if itemUnderscoreSeq.Subs() != 0 || !itemUnderscoreSeq.HasSequence() {
		t.Errorf("a literal '_': %d subs, a sequence %v", itemUnderscoreSeq.Subs(), itemUnderscoreSeq.HasSequence())
	}
}

// validPatterns returns every NamePattern that Validate accepts.
func validPatterns() []bucket.NamePattern {
	var patterns []bucket.NamePattern
	for length := 1; length <= bucket.MaxItemLength; length++ {
		for _, class := range []bucket.ItemClass{bucket.ItemDigits, bucket.ItemAlnum} {
			for seq := 0; seq <= bucket.MaxSequenceLength; seq++ {
				for _, ext := range []bucket.ExtensionRule{bucket.ExtensionRequired, bucket.ExtensionOptional, bucket.ExtensionNone} {
					patterns = append(patterns, bucket.NamePattern{ItemLength: length, ItemClass: class, SequenceLength: seq, Extension: ext})
				}
			}
		}
	}
	return patterns
}

// splitMix is SplitMix64: numbers that are the same on every run of a seed,
// for a sample of tests (gosec G404 refuses math/rand). It is no source of
// secrets.
type splitMix struct{ state uint64 }

// IntN returns a number in [0, n), for n of at most 65536.
func (s *splitMix) IntN(n int) int {
	s.state += 0x9E3779B97F4A7C15
	z := s.state
	z = (z ^ z>>30) * 0xBF58476D1CE4E5B9
	z = (z ^ z>>27) * 0x94D049BB133111EB
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], z^z>>31)
	return int(binary.BigEndian.Uint16(b[:2])) % n
}

// namesFor returns names made for a pattern: names it matches, and the
// same mutated - a character changed, dropped or added, an extension added,
// changed or removed.
func namesFor(p bucket.NamePattern, rng *splitMix) []string {
	const alphabet = "0123456789abcxyzABCXYZ-_. é/\x00"
	digits, alnum := "0123456789", "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	from := func(set string, n int) string {
		var b strings.Builder
		for range n {
			b.WriteByte(set[rng.IntN(len(set))])
		}
		return b.String()
	}
	itemSet := digits
	if p.ItemClass == bucket.ItemAlnum {
		itemSet = alnum
	}
	stem := from(itemSet, p.ItemLength) + from(digits, p.SequenceLength)
	names := []string{stem, stem + ".jpg", stem + ".JPEG", stem + ".", stem + ".tar.gz", stem + "." + strings.Repeat("x", 17)}
	for range 6 {
		r := []rune(stem)
		at := rng.IntN(len(r) + 1)
		c := []rune(alphabet)[rng.IntN(len([]rune(alphabet)))]
		switch rng.IntN(3) {
		case 0:
			if at < len(r) {
				r[at] = c
			}
		case 1:
			if at < len(r) {
				r = append(r[:at], r[at+1:]...)
			}
		default:
			r = append(r[:at], append([]rune{c}, r[at:]...)...)
		}
		names = append(names, string(r), string(r)+".png")
	}
	names = append(names, from(alphabet, rng.IntN(p.ItemLength+p.SequenceLength+3)))
	return names
}

// TestPatternAndItsBuilderAgree: for every valid NamePattern, its builder
// matches the same names with the same item, sequence and extension - the
// legacy rules keep their meaning when they are read as builders.
func TestPatternAndItsBuilderAgree(t *testing.T) {
	t.Parallel()
	rng := &splitMix{state: 20261218}
	checked, matched := 0, 0
	for _, p := range validPatterns() {
		b := p.Builder()
		if err := b.Validate(); err != nil {
			t.Fatalf("the builder of %+v is not valid: %v", p, err)
		}
		for _, name := range namesFor(p, rng) {
			item, seq, ext, ok := p.Match(name)
			m, bok := b.Match(name)
			checked++
			if ok != bok || m.Item != item || m.Seq != seq || m.Ext != ext || len(m.Subs) != 0 {
				t.Fatalf("%+v on %q: the pattern says (%q, %q, %q, %v), its builder %+v, %v", p, name, item, seq, ext, ok, m, bok)
			}
			if ok {
				matched++
			}
		}
	}
	if matched == 0 || matched == checked {
		t.Fatalf("%d of %d names matched: the names do not test both answers", matched, checked)
	}
}
