package bucket_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/object"
)

// TestTagRulesS3OriginalFilenameDocument covers the document versions of
// PLAN BS.13: rules without the setting are written as version 1, exactly
// as the release before wrote them, so a cluster rolled back reads them;
// rules with it on are version 2, which that release refuses as of a later
// release.
func TestTagRulesS3OriginalFilenameDocument(t *testing.T) {
	t.Parallel()
	required := []bucket.RequiredTag{{Key: "project"}}
	for name, tt := range map[string]struct {
		rules bucket.TagRules
		want  string
	}{
		"off, no rules": {
			bucket.TagRules{},
			`{"version":1,"lowercase":false,"catalogue_only":false,"required":[]}`,
		},
		"off, lower-casing (CreateLowercasing)": {
			bucket.TagRules{Lowercase: true},
			`{"version":1,"lowercase":true,"catalogue_only":false,"required":[]}`,
		},
		"off, every other rule": {
			bucket.TagRules{Lowercase: true, CatalogueOnly: true, Required: required},
			`{"version":1,"lowercase":true,"catalogue_only":true,"required":[{"key":"project"}]}`,
		},
		"on alone": {
			bucket.TagRules{S3OriginalFilename: true},
			`{"version":2,"lowercase":false,"catalogue_only":false,"required":[],"s3_original_filename":true}`,
		},
		"on with every other rule": {
			bucket.TagRules{Lowercase: true, CatalogueOnly: true, Required: required, S3OriginalFilename: true},
			`{"version":2,"lowercase":true,"catalogue_only":true,"required":[{"key":"project"}],"s3_original_filename":true}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			document, err := tt.rules.Document()
			if err != nil {
				t.Fatal(err)
			}
			if string(document) != tt.want {
				t.Errorf("Document() = %s, want %s", document, tt.want)
			}
			back, err := bucket.ParseTagRules(document)
			want := tt.rules
			if want.Required == nil {
				want.Required = []bucket.RequiredTag{}
			}
			if err != nil || !reflect.DeepEqual(back, want) {
				t.Errorf("ParseTagRules(Document()) = %+v, %v; want %+v", back, err, want)
			}
		})
	}
	if (bucket.TagRules{S3OriginalFilename: true}).Empty() {
		t.Error("rules that add original_filename are empty")
	}
}

// TestTagRulesOfEarlierReleasesAreRead reads documents as the releases
// before PLAN BS.13 stored them, and documents this release refuses.
func TestTagRulesOfEarlierReleasesAreRead(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		document string
		want     bucket.TagRules
		err      error
	}{
		"version 1 of an earlier release": {
			document: `{"version":1,"lowercase":true,"catalogue_only":false,"required":[{"key":"stage"}]}`,
			want:     bucket.TagRules{Lowercase: true, Required: []bucket.RequiredTag{{Key: "stage"}}},
		},
		"version 1 with fields left out": {
			document: `{"version":1}`,
			want:     bucket.TagRules{},
		},
		"version 2 on": {
			document: `{"version":2,"lowercase":false,"catalogue_only":false,"required":[],"s3_original_filename":true}`,
			want:     bucket.TagRules{Required: []bucket.RequiredTag{}, S3OriginalFilename: true},
		},
		// Never written (off is version 1), but harmless to read.
		"version 2 off": {
			document: `{"version":2,"required":[],"s3_original_filename":false}`,
			want:     bucket.TagRules{Required: []bucket.RequiredTag{}},
		},
		"version 1 cannot hold the setting": {
			document: `{"version":1,"required":[],"s3_original_filename":true}`,
			err:      domain.ErrInvalidArgument,
		},
		"version 2 still refuses unknown fields": {
			document: `{"version":2,"required":[],"s3_original_filename":true,"s3_original_filepath":true}`,
			err:      domain.ErrInvalidArgument,
		},
		"the setting is a boolean": {
			document: `{"version":2,"required":[],"s3_original_filename":"yes"}`,
			err:      domain.ErrInvalidArgument,
		},
		"version 3 is of a later release": {
			document: `{"version":3,"required":[],"s3_original_filename":true}`,
			err:      domain.ErrUnsupportedFormat,
		},
		"version 0": {
			document: `{"required":[]}`,
			err:      domain.ErrUnsupportedFormat,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := bucket.ParseTagRules([]byte(tt.document))
			if tt.err != nil {
				if !errors.Is(err, tt.err) {
					t.Errorf("ParseTagRules = %+v, %v; want %v", got, err, tt.err)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ParseTagRules = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

func TestAddsS3OriginalFilename(t *testing.T) {
	t.Parallel()
	on := bucket.TagRules{S3OriginalFilename: true}
	for name, tt := range map[string]struct {
		rules bucket.TagRules
		key   string
		own   int
		want  string
		ok    bool
	}{
		"off":                                       {bucket.TagRules{Lowercase: true}, "photos/Beach Day.JPG", 0, "", false},
		"on, no tags of its own":                    {on, "photos/Beach Day.JPG", 0, "Beach Day.JPG", true},
		"on, a key without a slash":                 {on, "Data _1.json", 0, "Data _1.json", true},
		"on, nine of its own":                       {on, "a/b.txt", object.MaxObjectTags - 1, "b.txt", true},
		"on, ten of its own: no room":               {on, "a/b.txt", object.MaxObjectTags, "", false},
		"on, a key ending in a slash":               {on, "folder/", 0, "", false},
		"on, a backslash is a character of the key": {on, `a\b.txt`, 0, `a_b.txt`, true},
		"on, a long name keeps 256":                 {on, "x/" + strings.Repeat("n", 300), 0, strings.Repeat("n", 256), true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, ok := tt.rules.AddsS3OriginalFilename(tt.key, tt.own)
			if got != tt.want || ok != tt.ok {
				t.Errorf("AddsS3OriginalFilename(%q, %d) = %q, %v; want %q, %v", tt.key, tt.own, got, ok, tt.want, tt.ok)
			}
			if ok && object.ValidateTagValue(got) != nil {
				t.Errorf("%q is no tag's value", got)
			}
		})
	}
}
