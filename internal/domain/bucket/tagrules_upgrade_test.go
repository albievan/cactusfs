package bucket_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
)

// The reader of tag rules of release 0.21.3, frozen (CLAUDE.md §10, an
// upgrade test): a copy of its bucket.ParseTagRules, taken from
// `git show 7d8aed2c:internal/domain/bucket/tagrules.go` (PLAN BS.17
// review). It decodes with DisallowUnknownFields before it looks at the
// version, so a document of version 2 - which always holds
// "s3_original_filename":true - is refused for the unknown field
// (domain.ErrInvalidArgument), never as a later version
// (domain.ErrUnsupportedFormat); 0.21.3's app.readTagRules then answers
// domain.ErrIntegrity, "stored data failed integrity verification" (a 500,
// and a false signal of corruption), for every put and change of tags in
// the bucket. This file must not follow later changes of the reader.

type requiredTag0213 struct {
	SubBucket string   `json:"sub_bucket,omitempty"`
	Key       string   `json:"key"`
	Values    []string `json:"values,omitempty"`
}

type tagRules0213 struct {
	Lowercase     bool              `json:"lowercase"`
	CatalogueOnly bool              `json:"catalogue_only"`
	Required      []requiredTag0213 `json:"required"`
}

type tagRulesDocument0213 struct {
	Version int `json:"version"`
	tagRules0213
}

// parseTagRules0213 is 0.21.3's ParseTagRules but for its last step,
// Validate, which is asked of the rules as this release has them.
func parseTagRules0213(document []byte) (tagRules0213, error) {
	if len(document) == 0 {
		return tagRules0213{}, nil
	}
	if len(document) > bucket.MaxConfigBytes {
		return tagRules0213{}, fmt.Errorf("%w: tag rules: the document is longer than %d bytes", domain.ErrInvalidArgument, bucket.MaxConfigBytes)
	}
	var doc tagRulesDocument0213
	decoder := json.NewDecoder(strings.NewReader(string(document)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&doc); err != nil {
		return tagRules0213{}, fmt.Errorf("%w: tag rules: %s", domain.ErrInvalidArgument, err.Error())
	}
	if decoder.More() {
		return tagRules0213{}, fmt.Errorf("%w: tag rules: something follows the document", domain.ErrInvalidArgument)
	}
	if doc.Version != 1 {
		return tagRules0213{}, fmt.Errorf("%w: tag rules of version %d", domain.ErrUnsupportedFormat, doc.Version)
	}
	rules := bucket.TagRules{Lowercase: doc.Lowercase, CatalogueOnly: doc.CatalogueOnly}
	for _, r := range doc.Required {
		rules.Required = append(rules.Required, bucket.RequiredTag{SubBucket: r.SubBucket, Key: r.Key, Values: r.Values})
	}
	if err := rules.Validate(); err != nil {
		return tagRules0213{}, err
	}
	return doc.tagRules0213, nil
}

// TestTagRulesAsRelease0213ReadsThem: what this release writes, read by
// 0.21.3. Rules without s3_original_filename read as they were written
// (a rollback keeps them); rules with it are refused as malformed, which
// is why it is turned on only once every node runs 0.21.4 or later
// (ADR-0054 item 12; a gate that refuses it is PLAN BS.18).
func TestTagRulesAsRelease0213ReadsThem(t *testing.T) {
	t.Parallel()
	required := []bucket.RequiredTag{{Key: "project"}, {SubBucket: "reports", Key: "stage", Values: []string{"draft", "final"}}}
	for name, tt := range map[string]struct {
		rules bucket.TagRules
		want  tagRules0213
	}{
		"no rules":  {bucket.TagRules{}, tagRules0213{Required: []requiredTag0213{}}},
		"lowercase": {bucket.TagRules{Lowercase: true}, tagRules0213{Lowercase: true, Required: []requiredTag0213{}}},
		"every rule": {
			bucket.TagRules{Lowercase: true, CatalogueOnly: true, Required: required},
			tagRules0213{Lowercase: true, CatalogueOnly: true, Required: []requiredTag0213{
				{Key: "project"}, {SubBucket: "reports", Key: "stage", Values: []string{"draft", "final"}},
			}},
		},
	} {
		t.Run("off, "+name, func(t *testing.T) {
			t.Parallel()
			document, err := tt.rules.Document()
			if err != nil {
				t.Fatal(err)
			}
			got, err := parseTagRules0213(document)
			if err != nil || !reflect.DeepEqual(got, tt.want) {
				t.Errorf("0.21.3 reads %s as %+v, %v; want %+v", document, got, err, tt.want)
			}
		})
		t.Run("on, "+name, func(t *testing.T) {
			t.Parallel()
			on := tt.rules
			on.S3OriginalFilename = true
			document, err := on.Document()
			if err != nil {
				t.Fatal(err)
			}
			_, err = parseTagRules0213(document)
			if !errors.Is(err, domain.ErrInvalidArgument) || errors.Is(err, domain.ErrUnsupportedFormat) {
				t.Errorf("0.21.3 reads %s: %v; want a malformed document (%v), not one of a later version", document, err, domain.ErrInvalidArgument)
			}
		})
	}
}
