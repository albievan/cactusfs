// Package search is the language of the search field: what somebody types,
// and whether a name answers to it.
//
// A query is one of three things. Plain text is found anywhere in a name,
// whatever its case. Text with * or ? in it is a pattern for the whole name:
// * stands for any run of characters, the separator of a key included, and ?
// for exactly one. Text that begins with "rx:" is a regular expression in
// the syntax of RE2, taken as written - case and all - and found anywhere in
// a name unless it anchors itself.
//
// Before the query a scope may say what kind of thing is looked for:
// "bucket:" for buckets and sub-buckets, "obj:" for objects; without one,
// everything is. The scope word is read whatever its case, and spaces may
// follow its colon: "Bucket: rx:^inv" is a regular expression looked for
// among buckets and sub-buckets.
//
// Every query becomes one regular expression of RE2, whose matching takes
// time linear in the name however the pattern is written: there is nothing
// in it that backtracks.
package search

import (
	"fmt"
	"regexp"
	"regexp/syntax"
	"strings"
	"unicode/utf8"

	"github.com/albievan/cactusfs/internal/domain"
)

// Kind says how a query is read.
type Kind string

// The kinds of query.
const (
	Substring Kind = "substring"
	Wildcard  Kind = "wildcard"
	Regex     Kind = "regex"
)

// RegexPrefix begins a query that is a regular expression.
const RegexPrefix = "rx:"

// Scope says what kind of thing a query looks for.
type Scope string

// The scopes of a query.
const (
	// ScopeAll looks for buckets, sub-buckets and objects: a query without
	// a scope word.
	ScopeAll Scope = "all"
	// ScopeBuckets looks for buckets and sub-buckets only.
	ScopeBuckets Scope = "bucket"
	// ScopeObjects looks for objects only.
	ScopeObjects Scope = "obj"
)

// The words that begin a query with a scope, read whatever their case.
const (
	// BucketScopePrefix begins a query for buckets and sub-buckets.
	BucketScopePrefix = "bucket:"
	// ObjectScopePrefix begins a query for objects.
	ObjectScopePrefix = "obj:"
)

// Bounds of a query.
const (
	// MaxLength is the longest query, in bytes.
	MaxLength = 256
	// maxProgram bounds the compiled form of a regular expression: a short
	// pattern can ask for a large program with counted repetitions.
	maxProgram = 4096
)

// Query is a parsed query. The zero value matches nothing.
type Query struct {
	kind  Kind
	scope Scope
	text  string
	re    *regexp.Regexp
}

// Parse reads what was typed into the search field: a scope, when it begins
// with one, and the query. The error wraps domain.ErrInvalidArgument and
// says, for a regular expression, what the matter with it is.
func Parse(typed string) (Query, error) {
	text := strings.TrimSpace(typed)
	switch {
	case text == "":
		return Query{}, fmt.Errorf("%w: nothing to search for", domain.ErrInvalidArgument)
	case len(text) > MaxLength:
		return Query{}, fmt.Errorf("%w: a search is at most %d bytes", domain.ErrInvalidArgument, MaxLength)
	case !utf8.ValidString(text):
		return Query{}, fmt.Errorf("%w: a search is text", domain.ErrInvalidArgument)
	}
	scope, rest, word := cutScope(text)
	if word != "" && rest == "" {
		return Query{}, fmt.Errorf("%w: %s is followed by what to search for", domain.ErrInvalidArgument, word)
	}
	q, err := parseQuery(rest)
	if err != nil {
		return Query{}, err
	}
	q.scope = scope
	return q, nil
}

// cutScope takes the scope word off the front of a query that begins with
// one, whatever its case, and the spaces after it. It returns the scope,
// what follows, and the word as it was typed - empty when there was none.
func cutScope(text string) (scope Scope, rest, word string) {
	for _, s := range []struct {
		prefix string
		scope  Scope
	}{{BucketScopePrefix, ScopeBuckets}, {ObjectScopePrefix, ScopeObjects}} {
		if len(text) >= len(s.prefix) && strings.EqualFold(text[:len(s.prefix)], s.prefix) {
			return s.scope, strings.TrimSpace(text[len(s.prefix):]), text[:len(s.prefix)]
		}
	}
	return ScopeAll, text, ""
}

// parseQuery reads a query without its scope: text, a wildcard or a regular
// expression. text is trimmed and not empty.
func parseQuery(text string) (Query, error) {
	if pattern, ok := strings.CutPrefix(text, RegexPrefix); ok {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			return Query{}, fmt.Errorf("%w: %s is followed by a regular expression", domain.ErrInvalidArgument, RegexPrefix)
		}
		re, err := compile(pattern)
		if err != nil {
			return Query{}, err
		}
		return Query{kind: Regex, text: pattern, re: re}, nil
	}
	if strings.ContainsAny(text, "*?") {
		var pattern strings.Builder
		pattern.WriteString("(?is)^")
		for _, r := range text {
			switch r {
			case '*':
				pattern.WriteString(".*")
			case '?':
				pattern.WriteString(".")
			default:
				pattern.WriteString(regexp.QuoteMeta(string(r)))
			}
		}
		pattern.WriteString("$")
		re, err := compile(pattern.String())
		if err != nil {
			return Query{}, err
		}
		return Query{kind: Wildcard, text: text, re: re}, nil
	}
	re, err := compile("(?is)" + regexp.QuoteMeta(text))
	if err != nil {
		return Query{}, err
	}
	return Query{kind: Substring, text: text, re: re}, nil
}

// compile compiles a pattern, within the bound on its program.
func compile(pattern string) (*regexp.Regexp, error) {
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil, fmt.Errorf("%w: regular expression: %s", domain.ErrInvalidArgument, err.Error())
	}
	program, err := syntax.Compile(parsed.Simplify())
	if err != nil {
		return nil, fmt.Errorf("%w: regular expression: %s", domain.ErrInvalidArgument, err.Error())
	}
	if len(program.Inst) > maxProgram {
		return nil, fmt.Errorf("%w: regular expression: it asks for too much repetition", domain.ErrInvalidArgument)
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("%w: regular expression: %s", domain.ErrInvalidArgument, err.Error())
	}
	return re, nil
}

// Kind returns how the query is read.
func (q Query) Kind() Kind { return q.kind }

// Scope returns what kind of thing the query looks for. The zero query has
// no scope.
func (q Query) Scope() Scope { return q.scope }

// Buckets reports whether the query looks for buckets and sub-buckets.
func (q Query) Buckets() bool { return q.scope == ScopeAll || q.scope == ScopeBuckets }

// Objects reports whether the query looks for objects.
func (q Query) Objects() bool { return q.scope == ScopeAll || q.scope == ScopeObjects }

// Text returns the query without its scope and what marked its kind.
func (q Query) Text() string { return q.text }

// Match reports whether a name - of a bucket, or the key of an object -
// answers to the query.
func (q Query) Match(name string) bool {
	return q.re != nil && q.re.MatchString(name)
}
