package bucket

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// The name builder (PLAN Goal AS, ADR-0049): a file name described as
// ordered parts, each of a fixed number of characters or "the rest", each
// with a class of character and a role - the item, a sub-bucket, the
// sequence, something ignored, or fixed text. It covers "the first N
// characters are the item" and "the last N characters are a sub-bucket, or
// ignored", and a legacy NamePattern is one of its shapes
// (NamePattern.Builder). It is no regular expression: a name is matched in
// one pass over it, in time linear in its length.

// Bounds of a name builder.
const (
	// MaxNameParts is how many parts a builder can have.
	MaxNameParts = 12
	// MaxSubParts is how many parts of a builder can be sub-buckets: the
	// placeholders {sub1} to {sub8} of a target template.
	MaxSubParts = 8
	// MaxLiteralLength is the longest fixed text of a literal part, in
	// characters.
	MaxLiteralLength = 16
	// MaxRestLength is the most characters a part can take, "the rest"
	// included, and the most the stem of a name a builder matches can need.
	MaxRestLength = 255
)

// CharClass is what the characters of a part may be.
type CharClass string

// The classes of character.
const (
	// CharDigits is the ASCII digits only.
	CharDigits CharClass = "digits"
	// CharAlnum is ASCII letters and digits; in an item and a sub-bucket the
	// letters are lower-cased, so that they can name a sub-bucket.
	CharAlnum CharClass = "alnum"
	// CharAny is any character but a control character and '/'; only a part
	// that is ignored may be of it.
	CharAny CharClass = "any"
)

// PartRole is what a part of a name is used as.
type PartRole string

// The roles of a part.
const (
	// RoleItem is the item: the sub-bucket the copy goes into, the
	// placeholder {item}.
	RoleItem PartRole = "item"
	// RoleSub is a sub-bucket of the target template: the k-th part of this
	// role is the placeholder {subk}.
	RoleSub PartRole = "sub"
	// RoleSequence is the sequence of the name: the placeholder {seq} and
	// the copy's MetaSequence.
	RoleSequence PartRole = "seq"
	// RoleIgnore is matched by its class and length and then left out.
	RoleIgnore PartRole = "ignore"
	// RoleLiteral is fixed text the name must have there, as it is written.
	RoleLiteral PartRole = "literal"
)

// ItemSource is where the item of a name is taken from.
type ItemSource string

// The sources of an item.
const (
	// ItemFromName takes the item from the part of the name of role item.
	ItemFromName ItemSource = "name"
	// ItemFromFolder takes the item from the key: the first sub-bucket below
	// the rule's scope. The name then has no part of role item.
	ItemFromFolder ItemSource = "folder"
)

// NamePart is one part of a name: Length characters, or the rest of the
// stem when Rest is set, of Class, used as Role. A literal has Text and no
// class; its length is that of its text.
type NamePart struct {
	// Length is how many characters the part has: 1 to its role's bound,
	// 0 for "the rest" and for a literal (whose Length may also be the
	// length of its text).
	Length int `json:"length,omitempty"`
	// Rest says that the part takes what the fixed parts leave of the stem:
	// at least one character, and at most its role's bound. One part at
	// most.
	Rest bool `json:"rest,omitempty"`
	// Class is what the characters may be; empty for a literal.
	Class CharClass `json:"class,omitempty"`
	// Role is what the part is used as.
	Role PartRole `json:"role"`
	// Text is the fixed text of a literal: 1 to MaxLiteralLength ASCII
	// letters, digits, '_' and '-'. Empty for every other role.
	Text string `json:"text,omitempty"`
}

// NameBuilder describes the file names a rule is about: the stem in Parts,
// in order, and the extension as Extension says (as for a NamePattern). The
// item comes from the name or, with ItemFrom ItemFromFolder, from the key.
type NameBuilder struct {
	// Parts are the parts of the stem, 1 to MaxNameParts, in order.
	Parts []NamePart `json:"parts"`
	// Extension is what is asked of the extension.
	Extension ExtensionRule `json:"extension"`
	// ItemFrom is where the item is taken from; empty is ItemFromName.
	ItemFrom ItemSource `json:"item_from,omitempty"`
}

// NameMatch is what a builder found in a name.
type NameMatch struct {
	// Item is the item, its letters lower-cased; empty when the item comes
	// from the folder.
	Item string
	// Seq is the sequence, as it was written; empty when the builder has no
	// sequence.
	Seq string
	// Subs are the sub-buckets, in the order of their parts, their letters
	// lower-cased: Subs[k-1] is {subk}.
	Subs []string
	// Ext is the extension as it was written, without its dot; empty for a
	// name without one.
	Ext string
	// Parts is the text each part matched, as it was written, in the order
	// of the parts: joined, they are the stem.
	Parts []string
}

// fromFolder reports whether the item comes from the key.
func (b NameBuilder) fromFolder() bool { return b.ItemFrom == ItemFromFolder }

// maxPartLength returns the most characters a part of a role can take.
func maxPartLength(role PartRole) int {
	switch role {
	case RoleItem, RoleSub:
		return MaxItemLength
	case RoleSequence:
		return MaxSequenceLength
	}
	return MaxRestLength
}

// validLiteral reports whether text can be a literal part: 1 to
// MaxLiteralLength ASCII letters, digits, '_' and '-'.
func validLiteral(text string) bool {
	valid := len(text) >= 1 && len(text) <= MaxLiteralLength
	for i := 0; valid && i < len(text); i++ {
		c := text[i]
		valid = (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
	}
	return valid
}

// validatePart reports whether a part can be kept, on its own.
func validatePart(p NamePart) error {
	if p.Role == RoleLiteral {
		switch {
		case !validLiteral(p.Text):
			return invalidTransformations("a literal part is 1 to %d letters, digits, '_' and '-'", MaxLiteralLength)
		case p.Rest || p.Class != "" || (p.Length != 0 && p.Length != len(p.Text)):
			return invalidTransformations("a literal part has text only: no class, and no length but its text's")
		}
		return nil
	}
	switch p.Role {
	case RoleItem, RoleSub, RoleSequence, RoleIgnore:
	default:
		return invalidTransformations("a part is an item, a sub-bucket, a sequence, ignored or a literal")
	}
	switch {
	case p.Text != "":
		return invalidTransformations("only a literal part has text")
	case p.Rest && p.Length != 0:
		return invalidTransformations("a part that takes the rest has no length")
	case !p.Rest && (p.Length < 1 || p.Length > maxPartLength(p.Role)):
		return invalidTransformations("a %s part has 1 to %d characters", p.Role, maxPartLength(p.Role))
	}
	switch p.Class {
	case CharDigits:
	case CharAlnum:
		if p.Role == RoleSequence {
			return invalidTransformations("a sequence is of digits")
		}
	case CharAny:
		if p.Role != RoleIgnore {
			return invalidTransformations("only a part that is ignored may be of any character")
		}
	default:
		return invalidTransformations("a part is of digits, of letters and digits, or of any character")
	}
	return nil
}

// Validate reports whether the builder can be kept: 1 to MaxNameParts valid
// parts, at most one of them the rest; the item exactly once when it comes
// from the name, and never when it comes from the folder; at most one
// sequence, of digits; at most MaxSubParts sub-buckets; only an ignored part
// of any character; and a shortest stem of at most MaxRestLength
// characters. The error wraps domain.ErrInvalidArgument.
func (b NameBuilder) Validate() error {
	switch {
	case len(b.Parts) == 0 || len(b.Parts) > MaxNameParts:
		return invalidTransformations("a name has 1 to %d parts", MaxNameParts)
	case b.Extension != ExtensionRequired && b.Extension != ExtensionOptional && b.Extension != ExtensionNone:
		return invalidTransformations("an extension is required, optional or none")
	case b.ItemFrom != "" && b.ItemFrom != ItemFromName && b.ItemFrom != ItemFromFolder:
		return invalidTransformations("the item comes from the name or from the folder")
	}
	var rests, items, seqs, subs, shortest int
	for _, p := range b.Parts {
		if err := validatePart(p); err != nil {
			return err
		}
		switch p.Role {
		case RoleItem:
			items++
		case RoleSequence:
			seqs++
		case RoleSub:
			subs++
		}
		switch {
		case p.Rest:
			rests++
			shortest++
		case p.Role == RoleLiteral:
			shortest += len(p.Text)
		default:
			shortest += p.Length
		}
	}
	switch {
	case rests > 1:
		return invalidTransformations("one part at most takes the rest")
	case b.fromFolder() && items != 0:
		return invalidTransformations("an item from the folder has no part in the name")
	case !b.fromFolder() && items != 1:
		return invalidTransformations("a name has one item")
	case seqs > 1:
		return invalidTransformations("a name has one sequence at most")
	case subs > MaxSubParts:
		return invalidTransformations("a name has %d sub-buckets at most", MaxSubParts)
	case shortest > MaxRestLength:
		return invalidTransformations("the parts need more than %d characters", MaxRestLength)
	}
	return nil
}

// Subs returns how many parts of the builder are sub-buckets.
func (b NameBuilder) Subs() int {
	n := 0
	for _, p := range b.Parts {
		if p.Role == RoleSub {
			n++
		}
	}
	return n
}

// HasSequence reports whether a part of the builder is the sequence.
func (b NameBuilder) HasSequence() bool {
	for _, p := range b.Parts {
		if p.Role == RoleSequence {
			return true
		}
	}
	return false
}

// part returns the first part of a role, and whether there is one.
func (b NameBuilder) part(role PartRole) (NamePart, bool) {
	for _, p := range b.Parts {
		if p.Role == role {
			return p, true
		}
	}
	return NamePart{}, false
}

// classAccepts reports whether a character is of a class.
func classAccepts(class CharClass, r rune) bool {
	switch class {
	case CharDigits:
		return r >= '0' && r <= '9'
	case CharAlnum:
		return (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
	case CharAny:
		return r != '/' && r != utf8.RuneError && !unicode.IsControl(r)
	}
	return false
}

// Match reports whether a file name - the last segment of a key - fits the
// builder, and returns what it found. The extension is split off at the
// last dot as NamePattern.Match does; the stem is then cut into the parts in
// one pass, counted in characters, "the rest" taking what the fixed parts
// leave (1 to its role's bound). An item or sub-bucket that cannot name a
// sub-bucket is not matched; a literal is matched as it is written. A
// builder that is not valid matches nothing.
func (b NameBuilder) Match(fileName string) (NameMatch, bool) {
	if b.Validate() != nil || !utf8.ValidString(fileName) {
		return NameMatch{}, false
	}
	stem, ext := fileName, ""
	dot := strings.LastIndexByte(fileName, '.')
	switch {
	case dot < 0 && b.Extension == ExtensionRequired:
		return NameMatch{}, false
	case dot >= 0 && b.Extension == ExtensionNone:
		return NameMatch{}, false
	case dot >= 0:
		stem, ext = fileName[:dot], fileName[dot+1:]
		if !validExtension(ext) {
			return NameMatch{}, false
		}
	}
	chars := utf8.RuneCountInString(stem)
	fixed, rest := 0, -1
	for i, p := range b.Parts {
		switch {
		case p.Rest:
			rest = i
		case p.Role == RoleLiteral:
			fixed += len(p.Text)
		default:
			fixed += p.Length
		}
	}
	restLength := chars - fixed
	switch {
	case rest < 0 && restLength != 0:
		return NameMatch{}, false
	case rest >= 0 && (restLength < 1 || restLength > maxPartLength(b.Parts[rest].Role)):
		return NameMatch{}, false
	}
	m := NameMatch{Ext: ext, Parts: make([]string, 0, len(b.Parts))}
	at := 0 // a byte offset into stem
	for i, p := range b.Parts {
		if p.Role == RoleLiteral {
			if !strings.HasPrefix(stem[at:], p.Text) {
				return NameMatch{}, false
			}
			m.Parts = append(m.Parts, p.Text)
			at += len(p.Text)
			continue
		}
		length := p.Length
		if i == rest {
			length = restLength
		}
		start := at
		var lower strings.Builder
		for range length {
			r, size := utf8.DecodeRuneInString(stem[at:])
			if !classAccepts(p.Class, r) {
				return NameMatch{}, false
			}
			if r >= 'A' && r <= 'Z' {
				r += 'a' - 'A'
			}
			if p.Role == RoleItem || p.Role == RoleSub {
				lower.WriteRune(r)
			}
			at += size
		}
		text := stem[start:at]
		m.Parts = append(m.Parts, text)
		switch p.Role {
		case RoleItem:
			m.Item = lower.String()
			if ValidateSubBucketName(m.Item) != nil {
				return NameMatch{}, false
			}
		case RoleSub:
			sub := lower.String()
			if ValidateSubBucketName(sub) != nil {
				return NameMatch{}, false
			}
			m.Subs = append(m.Subs, sub)
		case RoleSequence:
			m.Seq = text
		}
	}
	return m, true
}

// Builder returns the name builder that matches what the pattern matches:
// an item of ItemLength characters of its class, then - when SequenceLength
// is not 0 - a sequence of that many digits, with the pattern's extension
// rule and the item from the name. A property test holds the two to the
// same answers.
func (p NamePattern) Builder() NameBuilder {
	parts := []NamePart{{Length: p.ItemLength, Class: CharClass(p.ItemClass), Role: RoleItem}}
	if p.SequenceLength != 0 {
		parts = append(parts, NamePart{Length: p.SequenceLength, Class: CharDigits, Role: RoleSequence})
	}
	return NameBuilder{Parts: parts, Extension: p.Extension, ItemFrom: ItemFromName}
}
