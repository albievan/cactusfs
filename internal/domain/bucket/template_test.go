package bucket_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
)

// copyUUID stands for the UUID of a copy in a rendering.
const copyUUID = "0b9e1c4a-55d2-8f3e-9a01-23456789abcd"

// keyOf joins what a template renders into a key.
func keyOf(dirs []string, file string) string {
	return strings.Join(append(slices.Clone(dirs), file), "/")
}

func TestParseTargetTemplate(t *testing.T) {
	t.Parallel()
	restItem := bucket.NameBuilder{Parts: []bucket.NamePart{{Rest: true, Class: bucket.CharAlnum, Role: bucket.RoleItem}}, Extension: bucket.ExtensionOptional}
	shortItem := bucket.NameBuilder{Parts: []bucket.NamePart{{Length: 3, Class: bucket.CharAlnum, Role: bucket.RoleItem}}, Extension: bucket.ExtensionOptional}
	fifteen := strings.Repeat("{item}/", 15)
	oneDigitSub := bucket.NameBuilder{Parts: []bucket.NamePart{
		{Rest: true, Class: bucket.CharAlnum, Role: bucket.RoleItem}, {Length: 1, Class: bucket.CharDigits, Role: bucket.RoleSub},
	}, Extension: bucket.ExtensionOptional}
	tests := []struct {
		name     string
		template string
		builder  bucket.NameBuilder
		numbered bool
		levels   int
		ok       bool
	}{
		{"the legacy layout", "{item}/{uuid}.{ext}", albie.Builder(), false, 1, true},
		{"Albie's example", "{sub1}/{item}/{item}_{n:4}.{ext}", lastThreeASub, true, 2, true},
		{"into the target itself", "{item}_{n}.{ext}", itemUnderscoreSeq, true, 0, true},
		{"literal directories", "photos/2026/{item}/{n}.{ext}", firstSixTheItem, true, 3, true},
		{"the sequence and no extension", "{seq}/{item}/{uuid}", itemUnderscoreSeq, false, 2, true},
		{"the folder's item", "{item}/{n:9}.{ext}", fromTheFolder, true, 1, true},
		{"a literal next to the number", "{item}/img{n}_x.{ext}", firstSixTheItem, true, 1, true},
		{"a reserved word with a separator", "{item}/nul_{n}.{ext}", firstSixTheItem, true, 1, true},
		{"the UUID and the number", "{item}/{n}/{uuid}.{ext}", firstSixTheItem, true, 2, true},
		{"a letter and a hyphen inside a directory", "a-{item}-b/{uuid}", firstSixTheItem, false, 1, true},
		{"fifteen levels of a short item", strings.Repeat("{item}/", 15) + "{uuid}.{ext}", shortItem, false, 15, true},

		{"an unknown placeholder", "{foo}/{uuid}", firstSixTheItem, false, 0, false},
		{"{ext} without its dot", "{item}/{uuid}{ext}", firstSixTheItem, false, 0, false},
		{"{ext} in a directory", "{item}.{ext}/{uuid}", firstSixTheItem, false, 0, false},
		{"{ext} not at the end", "{item}/{uuid}.{ext}_x", firstSixTheItem, false, 0, false},
		{"{seq} without a sequence", "{seq}/{uuid}.{ext}", firstSixTheItem, false, 0, false},
		{"{sub1} without a sub-bucket", "{sub1}/{uuid}.{ext}", firstSixTheItem, false, 0, false},
		{"{sub2} beyond the parts", "{sub2}/{uuid}.{ext}", lastThreeASub, false, 0, false},
		{"{sub9}", "{sub9}/{uuid}", lastThreeASub, false, 0, false},
		{"{n:0}", "{item}/{n:0}", firstSixTheItem, false, 0, false},
		{"{n:10}", "{item}/{n:10}", firstSixTheItem, false, 0, false},
		{"{n} without {item}", "photos/{n}.{ext}", firstSixTheItem, false, 0, false},
		{"neither {uuid} nor {n}", "{item}/photo.{ext}", firstSixTheItem, false, 0, false},
		{"{n} after a hyphen of the folder's item", "{item}/{item}-{n}", fromTheFolder, false, 0, false},
		{"the folder's item alone may be CON", "{item}/{item}.{n}", fromTheFolder, false, 0, false},
		{"{n} not alone", "{item}/{seq}{n}.{ext}", itemUnderscoreSeq, false, 0, false},
		{"{item} not alone", "x/{item}{n}.{ext}", firstSixTheItem, false, 0, false},
		{"{uuid} not alone", "{item}/{seq}{uuid}", itemUnderscoreSeq, false, 0, false},
		{"an upper-case directory", "Photos/{uuid}.{ext}", firstSixTheItem, false, 0, false},
		{"a directory Windows reserves", "con/{item}_{n}.{ext}", firstSixTheItem, false, 0, false},
		{"a directory Windows reserves, deeper", "{item}/nul/{uuid}", firstSixTheItem, false, 0, false},
		{"a directory whose text and value could be reserved", "lpt{sub1}/{uuid}", oneDigitSub, false, 0, false},
		{"a directory of a value alone that could be reserved", "{sub1}/{uuid}", oneDigitSub, false, 1, true},
		{"a '_' in a directory", "my_photos/{uuid}.{ext}", firstSixTheItem, false, 0, false},
		{"a directory beginning with '-'", "-x/{uuid}", firstSixTheItem, false, 0, false},
		{"a directory ending with '-'", "{item}-/{uuid}", firstSixTheItem, false, 0, false},
		{"a space in a file name", "{item}/a {uuid}", firstSixTheItem, false, 0, false},
		{"a directory that can pass 63 bytes", "{item}-{item}/{uuid}", restItem, false, 0, false},
		{"a file name that can pass 255 bytes", "{uuid}_{item}{item}{item}{item}", restItem, false, 0, false},
		{"directories that can pass 959 bytes", strings.Repeat("{item}/", 16) + "{uuid}", restItem, false, 0, false},
		{"a key that can pass 1024 bytes", fifteen + "{uuid}_{item}{item}{item}", restItem, false, 0, false},
		{"a file name beginning with a dot", "{item}/.{uuid}", firstSixTheItem, false, 0, false},
		{"only the extension", "{item}/.{ext}", firstSixTheItem, false, 0, false},
		{"a file name ending with a dot", "{item}/{uuid}..{ext}", firstSixTheItem, false, 0, false},
		{"a file name ending with a dot, no extension", "{item}/{uuid}.", firstSixTheItem, false, 0, false},
		{"a file name Windows may reserve", "{item}/com{n}.{ext}", firstSixTheItem, false, 0, false},
		{"a file name Windows may reserve, from the item", "{item}/{n}/{item}", shortItem, false, 0, false},
		{"an empty segment", "{item}//{uuid}", firstSixTheItem, false, 0, false},
		{"a leading slash", "/{item}/{uuid}", firstSixTheItem, false, 0, false},
		{"a trailing slash", "{item}/{uuid}/", firstSixTheItem, false, 0, false},
		{"nothing", "", firstSixTheItem, false, 0, false},
		{"too long", strings.Repeat("a", 1025), firstSixTheItem, false, 0, false},
		{"a placeholder not closed", "{item}/{uuid", firstSixTheItem, false, 0, false},
		{"a stray '}'", "{item}/x}{uuid}", firstSixTheItem, false, 0, false},
		{"a builder that is not valid", "{item}/{uuid}", bucket.NameBuilder{}, false, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := bucket.ParseTargetTemplate(tt.template, tt.builder)
			if !tt.ok {
				if !errors.Is(err, domain.ErrInvalidArgument) {
					t.Fatalf("ParseTargetTemplate(%q) = %v, want ErrInvalidArgument", tt.template, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseTargetTemplate(%q) = %v", tt.template, err)
			}
			if got.String() != tt.template || got.Numbered() != tt.numbered || got.Levels() != tt.levels ||
				got.MaxKeyBytes() < 1 || got.MaxKeyBytes() > bucket.MaxTargetKeyBytes {
				t.Errorf("ParseTargetTemplate(%q) = %q, numbered %v, %d levels, at most %d bytes",
					tt.template, got.String(), got.Numbered(), got.Levels(), got.MaxKeyBytes())
			}
		})
	}
}

func TestRenderTargetTemplate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		template string
		builder  bucket.NameBuilder
		file     string
		item     string // the folder's, for a builder whose item is it
		n        uint64
		want     string
	}{
		{"Albie's example", "{sub1}/{item}/{item}_{n:4}.{ext}", lastThreeASub, "023123ABC.jpg", "", 7, "abc/023123/023123_0007.jpg"},
		{"a number wider than its padding", "{sub1}/{item}/{item}_{n:4}.{ext}", lastThreeASub, "023123ABC.jpg", "", 123456, "abc/023123/023123_123456.jpg"},
		{"no extension, no dot", "{item}_{n}.{ext}", lastThreeIgnored, "17abc", "", 3, "17_3"},
		{"the sequence", "{seq}/{item}/{uuid}.{ext}", itemUnderscoreSeq, "023123_12.PNG", "", 1, "12/023123/" + copyUUID + ".PNG"},
		{"the folder's item", "{item}/{item}_{n:3}.{ext}", fromTheFolder, "IMG 0001.JPG", "holiday-2026", 12, "holiday-2026/holiday-2026_012.JPG"},
		{"literals", "photos/{item}/img{n}_x.{ext}", firstSixTheItem, "023123 a.jpg", "", 5, "photos/023123/img5_x.jpg"},
		// The preset "last characters a sequence to ignore, text around the
		// item" (PLAN Goal AV): the item twice, the text before it between.
		{"the item twice around text", "{item}/photos/{item}/{uuid}.{ext}", sequenceThenItem, "cd269801124879.webp", "", 1, "cd269801124/photos/cd269801124/" + copyUUID + ".webp"},
		{"the item twice, text after it", "{item}/north/{item}/large/{uuid}.{ext}", sequenceThenItem, "CD269801124879.WEBP", "", 1, "cd269801124/north/cd269801124/large/" + copyUUID + ".WEBP"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tmpl, err := bucket.ParseTargetTemplate(tt.template, tt.builder)
			if err != nil {
				t.Fatal(err)
			}
			m, ok := tt.builder.Match(tt.file)
			if !ok {
				t.Fatalf("%q is not matched", tt.file)
			}
			item := m.Item
			if tt.item != "" {
				item = tt.item
			}
			dirs, file := tmpl.Render(bucket.TemplateValues{Item: item, Seq: m.Seq, Subs: m.Subs, Ext: m.Ext, UUID: copyUUID, N: tt.n})
			if got := keyOf(dirs, file); got != tt.want {
				t.Errorf("Render = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestNumberedNamesAreUnique: items of any length and numbers make keys that
// differ whenever the item or the number does, as the template's rule of
// "alone between separators" promises.
func TestNumberedNamesAreUnique(t *testing.T) {
	t.Parallel()
	for _, template := range []string{"{item}_{n}.{ext}", "{item}/{n:3}", "x{item}y_{n}z.{ext}", "{item}/{item}_x.{n:2}"} {
		tmpl, err := bucket.ParseTargetTemplate(template, fromTheFolder)
		if err != nil {
			t.Fatalf("%q: %v", template, err)
		}
		seen := map[string]string{}
		for _, item := range []string{"a", "a1", "a11", "ab", "1", "11", "1-1"} {
			for n := uint64(1); n <= 120; n++ {
				key := keyOf(tmpl.Render(bucket.TemplateValues{Item: item, Ext: "jpg", N: n}))
				who := fmt.Sprintf("%s#%d", item, n)
				if other, taken := seen[key]; taken {
					t.Fatalf("%q: %s and %s both make %q", template, other, who, key)
				}
				seen[key] = who
			}
		}
	}
}

// TestDefaultTemplateIsTheLegacyKey: for every valid legacy rule - a
// pattern, a target sub-bucket, a prefix and a suffix - the default template
// is accepted for the pattern's builder and renders TargetKey, below the
// target sub-bucket.
func TestDefaultTemplateIsTheLegacyKey(t *testing.T) {
	t.Parallel()
	rng := &splitMix{state: 492026}
	paths := []string{
		"", "a", "catalogue/2026", strings.Repeat("p", 63), strings.Repeat("q", 63) + "/" + strings.Repeat("r", 63),
		strings.TrimSuffix(strings.Repeat(strings.Repeat("s", 63)+"/", 13), "/"),
	}
	patterns := validPatterns()
	tested := 0
	for range 4000 {
		p := patterns[rng.IntN(len(patterns))]
		rule := bucket.TransformRule{
			ID: ruleID, Enabled: true, Pattern: p, TargetBucket: "items",
			TargetSubBucket: paths[rng.IntN(len(paths)-1)],
			TargetPrefix:    paths[rng.IntN(len(paths))],
			TargetSuffix:    paths[rng.IntN(len(paths))],
		}
		if rule.Validate() != nil {
			continue
		}
		tested++
		tmpl, err := bucket.ParseTargetTemplate(bucket.DefaultTargetTemplate(rule.TargetPrefix, rule.TargetSuffix), p.Builder())
		if err != nil {
			t.Fatalf("the default template of %+v: %v", rule, err)
		}
		if tmpl.Numbered() {
			t.Fatal("the default template is numbered")
		}
		var names []string
		for _, name := range namesFor(p, rng) {
			if _, _, _, ok := p.Match(name); ok {
				names = append(names, name)
			}
		}
		for _, name := range names {
			item, seq, ext, _ := p.Match(name)
			m, _ := p.Builder().Match(name)
			want := rule.TargetKey(item, ext, "uploads", "in/"+name, "data-1")
			uuid := want[strings.LastIndexByte(want, '/')+1:][:36]
			dirs, file := tmpl.Render(bucket.TemplateValues{Item: m.Item, Seq: seq, Subs: m.Subs, Ext: m.Ext, UUID: uuid, N: 1})
			got := keyOf(dirs, file)
			if rule.TargetSubBucket != "" {
				got = rule.TargetSubBucket + "/" + got
			}
			if got != want {
				t.Fatalf("%+v on %q: the template renders %q, TargetKey is %q", rule, name, got, want)
			}
			below := rule.TargetSubBucketPath(item)
			if rule.TargetSubBucket != "" {
				below = strings.TrimPrefix(below, rule.TargetSubBucket+"/")
			}
			if strings.Join(dirs, "/") != below {
				t.Fatalf("the directories %q are not the sub-buckets %q", dirs, rule.TargetSubBuckets(item))
			}
		}
	}
	if tested < 1000 {
		t.Fatalf("only %d valid rules were tested", tested)
	}
}

// fuzzBuilders are the builders FuzzTargetTemplate parses templates for.
func fuzzBuilders() []bucket.NameBuilder {
	return []bucket.NameBuilder{
		lastThreeASub, lastThreeIgnored, firstSixTheItem, itemUnderscoreSeq, fromTheFolder, albie.Builder(),
		{Parts: []bucket.NamePart{
			{Rest: true, Class: bucket.CharAlnum, Role: bucket.RoleItem},
			{Length: 2, Class: bucket.CharDigits, Role: bucket.RoleSub},
			{Length: 1, Class: bucket.CharAlnum, Role: bucket.RoleSub},
			{Length: 3, Class: bucket.CharDigits, Role: bucket.RoleSequence},
		}, Extension: bucket.ExtensionOptional},
	}
}

// FuzzTargetTemplate holds what a template renders to what it promises,
// whatever the template and the name: every directory a sub-bucket name,
// the file name portable, the key at most MaxKeyBytes - at most 1024 - and
// the directories a path a sub-bucket can have.
func FuzzTargetTemplate(f *testing.F) {
	f.Add("{sub1}/{item}/{item}_{n:4}.{ext}", "023123ABC.jpg", "", uint64(7), uint8(0))
	f.Add("{item}/{uuid}.{ext}", "0231231.jpg", "", uint64(1), uint8(5))
	f.Add("{item}/{n:9}.{ext}", "IMG 0001.JPG", "holiday", uint64(18446744073709551615), uint8(4))
	f.Add("{seq}/{item}/{uuid}", "023123_12.jpg", "", uint64(0), uint8(3))
	f.Add("{sub2}/{sub1}-{item}/{item}.{seq}.{n}.{ext}", "Ab12x123.txt", "", uint64(42), uint8(6))
	f.Add(strings.Repeat("{item}/", 15)+"{uuid}_{item}.{ext}", strings.Repeat("z", 63)+"abc.jpg", "", uint64(3), uint8(0))
	f.Fuzz(func(t *testing.T, template, name, folder string, n uint64, which uint8) {
		builders := fuzzBuilders()
		b := builders[int(which)%len(builders)]
		tmpl, err := bucket.ParseTargetTemplate(template, b)
		if err != nil {
			if !errors.Is(err, domain.ErrInvalidArgument) {
				t.Fatalf("ParseTargetTemplate: an untyped error %v", err)
			}
			return
		}
		if tmpl.MaxKeyBytes() > bucket.MaxTargetKeyBytes {
			t.Fatalf("MaxKeyBytes = %d", tmpl.MaxKeyBytes())
		}
		m, ok := b.Match(name)
		if !ok {
			return
		}
		item := m.Item
		if b.ItemFrom == bucket.ItemFromFolder {
			if bucket.ValidateSubBucketName(folder) != nil {
				return
			}
			item = folder
		}
		dirs, file := tmpl.Render(bucket.TemplateValues{Item: item, Seq: m.Seq, Subs: m.Subs, Ext: m.Ext, UUID: copyUUID, N: n})
		if len(dirs) != tmpl.Levels() {
			t.Fatalf("%d directories, and the template has %d levels", len(dirs), tmpl.Levels())
		}
		for _, dir := range dirs {
			if err := bucket.ValidateSubBucketName(dir); err != nil {
				t.Fatalf("%q renders the directory %q: %v", template, dir, err)
			}
		}
		if len(dirs) > 0 {
			if err := bucket.ValidateDeepSubBucketPath(strings.Join(dirs, "/")); err != nil {
				t.Fatalf("%q renders the directories %q: %v", template, dirs, err)
			}
		}
		if err := bucket.ValidatePortableName(file); err != nil {
			t.Fatalf("%q renders the file name %q: %v", template, file, err)
		}
		if key := keyOf(dirs, file); len(key) > tmpl.MaxKeyBytes() {
			t.Fatalf("%q renders a key of %d bytes, more than its bound %d", template, len(key), tmpl.MaxKeyBytes())
		}
	})
}
