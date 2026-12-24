package bucket

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/object"
)

// ConfigTagRules is the kind of bucket configuration that holds the rules
// for the tags of the bucket's objects. It exists from entry schema 3 on
// (ADR-0018); ValidConfigKind does not name it, and the metadata store
// accepts it only where every member of the cluster knows it.
const ConfigTagRules = "tagrules"

// Bounds of tag rules.
const (
	// MaxRequiredTags is how many tags a bucket can require.
	MaxRequiredTags = 10
	// MaxAllowedValues is how many values a required tag can be held to.
	MaxAllowedValues = 50
)

// What a key and a value of a tag may be (object.ValidateTagKey,
// object.ValidateTagValue), in the words of a refusal.
const (
	tagTextRule  = "1 to 128 characters, each a letter, a digit, a space or one of + - = . _ : / @"
	tagValueRule = "at most 256 characters, each a letter, a digit, a space or one of + - = . _ : / @"
)

// Versions of the stored document. Version 2 adds S3OriginalFilename
// (PLAN BS.13, ADR-0054 item 12) and is written only when it is on, so
// rules that never use it stay version 1 and a release before it - which
// refuses a version it does not know - still reads them. This release
// reads both.
const (
	// tagRulesVersion1 is the version of rules without S3OriginalFilename.
	tagRulesVersion1 = 1
	// tagRulesVersion2 is the version of rules with S3OriginalFilename on.
	tagRulesVersion2 = 2
)

// RequiredTag is one tag that an object must carry.
type RequiredTag struct {
	// SubBucket, when not empty, confines the rule to keys of that
	// sub-bucket: keys that begin with its name and a slash.
	SubBucket string `json:"sub_bucket,omitempty"`
	// Key is the key of the tag, as it is compared: in lower case when
	// the rules lower-case tags.
	Key string `json:"key"`
	// Values, when not empty, are the only values the tag may have.
	Values []string `json:"values,omitempty"`
}

// TagRules are the rules for the tags of a bucket's objects.
type TagRules struct {
	// Lowercase says that the keys and values of tags are stored in lower
	// case, whatever case they are sent in.
	Lowercase bool `json:"lowercase"`
	// CatalogueOnly says that an object may carry only tags the
	// deployment's catalogue defines.
	CatalogueOnly bool `json:"catalogue_only"`
	// Required are the tags every object must carry.
	Required []RequiredTag `json:"required"`
	// S3OriginalFilename says that S3 uploads into the bucket - PutObject
	// and CompleteMultipartUpload, not copies or replicas - get the
	// automatic tag original_filename, the file name of their key, where
	// the client's own tags leave room for it (ADR-0054 item 12). Off, an
	// S3 upload carries only the tags its client gave. It is stored only
	// when on, in a document of version 2.
	S3OriginalFilename bool `json:"s3_original_filename,omitempty"`
}

type tagRulesDocument struct {
	Version int `json:"version"`
	TagRules
}

func invalidTagRules(format string, args ...any) error {
	return fmt.Errorf("%w: tag rules: %s", domain.ErrInvalidArgument, fmt.Sprintf(format, args...))
}

// Validate reports whether the rules can be kept.
func (r TagRules) Validate() error {
	if len(r.Required) > MaxRequiredTags {
		return invalidTagRules("more than %d required tags", MaxRequiredTags)
	}
	seen := map[string]bool{}
	for _, tag := range r.Required {
		// A key or a value no tag can have would refuse every object.
		if object.ValidateTagKey(tag.Key) != nil {
			return invalidTagRules("a required tag has a key no tag can have: %s", tagTextRule)
		}
		if r.Lowercase && tag.Key != strings.ToLower(tag.Key) {
			return invalidTagRules("the bucket lower-cases its tags: write the key %q in lower case", tag.Key)
		}
		if tag.SubBucket != "" {
			if err := ValidateSubBucketName(tag.SubBucket); err != nil {
				return invalidTagRules("%v", err)
			}
		}
		if id := tag.SubBucket + "\x00" + tag.Key; seen[id] {
			return invalidTagRules("the tag %q is required twice", tag.Key)
		} else {
			seen[id] = true
		}
		if len(tag.Values) > MaxAllowedValues {
			return invalidTagRules("more than %d values for the tag %q", MaxAllowedValues, tag.Key)
		}
		for i, value := range tag.Values {
			if object.ValidateTagValue(value) != nil {
				return invalidTagRules("a value of the tag %q is one no tag can have: %s", tag.Key, tagValueRule)
			}
			if r.Lowercase && value != strings.ToLower(value) {
				return invalidTagRules("the bucket lower-cases its tags: write the value %q in lower case", value)
			}
			if slices.Contains(tag.Values[:i], value) {
				return invalidTagRules("the value %q of the tag %q is given twice", value, tag.Key)
			}
		}
	}
	return nil
}

// Document returns the rules as the document that is stored.
func (r TagRules) Document() ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	if r.Required == nil {
		r.Required = []RequiredTag{}
	}
	version := tagRulesVersion1
	if r.S3OriginalFilename {
		version = tagRulesVersion2
	}
	return json.Marshal(tagRulesDocument{Version: version, TagRules: r})
}

// ParseTagRules reads a stored document, of version 1 or 2. An empty
// document is no rules. The error wraps domain.ErrInvalidArgument - a
// version 1 document holding s3_original_filename among other things - or
// domain.ErrUnsupportedFormat for a document of a version this code does
// not know.
func ParseTagRules(document []byte) (TagRules, error) {
	if len(document) == 0 {
		return TagRules{}, nil
	}
	if len(document) > MaxConfigBytes {
		return TagRules{}, invalidTagRules("the document is longer than %d bytes", MaxConfigBytes)
	}
	var doc tagRulesDocument
	decoder := json.NewDecoder(strings.NewReader(string(document)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&doc); err != nil {
		return TagRules{}, invalidTagRules("%v", err)
	}
	if decoder.More() {
		return TagRules{}, invalidTagRules("something follows the document")
	}
	switch doc.Version {
	case tagRulesVersion1:
		if doc.S3OriginalFilename {
			return TagRules{}, invalidTagRules("a document of version %d does not hold s3_original_filename", tagRulesVersion1)
		}
	case tagRulesVersion2:
	default:
		return TagRules{}, fmt.Errorf("%w: tag rules of version %d", domain.ErrUnsupportedFormat, doc.Version)
	}
	if err := doc.Validate(); err != nil {
		return TagRules{}, err
	}
	return doc.TagRules, nil
}

// Defined says, for a tag key, whether the catalogue defines it and which
// values it allows; no values means any value.
type Defined func(key string) (values []string, ok bool)

// Keep returns tags as they are kept under these rules: in lower case where
// the rules say so (object.NormalizeTags, which refuses two keys that become
// one), and then held to what tags may be, at most limit of them
// (object.ValidateTags) - lower-casing can lengthen a string. The error
// wraps domain.ErrInvalidTag. It does not check what the rules ask of an
// object's tags (Check): a bucket's own tags are kept by it too.
//
// The automatic tags of the store (object.IsAutomaticTag, ADR-0054) are
// kept as they are: a path keeps its case.
func (r TagRules) Keep(tags map[string]string, limit int) (map[string]string, error) {
	if r.Lowercase {
		own, automatic := splitAutomatic(tags)
		normalized, err := object.NormalizeTags(own)
		if err != nil {
			return nil, err
		}
		if len(automatic) > 0 {
			if normalized == nil {
				normalized = make(map[string]string, len(automatic))
			}
			// No key of the client's own is one of theirs in any case,
			// so none is lost here.
			maps.Copy(normalized, automatic)
		}
		tags = normalized
	}
	if err := object.ValidateTags(tags, limit); err != nil {
		return nil, err
	}
	if len(tags) == 0 {
		return nil, nil
	}
	return tags, nil
}

// splitAutomatic parts tags into the client's own and the automatic tags
// of the store (object.IsAutomaticTag); either is nil when empty.
func splitAutomatic(tags map[string]string) (own, automatic map[string]string) {
	for key, value := range tags {
		if object.IsAutomaticTag(key) {
			if automatic == nil {
				automatic = map[string]string{}
			}
			automatic[key] = value
			continue
		}
		if own == nil {
			own = map[string]string{}
		}
		own[key] = value
	}
	return own, automatic
}

// Check reports whether an object with this key may carry these tags, as
// they will be stored: where the rules lower-case tags, tags that are not
// in lower case break them (Keep makes them so; tags kept before the rules
// were set are not). defined is asked only when the rules hold tags to the
// catalogue and there is a tag to look up, and may be nil otherwise; a nil
// one when it would be asked refuses the tags, so a caller that cannot read
// the catalogue must say so itself rather than pass nil. The error wraps
// domain.ErrTagRule and names the rule that was broken, never a tag's value.
//
// The automatic tags of the store (object.IsAutomaticTag, ADR-0054) are
// judged apart: neither lowercase nor catalogue_only holds them - a path
// keeps its case, and the catalogue is the vocabulary of clients - while
// required does, so that a rule may require a filetype.
func (r TagRules) Check(key string, tags map[string]string, defined Defined) error {
	if r.Lowercase {
		for tagKey, value := range tags {
			if object.IsAutomaticTag(tagKey) {
				continue
			}
			if tagKey != strings.ToLower(tagKey) || value != strings.ToLower(value) {
				return fmt.Errorf("%w: the bucket keeps its tags in lower case", domain.ErrTagRule)
			}
		}
	}
	for _, rule := range r.Required {
		if rule.SubBucket != "" && !strings.HasPrefix(key, rule.SubBucket+"/") {
			continue
		}
		value, ok := tags[rule.Key]
		if !ok {
			return fmt.Errorf("%w: the tag %q is required", domain.ErrTagRule, rule.Key)
		}
		if len(rule.Values) > 0 && !slices.Contains(rule.Values, value) {
			return fmt.Errorf("%w: the tag %q has a value that is not one of those allowed", domain.ErrTagRule, rule.Key)
		}
	}
	if own, _ := splitAutomatic(tags); r.CatalogueOnly && len(own) > 0 {
		if defined == nil {
			return fmt.Errorf("%w: the bucket takes only tags of the catalogue, which could not be read", domain.ErrTagRule)
		}
		for tagKey, value := range own {
			values, ok := defined(tagKey)
			if !ok {
				return fmt.Errorf("%w: the tag %q is not in the catalogue", domain.ErrTagRule, tagKey)
			}
			if len(values) > 0 && !slices.Contains(values, value) {
				return fmt.Errorf("%w: the tag %q has a value the catalogue does not list", domain.ErrTagRule, tagKey)
			}
		}
	}
	return nil
}

// Empty reports whether the rules ask for nothing.
func (r TagRules) Empty() bool {
	return !r.Lowercase && !r.CatalogueOnly && len(r.Required) == 0 && !r.S3OriginalFilename
}

// AddsS3OriginalFilename reports whether an S3 upload of key into the bucket
// gets the automatic tag original_filename: the rules say so, the key has
// a file name (object.KeyFilenameTag; a key ending in a slash has none), and
// the client's own tags, own of them, leave room for it among
// object.MaxObjectTags. A full set leaves it off; the upload is never
// refused for it.
func (r TagRules) AddsS3OriginalFilename(key string, own int) (string, bool) {
	if !r.S3OriginalFilename || own >= object.MaxObjectTags {
		return "", false
	}
	return object.KeyFilenameTag(key)
}
