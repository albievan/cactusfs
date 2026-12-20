package bucket

import (
	"strconv"
	"strings"
)

// The target template (PLAN Goal AS, ADR-0049): where a copy goes below its
// target bucket and target sub-bucket, and what it is called, written as
// text such as "{sub1}/{item}/{item}_{n:4}.{ext}". Its grammar is closed:
//
//   - segments are joined by '/'; the last is the file name, the others are
//     directories - sub-buckets, made when they are missing;
//   - a placeholder is {item}, {seq}, {sub1} to {sub8}, {n}, {n:W} (the
//     number padded with zeros to W digits, W 1 to 9), {uuid}, or .{ext} -
//     the extension with its dot, both left out when the name has none, and
//     only at the end of the file name;
//   - the text of a directory is lower-case letters, digits and '-'; that of
//     the file name ASCII letters, digits, '.', '_' and '-'.
//
// Every directory a template renders is a sub-bucket name and its file name
// is portable (ValidatePortableName), whatever the values of a match: that
// is checked once, from the bounds of the builder, when it is parsed. So is
// that two copies of a rule never share a name: the file name holds {uuid},
// or {n} with {item} in the template, each alone between separators ('/',
// '_', '.', the ends), so that the item and the number can be read back from
// the key.

// Bounds of a target template.
const (
	// MaxTargetTemplateLength is the longest template, in bytes.
	MaxTargetTemplateLength = 1024
	// MaxTargetKeyBytes is the longest key a template may render: S3's.
	MaxTargetKeyBytes = 1024
	// MaxNumberWidth is the widest padding of {n:W}.
	MaxNumberWidth = 9
	// maxNumberDigits is how many digits the largest number has: that of a
	// uint64.
	maxNumberDigits = 20
	// uuidLength is the length of the UUID of a copy, written 8-4-4-4-12.
	uuidLength = 36
)

// tokenKind is what a token of a template is.
type tokenKind int

const (
	tokenLiteral tokenKind = iota
	tokenItem
	tokenSeq
	tokenSub
	tokenNumber
	tokenUUID
	tokenExt
)

// templateToken is a literal or a placeholder of a template.
type templateToken struct {
	kind tokenKind
	// text is a literal's text.
	text string
	// index is k of {subk}, and W of {n:W} (0 for {n}).
	index int
	// minLen and maxLen bound the bytes the token renders.
	minLen, maxLen int
	// class is what the characters a placeholder renders are: the class of
	// its part (CharAlnum for an item from the folder, which may also hold
	// '-'), CharDigits for {seq} and {n}.
	class CharClass
}

// TargetTemplate is a target template that ParseTargetTemplate accepted for
// a name builder.
type TargetTemplate struct {
	source   string
	dirs     [][]templateToken
	file     []templateToken
	numbered bool
	maxKey   int
	// maxDirs is the most bytes the directories joined by '/' can have;
	// -1 for a template with none.
	maxDirs int
}

// TemplateValues are what a template is rendered with: a NameMatch's parts,
// the UUID of the copy and its number.
type TemplateValues struct {
	// Item is the item: NameMatch.Item, or the folder's name.
	Item string
	// Seq is NameMatch.Seq.
	Seq string
	// Subs are NameMatch.Subs.
	Subs []string
	// Ext is NameMatch.Ext, without its dot.
	Ext string
	// UUID is the UUID of the copy, 36 characters.
	UUID string
	// N is the number of the copy, from 1.
	N uint64
}

// DefaultTargetTemplate returns the template of the legacy layout of a copy
// (ADR-0044, ADR-0045, ADR-0047 item 10): "[<prefix>/]{item}[/<suffix>]/{uuid}.{ext}",
// below the rule's target sub-bucket. Rendered with a rule's UUID, it is
// TransformRule.TargetKey without the target sub-bucket.
func DefaultTargetTemplate(prefix, suffix string) string {
	template := "{item}"
	if prefix != "" {
		template = prefix + "/" + template
	}
	if suffix != "" {
		template += "/" + suffix
	}
	return template + "/{uuid}.{ext}"
}

// String returns the template as it was written.
func (t TargetTemplate) String() string { return t.source }

// Numbered reports whether the template holds {n}: whether its copies are
// numbered.
func (t TargetTemplate) Numbered() bool { return t.numbered }

// MaxKeyBytes returns the most bytes a key the template renders can have,
// at most MaxTargetKeyBytes.
func (t TargetTemplate) MaxKeyBytes() int { return t.maxKey }

// MaxDirBytes returns the most bytes the directories a template renders can
// have, joined by '/': at most MaxSubBucketPathBytes, and -1 for a template
// whose copies go into the target itself.
func (t TargetTemplate) MaxDirBytes() int { return t.maxDirs }

// Levels returns how many directories - levels of sub-buckets - the
// template renders.
func (t TargetTemplate) Levels() int { return len(t.dirs) }

// Render returns the directories and the file name of a copy. The values
// are a match of the builder the template was parsed for; with those, every
// directory is a sub-bucket name, the file name is portable and the key
// "<dirs joined by '/'>/<file>" has at most MaxKeyBytes bytes.
func (t TargetTemplate) Render(v TemplateValues) (dirs []string, file string) {
	dirs = make([]string, 0, len(t.dirs))
	for _, segment := range t.dirs {
		dirs = append(dirs, renderSegment(segment, v))
	}
	return dirs, renderSegment(t.file, v)
}

func renderSegment(tokens []templateToken, v TemplateValues) string {
	var b strings.Builder
	for _, token := range tokens {
		switch token.kind {
		case tokenLiteral:
			b.WriteString(token.text)
		case tokenItem:
			b.WriteString(v.Item)
		case tokenSeq:
			b.WriteString(v.Seq)
		case tokenSub:
			if token.index <= len(v.Subs) {
				b.WriteString(v.Subs[token.index-1])
			}
		case tokenNumber:
			n := strconv.FormatUint(v.N, 10)
			if pad := token.index - len(n); pad > 0 {
				b.WriteString(strings.Repeat("0", pad))
			}
			b.WriteString(n)
		case tokenUUID:
			b.WriteString(v.UUID)
		case tokenExt:
			if v.Ext != "" {
				b.WriteByte('.')
				b.WriteString(v.Ext)
			}
		}
	}
	return b.String()
}

// partBounds returns the least and the most bytes a part of the builder - or
// the item from the folder - renders.
func partBounds(p NamePart) (low, high int) {
	if p.Rest {
		return 1, maxPartLength(p.Role)
	}
	return p.Length, p.Length
}

// placeholder reads the placeholder named name ("item", "sub2", "n:4"...)
// for a builder.
func placeholder(name string, b NameBuilder) (templateToken, error) {
	switch {
	case name == "item":
		if b.fromFolder() {
			return templateToken{kind: tokenItem, minLen: 1, maxLen: MaxItemLength, class: CharAlnum}, nil
		}
		p, _ := b.part(RoleItem)
		low, high := partBounds(p)
		return templateToken{kind: tokenItem, minLen: low, maxLen: high, class: p.Class}, nil
	case name == "seq":
		p, ok := b.part(RoleSequence)
		if !ok {
			return templateToken{}, invalidTransformations("{seq} names a sequence, and the name has none")
		}
		low, high := partBounds(p)
		return templateToken{kind: tokenSeq, minLen: low, maxLen: high, class: CharDigits}, nil
	case name == "uuid":
		return templateToken{kind: tokenUUID, minLen: uuidLength, maxLen: uuidLength, class: CharAlnum}, nil
	case name == "n":
		return templateToken{kind: tokenNumber, minLen: 1, maxLen: maxNumberDigits, class: CharDigits}, nil
	case len(name) == 3 && name[:2] == "n:" && name[2] >= '1' && name[2] <= '0'+MaxNumberWidth:
		width := int(name[2] - '0')
		return templateToken{kind: tokenNumber, index: width, minLen: width, maxLen: maxNumberDigits, class: CharDigits}, nil
	case len(name) == 4 && name[:3] == "sub" && name[3] >= '1' && name[3] <= '0'+MaxSubParts:
		k := int(name[3] - '0')
		var subs []NamePart
		for _, p := range b.Parts {
			if p.Role == RoleSub {
				subs = append(subs, p)
			}
		}
		if k > len(subs) {
			return templateToken{}, invalidTransformations("{sub%d} names a sub-bucket part the name does not have", k)
		}
		low, high := partBounds(subs[k-1])
		return templateToken{kind: tokenSub, index: k, minLen: low, maxLen: high, class: subs[k-1].Class}, nil
	case name == "ext":
		return templateToken{}, invalidTransformations("the extension is written .{ext}, at the end of the file name")
	}
	return templateToken{}, invalidTransformations("a placeholder is {item}, {seq}, {sub1} to {sub%d}, {n}, {n:1} to {n:%d}, {uuid} or .{ext}", MaxSubParts, MaxNumberWidth)
}

// directoryByte reports whether c can be in the text of a directory.
func directoryByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-'
}

// tokenize reads one segment of a template.
func tokenize(segment string, b NameBuilder, isFile bool) ([]templateToken, error) {
	var tokens []templateToken
	literal := func(c byte) {
		if n := len(tokens); n > 0 && tokens[n-1].kind == tokenLiteral {
			tokens[n-1].text += string(c)
			tokens[n-1].minLen++
			tokens[n-1].maxLen++
			return
		}
		tokens = append(tokens, templateToken{kind: tokenLiteral, text: string(c), minLen: 1, maxLen: 1})
	}
	for i := 0; i < len(segment); {
		c := segment[i]
		switch {
		case strings.HasPrefix(segment[i:], ".{ext}"):
			if !isFile || i+len(".{ext}") != len(segment) {
				return nil, invalidTransformations("the extension .{ext} ends the file name")
			}
			tokens = append(tokens, templateToken{kind: tokenExt, minLen: 0, maxLen: 1 + MaxExtensionLength, class: CharAlnum})
			i += len(".{ext}")
		case c == '{':
			end := strings.IndexByte(segment[i:], '}')
			if end < 0 {
				return nil, invalidTransformations("a placeholder is not closed")
			}
			token, err := placeholder(segment[i+1:i+end], b)
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, token)
			i += end + 1
		case c == '}':
			return nil, invalidTransformations("a '}' closes no placeholder")
		case isFile && portableByte(c), !isFile && directoryByte(c):
			literal(c)
			i++
		case isFile:
			return nil, invalidTransformations("the text of a file name is ASCII letters, digits, '.', '_' and '-'")
		default:
			return nil, invalidTransformations("the text of a directory is lower-case letters, digits and '-': it names a sub-bucket")
		}
	}
	return tokens, nil
}

// segmentBounds returns the least and the most bytes tokens render.
func segmentBounds(tokens []templateToken) (low, high int) {
	for _, token := range tokens {
		low += token.minLen
		high += token.maxLen
	}
	return low, high
}

// separators part a segment into pieces: no value of a placeholder holds
// one.
const separators = "_."

// alone reports whether the placeholder at i is alone in its piece: between
// it and the separator or end of segment on each side there is literal text
// only, so that its value can be read back from a rendered key.
func alone(tokens []templateToken, i int) bool {
	for j := i - 1; j >= 0; j-- {
		token := tokens[j]
		if token.kind != tokenLiteral {
			return false
		}
		if strings.ContainsAny(token.text, separators) {
			break
		}
	}
	for j := i + 1; j < len(tokens); j++ {
		token := tokens[j]
		if token.kind == tokenExt {
			break // it begins with its dot, or renders nothing
		}
		if token.kind != tokenLiteral {
			return false
		}
		if strings.ContainsAny(token.text, separators) {
			break
		}
	}
	return true
}

// classAcceptsByte reports whether a placeholder of a class can render c,
// in lower case.
func classAcceptsByte(class CharClass, c byte) bool {
	switch class {
	case CharDigits:
		return c >= '0' && c <= '9'
	case CharAlnum:
		return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || c == '-'
	}
	return false
}

// canRender reports whether tokens can render name, in any case: a literal
// as it is, a placeholder as 1 or more characters of its class within its
// bounds. It is decided over the positions of the name, which is short.
func canRender(tokens []templateToken, name string) bool {
	// reach[p] is whether the first p bytes of name can be rendered by the
	// tokens seen so far.
	reach := make([]bool, len(name)+1)
	reach[0] = true
	for _, token := range tokens {
		next := make([]bool, len(name)+1)
		for p, ok := range reach {
			if !ok {
				continue
			}
			if token.kind == tokenLiteral {
				if end := p + len(token.text); end <= len(name) && strings.EqualFold(name[p:end], token.text) {
					next[end] = true
				}
				continue
			}
			for n := 0; n <= token.maxLen && p+n <= len(name); n++ {
				if n >= token.minLen {
					next[p+n] = true
				}
				if p+n < len(name) && !classAcceptsByte(token.class, name[p+n]) {
					break
				}
			}
		}
		reach = next
	}
	return reach[len(name)]
}

// ParseTargetTemplate reads a target template for the rules of a name
// builder, which must be valid. It refuses a template of more than
// MaxTargetTemplateLength bytes; an empty segment; a placeholder it does not
// know, {seq} for a builder without a sequence and {subk} beyond its
// sub-bucket parts; text a directory or a file name cannot have; .{ext}
// anywhere but at the end of the file name; a directory that could begin or
// end with '-' or pass 63 bytes, or whose text of its own could make it a
// name Windows reserves; a file name that could begin or end with a
// dot, pass MaxPortableNameBytes or be a name Windows reserves; a file name
// with neither {uuid} nor {n}, {n} without {item} in the template, or
// either not alone between separators; and a template whose directories
// could pass MaxSubBucketPathBytes or whose key could pass
// MaxTargetKeyBytes. The error wraps domain.ErrInvalidArgument.
func ParseTargetTemplate(s string, b NameBuilder) (TargetTemplate, error) {
	if err := b.Validate(); err != nil {
		return TargetTemplate{}, err
	}
	if len(s) == 0 || len(s) > MaxTargetTemplateLength {
		return TargetTemplate{}, invalidTransformations("a target template has 1 to %d bytes", MaxTargetTemplateLength)
	}
	segments := strings.Split(s, "/")
	t := TargetTemplate{source: s}
	itemAlone := false
	dirBytes := -1
	for i, segment := range segments {
		isFile := i == len(segments)-1
		if segment == "" {
			return TargetTemplate{}, invalidTransformations("a target template has no empty segment")
		}
		tokens, err := tokenize(segment, b, isFile)
		if err != nil {
			return TargetTemplate{}, err
		}
		for j, token := range tokens {
			switch token.kind {
			case tokenItem:
				itemAlone = itemAlone || alone(tokens, j)
			case tokenNumber:
				t.numbered = true
			}
		}
		_, high := segmentBounds(tokens)
		if isFile {
			t.file = tokens
			t.maxKey = dirBytes + 1 + high
			break
		}
		first, last := tokens[0], tokens[len(tokens)-1]
		switch {
		case first.kind == tokenLiteral && first.text[0] == '-',
			last.kind == tokenLiteral && last.text[len(last.text)-1] == '-':
			return TargetTemplate{}, invalidTransformations("a directory of a target template cannot begin or end with '-'")
		case high > MaxItemLength:
			return TargetTemplate{}, invalidTransformations("a directory of a target template can be %d bytes, and a sub-bucket's name is at most %d", high, MaxItemLength)
		}
		if err := checkDirectory(tokens); err != nil {
			return TargetTemplate{}, err
		}
		t.dirs = append(t.dirs, tokens)
		dirBytes += 1 + high
	}
	if err := t.checkFile(itemAlone); err != nil {
		return TargetTemplate{}, err
	}
	t.maxDirs = dirBytes
	switch {
	case dirBytes > MaxSubBucketPathBytes:
		return TargetTemplate{}, invalidTransformations("the directories of a target template can be %d bytes, and a sub-bucket's path is at most %d", dirBytes, MaxSubBucketPathBytes)
	case t.maxKey > MaxTargetKeyBytes:
		return TargetTemplate{}, invalidTransformations("a target template can make a key of %d bytes, and a key is at most %d", t.maxKey, MaxTargetKeyBytes)
	}
	return t, nil
}

// checkDirectory refuses a directory of a template with text of its own
// that could render a name Windows reserves ("con", "com{sub1}"): a copy
// under it could not be exported to Windows (ADR-0049 item 2). A directory
// that is a placeholder alone - a folder's item named "aux" - is the
// value's, not the template's: it is accepted, and trying a name warns of
// it. A directory has no dot, so the whole of it is its base.
func checkDirectory(tokens []templateToken) error {
	literal := false
	for _, token := range tokens {
		literal = literal || token.kind == tokenLiteral
	}
	if !literal {
		return nil
	}
	for _, name := range windowsReserved() {
		if canRender(tokens, name) {
			return invalidTransformations("a directory of a target template could be %s, which Windows reserves", strings.ToUpper(name))
		}
	}
	return nil
}

// checkFile judges the file name of a parsed template: portable whatever
// its values, and unique to its copy.
func (t TargetTemplate) checkFile(itemAlone bool) error {
	file := t.file
	first, last := file[0], file[len(file)-1]
	if last.kind == tokenExt && len(file) > 1 {
		last = file[len(file)-2]
	}
	_, high := segmentBounds(file)
	switch {
	case first.kind == tokenExt || (first.kind == tokenLiteral && first.text[0] == '.'):
		return invalidTransformations("the file name of a target template cannot begin with a dot")
	case last.kind == tokenLiteral && last.text[len(last.text)-1] == '.':
		return invalidTransformations("the file name of a target template cannot end with a dot")
	case high > MaxPortableNameBytes:
		return invalidTransformations("the file name of a target template can be %d bytes, and a file name is at most %d", high, MaxPortableNameBytes)
	}
	// The base of the name - before its first dot - is never a name Windows
	// reserves: no placeholder renders a dot, so the base is the tokens
	// before the first literal dot or .{ext}.
	var base []templateToken
	for _, token := range file {
		if token.kind == tokenExt {
			break
		}
		if token.kind == tokenLiteral {
			if before, _, found := strings.Cut(token.text, "."); found {
				if before != "" {
					base = append(base, templateToken{kind: tokenLiteral, text: before})
				}
				break
			}
		}
		base = append(base, token)
	}
	for _, name := range windowsReserved() {
		if canRender(base, name) {
			return invalidTransformations("the file name of a target template could be %s, which Windows reserves: put a '_' or '-' in it", strings.ToUpper(name))
		}
	}
	unique := false
	for i, token := range file {
		switch token.kind {
		case tokenUUID:
			unique = unique || alone(file, i)
		case tokenNumber:
			unique = unique || (itemAlone && alone(file, i))
		}
	}
	if !unique {
		return invalidTransformations("the file name of a target template holds {uuid}, or {n} with {item} in the template, each alone between '/', '_' or '.', so that no two copies share a name")
	}
	return nil
}
