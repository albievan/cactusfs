package bucket_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
)

// Rules and documents of version 4 (PLAN AS.3, ADR-0049): a name builder in
// place of the pattern, the item from the folder, nested sub-buckets left
// out, and a target template.

// The documents the golden files of entry schemas 11, 12 and 14 pin
// (internal/adapters/raftmeta/testdata), as they are stored: versions 1 to 3.
const (
	goldenVersion1 = `{"version":1,"owner":{"user":"alice","user_created_at":"2026-12-01T09:00:00Z","access_key_id":"AKIAALICE","via":"api-key"},"set_at":"2026-12-14T10:30:00Z","rules":[{"id":"0123456789abcdef0123456789abcdef","label":"Items by number","enabled":true,"prefix":"incoming/","pattern":{"item_length":6,"item_class":"digits","sequence_length":1,"extension":"required"},"target_bucket":"items"}]}`
	goldenVersion2 = `{"version":2,"owner":{"user":"alice","user_created_at":"2026-12-01T09:00:00Z","access_key_id":"AKIAALICE","via":"api-key"},"set_at":"2026-12-14T10:30:00Z","rules":[{"id":"0123456789abcdef0123456789abcdef","label":"Items by number","enabled":true,"prefix":"incoming/","pattern":{"item_length":6,"item_class":"digits","sequence_length":1,"extension":"required"},"target_bucket":"items","target_sub_bucket":"catalogue/2026"}]}`
	goldenVersion3 = `{"version":3,"owner":{"user":"alice","user_created_at":"2026-12-01T09:00:00Z","access_key_id":"AKIAALICE","via":"api-key"},"set_at":"2026-12-14T10:30:00Z","rules":[{"id":"0123456789abcdef0123456789abcdef","label":"Items by number","enabled":true,"prefix":"incoming/","pattern":{"item_length":6,"item_class":"digits","sequence_length":1,"extension":"required"},"target_bucket":"items","target_prefix":"north/aisle-2","target_suffix":"photos"}]}`
)

// TestDocumentsOfVersions1To3KeepTheirBytes: the documents of versions 1 to
// 3 the golden files pin are read, are of their version, and are written
// back byte for byte - a rule with a pattern keeps it, and none of the
// fields of version 4 appears.
func TestDocumentsOfVersions1To3KeepTheirBytes(t *testing.T) {
	t.Parallel()
	for want, document := range map[int]string{1: goldenVersion1, 2: goldenVersion2, 3: goldenVersion3} {
		parsed, err := bucket.ParseTransformations([]byte(document))
		if err != nil {
			t.Fatalf("version %d: %v", want, err)
		}
		if parsed.Version != want || parsed.DocumentVersion() != want {
			t.Errorf("version %d is read as %d, its rules make %d", want, parsed.Version, parsed.DocumentVersion())
		}
		written, err := parsed.Document()
		if err != nil || string(written) != document {
			t.Errorf("version %d is written back as\n%s\nwant\n%s (%v)", want, written, document, err)
		}
		for _, field := range []string{`"name"`, `"target_template"`, `"exclude_nested"`} {
			if strings.Contains(string(written), field) {
				t.Errorf("version %d says %s", want, field)
			}
		}
	}
}

// v4 returns sample() with its rule changed by edit, at the version its
// rules make.
func v4(edit func(*bucket.TransformRule)) bucket.Transformations {
	t := sample()
	edit(&t.Rules[0])
	t.Version = t.DocumentVersion()
	return t
}

// albieBuilder is the builder of albie, as a name builder.
func albieBuilder() *bucket.NameBuilder {
	b := albie.Builder()
	return &b
}

func TestRulesOfVersion4(t *testing.T) {
	t.Parallel()
	numbered := "{item}/{item}_{n:4}.{ext}"
	tests := []struct {
		name    string
		edit    func(*bucket.TransformRule)
		version int
		wantErr bool
	}{
		{"a pattern and nothing new", func(*bucket.TransformRule) {}, bucket.TransformationsVersion, false},
		{"a name builder", func(r *bucket.TransformRule) { r.Pattern, r.Name = bucket.NamePattern{}, albieBuilder() }, 4, false},
		{"exclude nested with a pattern", func(r *bucket.TransformRule) { r.ExcludeNested = true }, 4, false},
		{"a template with a pattern", func(r *bucket.TransformRule) { r.TargetTemplate = numbered }, 4, false},
		{"a template under a sub-bucket", func(r *bucket.TransformRule) {
			r.TargetTemplate, r.TargetSubBucket = numbered, "catalogue/2026"
		}, 4, false},
		{"a template into the target itself", func(r *bucket.TransformRule) { r.TargetTemplate = "{uuid}.{ext}" }, 4, false},
		{"the item from the folder", func(r *bucket.TransformRule) {
			r.Pattern, r.Name, r.TargetTemplate = bucket.NamePattern{}, &fromTheFolder, "{item}/{n}.{ext}"
		}, 4, false},
		{"the item from the folder of the whole bucket", func(r *bucket.TransformRule) {
			r.Prefix, r.Pattern, r.Name = "", bucket.NamePattern{}, &fromTheFolder
		}, 4, false},
		{"both a pattern and a name", func(r *bucket.TransformRule) { r.Name = albieBuilder() }, 4, true},
		{"neither a pattern nor a name", func(r *bucket.TransformRule) {
			r.Pattern, r.ExcludeNested = bucket.NamePattern{}, true
		}, 4, true},
		{"a name builder that is not valid", func(r *bucket.TransformRule) {
			r.Pattern, r.Name = bucket.NamePattern{}, &bucket.NameBuilder{Extension: bucket.ExtensionNone}
		}, 4, true},
		{"a pattern that is not valid", func(r *bucket.TransformRule) {
			r.Pattern.ItemLength, r.ExcludeNested = 0, true
		}, 4, true},
		{"a folder item under a prefix without a slash", func(r *bucket.TransformRule) {
			r.Prefix, r.Pattern, r.Name = "incoming", bucket.NamePattern{}, &fromTheFolder
		}, 4, true},
		{"a template with a target prefix", func(r *bucket.TransformRule) {
			r.TargetTemplate, r.TargetPrefix = numbered, "north"
		}, 4, true},
		{"a template with a target suffix", func(r *bucket.TransformRule) {
			r.TargetTemplate, r.TargetSuffix = numbered, "photos"
		}, 4, true},
		{"a template that cannot be parsed", func(r *bucket.TransformRule) { r.TargetTemplate = "{item}/{nope}" }, 4, true},
		{"a numbered name without the item", func(r *bucket.TransformRule) { r.TargetTemplate = "x/{n}.{ext}" }, 4, true},
		{"a template too deep under its sub-bucket", func(r *bucket.TransformRule) {
			r.TargetSubBucket = strings.TrimSuffix(strings.Repeat(strings.Repeat("s", 63)+"/", 14), "/")
			r.TargetTemplate = strings.Repeat("d", 63) + "/{item}/{uuid}.{ext}"
		}, 4, true},
		{"a key too long under its sub-bucket", func(r *bucket.TransformRule) {
			r.TargetSubBucket = strings.TrimSuffix(strings.Repeat(strings.Repeat("s", 63)+"/", 13), "/")
			r.TargetTemplate = "{uuid}" + strings.Repeat("f", 200) + ".{ext}"
		}, 4, true},
		{"a folder item too long for its sub-bucket", func(r *bucket.TransformRule) {
			r.Pattern, r.Name = bucket.NamePattern{}, &fromTheFolder
			r.TargetSubBucket = strings.TrimSuffix(strings.Repeat(strings.Repeat("s", 63)+"/", 14), "/")
			r.TargetSuffix = strings.Repeat("x", 30)
		}, 4, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			doc := v4(tt.edit)
			if got := doc.DocumentVersion(); got != tt.version {
				t.Errorf("DocumentVersion = %d, want %d", got, tt.version)
			}
			err := doc.Validate()
			if (err != nil) != tt.wantErr {
				t.Fatalf("Validate = %v, want an error: %v", err, tt.wantErr)
			}
			if err != nil {
				if !errors.Is(err, domain.ErrInvalidArgument) {
					t.Errorf("Validate = %v, want %v", err, domain.ErrInvalidArgument)
				}
				return
			}
			document, err := doc.Document()
			if err != nil {
				t.Fatal(err)
			}
			back, err := bucket.ParseTransformations(document)
			if err != nil || !reflect.DeepEqual(back, doc) {
				t.Errorf("read back as %+v, %v", back, err)
			}
			if tt.version == bucket.TransformationsVersion4 && strings.Contains(string(document), `"pattern":{}`) {
				t.Errorf("an empty pattern is written: %s", document)
			}
		})
	}
	// A document of version 4 that says a lower version is refused, and
	// one of a lower version cannot claim 4.
	doc := v4(func(r *bucket.TransformRule) { r.ExcludeNested = true })
	doc.Version = bucket.TransformationsVersion3
	if err := doc.Validate(); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("a rule of version 4 in a document of version 3 = %v", err)
	}
	if _, err := bucket.ParseTransformations([]byte(strings.Replace(goldenVersion1, `"version":1`, `"version":4`, 1))); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("a document of version 1 that claims 4 = %v", err)
	}
	withNull := strings.Replace(strings.Replace(goldenVersion1, `"version":1`, `"version":4`, 1), `"target_bucket":"items"`, `"target_bucket":"items","exclude_nested":true,"name":null`, 1)
	if _, err := bucket.ParseTransformations([]byte(withNull)); err != nil {
		// The document is read; that it is not canonical is the store's
		// to refuse (it writes it back without the null).
		t.Errorf("a document with a null name = %v", err)
	}
}

func TestRuleScope(t *testing.T) {
	t.Parallel()
	pattern := bucket.TransformRule{ID: ruleID, Enabled: true, Prefix: "photos/", Pattern: albie, TargetBucket: "items"}
	nested := pattern
	nested.ExcludeNested = true
	folder := bucket.TransformRule{ID: ruleID, Enabled: true, Prefix: "photos/", Name: &fromTheFolder, TargetBucket: "items"}
	folderFlat := folder
	folderFlat.ExcludeNested = true
	wholeBucket := folder
	wholeBucket.Prefix = ""
	builder := bucket.TransformRule{ID: ruleID, Enabled: true, Prefix: "in/", Name: &lastThreeASub, TargetBucket: "items"}
	tests := []struct {
		name string
		rule bucket.TransformRule
		key  string
		want bucket.TransformMatch
		ok   bool
	}{
		{"a pattern at the prefix", pattern, "photos/0231231.jpg", bucket.TransformMatch{Item: "023123", Seq: "1", Ext: "jpg"}, true},
		{"a pattern in a nested sub-bucket", pattern, "photos/2026/0231231.jpg", bucket.TransformMatch{Item: "023123", Seq: "1", Ext: "jpg"}, true},
		{"nested left out, at the prefix", nested, "photos/0231231.jpg", bucket.TransformMatch{Item: "023123", Seq: "1", Ext: "jpg"}, true},
		{"nested left out, in a nested sub-bucket", nested, "photos/2026/0231231.jpg", bucket.TransformMatch{}, false},
		{"outside the prefix", pattern, "other/0231231.jpg", bucket.TransformMatch{}, false},
		{"the item from the folder", folder, "photos/Box-7/IMG_0001.JPG", bucket.TransformMatch{}, false},
		{"the item from a folder that names a sub-bucket", folder, "photos/box-7/IMG_0001.JPG", bucket.TransformMatch{Item: "box-7", Ext: "JPG"}, true},
		{"the item from the folder, deeper", folder, "photos/box-7/2026/a.jpg", bucket.TransformMatch{Item: "box-7", Ext: "jpg"}, true},
		{"the item from the folder, only directly in it", folderFlat, "photos/box-7/a.jpg", bucket.TransformMatch{Item: "box-7", Ext: "jpg"}, true},
		{"the item from the folder, deeper left out", folderFlat, "photos/box-7/2026/a.jpg", bucket.TransformMatch{}, false},
		{"no folder below the prefix", folder, "photos/a.jpg", bucket.TransformMatch{}, false},
		{"an empty folder", folder, "photos//a.jpg", bucket.TransformMatch{}, false},
		{"a folder of the whole bucket", wholeBucket, "box-7/a", bucket.TransformMatch{Item: "box-7"}, true},
		{"the folder's file name not matched", folder, "photos/box-7/.hidden", bucket.TransformMatch{}, false},
		{"a builder with a sub-bucket", builder, "in/023123ABC.jpg", bucket.TransformMatch{Item: "023123", Subs: []string{"abc"}, Ext: "jpg"}, true},
		{"a builder that does not fit", builder, "in/AB_.jpg", bucket.TransformMatch{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := tt.rule.Match(tt.key)
			if ok != tt.ok || !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Match(%q) = %+v, %v; want %+v, %v", tt.key, got, ok, tt.want, tt.ok)
			}
			item, seq, ext, ok := tt.rule.MatchKey(tt.key)
			if ok != tt.ok || item != tt.want.Item || seq != tt.want.Seq || ext != tt.want.Ext {
				t.Errorf("MatchKey(%q) = %q, %q, %q, %v", tt.key, item, seq, ext, ok)
			}
		})
	}
}

func TestTransformTarget(t *testing.T) {
	t.Parallel()
	const dataID = "0101010101010101010101010101010a"
	legacy := bucket.TransformRule{ID: ruleID, Prefix: "incoming/", Pattern: albie, TargetBucket: "items", TargetSubBucket: "catalogue", TargetPrefix: "north", TargetSuffix: "photos"}
	numbered := bucket.TransformRule{ID: ruleID, Prefix: "photos/", Name: &fromTheFolder, TargetBucket: "items", TargetSubBucket: "out", TargetTemplate: "{item}/{item}_{n:4}.{ext}"}
	flat := bucket.TransformRule{ID: ruleID, Prefix: "in/", Name: &lastThreeASub, TargetBucket: "items", TargetTemplate: "{sub1}/{uuid}.{ext}"}
	root := bucket.TransformRule{ID: ruleID, Pattern: albie, TargetBucket: "items", TargetTemplate: "{item}_{n}.{ext}"}
	for _, rule := range []bucket.TransformRule{legacy, numbered, flat, root} {
		if err := rule.Validate(); err != nil {
			t.Fatalf("%+v: %v", rule, err)
		}
	}
	uuid := func(rule bucket.TransformRule, key string) string {
		// The UUID is the legacy key's last segment, without the extension.
		plain := rule
		plain.TargetTemplate, plain.TargetPrefix, plain.TargetSuffix, plain.TargetSubBucket = "", "", "", ""
		file := bucket.FileName(plain.TargetKey("x", "", "photos", key, dataID))
		return file
	}
	tests := []struct {
		name     string
		rule     bucket.TransformRule
		key      string
		n        uint64
		want     bucket.TransformTarget
		numbered bool
	}{
		{
			"the legacy layout", legacy, "incoming/0231231.jpg", 7,
			bucket.TransformTarget{
				Key:        "catalogue/north/023123/photos/" + uuid(legacy, "incoming/0231231.jpg") + ".jpg",
				SubBuckets: []string{"catalogue/north", "catalogue/north/023123", "catalogue/north/023123/photos"},
			},
			false,
		},
		{
			"a numbered copy of a folder's item", numbered, "photos/box-7/a.jpg", 12,
			bucket.TransformTarget{Key: "out/box-7/box-7_0012.jpg", SubBuckets: []string{"out/box-7"}},
			true,
		},
		{
			"a number wider than its padding", numbered, "photos/box-7/a", 123456,
			bucket.TransformTarget{Key: "out/box-7/box-7_123456", SubBuckets: []string{"out/box-7"}},
			true,
		},
		{
			"a sub-bucket from the name", flat, "in/023123ABC.png", 0,
			bucket.TransformTarget{Key: "abc/" + uuid(flat, "in/023123ABC.png") + ".png", SubBuckets: []string{"abc"}},
			false,
		},
		{
			"into the target itself", root, "0231231.jpg", 3,
			bucket.TransformTarget{Key: "023123_3.jpg", SubBuckets: []string{}},
			true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m, ok := tt.rule.Match(tt.key)
			if !ok {
				t.Fatalf("%q is not matched", tt.key)
			}
			got := tt.rule.Target(m, "photos", tt.key, dataID, tt.n)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Target = %+v, want %+v", got, tt.want)
			}
			if tt.rule.Numbered() != tt.numbered {
				t.Errorf("Numbered = %v", !tt.numbered)
			}
			for _, path := range got.SubBuckets {
				if err := bucket.ValidateSubBucketPath(path, bucket.MaxSubBucketDepth); err != nil {
					t.Errorf("the sub-bucket %q: %v", path, err)
				}
			}
		})
	}
	// The wrappers of the rules before agree with Target.
	m, _ := legacy.Match("incoming/0231231.jpg")
	if got := legacy.TargetKey(m.Item, m.Ext, "photos", "incoming/0231231.jpg", dataID); got != legacy.Target(m, "photos", "incoming/0231231.jpg", dataID, 0).Key {
		t.Errorf("TargetKey = %q", got)
	}
	// A rule that cannot be kept is not numbered, and a template it cannot
	// parse has no target.
	broken := numbered
	broken.TargetTemplate = "{nope}"
	if broken.Numbered() || !reflect.DeepEqual(broken.Target(bucket.TransformMatch{Item: "a"}, "photos", "k", dataID, 1), bucket.TransformTarget{}) {
		t.Errorf("a broken template: numbered %v", broken.Numbered())
	}
	// CopyID is the UUID Target names the copy by.
	if id := legacy.CopyID("photos", "incoming/0231231.jpg", dataID); !strings.HasSuffix(legacy.Target(m, "photos", "incoming/0231231.jpg", dataID, 0).Key, "/"+id+".jpg") {
		t.Errorf("CopyID = %q", id)
	}
	// TargetNamed is Target with the UUID given.
	fm, _ := flat.Match("in/023123ABC.png")
	if got := flat.TargetNamed(fm, "00000000-0000-8000-8000-000000000000", 0); got.Key != "abc/00000000-0000-8000-8000-000000000000.png" {
		t.Errorf("TargetNamed = %+v", got)
	}
}

// TestTargetDepth: how deep the deepest sub-bucket a copy goes into is,
// from the target bucket, for the layout of the rules before and for a
// template.
func TestTargetDepth(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		rule bucket.TransformRule
		want int
	}{
		{"the item alone", bucket.TransformRule{ID: ruleID, Pattern: albie, TargetBucket: "items"}, 1},
		{
			"a target sub-bucket, prefix and suffix",
			bucket.TransformRule{ID: ruleID, Pattern: albie, TargetBucket: "items", TargetSubBucket: "a/b", TargetPrefix: "north", TargetSuffix: "photos"},
			5,
		},
		{"a template into the target itself", bucket.TransformRule{ID: ruleID, Pattern: albie, TargetBucket: "items", TargetTemplate: "{item}_{n}.{ext}"}, 0},
		{
			"a template of two directories under a target sub-bucket",
			bucket.TransformRule{ID: ruleID, Name: &fromTheFolder, TargetBucket: "items", TargetSubBucket: "out", TargetTemplate: "x/{item}/{item}_{n}.{ext}"},
			3,
		},
		{"a template that cannot be parsed", bucket.TransformRule{ID: ruleID, Pattern: albie, TargetBucket: "items", TargetSubBucket: "out", TargetTemplate: "{nope}"}, 1},
	}
	for _, tt := range tests {
		if got := tt.rule.TargetDepth(); got != tt.want {
			t.Errorf("%s: TargetDepth = %d, want %d", tt.name, got, tt.want)
		}
	}
}

func TestTransformClaimValidate(t *testing.T) {
	t.Parallel()
	good := bucket.TransformClaim{RuleID: ruleID, Item: "box-7", Key: "photos/box-7/a.jpg", DataID: "0101010101010101010101010101010a"}
	tests := []struct {
		name string
		edit func(*bucket.TransformClaim)
		ok   bool
	}{
		{"a claim", func(*bucket.TransformClaim) {}, true},
		{"no rule", func(c *bucket.TransformClaim) { c.RuleID = "" }, false},
		{"an upper-case rule", func(c *bucket.TransformClaim) { c.RuleID = strings.ToUpper(ruleID) }, false},
		{"an item that is not a sub-bucket name", func(c *bucket.TransformClaim) { c.Item = "Box" }, false},
		{"no item", func(c *bucket.TransformClaim) { c.Item = "" }, false},
		{"no key", func(c *bucket.TransformClaim) { c.Key = "" }, false},
		{"a key too long", func(c *bucket.TransformClaim) { c.Key = strings.Repeat("k", 1025) }, false},
		{"a key not UTF-8", func(c *bucket.TransformClaim) { c.Key = "\xff" }, false},
		{"no data ID", func(c *bucket.TransformClaim) { c.DataID = "" }, false},
		{"a zero data ID", func(c *bucket.TransformClaim) { c.DataID = strings.Repeat("0", 32) }, false},
		{"a data ID of another form", func(c *bucket.TransformClaim) { c.DataID = "xyz" }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			claim := good
			tt.edit(&claim)
			err := claim.Validate()
			if (err == nil) != tt.ok || err != nil && !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("Validate = %v, want ok %v", err, tt.ok)
			}
			err = bucket.ValidateTransformClaims([]bucket.TransformClaim{good, claim})
			if (err == nil) != tt.ok {
				t.Errorf("ValidateTransformClaims = %v, want ok %v", err, tt.ok)
			}
		})
	}
	many := make([]bucket.TransformClaim, bucket.MaxTransformClaims+1)
	for i := range many {
		many[i] = good
	}
	if err := bucket.ValidateTransformClaims(many[:bucket.MaxTransformClaims]); err != nil {
		t.Errorf("%d claims of one key = %v", bucket.MaxTransformClaims, err)
	}
	for _, claims := range [][]bucket.TransformClaim{nil, many} {
		if err := bucket.ValidateTransformClaims(claims); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("%d claims = %v", len(claims), err)
		}
	}
}

func TestValidateTransformSweep(t *testing.T) {
	t.Parallel()
	many := make([]string, bucket.MaxTransformRules+1)
	for i := range many {
		many[i] = ruleID
	}
	tests := []struct {
		name  string
		keep  []string
		limit int
		ok    bool
	}{
		{"none kept", nil, 1, true},
		{"one kept", []string{ruleID}, bucket.MaxTransformSweep, true},
		{"as many as a bucket has", many[:bucket.MaxTransformRules], 10, true},
		{"more than a bucket has", many, 10, false},
		{"no rows", nil, 0, false},
		{"too many rows", nil, bucket.MaxTransformSweep + 1, false},
		{"an ID of another form", []string{"rule"}, 1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := bucket.ValidateTransformSweep(tt.keep, tt.limit)
			if (err == nil) != tt.ok || err != nil && !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("ValidateTransformSweep = %v, want ok %v", err, tt.ok)
			}
		})
	}
}
