package bucket_test

import (
	"errors"
	"maps"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/object"
)

// TestTagRulesAutomatic: the automatic tags of the store (ADR-0054) are
// judged apart - lowercase and catalogue_only leave them be, required
// judges them.
func TestTagRulesAutomatic(t *testing.T) {
	t.Parallel()
	catalogue := func(key string) ([]string, bool) { return nil, key == "project" }
	auto := map[string]string{"original_filepath": "Photos/Beach.JPG", "original_clientuploadip": "2001:db8::1", "filetype": "image"}
	with := func(extra map[string]string) map[string]string {
		out := maps.Clone(auto)
		maps.Copy(out, extra)
		return out
	}
	for name, tt := range map[string]struct {
		rules   bucket.TagRules
		key     string
		tags    map[string]string
		defined bucket.Defined
		refused bool
	}{
		"lower case leaves the path's case":         {bucket.TagRules{Lowercase: true}, "a", with(map[string]string{"stage": "x"}), nil, false},
		"lower case still holds the client's own":   {bucket.TagRules{Lowercase: true}, "a", with(map[string]string{"Stage": "x"}), nil, true},
		"catalogue only leaves them be":             {bucket.TagRules{CatalogueOnly: true}, "a", with(map[string]string{"project": "x"}), catalogue, false},
		"catalogue only, only them, no catalogue":   {bucket.TagRules{CatalogueOnly: true}, "a", auto, nil, false},
		"catalogue only, the client's own judged":   {bucket.TagRules{CatalogueOnly: true}, "a", with(map[string]string{"colour": "x"}), catalogue, true},
		"required filetype, there":                  {bucket.TagRules{Required: []bucket.RequiredTag{{Key: "filetype"}}}, "a", auto, nil, false},
		"required filetype, missing (an S3 upload)": {bucket.TagRules{Required: []bucket.RequiredTag{{Key: "filetype"}}}, "a", map[string]string{"p": "x"}, nil, true},
		"required filetype of values, matched":      {bucket.TagRules{Required: []bucket.RequiredTag{{Key: "filetype", Values: []string{"image", "pdf"}}}}, "a", auto, nil, false},
		"required filetype of values, other":        {bucket.TagRules{Required: []bucket.RequiredTag{{Key: "filetype", Values: []string{"pdf"}}}}, "a", auto, nil, true},
		"required path under a lower-casing bucket": {bucket.TagRules{Lowercase: true, Required: []bucket.RequiredTag{{Key: "original_filepath"}}}, "a", auto, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := tt.rules.Check(tt.key, tt.tags, tt.defined)
			if tt.refused != errors.Is(err, domain.ErrTagRule) || (!tt.refused && err != nil) {
				t.Errorf("Check = %v, refused wanted: %v", err, tt.refused)
			}
		})
	}

	// Keep lower-cases the client's own, never them.
	lower := bucket.TagRules{Lowercase: true}
	got, err := lower.Keep(with(map[string]string{"Stage": "Draft"}), object.MaxObjectTags)
	if err != nil || !maps.Equal(got, with(map[string]string{"stage": "draft"})) {
		t.Errorf("Keep = %v, %v", got, err)
	}
	if err := lower.Check("a", got, nil); err != nil {
		t.Errorf("what Keep kept breaks the rules: %v", err)
	}
	// Only automatic tags.
	if got, err := lower.Keep(auto, object.MaxObjectTags); err != nil || !maps.Equal(got, auto) {
		t.Errorf("Keep(only automatic) = %v, %v", got, err)
	}
	// The count still holds.
	eleven := with(map[string]string{"a": "1", "b": "1", "c": "1", "d": "1", "e": "1", "f": "1", "g": "1", "h": "1"})
	if _, err := lower.Keep(eleven, object.MaxObjectTags); !errors.Is(err, domain.ErrInvalidTag) {
		t.Errorf("Keep(11 tags) = %v, want ErrInvalidTag", err)
	}
}
