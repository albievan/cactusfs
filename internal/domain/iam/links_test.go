package iam

import (
	"math/rand/v2"
	"slices"
	"testing"
)

// The coverage of a pattern under a prefix (PLAN Goal T): decided by reading
// the prefix once, and checked against matching every string there is, up to
// a length, over a small alphabet with a two-byte character in it.

var linkAlphabet = []string{"a", "b", "/", "é"}

// suffixes returns every string of the alphabet up to n characters.
func suffixes(n int) []string {
	all := []string{""}
	level := []string{""}
	for range n {
		var next []string
		for _, s := range level {
			for _, c := range linkAlphabet {
				next = append(next, s+c)
			}
		}
		all = append(all, next...)
		level = next
	}
	return all
}

func TestPatternCoverageAgreesWithMatching(t *testing.T) {
	t.Parallel()
	chars := []string{"a", "b", "/", "é", "*", "?"}
	rng := rand.New(rand.NewPCG(20261209, 35))
	tails := suffixes(6)
	for range 3000 {
		var pattern, prefix string
		for range rng.IntN(6) {
			pattern += chars[rng.IntN(len(chars))]
		}
		for range rng.IntN(4) {
			prefix += linkAlphabet[rng.IntN(len(linkAlphabet))]
		}
		some, all := false, true
		for _, tail := range tails {
			if wildcardMatch(pattern, prefix+tail) {
				some = true
			} else {
				all = false
			}
		}
		if got := PatternMayMatchPrefix(pattern, prefix); got != some {
			t.Fatalf("PatternMayMatchPrefix(%q, %q) = %v, want %v", pattern, prefix, got, some)
		}
		if got := PatternCoversPrefix(pattern, prefix); got != all {
			t.Fatalf("PatternCoversPrefix(%q, %q) = %v, want %v", pattern, prefix, got, all)
		}
	}
}

func TestBucketLinks(t *testing.T) {
	t.Parallel()
	statement := func(effect Effect, resources ...string) Statement {
		return Statement{Effect: effect, Actions: []string{"s3:GetObject"}, Resources: resources}
	}
	tests := []struct {
		name     string
		resource string
		bucket   bool
		objects  ObjectsReach
	}{
		{name: "everything", resource: "*", bucket: true, objects: ObjectsAll},
		{name: "every S3 resource", resource: "arn:aws:s3:::*", bucket: true, objects: ObjectsAll},
		{name: "the bucket", resource: "arn:aws:s3:::citydeep", bucket: true, objects: ObjectsNone},
		{name: "its keys", resource: "arn:aws:s3:::citydeep/*", objects: ObjectsAll},
		{name: "a prefix of it", resource: "arn:aws:s3:::citydeep/photos/*", objects: ObjectsSome},
		{name: "one key", resource: "arn:aws:s3:::citydeep/report.csv", objects: ObjectsSome},
		{name: "buckets by a wildcard", resource: "arn:aws:s3:::city*", bucket: true, objects: ObjectsAll},
		{name: "a one-character wildcard", resource: "arn:aws:s3:::?itydeep", bucket: true, objects: ObjectsNone},
		{name: "another bucket", resource: "arn:aws:s3:::other/*", objects: ObjectsNone},
		{name: "another bucket that begins the same", resource: "arn:aws:s3:::citydeeper/*", objects: ObjectsNone},
		{name: "case matters", resource: "arn:aws:s3:::CityDeep/*", objects: ObjectsNone},
		{name: "an admin resource", resource: "arn:cactusfs:admin:::user/alice", objects: ObjectsNone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			doc := Document{Version: PolicyVersion, Statements: []Statement{statement(Allow, "arn:aws:s3:::unrelated"), statement(Deny, tt.resource)}}
			links := BucketLinks(doc, "citydeep")
			if !tt.bucket && tt.objects == ObjectsNone {
				if len(links) != 0 {
					t.Fatalf("BucketLinks = %+v, want none", links)
				}
				return
			}
			if len(links) != 1 {
				t.Fatalf("BucketLinks = %+v, want one link", links)
			}
			link := links[0]
			if link.Index != 1 || link.Effect != Deny || link.Bucket != tt.bucket || link.Objects != tt.objects ||
				!slices.Equal(link.Resources, []string{tt.resource}) || link.Conditional {
				t.Errorf("BucketLinks = %+v, want bucket %v objects %s", link, tt.bucket, tt.objects)
			}
		})
	}
	// A statement with a condition says so; the widest reach of its patterns is told.
	doc := Document{Version: PolicyVersion, Statements: []Statement{{
		Effect: Allow, Actions: []string{"s3:*"}, Resources: []string{"arn:aws:s3:::citydeep/a/*", "arn:aws:s3:::citydeep/*"},
		Conditions: []Condition{{Operator: OpBool, Key: KeySecureTransport, Values: []string{"true"}}},
	}}}
	if links := BucketLinks(doc, "citydeep"); len(links) != 1 || !links[0].Conditional || links[0].Objects != ObjectsAll || len(links[0].Resources) != 2 {
		t.Errorf("BucketLinks of a conditional statement = %+v", links)
	}
	// Administrative actions are about no bucket, though the resource is everything; S3 ones written in any case are.
	admin := Document{Version: PolicyVersion, Statements: []Statement{
		{Effect: Allow, Actions: []string{"admin:Get*", "admin:List*"}, Resources: []string{"*"}},
		{Effect: Allow, Actions: []string{"S3:GetObject"}, Resources: []string{"*"}},
		{Effect: Allow, Actions: []string{"*"}, Resources: []string{"*"}},
	}}
	if links := BucketLinks(admin, "citydeep"); len(links) != 2 || links[0].Index != 1 || links[1].Index != 2 {
		t.Errorf("BucketLinks of administrative and S3 statements = %+v", links)
	}
}

// FuzzPatternCoverage: never a panic, and covering implies matching some.
func FuzzPatternCoverage(f *testing.F) {
	for _, seed := range [][2]string{{"*", ""}, {"arn:aws:s3:::b/*", "arn:aws:s3:::b/"}, {"a?é*", "aé"}, {"\xff*", "\xff"}} {
		f.Add(seed[0], seed[1])
	}
	f.Fuzz(func(t *testing.T, pattern, prefix string) {
		if len(pattern) > 64 || len(prefix) > 64 {
			return
		}
		some, all := PatternMayMatchPrefix(pattern, prefix), PatternCoversPrefix(pattern, prefix)
		if all && !some {
			t.Fatalf("%q covers %q and matches nothing under it", pattern, prefix)
		}
		if all && !wildcardMatch(pattern, prefix) {
			t.Fatalf("%q covers %q and does not match the prefix itself", pattern, prefix)
		}
		if wildcardMatch(pattern, prefix) && !some {
			t.Fatalf("%q matches %q and may match nothing under it", pattern, prefix)
		}
	})
}
