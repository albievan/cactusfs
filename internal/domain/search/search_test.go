package search_test

import (
	"errors"
	"strings"
	"testing"
	"testing/quick"
	"time"
	"unicode/utf8"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/search"
)

func TestParseAndMatch(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		query   string
		kind    search.Kind
		matches []string
		misses  []string
	}{
		"plain text, anywhere, any case": {
			query: "Report", kind: search.Substring,
			matches: []string{"report", "reports/2026/q1.txt", "Annual-REPORT.pdf", "x/y/quarterly_report"},
			misses:  []string{"repor", "rep/ort", ""},
		},
		"plain text is not a pattern": {
			query: "a.b+c(1)", kind: search.Substring,
			matches: []string{"A.B+C(1).txt"},
			misses:  []string{"aXb+c(1)", "a.bbc(1)"},
		},
		"spaces around are not searched for": {
			query: "  photos  ", kind: search.Substring,
			matches: []string{"my photos"},
		},
		"a star is any run, also across separators": {
			query: "reports/*.txt", kind: search.Wildcard,
			matches: []string{"reports/q1.txt", "Reports/2026/Q1.TXT", "reports/.txt"},
			misses:  []string{"old/reports/q1.txt", "reports/q1.txt.bak", "reports/q1.pdf"},
		},
		"a question mark is one character": {
			query: "log-?.gz", kind: search.Wildcard,
			matches: []string{"log-1.gz", "LOG-a.GZ", "log-é.gz"},
			misses:  []string{"log-10.gz", "log-.gz", "x/log-1.gz"},
		},
		"a wildcard is the whole name": {
			query: "*cactus*", kind: search.Wildcard,
			matches: []string{"cactus", "the/Cactus/file", "xcactusx"},
			misses:  []string{"cactu"},
		},
		"other signs in a wildcard stand for themselves": {
			query: "a.b[1]*", kind: search.Wildcard,
			matches: []string{"a.b[1]", "A.B[1]/x"},
			misses:  []string{"aXb[1]", "a.b1"},
		},
		"a regular expression, as written": {
			query: `rx:^reports/\d{4}/q[1-4]\.txt$`, kind: search.Regex,
			matches: []string{"reports/2026/q1.txt"},
			misses:  []string{"Reports/2026/q1.txt", "reports/2026/q5.txt", "x/reports/2026/q1.txt"},
		},
		"a regular expression is found anywhere unless it anchors": {
			query: "rx: q[12]", kind: search.Regex,
			matches: []string{"reports/q1.txt", "q2"},
			misses:  []string{"Q1", "q3"},
		},
		"a regular expression folds case when it says so": {
			query: "rx:(?i)readme", kind: search.Regex,
			matches: []string{"README.md", "docs/ReadMe"},
		},
		"only the prefix in lower case marks a regular expression": {
			query: "RX:abc", kind: search.Substring,
			matches: []string{"x/rx:abc"},
			misses:  []string{"abc"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			q, err := search.Parse(tt.query)
			if err != nil {
				t.Fatalf("Parse(%q): %v", tt.query, err)
			}
			if q.Kind() != tt.kind {
				t.Errorf("Parse(%q) is a %s, want a %s", tt.query, q.Kind(), tt.kind)
			}
			for _, name := range tt.matches {
				if !q.Match(name) {
					t.Errorf("%q does not match %q", tt.query, name)
				}
			}
			for _, name := range tt.misses {
				if q.Match(name) {
					t.Errorf("%q matches %q", tt.query, name)
				}
			}
		})
	}
}

// TestParseScopes: a scope word before the query says what kind of thing is
// looked for (PLAN BB.1); the query after it is read as any other.
func TestParseScopes(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		query   string
		scope   search.Scope
		kind    search.Kind
		text    string
		buckets bool
		objects bool
		matches []string
		misses  []string
	}{
		"no scope is everything": {
			query: "report", scope: search.ScopeAll, kind: search.Substring, text: "report", buckets: true, objects: true,
			matches: []string{"reports"},
		},
		"buckets and sub-buckets": {
			query: "bucket:inv", scope: search.ScopeBuckets, kind: search.Substring, text: "inv", buckets: true,
			matches: []string{"inventory", "photos/Invoices"}, misses: []string{"bucket:x"},
		},
		"objects": {
			query: "obj:*.jpg", scope: search.ScopeObjects, kind: search.Wildcard, text: "*.jpg", objects: true,
			matches: []string{"a/b.JPG"}, misses: []string{"a/b.jpg.bak"},
		},
		"a regular expression among buckets": {
			query: "bucket:rx:^inv", scope: search.ScopeBuckets, kind: search.Regex, text: "^inv", buckets: true,
			matches: []string{"inventory"}, misses: []string{"x-inventory", "Inventory"},
		},
		"the scope word in any case": {
			query: "BUCKET:inv", scope: search.ScopeBuckets, kind: search.Substring, text: "inv", buckets: true,
		},
		"the object word in any case": {
			query: "Obj:a", scope: search.ScopeObjects, kind: search.Substring, text: "a", objects: true,
		},
		"spaces after the colon": {
			query: "obj:   rx: q[12]", scope: search.ScopeObjects, kind: search.Regex, text: "q[12]", objects: true,
			matches: []string{"q1"},
		},
		"spaces around it all": {
			query: "  bucket:  photos  ", scope: search.ScopeBuckets, kind: search.Substring, text: "photos", buckets: true,
		},
		"a scope word not at the front is text": {
			query: "my bucket:x", scope: search.ScopeAll, kind: search.Substring, text: "my bucket:x", buckets: true, objects: true,
		},
		"a word that only begins like a scope is text": {
			query: "objects:x", scope: search.ScopeAll, kind: search.Substring, text: "objects:x", buckets: true, objects: true,
		},
		"a scope with no colon is text": {
			query: "bucket x", scope: search.ScopeAll, kind: search.Substring, text: "bucket x", buckets: true, objects: true,
		},
		"only the first scope word is one": {
			query: "obj:bucket:x", scope: search.ScopeObjects, kind: search.Substring, text: "bucket:x", objects: true,
			matches: []string{"a/bucket:x"},
		},
		"the regular expression marker keeps its case after a scope": {
			query: "obj:RX:abc", scope: search.ScopeObjects, kind: search.Substring, text: "RX:abc", objects: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			q, err := search.Parse(tt.query)
			if err != nil {
				t.Fatalf("Parse(%q): %v", tt.query, err)
			}
			if q.Scope() != tt.scope || q.Kind() != tt.kind || q.Text() != tt.text {
				t.Errorf("Parse(%q) = scope %q, kind %q, text %q; want %q, %q, %q", tt.query, q.Scope(), q.Kind(), q.Text(), tt.scope, tt.kind, tt.text)
			}
			if q.Buckets() != tt.buckets || q.Objects() != tt.objects {
				t.Errorf("Parse(%q) looks for buckets %v and objects %v; want %v and %v", tt.query, q.Buckets(), q.Objects(), tt.buckets, tt.objects)
			}
			for _, name := range tt.matches {
				if !q.Match(name) {
					t.Errorf("%q does not match %q", tt.query, name)
				}
			}
			for _, name := range tt.misses {
				if q.Match(name) {
					t.Errorf("%q matches %q", tt.query, name)
				}
			}
		})
	}
	// The zero query looks for nothing.
	if zero := (search.Query{}); zero.Buckets() || zero.Objects() || zero.Scope() != "" {
		t.Error("the zero query looks for something")
	}
}

func TestParseRefuses(t *testing.T) {
	t.Parallel()
	for name, query := range map[string]string{
		"nothing":                       "",
		"only spaces":                   "   ",
		"too long":                      strings.Repeat("a", search.MaxLength+1),
		"not text":                      "\xff\xfe",
		"a prefix with nothing after":   "rx:",
		"a prefix with spaces after":    "rx:   ",
		"an expression that is not one": "rx:(unclosed",
		"a bad repetition":              "rx:a{5,2}",
		"too much repetition":           "rx:((a{100}){100}){100}",
		"a large program":               "rx:" + strings.Repeat("(a{1,500})", 10),
		"a scope with nothing after":    "bucket:",
		"a scope with spaces after":     "obj:   ",
		"a scope in capitals, alone":    "OBJ:",
		"a scope and rx: alone":         "bucket: rx:",
		"a scope and a bad expression":  "obj:rx:(unclosed",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			q, err := search.Parse(query)
			if !errors.Is(err, domain.ErrInvalidArgument) {
				t.Fatalf("Parse(%q) = %v, want %v", query, err, domain.ErrInvalidArgument)
			}
			if q.Match("anything") || q.Match("") {
				t.Error("a query that was refused matches")
			}
		})
	}
	// The zero value matches nothing either.
	if (search.Query{}).Match("") {
		t.Error("the zero query matches")
	}
}

// TestMatchingIsLinear: a pattern that would take a backtracking matcher
// until the end of time takes this one no time to speak of.
func TestMatchingIsLinear(t *testing.T) {
	t.Parallel()
	q, err := search.Parse("rx:^(a+)+$")
	if err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if q.Match(strings.Repeat("a", 1024) + "!") {
		t.Error("matched")
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("matching took %s", took)
	}
}

// glob is the wildcard written out by hand: * any run, ? one character,
// everything else itself, case folded, over the whole name.
func glob(pattern, name []rune) bool {
	for len(pattern) > 0 {
		switch pattern[0] {
		case '*':
			for i := 0; i <= len(name); i++ {
				if glob(pattern[1:], name[i:]) {
					return true
				}
			}
			return false
		case '?':
			if len(name) == 0 {
				return false
			}
		default:
			if len(name) == 0 || !strings.EqualFold(string(pattern[0]), string(name[0])) {
				return false
			}
		}
		pattern, name = pattern[1:], name[1:]
	}
	return len(name) == 0
}

// containsFold is plain text written out by hand: found anywhere, case folded.
func containsFold(name, text []rune) bool {
	for i := 0; i+len(text) <= len(name); i++ {
		if strings.EqualFold(string(name[i:i+len(text)]), string(text)) {
			return true
		}
	}
	return false
}

// letters turns arbitrary bytes into short text over a small alphabet, so
// that matches are common enough to be tested.
func letters(raw []byte, alphabet string, limit int) string {
	var out strings.Builder
	for i, b := range raw {
		if i == limit {
			break
		}
		out.WriteByte(alphabet[int(b)%len(alphabet)])
	}
	return out.String()
}

func TestWildcardAgreesWithAGlobWrittenByHand(t *testing.T) {
	t.Parallel()
	property := func(rawPattern, rawName []byte) bool {
		pattern := "*" + letters(rawPattern, "aAbB/.*?", 8)
		name := letters(rawName, "aAbB/.x", 12)
		q, err := search.Parse(pattern)
		if err != nil || q.Kind() != search.Wildcard {
			return false
		}
		return q.Match(name) == glob([]rune(pattern), []rune(name))
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 3000}); err != nil {
		t.Error(err)
	}
}

func TestPlainTextAgreesWithAFoldedContains(t *testing.T) {
	t.Parallel()
	property := func(rawText, rawName []byte) bool {
		text := "a" + letters(rawText, "aAbB/.+(", 4)
		name := letters(rawName, "aAbB/.+(x", 14)
		q, err := search.Parse(text)
		if err != nil || q.Kind() != search.Substring {
			return false
		}
		return q.Match(name) == containsFold([]rune(name), []rune(text))
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 3000}); err != nil {
		t.Error(err)
	}
}

func FuzzParse(f *testing.F) {
	for _, seed := range []string{
		"report", "*.txt", "rx:^a+$", "rx:(", "a?b", "rx:(?i)x{1,1000}", "\xff", "rx:\\p{Greek}+",
		"bucket:inv", "OBJ: *.jpg", "bucket:rx:^a", "obj:", "Bucket:  ", "obj:bucket:x",
	} {
		f.Add(seed, "reports/2026/q1.txt")
	}
	f.Fuzz(func(t *testing.T, typed, name string) {
		q, err := search.Parse(typed)
		if err != nil {
			if !errors.Is(err, domain.ErrInvalidArgument) {
				t.Fatalf("Parse(%q): %v does not wrap ErrInvalidArgument", typed, err)
			}
			if q.Match(name) {
				t.Fatalf("a refused query matches")
			}
			return
		}
		if len(strings.TrimSpace(typed)) > search.MaxLength || !utf8.ValidString(strings.TrimSpace(typed)) {
			t.Fatalf("Parse accepted %q", typed)
		}
		// Whatever it is, matching ends and does not panic.
		_ = q.Match(name)
		// A scope is said by the word it begins with, and by nothing else;
		// the query after it is read as it would be alone.
		trimmed := strings.TrimSpace(typed)
		lower := strings.ToLower(trimmed)
		want := search.ScopeAll
		rest := trimmed
		switch {
		case strings.HasPrefix(lower, search.BucketScopePrefix):
			want, rest = search.ScopeBuckets, trimmed[len(search.BucketScopePrefix):]
		case strings.HasPrefix(lower, search.ObjectScopePrefix):
			want, rest = search.ScopeObjects, trimmed[len(search.ObjectScopePrefix):]
		}
		if q.Scope() != want {
			t.Fatalf("Parse(%q) has the scope %q, want %q", typed, q.Scope(), want)
		}
		inner := strings.ToLower(strings.TrimSpace(rest))
		nested := strings.HasPrefix(inner, search.BucketScopePrefix) || strings.HasPrefix(inner, search.ObjectScopePrefix)
		if want != search.ScopeAll && !nested {
			// What follows a scope is read as it would be alone - but a
			// second scope word, which alone would be one, is text.
			alone, err := search.Parse(rest)
			if err != nil || alone.Kind() != q.Kind() || alone.Text() != q.Text() || alone.Match(name) != q.Match(name) {
				t.Fatalf("Parse(%q) reads its query unlike Parse(%q): %v", typed, rest, err)
			}
		}
		if q.Kind() == search.Substring && !q.Match("x"+q.Text()+"y") {
			t.Fatalf("plain text %q is not found in a name that contains it", q.Text())
		}
	})
}
