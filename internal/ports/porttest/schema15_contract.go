package porttest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/ports"
)

// What entry schema 15 adds (PLAN Goal AS, ADR-0049): transformations
// documents of version 4 and the numbers of numbered copies.

// Schema15 is everything the contract of entry schema 15 exercises: the
// metadata ports of schema 12 and the numbers of numbered copies.
type Schema15 interface {
	Schema12
	ports.TransformNumbers
}

// The rules of the contract's claims, by ID.
const (
	ruleOne = "11111111111111111111111111111111"
	ruleTwo = "22222222222222222222222222222222"
)

// SampleTransformationsV4 returns SampleTransformations whose rule takes its
// item from the folder below its prefix and numbers its copies into target
// as "<item>/<item>_<n, 4 digits>.<ext>", leaving nested sub-buckets out: a
// document of version 4.
func SampleTransformationsV4(target string) bucket.Transformations {
	t := SampleTransformations(target)
	rule := &t.Rules[0]
	rule.Pattern = bucket.NamePattern{}
	rule.Name = &bucket.NameBuilder{
		Parts:     []bucket.NamePart{{Rest: true, Class: bucket.CharAny, Role: bucket.RoleIgnore}},
		Extension: bucket.ExtensionOptional, ItemFrom: bucket.ItemFromFolder,
	}
	rule.ExcludeNested, rule.TargetTemplate = true, "{item}/{item}_{n:4}.{ext}"
	t.Version = bucket.TransformationsVersion4
	return t
}

// sampleDocumentV4 is the canonical document of SampleTransformationsV4.
func sampleDocumentV4(t *testing.T, target string) []byte {
	t.Helper()
	document, err := SampleTransformationsV4(target).Document()
	if err != nil {
		t.Fatal(err)
	}
	return document
}

// claimOf is a claim of rule for the write dataN of key in item.
func claimOf(rule, item, key string, dataN int) bucket.TransformClaim {
	return bucket.TransformClaim{RuleID: rule, Item: item, Key: key, DataID: fmt.Sprintf("%032x", dataN)}
}

// Schema15Contract is the behaviour every store of entry schema 15 must
// have. open returns a new, empty store every member of whose cluster knows
// entry schema 15.
func Schema15Contract(t *testing.T, open func(t *testing.T) Schema15) {
	t.Helper()
	ctx := context.Background()
	withBuckets := func(t *testing.T) Schema15 {
		t.Helper()
		s := open(t)
		if level := levelOf(t, s); level < ports.Level15 {
			t.Fatalf("the store is at metadata level %d: this contract is of level %d", level, ports.Level15)
		}
		for _, name := range []string{"photos", "items", "other"} {
			if err := s.CreateBucket(ctx, bucket.Bucket{Name: name, CreatedAt: contractTime}); err != nil {
				t.Fatal(err)
			}
		}
		return s
	}
	claim := func(t *testing.T, s Schema15, bucketName string, claims ...bucket.TransformClaim) []uint64 {
		t.Helper()
		numbers, err := s.ClaimTransformNumbers(ctx, bucketName, claims)
		if err != nil {
			t.Fatalf("ClaimTransformNumbers(%+v) = %v", claims, err)
		}
		return numbers
	}
	t.Run("a document of version 4 is kept", func(t *testing.T) {
		t.Parallel()
		s := withBuckets(t)
		v4 := sampleDocumentV4(t, "items")
		if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, v4); err != nil {
			t.Fatalf("a document of version 4 = %v", err)
		}
		if got, err := s.GetBucketConfig(ctx, "photos", bucket.ConfigTransformations); err != nil || !bytes.Equal(got, v4) {
			t.Errorf("GetBucketConfig = %s, %v", got, err)
		}
		back := mustDocument(t, "items")
		if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, back); err != nil {
			t.Fatalf("a document of version 1 after one of 4 = %v", err)
		}
		if got, err := s.GetBucketConfig(ctx, "photos", bucket.ConfigTransformations); err != nil || !bytes.Equal(got, back) {
			t.Errorf("GetBucketConfig = %s, %v", got, err)
		}
	})
	t.Run("the same write keeps its number, a new one takes the next", func(t *testing.T) {
		t.Parallel()
		s := withBuckets(t)
		if got := claim(t, s, "photos", claimOf(ruleOne, "box-1", "in/box-1/a.jpg", 1)); !slices.Equal(got, []uint64{1}) {
			t.Errorf("the first claim = %v", got)
		}
		if got := claim(t, s, "photos", claimOf(ruleOne, "box-1", "in/box-1/a.jpg", 1)); !slices.Equal(got, []uint64{1}) {
			t.Errorf("the same write again = %v", got)
		}
		if got := claim(t, s, "photos", claimOf(ruleOne, "box-1", "in/box-1/b.jpg", 2)); !slices.Equal(got, []uint64{2}) {
			t.Errorf("another key of the item = %v", got)
		}
		// An overwrite takes a new number; the old one is not used again.
		if got := claim(t, s, "photos", claimOf(ruleOne, "box-1", "in/box-1/a.jpg", 3)); !slices.Equal(got, []uint64{3}) {
			t.Errorf("a new write of a key = %v", got)
		}
		if got := claim(t, s, "photos", claimOf(ruleOne, "box-1", "in/box-1/a.jpg", 3)); !slices.Equal(got, []uint64{3}) {
			t.Errorf("the new write again = %v", got)
		}
	})
	t.Run("numbers are counted per item, rule and bucket", func(t *testing.T) {
		t.Parallel()
		s := withBuckets(t)
		got := claim(t, s, "photos",
			claimOf(ruleOne, "box-1", "in/box-1/a", 1), claimOf(ruleOne, "box-2", "in/box-2/a", 2),
			claimOf(ruleTwo, "box-1", "in/box-1/a", 1), claimOf(ruleOne, "box-1", "in/box-1/b", 3))
		if want := []uint64{1, 1, 1, 2}; !slices.Equal(got, want) {
			t.Errorf("claims of two items and two rules = %v, want %v", got, want)
		}
		if got := claim(t, s, "other", claimOf(ruleOne, "box-1", "in/box-1/a", 1)); !slices.Equal(got, []uint64{1}) {
			t.Errorf("the same claim in another bucket = %v", got)
		}
	})
	t.Run("claims of one call are answered in order", func(t *testing.T) {
		t.Parallel()
		s := withBuckets(t)
		claims := make([]bucket.TransformClaim, 0, bucket.MaxTransformClaims)
		for i := range bucket.MaxTransformClaims - 2 {
			claims = append(claims, claimOf(ruleOne, "box-1", fmt.Sprintf("in/box-1/%03d", i), i+1))
		}
		// The first key again, as it was, and once more as a new write.
		claims = append(claims, claims[0], claimOf(ruleOne, "box-1", "in/box-1/000", 1000))
		got := claim(t, s, "photos", claims...)
		for i := range bucket.MaxTransformClaims - 2 {
			if got[i] != uint64(i+1) {
				t.Fatalf("claim %d = %d, want %d", i, got[i], i+1)
			}
		}
		if tail := got[len(got)-2:]; !slices.Equal(tail, []uint64{1, bucket.MaxTransformClaims - 1}) {
			t.Errorf("the key again and anew = %v", tail)
		}
	})
	t.Run("claims that cannot be asked are refused and change nothing", func(t *testing.T) {
		t.Parallel()
		s := withBuckets(t)
		good := claimOf(ruleOne, "box-1", "in/box-1/a", 1)
		tooMany := make([]bucket.TransformClaim, bucket.MaxTransformClaims+1)
		for i := range tooMany {
			tooMany[i] = claimOf(ruleOne, "box-1", fmt.Sprintf("in/box-1/%d", i), i+1)
		}
		for name, claims := range map[string][]bucket.TransformClaim{
			"none":                 nil,
			"too many":             tooMany,
			"a bad item after one": {good, claimOf(ruleOne, "Box", "in/Box/a", 2)},
			"a bad rule":           {claimOf("rule", "box-1", "in/box-1/a", 1)},
			"a data ID of zero":    {claimOf(ruleOne, "box-1", "in/box-1/a", 0)},
			"an empty key":         {claimOf(ruleOne, "box-1", "", 1)},
		} {
			if _, err := s.ClaimTransformNumbers(ctx, "photos", claims); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("%s: ClaimTransformNumbers = %v, want %v", name, err, domain.ErrInvalidArgument)
			}
		}
		if _, err := s.ClaimTransformNumbers(ctx, "missing", []bucket.TransformClaim{good}); !errors.Is(err, domain.ErrBucketNotFound) {
			t.Errorf("a claim in a missing bucket = %v, want %v", err, domain.ErrBucketNotFound)
		}
		if got := claim(t, s, "photos", good); !slices.Equal(got, []uint64{1}) {
			t.Errorf("after the refusals the first claim = %v", got)
		}
	})
	t.Run("a sweep keeps the rules named", func(t *testing.T) {
		t.Parallel()
		s := withBuckets(t)
		for i := range 3 {
			claim(t, s, "photos", claimOf(ruleOne, "box-1", fmt.Sprintf("in/box-1/%d", i), i+1), claimOf(ruleTwo, "box-1", fmt.Sprintf("in/box-1/%d", i), i+1))
		}
		claim(t, s, "other", claimOf(ruleTwo, "box-1", "in/box-1/0", 1))
		// Rule two has a counter and three numbers in photos: four rows,
		// swept one at a time.
		for sweep := 1; ; sweep++ {
			more, err := s.SweepTransformNumbers(ctx, "photos", []string{ruleOne}, 1)
			if err != nil {
				t.Fatalf("sweep %d: %v", sweep, err)
			}
			if !more {
				if sweep != 4 {
					t.Errorf("the rows of a rule were swept in %d sweeps, want 4", sweep)
				}
				break
			}
			if sweep > 4 {
				t.Fatal("the sweep does not end")
			}
		}
		if more, err := s.SweepTransformNumbers(ctx, "photos", []string{ruleOne}, bucket.MaxTransformSweep); err != nil || more {
			t.Errorf("a sweep of nothing = %v, %v", more, err)
		}
		// Rule one kept its numbers; rule two counts from 1 again; the
		// other bucket was not swept.
		if got := claim(t, s, "photos", claimOf(ruleOne, "box-1", "in/box-1/2", 3), claimOf(ruleOne, "box-1", "in/box-1/9", 9)); !slices.Equal(got, []uint64{3, 4}) {
			t.Errorf("rule one after the sweep = %v", got)
		}
		if got := claim(t, s, "photos", claimOf(ruleTwo, "box-1", "in/box-1/2", 3)); !slices.Equal(got, []uint64{1}) {
			t.Errorf("rule two after the sweep = %v", got)
		}
		if got := claim(t, s, "other", claimOf(ruleTwo, "box-1", "in/box-1/0", 1), claimOf(ruleTwo, "box-1", "in/box-1/1", 2)); !slices.Equal(got, []uint64{1, 2}) {
			t.Errorf("the other bucket after the sweep = %v", got)
		}
		// A sweep never removes the numbers of a rule the bucket's
		// transformations have, whatever it was told to keep: one proposed
		// before the rule was added would otherwise let a number be given
		// twice.
		if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, sampleDocumentV4(t, "items")); err != nil {
			t.Fatal(err)
		}
		sampleRule := SampleTransformationsV4("items").Rules[0].ID
		if got := claim(t, s, "photos", claimOf(sampleRule, "box-1", "in/box-1/a", 1), claimOf(sampleRule, "box-1", "in/box-1/b", 2)); !slices.Equal(got, []uint64{1, 2}) {
			t.Errorf("the rule of the document = %v", got)
		}
		if _, err := s.SweepTransformNumbers(ctx, "photos", nil, bucket.MaxTransformSweep); err != nil {
			t.Fatalf("a stale sweep = %v", err)
		}
		if got := claim(t, s, "photos", claimOf(sampleRule, "box-1", "in/box-1/a", 1), claimOf(sampleRule, "box-1", "in/box-1/c", 3)); !slices.Equal(got, []uint64{1, 3}) {
			t.Errorf("the rule of the document after a stale sweep = %v, want [1 3]", got)
		}
		// The numbers of a bucket that is gone are swept by keeping none.
		if more, err := s.SweepTransformNumbers(ctx, "missing", nil, 10); err != nil || more {
			t.Errorf("a sweep of a missing bucket = %v, %v", more, err)
		}
		for name, sweep := range map[string]struct {
			keep  []string
			limit int
		}{
			"no rows":       {nil, 0},
			"too many rows": {nil, bucket.MaxTransformSweep + 1},
			"a bad rule ID": {[]string{"rule"}, 1},
		} {
			if _, err := s.SweepTransformNumbers(ctx, "photos", sweep.keep, sweep.limit); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("%s: SweepTransformNumbers = %v, want %v", name, err, domain.ErrInvalidArgument)
			}
		}
	})
}

// BelowLevel15Contract is what a store answers while a member of its
// cluster does not know entry schema 15 (ADR-0049): a transformations
// document of version 4, a claim and a sweep are a ports.BelowLevelError
// that names level 15, definitely, and change nothing; a document of version
// 3 is kept as before. open returns a new, empty store of a cluster at
// metadata level 14.
func BelowLevel15Contract(t *testing.T, open func(t *testing.T) Schema15) {
	t.Helper()
	ctx := context.Background()
	t.Run("nothing of schema 15 below level 15", func(t *testing.T) {
		t.Parallel()
		s := open(t)
		if level := levelOf(t, s); level != ports.Level14 {
			t.Fatalf("the store is at metadata level %d, want %d", level, ports.Level14)
		}
		for _, name := range []string{"photos", "items"} {
			if err := s.CreateBucket(ctx, bucket.Bucket{Name: name, CreatedAt: contractTime}); err != nil {
				t.Fatal(err)
			}
		}
		belowLevel15 := func(what string, err error) {
			t.Helper()
			var below *ports.BelowLevelError
			if !definitelyUnavailable(err) || !errors.As(err, &below) || below.Needs != ports.Level15 || below.At != ports.Level14 {
				t.Errorf("%s = %v, want a definite %v that names level %d", what, err, domain.ErrUnavailable, ports.Level15)
			}
		}
		v1 := mustDocument(t, "items")
		if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, v1); err != nil {
			t.Fatal(err)
		}
		belowLevel15("a document of version 4", s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, sampleDocumentV4(t, "items")))
		if got, err := s.GetBucketConfig(ctx, "photos", bucket.ConfigTransformations); err != nil || !bytes.Equal(got, v1) {
			t.Errorf("after the refusal: %s, %v", got, err)
		}
		_, err := s.ClaimTransformNumbers(ctx, "photos", []bucket.TransformClaim{claimOf(ruleOne, "box-1", "in/box-1/a", 1)})
		belowLevel15("a claim", err)
		_, err = s.SweepTransformNumbers(ctx, "photos", nil, 1)
		belowLevel15("a sweep", err)
		v3 := sampleTransformationsAround(t, "items", "north", "photos")
		if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, v3); err != nil {
			t.Errorf("a document of version 3 at level 14 = %v", err)
		}
	})
}
