package iam

import (
	"strings"
	"unicode/utf8"
)

// What links a policy to a bucket (PLAN Goal T, ADR-0035): which statements
// of an identity policy name the bucket or keys of it by their Resource
// patterns. A link says that a statement is about the bucket, not what it
// allows: its effect, actions and conditions are given with it, and what a
// request is allowed is the authorizer's to decide.

// ObjectsReach says how many keys of a bucket a pattern can name.
type ObjectsReach string

const (
	// ObjectsNone: no key of the bucket.
	ObjectsNone ObjectsReach = "none"
	// ObjectsSome: some keys of the bucket, not every one.
	ObjectsSome ObjectsReach = "some"
	// ObjectsAll: every key of the bucket.
	ObjectsAll ObjectsReach = "all"
)

// StatementLink is a statement of a policy that names a bucket or keys of it.
type StatementLink struct {
	// Index is the statement's place in the document, from 0.
	Index   int
	Sid     string
	Effect  Effect
	Actions []string
	// Resources are the patterns of the statement that name the bucket or
	// keys of it, in the order written.
	Resources []string
	// Conditional says that the statement holds only when its conditions do.
	Conditional bool
	// Bucket says that a pattern names the bucket itself.
	Bucket bool
	// Objects says how many keys of the bucket the patterns name.
	Objects ObjectsReach
}

// BucketLinks returns the statements of a document that name a bucket, or
// keys of it, in the order written; none when no statement does. A
// statement whose actions are all administrative is about no bucket, whatever
// its resources: an action is matched without regard to case, so a pattern
// is of S3 when it can name an action beginning "s3:".
func BucketLinks(doc Document, bucket string) []StatementLink {
	arn := s3ARNPrefix + bucket
	keys := arn + "/"
	var links []StatementLink
	for i, statement := range doc.Statements {
		if !namesS3(statement.Actions) {
			continue
		}
		link := StatementLink{
			Index: i, Sid: statement.Sid, Effect: statement.Effect, Actions: statement.Actions,
			Conditional: len(statement.Conditions) > 0, Objects: ObjectsNone,
		}
		for _, pattern := range statement.Resources {
			onBucket := wildcardMatch(pattern, arn)
			objects := ObjectsNone
			switch {
			case PatternCoversPrefix(pattern, keys):
				objects = ObjectsAll
			case PatternMayMatchPrefix(pattern, keys):
				objects = ObjectsSome
			}
			if !onBucket && objects == ObjectsNone {
				continue
			}
			link.Resources = append(link.Resources, pattern)
			link.Bucket = link.Bucket || onBucket
			link.Objects = widest(link.Objects, objects)
		}
		if len(link.Resources) > 0 {
			links = append(links, link)
		}
	}
	return links
}

// namesS3 reports whether an action pattern of a list can name an S3 action.
func namesS3(actions []string) bool {
	for _, action := range actions {
		if PatternMayMatchPrefix(strings.ToLower(action), "s3:") {
			return true
		}
	}
	return false
}

func widest(a, b ObjectsReach) ObjectsReach {
	rank := map[ObjectsReach]int{ObjectsNone: 0, ObjectsSome: 1, ObjectsAll: 2}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// step returns the places in pattern a match can be at after one more
// character, from those it can be at now; nil when none.
func step(pattern string, states []bool, char string) []bool {
	next := make([]bool, len(pattern)+1)
	moved := false
	for p, on := range states {
		if !on || p == len(pattern) {
			continue
		}
		switch {
		case pattern[p] == '*':
			// The star takes the character and stays.
			next[p] = true
			moved = true
		case pattern[p] == '?':
			next[p+1] = true
			moved = true
		default:
			_, w := utf8.DecodeRuneInString(pattern[p:])
			if w == len(char) && pattern[p:p+w] == char {
				next[p+w] = true
				moved = true
			}
		}
	}
	if !moved {
		return nil
	}
	closeStars(pattern, next)
	return next
}

// patternStates returns the places in pattern that a match can be at once
// prefix is read, as wildcardMatch reads: '*' any run of characters, '?'
// one character, a character - a UTF-8 code point, an invalid byte one of
// its own - itself; nil when there are none. The work is len(pattern) *
// len(prefix) at worst.
func patternStates(pattern, prefix string) []bool {
	states := make([]bool, len(pattern)+1)
	states[0] = true
	closeStars(pattern, states)
	for i := 0; i < len(prefix); {
		_, width := utf8.DecodeRuneInString(prefix[i:])
		states = step(pattern, states, prefix[i:i+width])
		if states == nil {
			return nil
		}
		i += width
	}
	return states
}

// closeStars adds to a set of places those reached by a star taking nothing.
func closeStars(pattern string, states []bool) {
	for p := 0; p < len(pattern); p++ {
		if states[p] && pattern[p] == '*' {
			states[p+1] = true
		}
	}
}

// accepting reports whether a set of places matches the empty rest: one of
// them has only stars, or nothing, left of the pattern.
func accepting(pattern string, states []bool) bool {
	for p, on := range states {
		if on && strings.Trim(pattern[p:], "*") == "" {
			return true
		}
	}
	return false
}

// PatternMayMatchPrefix reports whether some string beginning with prefix
// matches pattern, as a Resource pattern is matched: whether the pattern can
// name anything under the prefix.
func PatternMayMatchPrefix(pattern, prefix string) bool {
	return patternStates(pattern, prefix) != nil
}

// maxCoverSets bounds the sets of places PatternCoversPrefix looks at; a
// pattern that needs more is said not to cover, which never says more than
// is so.
const maxCoverSets = 4096

// PatternCoversPrefix reports whether every string beginning with prefix,
// the prefix itself included, matches pattern: whether the pattern names all
// there is under the prefix. It reads on from the prefix every character the
// pattern names and one it does not - any other character is read as that
// one is - and is so when every set of places it comes to matches.
func PatternCoversPrefix(pattern, prefix string) bool {
	start := patternStates(pattern, prefix)
	if start == nil {
		return false
	}
	chars := literalsOf(pattern)
	seen := map[string]bool{key(start): true}
	queue := [][]bool{start}
	for len(queue) > 0 {
		states := queue[0]
		queue = queue[1:]
		if !accepting(pattern, states) {
			return false
		}
		for _, char := range chars {
			next := step(pattern, states, char)
			if next == nil {
				return false
			}
			if k := key(next); !seen[k] {
				if len(seen) >= maxCoverSets {
					return false
				}
				seen[k] = true
				queue = append(queue, next)
			}
		}
	}
	return true
}

// literalsOf returns the characters a pattern names, and one it does not.
func literalsOf(pattern string) []string {
	var chars []string
	have := map[string]bool{}
	for i := 0; i < len(pattern); {
		_, w := utf8.DecodeRuneInString(pattern[i:])
		c := pattern[i : i+w]
		if c != "*" && c != "?" && !have[c] {
			have[c] = true
			chars = append(chars, c)
		}
		i += w
	}
	// The first character the pattern does not name: one always exists,
	// since a pattern names fewer characters than there are.
	for r := rune(0); r <= utf8.MaxRune; r++ {
		if other := string(r); utf8.ValidRune(r) && !have[other] {
			return append(chars, other)
		}
	}
	return chars
}

// key is a set of places as a map key.
func key(states []bool) string {
	b := make([]byte, len(states))
	for i, on := range states {
		if on {
			b[i] = 1
		}
	}
	return string(b)
}
