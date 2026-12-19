package bucket

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
)

// ConfigTransformations is the kind of bucket configuration that holds the
// name transformations of a bucket (PLAN Goal AJ, ADR-0044): rules that copy
// an object whose file name fits a pattern into a sub-bucket of a target
// bucket. It exists from entry schema 11 on; ValidConfigKind does not name
// it, and the metadata store accepts it only where every member of the
// cluster knows it.
const ConfigTransformations = "transformations"

// The versions of the stored document. A document is of version 1 while no
// rule has a target sub-bucket - byte for byte what entry schema 11 stores -
// and of version 2 when one has (ADR-0045): the state machine of a member of
// schema 11 refuses a field it does not know, so a document of version 2 is
// set only where every member applies entry schema 12. A document with a
// rule that has a target prefix or a target suffix is of version 3 (PLAN
// Goal AQ, ADR-0047 item 10), set only where every member applies entry
// schema 14; one without stays of version 1 or 2, byte for byte.
const (
	// TransformationsVersion is the version of a document whose rules all
	// copy into their target bucket itself.
	TransformationsVersion = 1
	// TransformationsVersion2 is the version of a document with a rule that
	// copies into a sub-bucket of its target bucket.
	TransformationsVersion2 = 2
	// TransformationsVersion3 is the version of a document with a rule that
	// has a target prefix or a target suffix: sub-buckets around the item.
	TransformationsVersion3 = 3
)

// Bounds of the transformations of a bucket.
const (
	// MaxTransformRules is how many rules a bucket can have.
	MaxTransformRules = 100
	// MaxTransformLabel is the longest label of a rule, in bytes.
	MaxTransformLabel = 128
	// MaxTransformPrefix is the longest prefix of a rule, in bytes.
	MaxTransformPrefix = 1024
	// MaxItemLength is the most characters the item of a pattern can
	// have: the longest name of a sub-bucket.
	MaxItemLength = 63
	// MaxSequenceLength is the most digits the sequence of a pattern can
	// have.
	MaxSequenceLength = 9
	// MaxExtensionLength is the longest extension a name can have to be
	// matched.
	MaxExtensionLength = 16
	// transformRuleIDLength is the length of a rule's ID: 16 bytes, in hex.
	transformRuleIDLength = 32
	// maxOwnerText bounds a name and a key ID of the owner.
	maxOwnerText = 256
)

// The user metadata a copy made by a transformation carries: its lineage.
// The keys are those of x-amz-meta- headers, without the prefix.
const (
	// MetaTransformRule names the rule that made the copy, by its ID. A
	// version that carries it is never the input of a transformation.
	MetaTransformRule = "cactusfs-transform-rule"
	// MetaSourceVersion is the version ID of the object that was copied.
	MetaSourceVersion = "cactusfs-source-version"
	// MetaSourceName is the file name of the object that was copied.
	MetaSourceName = "cactusfs-source-name"
	// MetaSequence is the sequence of the name that was matched; empty
	// when the pattern has none.
	MetaSequence = "cactusfs-sequence"
)

// IsTransformOutput reports whether a version with this user metadata was
// made by a transformation, and so is never the input of one: no rule can
// copy its own copies. Keys are compared without regard to case.
func IsTransformOutput(userMetadata map[string]string) bool {
	for key := range userMetadata {
		if strings.EqualFold(key, MetaTransformRule) {
			return true
		}
	}
	return false
}

// ItemClass is what the characters of an item may be.
type ItemClass string

// The classes of item.
const (
	// ItemDigits is digits only.
	ItemDigits ItemClass = "digits"
	// ItemAlnum is letters and digits; letters are lower-cased in the
	// item that is matched, so that it can name a sub-bucket.
	ItemAlnum ItemClass = "alnum"
)

// ExtensionRule is what a pattern asks of the extension of a name.
type ExtensionRule string

// The rules of an extension.
const (
	// ExtensionRequired matches only a name with an extension.
	ExtensionRequired ExtensionRule = "required"
	// ExtensionOptional matches a name with an extension or without one.
	ExtensionOptional ExtensionRule = "optional"
	// ExtensionNone matches only a name without a dot.
	ExtensionNone ExtensionRule = "none"
)

// NamePattern is a file name in fixed parts: an item of ItemLength
// characters, then a sequence of SequenceLength digits, then - as Extension
// says - a dot and an extension of 1 to MaxExtensionLength letters and
// digits. It is no regular expression: a name is matched in one pass over
// it, in time linear in its length.
type NamePattern struct {
	// ItemLength is how many characters the item has: 1 to MaxItemLength.
	ItemLength int `json:"item_length"`
	// ItemClass is what they may be.
	ItemClass ItemClass `json:"item_class"`
	// SequenceLength is how many digits follow the item: 0 to
	// MaxSequenceLength.
	SequenceLength int `json:"sequence_length"`
	// Extension is what is asked of the extension.
	Extension ExtensionRule `json:"extension"`
}

func invalidTransformations(format string, args ...any) error {
	return fmt.Errorf("%w: transformations: %s", domain.ErrInvalidArgument, fmt.Sprintf(format, args...))
}

// Validate reports whether the pattern can be kept. The error wraps
// domain.ErrInvalidArgument.
func (p NamePattern) Validate() error {
	switch {
	case p.ItemLength < 1 || p.ItemLength > MaxItemLength:
		return invalidTransformations("an item has 1 to %d characters", MaxItemLength)
	case p.ItemClass != ItemDigits && p.ItemClass != ItemAlnum:
		return invalidTransformations("an item is of digits or of letters and digits")
	case p.SequenceLength < 0 || p.SequenceLength > MaxSequenceLength:
		return invalidTransformations("a sequence has 0 to %d digits", MaxSequenceLength)
	case p.Extension != ExtensionRequired && p.Extension != ExtensionOptional && p.Extension != ExtensionNone:
		return invalidTransformations("an extension is required, optional or none")
	}
	return nil
}

// Match reports whether a file name - the last segment of a key - fits the
// pattern, and returns its parts: the item (its letters lower-cased), the
// sequence and the extension, as it was written, without its dot. An item
// that cannot name a sub-bucket is not matched. A pattern that is not valid
// matches nothing.
func (p NamePattern) Match(fileName string) (item, seq, ext string, ok bool) {
	if p.Validate() != nil {
		return "", "", "", false
	}
	stem := fileName
	dot := strings.LastIndexByte(fileName, '.')
	switch {
	case dot < 0 && p.Extension == ExtensionRequired:
		return "", "", "", false
	case dot >= 0 && p.Extension == ExtensionNone:
		return "", "", "", false
	case dot >= 0:
		stem, ext = fileName[:dot], fileName[dot+1:]
		if !validExtension(ext) {
			return "", "", "", false
		}
	}
	if len(stem) != p.ItemLength+p.SequenceLength {
		return "", "", "", false
	}
	var b strings.Builder
	b.Grow(p.ItemLength)
	for i := range p.ItemLength {
		c := stem[i]
		switch {
		case c >= '0' && c <= '9':
		case p.ItemClass == ItemAlnum && c >= 'a' && c <= 'z':
		case p.ItemClass == ItemAlnum && c >= 'A' && c <= 'Z':
			c += 'a' - 'A'
		default:
			return "", "", "", false
		}
		b.WriteByte(c)
	}
	seq = stem[p.ItemLength:]
	for i := range len(seq) {
		if seq[i] < '0' || seq[i] > '9' {
			return "", "", "", false
		}
	}
	item = b.String()
	if ValidateSubBucketName(item) != nil {
		return "", "", "", false
	}
	return item, seq, ext, true
}

// validExtension reports whether ext can be the extension of a name that is
// matched: 1 to MaxExtensionLength ASCII letters and digits.
func validExtension(ext string) bool {
	valid := len(ext) >= 1 && len(ext) <= MaxExtensionLength
	for i := 0; valid && i < len(ext); i++ {
		c := ext[i]
		valid = (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
	}
	return valid
}

// FileName returns the file name of a key: what follows its last slash, or
// the whole key when it has none.
func FileName(key string) string {
	return key[strings.LastIndexByte(key, '/')+1:]
}

// TransformRule copies each object of the bucket whose key begins with
// Prefix and whose file name fits Pattern into TargetBucket, as
// "<item>/<uuid>[.<ext>]" (TargetKey): into the sub-bucket named by the
// item, which is made when it is missing and reused when it is there. With
// a TargetSubBucket p the copy goes to "p/<item>/<uuid>[.<ext>]", and the
// item is the nested sub-bucket "p/<item>" (ADR-0045). With a TargetPrefix
// q and a TargetSuffix s (PLAN Goal AQ) the copy goes to
// "[p/][q/]<item>[/s]/<uuid>[.<ext>]": every level of q, the item and every
// level of s are sub-buckets made when missing; p never is.
type TransformRule struct {
	// ID names the rule: 32 lower-case hex characters, given by the server
	// (NewTransformRuleID). It is part of what the name of a copy is made
	// from, so that the name cannot be guessed from the source's.
	ID string `json:"id"`
	// Label is what the rule is called, for people: at most
	// MaxTransformLabel bytes.
	Label string `json:"label,omitempty"`
	// Enabled says whether the rule is applied.
	Enabled bool `json:"enabled"`
	// Prefix selects the keys the rule is about; empty selects all.
	Prefix string `json:"prefix,omitempty"`
	// Pattern is what the file name of a key must fit.
	Pattern NamePattern `json:"pattern"`
	// TargetBucket is the bucket the copies go to.
	TargetBucket string `json:"target_bucket"`
	// TargetSubBucket is the path of the sub-bucket of TargetBucket the
	// copies go into (ADR-0045): 1 to MaxSubBucketDepth-1 segments, so that
	// the item's sub-bucket below it can be made; empty for the bucket
	// itself. A rule with one makes its document version 2.
	TargetSubBucket string `json:"target_sub_bucket,omitempty"`
	// TargetPrefix is a path of sub-buckets between the target sub-bucket
	// (or the bucket) and the item: one or more names a sub-bucket can
	// have, joined by '/'; empty for none. Its levels are made when they
	// are missing. A rule with one makes its document version 3.
	TargetPrefix string `json:"target_prefix,omitempty"`
	// TargetSuffix is a path of sub-buckets below the item, which the copy
	// goes into: one or more names a sub-bucket can have, joined by '/';
	// empty for none. Its levels are made when they are missing. A rule
	// with one makes its document version 3.
	TargetSuffix string `json:"target_suffix,omitempty"`
}

// NewTransformRuleID returns a new ID of a rule: 16 random bytes, in hex.
func NewTransformRuleID(entropy io.Reader) (string, error) {
	var b [transformRuleIDLength / 2]byte
	if _, err := io.ReadFull(entropy, b[:]); err != nil {
		return "", fmt.Errorf("bucket.NewTransformRuleID: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// validTransformRuleID reports whether id has the form of a rule's ID.
func validTransformRuleID(id string) bool {
	valid := len(id) == transformRuleIDLength
	for i := 0; valid && i < len(id); i++ {
		c := id[i]
		valid = (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
	}
	return valid
}

// validText reports whether s is UTF-8 of at most limit bytes with no
// control character.
func validText(s string, limit int) bool {
	if len(s) > limit || !utf8.ValidString(s) {
		return false
	}
	return strings.IndexFunc(s, unicode.IsControl) < 0
}

// Validate reports whether the rule can be kept. The error wraps
// domain.ErrInvalidArgument and does not repeat the rule's texts. A target
// prefix and a target suffix are each a path of names a sub-bucket can
// have, and the deepest sub-bucket a copy goes into -
// "[p/][q/]<item>[/s]" with an item of the pattern's length - is at most
// MaxSubBucketPathBytes (PLAN Goal AQ): the byte bound of a sub-bucket
// without a limit of depth (ADR-0047), which keeps a copy's key within S3's
// 1024 bytes. How many levels that is, is the deployment's setting to judge.
func (r TransformRule) Validate() error {
	switch {
	case !validTransformRuleID(r.ID):
		return invalidTransformations("a rule's ID is %d lower-case hex characters", transformRuleIDLength)
	case !validText(r.Label, MaxTransformLabel):
		return invalidTransformations("a label is at most %d bytes of text", MaxTransformLabel)
	case len(r.Prefix) > MaxTransformPrefix || !utf8.ValidString(r.Prefix):
		return invalidTransformations("a prefix is at most %d bytes of UTF-8", MaxTransformPrefix)
	case ValidateName(r.TargetBucket) != nil:
		return invalidTransformations("the target is not a bucket name")
	case r.TargetSubBucket != "" && ValidateSubBucketPath(r.TargetSubBucket, MaxSubBucketDepth-1) != nil:
		// A path too deep can never be a target, whatever the setting: it is
		// refused as one that cannot be.
		return invalidTransformations("the target sub-bucket is a path of 1 to %d segments, each a name a sub-bucket can have", MaxSubBucketDepth-1)
	case r.TargetPrefix != "" && validSegments(r.TargetPrefix) != nil:
		return invalidTransformations("the target prefix is a path of segments joined by '/', each a name a sub-bucket can have")
	case r.TargetSuffix != "" && validSegments(r.TargetSuffix) != nil:
		return invalidTransformations("the target suffix is a path of segments joined by '/', each a name a sub-bucket can have")
	}
	if err := r.Pattern.Validate(); err != nil {
		return err
	}
	if n := len(r.TargetSubBucketPath(strings.Repeat("0", r.Pattern.ItemLength))); n > MaxSubBucketPathBytes {
		return invalidTransformations("the sub-buckets a copy goes into would be a path of %d bytes, and a sub-bucket's is at most %d", n, MaxSubBucketPathBytes)
	}
	return nil
}

// MatchKey reports whether the rule is about a key - the key begins with
// the rule's prefix and its file name fits the pattern - and returns the
// parts of the name as NamePattern.Match does. Whether the rule is enabled
// is for the caller to ask.
func (r TransformRule) MatchKey(key string) (item, seq, ext string, ok bool) {
	if !strings.HasPrefix(key, r.Prefix) {
		return "", "", "", false
	}
	return r.Pattern.Match(FileName(key))
}

// TargetSubBucketPath returns the path of the sub-bucket the copies of an
// item go into: "[<TargetSubBucket>/][<TargetPrefix>/]<item>[/<TargetSuffix>]",
// each part that is empty left out - the item alone for a rule with none.
func (r TransformRule) TargetSubBucketPath(item string) string {
	path := item
	if r.TargetPrefix != "" {
		path = r.TargetPrefix + "/" + path
	}
	if r.TargetSubBucket != "" {
		path = r.TargetSubBucket + "/" + path
	}
	if r.TargetSuffix != "" {
		path += "/" + r.TargetSuffix
	}
	return path
}

// TargetSubBuckets returns the sub-buckets a copy of an item needs, which
// are made when they are missing, outermost first: each level of
// TargetPrefix, the item, and each level of TargetSuffix, every one a full
// path under TargetSubBucket. The last is TargetSubBucketPath. The rule's
// TargetSubBucket and the levels above it are not among them: they are
// never made (ADR-0045).
func (r TransformRule) TargetSubBuckets(item string) []string {
	deepest := r.TargetSubBucketPath(item)
	above := len(r.TargetSubBucket)
	if above > 0 {
		above++ // and its slash
	}
	var levels []string
	for i := above; i < len(deepest); i++ {
		if deepest[i] == '/' {
			levels = append(levels, deepest[:i])
		}
	}
	return append(levels, deepest)
}

// TargetKey returns the key of the copy of a write under the rule:
// "<item>/<uuid>", with "."+ext when ext is not empty, under
// "<TargetSubBucket>/" when the rule has one, and with its TargetPrefix and
// TargetSuffix around the item (TargetSubBucketPath). They are paths only:
// the UUID is the same with them or without them. The UUID is one of
// RFC 9562 version 8, made from the SHA-256 of the rule's ID, the source
// bucket, key and dataID - the object.Version's DataID, which is generated
// for every write. The same write under the same rule always has the same
// copy, so a copy made twice is one key; another write of the key has
// another, also in a bucket that keeps no versions, where every write has
// the version ID "null" (ADR-0044).
func (r TransformRule) TargetKey(item, ext, sourceBucket, key, dataID string) string {
	name := r.TargetSubBucketPath(item) + "/" + transformUUID(r.ID, sourceBucket, key, dataID)
	if ext != "" {
		name += "." + ext
	}
	return name
}

// transformUUID returns the RFC 9562 version 8 UUID of a copy: the first 16
// bytes of the SHA-256 of each field with its length before it, the version
// nibble set to 8 and the variant bits to 10, written 8-4-4-4-12 in lower
// case. The lengths keep ("ab", "c") apart from ("a", "bc").
func transformUUID(fields ...string) string {
	h := sha256.New()
	var length [8]byte
	for _, field := range fields {
		binary.BigEndian.PutUint64(length[:], uint64(len(field)))
		h.Write(length[:])
		h.Write([]byte(field))
	}
	sum := h.Sum(nil)
	var u [16]byte
	copy(u[:], sum)
	u[6] = u[6]&0x0f | 0x80
	u[8] = u[8]&0x3f | 0x80
	var out [36]byte
	hex.Encode(out[0:8], u[0:4])
	out[8] = '-'
	hex.Encode(out[9:13], u[4:6])
	out[13] = '-'
	hex.Encode(out[14:18], u[6:8])
	out[18] = '-'
	hex.Encode(out[19:23], u[8:10])
	out[23] = '-'
	hex.Encode(out[24:36], u[10:16])
	return string(out[:])
}

// Transformations are the name transformations of a bucket.
type Transformations struct {
	// Version is the version of the document: DocumentVersion, which the
	// rules decide.
	Version int
	// Owner is who set the rules, as they authenticated: the copies are
	// made as them, an API key within its bound and stopped when it is
	// revoked. It names a user and a key's public ID, never a secret.
	Owner activity.Initiator
	// SetAt is when the rules were set.
	SetAt time.Time
	// Rules are the rules, 1 to MaxTransformRules, each ID once.
	Rules []TransformRule
}

// validOwner reports whether who can set rules: a user by the console or by
// an API key, or the root key - never the node itself.
func validOwner(who activity.Initiator) bool {
	if !validText(who.User, maxOwnerText) || !validText(who.AccessKeyID, maxOwnerText) || who.Service != "" {
		return false
	}
	switch who.Via {
	case activity.ViaConsole:
		return who.User != "" && who.AccessKeyID == ""
	case activity.ViaAPIKey:
		return who.User != "" && who.AccessKeyID != ""
	case activity.ViaRoot:
		return who.User == "" && who.AccessKeyID != ""
	}
	return false
}

// DocumentVersion returns the version of the document the rules make:
// TransformationsVersion3 when a rule has a target prefix or a target
// suffix, else TransformationsVersion2 when a rule has a target sub-bucket,
// and TransformationsVersion when none has.
func (t Transformations) DocumentVersion() int {
	version := TransformationsVersion
	for _, rule := range t.Rules {
		switch {
		case rule.TargetPrefix != "" || rule.TargetSuffix != "":
			return TransformationsVersion3
		case rule.TargetSubBucket != "":
			version = TransformationsVersion2
		}
	}
	return version
}

// Validate reports whether the transformations can be kept: among the rest,
// Version is DocumentVersion. The error wraps domain.ErrInvalidArgument.
func (t Transformations) Validate() error {
	switch {
	case t.Version != t.DocumentVersion():
		return invalidTransformations("version %d, and the rules are of version %d", t.Version, t.DocumentVersion())
	case !validOwner(t.Owner):
		return invalidTransformations("the owner is a user or the root key")
	case t.SetAt.IsZero():
		return invalidTransformations("no time they were set")
	case len(t.Rules) == 0 || len(t.Rules) > MaxTransformRules:
		return invalidTransformations("needs 1 to %d rules", MaxTransformRules)
	}
	ids := make(map[string]bool, len(t.Rules))
	for i, rule := range t.Rules {
		if err := rule.Validate(); err != nil {
			return fmt.Errorf("rule %d: %w", i, err)
		}
		if ids[rule.ID] {
			return invalidTransformations("rule %d: its ID is used twice", i)
		}
		ids[rule.ID] = true
	}
	return nil
}

// Rule returns the rule of an ID.
func (t Transformations) Rule(id string) (TransformRule, bool) {
	for _, rule := range t.Rules {
		if rule.ID == id {
			return rule, true
		}
	}
	return TransformRule{}, false
}

type transformOwnerDocument struct {
	User          string    `json:"user,omitempty"`
	UserCreatedAt time.Time `json:"user_created_at,omitzero"`
	AccessKeyID   string    `json:"access_key_id,omitempty"`
	Via           string    `json:"via"`
}

type transformationsDocument struct {
	Version int                    `json:"version"`
	Owner   transformOwnerDocument `json:"owner"`
	SetAt   time.Time              `json:"set_at"`
	Rules   []TransformRule        `json:"rules"`
}

// Document returns the transformations as the document that is stored: at
// most MaxConfigBytes, of version 1 when no rule has a target sub-bucket -
// the bytes entry schema 11 stores - of version 2 when one has, and of
// version 3 when a rule has a target prefix or suffix.
func (t Transformations) Document() ([]byte, error) {
	if err := t.Validate(); err != nil {
		return nil, err
	}
	document, err := json.Marshal(transformationsDocument{
		Version: t.Version,
		Owner: transformOwnerDocument{
			User: t.Owner.User, UserCreatedAt: t.Owner.UserCreatedAt,
			AccessKeyID: t.Owner.AccessKeyID, Via: string(t.Owner.Via),
		},
		SetAt: t.SetAt,
		Rules: t.Rules,
	})
	if err != nil {
		return nil, fmt.Errorf("bucket.Transformations.Document: %w", err)
	}
	if len(document) > MaxConfigBytes {
		return nil, invalidTransformations("the document is longer than %d bytes", MaxConfigBytes)
	}
	return document, nil
}

// ParseTransformations reads a stored document of version 1, 2 or 3. An empty
// document is no transformations. A document whose version is not the one
// Document writes for its rules is refused. The error wraps
// domain.ErrInvalidArgument, or domain.ErrUnsupportedFormat for a document of
// a version this code does not know.
func ParseTransformations(document []byte) (Transformations, error) {
	if len(document) == 0 {
		return Transformations{}, nil
	}
	if len(document) > MaxConfigBytes {
		return Transformations{}, invalidTransformations("the document is longer than %d bytes", MaxConfigBytes)
	}
	var doc transformationsDocument
	decoder := json.NewDecoder(strings.NewReader(string(document)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&doc); err != nil {
		return Transformations{}, invalidTransformations("%v", err)
	}
	if decoder.More() {
		return Transformations{}, invalidTransformations("something follows the document")
	}
	if doc.Version != TransformationsVersion && doc.Version != TransformationsVersion2 && doc.Version != TransformationsVersion3 {
		return Transformations{}, fmt.Errorf("%w: transformations of version %d", domain.ErrUnsupportedFormat, doc.Version)
	}
	t := Transformations{
		Version: doc.Version,
		Owner: activity.Initiator{
			User: doc.Owner.User, UserCreatedAt: doc.Owner.UserCreatedAt,
			AccessKeyID: doc.Owner.AccessKeyID, Via: activity.Via(doc.Owner.Via),
		},
		SetAt: doc.SetAt,
		Rules: doc.Rules,
	}
	if err := t.Validate(); err != nil {
		return Transformations{}, err
	}
	return t, nil
}

// TransformationsDocumentVersion returns the version of a stored document of
// transformations, after reading it whole as ParseTransformations does: 1, 2
// or 3, and 0 for an empty document, which is none. The state machine asks
// it to refuse a document of version 2 where entry schema 12 is not applied
// (ADR-0045), and one of version 3 where entry schema 14 is not (PLAN Goal
// AQ). The error is ParseTransformations'.
func TransformationsDocumentVersion(document []byte) (int, error) {
	t, err := ParseTransformations(document)
	if err != nil {
		return 0, err
	}
	return t.Version, nil
}
