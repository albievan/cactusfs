package app_test

import (
	"errors"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// Sub-buckets around a transformation's item (PLAN Goal AQ): a target
// prefix between the target sub-bucket and the item, and a target suffix
// below the item, each made when missing.

// aroundShelf is Albie's rule into the sub-bucket path of "catalogue" with
// a target prefix and a target suffix.
func aroundShelf(path, prefix, suffix string) bucket.TransformRule {
	rule := intoShelf(path)
	rule.TargetPrefix, rule.TargetSuffix = prefix, suffix
	return rule
}

// TestPutTransformationsAroundTheItem: a rule with a target prefix or
// suffix is kept as a document of version 3 whose levels need not be there;
// the deepest level of the rules into a target is judged against the
// deployment's depth; below level 14 it is refused and nothing is kept.
func TestPutTransformationsAroundTheItem(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		level     int
		subs      [][2]string
		depth     int
		noLimit   bool
		rules     []bucket.TransformRule
		wantErr   error
		wantAudit string
	}{
		{
			name: "a prefix and a suffix under a target sub-bucket", subs: [][2]string{{"shelf", ""}},
			rules: []bucket.TransformRule{aroundShelf("shelf", "north/aisle-2", "photos")}, wantAudit: "catalogue/shelf",
		},
		{
			name:  "a prefix into the bucket itself",
			rules: []bucket.TransformRule{aroundShelf("", "north", "")}, wantAudit: "catalogue",
		},
		{
			name:  "a suffix into the bucket itself",
			rules: []bucket.TransformRule{aroundShelf("", "", "photos/raw")}, wantAudit: "catalogue",
		},
		{
			name: "the deepest level at the depth allowed", subs: [][2]string{{"shelf", ""}}, depth: 4,
			rules: []bucket.TransformRule{aroundShelf("shelf", "north", "photos")}, wantAudit: "catalogue/shelf",
		},
		{
			name: "the deepest level too deep", subs: [][2]string{{"shelf", ""}}, depth: 3,
			rules: []bucket.TransformRule{aroundShelf("shelf", "north", "photos")}, wantErr: domain.ErrSubBucketTooDeep,
		},
		{
			name: "a prefix in the bucket itself too deep", depth: 1,
			rules: []bucket.TransformRule{aroundShelf("", "north", "")}, wantErr: domain.ErrSubBucketTooDeep,
		},
		{
			name: "the deeper of two rules into one target is judged", subs: [][2]string{{"shelf", ""}}, depth: 2,
			rules: []bucket.TransformRule{intoShelf("shelf"), aroundShelf("shelf", "", "photos")}, wantErr: domain.ErrSubBucketTooDeep,
		},
		{
			name: "deeper than 15 levels without a limit", subs: [][2]string{{"shelf", ""}}, noLimit: true,
			rules: []bucket.TransformRule{aroundShelf("shelf", strings.TrimSuffix(strings.Repeat("a/", 14), "/"), "b/c")}, wantAudit: "catalogue/shelf",
		},
		{
			name:  "no target sub-bucket: never made",
			rules: []bucket.TransformRule{aroundShelf("shelf", "north", "photos")}, wantErr: domain.ErrInvalidArgument,
		},
		{
			name: "a prefix that is no path", subs: [][2]string{{"shelf", ""}},
			rules: []bucket.TransformRule{aroundShelf("shelf", "north/", "")}, wantErr: domain.ErrInvalidArgument,
		},
		{
			name: "below level 14", level: int(ports.Level13), subs: [][2]string{{"shelf", ""}},
			rules: []bucket.TransformRule{aroundShelf("shelf", "north", "")}, wantErr: domain.ErrUnavailable,
		},
		{
			name: "a prefix into the bucket itself below level 14", level: int(ports.Level13),
			rules: []bucket.TransformRule{aroundShelf("", "", "photos")}, wantErr: domain.ErrUnavailable,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := nestedTransformFixture(t, tt.level, tt.subs...)
			if tt.depth != 0 || tt.noLimit {
				f.setDepth(t, tt.depth)
			}
			stored, err := f.svc.Put(t.Context(), alice(), "uploads", tt.rules)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("Put = %v, want %v", err, tt.wantErr)
				}
				if got, err := f.svc.Get(t.Context(), porttest.Root(), "uploads"); err != nil || len(got.Rules) != 0 {
					t.Errorf("a refused Put stored %+v, %v", got, err)
				}
				for _, path := range []string{"shelf/north", "north", "photos"} {
					if _, err := f.meta.GetSubBucket(t.Context(), "catalogue", path); err == nil {
						t.Errorf("Put made %s", path)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if stored.Version != bucket.TransformationsVersion3 {
				t.Errorf("the document is of version %d", stored.Version)
			}
			got, err := f.svc.Get(t.Context(), alice(), "uploads")
			if err != nil || len(got.Rules) != len(tt.rules) {
				t.Fatalf("Get = %+v, %v", got, err)
			}
			for i, rule := range got.Rules {
				if rule.TargetPrefix != tt.rules[i].TargetPrefix || rule.TargetSuffix != tt.rules[i].TargetSuffix {
					t.Errorf("rule %d kept as %+v", i, rule)
				}
			}
			var targets string
			for _, r := range f.trail(t) {
				if r.Action == string(iam.ActionPutBucketTransformation) && r.Outcome == audit.Succeeded {
					targets = r.Details["targets"]
				}
			}
			if targets != tt.wantAudit {
				t.Errorf("the audit names the targets %q, want %q", targets, tt.wantAudit)
			}
		})
	}
}

// withoutPutSubBucket leaves alice with what a copy needs and no more: she
// reads the source and writes the keys of catalogue, and holds no
// s3:PutSubBucket, so that she makes a sub-bucket only where she may write
// its keys (ADR-0038) - where a Deny of a sub-bucket's policy has a say.
func withoutPutSubBucket(t *testing.T, f *transformFixture) {
	t.Helper()
	identity := f.users.users["alice"]
	identity.Policies = []iam.Document{{Version: iam.PolicyVersion, Statements: []iam.Statement{
		{Effect: iam.Allow, Actions: []string{"s3:GetObject", "s3:GetObjectTagging"}, Resources: []string{"arn:aws:s3:::uploads/*"}},
		{Effect: iam.Allow, Actions: []string{"s3:PutObject"}, Resources: []string{"arn:aws:s3:::catalogue/*"}},
	}}}
	f.users.users["alice"] = identity
}

var aroundCopyKey = regexp.MustCompile(`^shelf/north/aisle-2/023123/photos/[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\.jpg$`)

// TestApplyAroundTheItem: a copy under a target prefix and suffix makes
// every missing level outermost first as the owner and reuses those there;
// a level too deep for a depth lowered later is skipped, the levels above it
// kept; a target sub-bucket that is gone is never made, nor anything below
// it.
func TestApplyAroundTheItem(t *testing.T) {
	t.Parallel()
	chain := []string{"shelf/north", "shelf/north/aisle-2", "shelf/north/aisle-2/023123", "shelf/north/aisle-2/023123/photos"}
	tests := []struct {
		name string
		subs [][2]string
		// change is made once the rules are set.
		change func(t *testing.T, f *transformFixture)
		want   app.TransformOutcome
		reason app.TransformReason
		// there is how many levels of chain are there afterwards, made
		// how many of them the copy made, and denied how many creations
		// were refused by authorization.
		there, made, denied int
	}{
		{name: "every level is made", subs: [][2]string{{"shelf", ""}}, want: app.TransformCopied, there: 4, made: 4},
		{
			name: "the prefix there is reused", subs: [][2]string{{"shelf", ""}, {"shelf/north", catalogueAllow("shelf/north")}, {"shelf/north/aisle-2", ""}},
			want: app.TransformCopied, there: 4, made: 2,
		},
		{
			name: "the item there is reused", subs: [][2]string{{"shelf", ""}, {"shelf/north", ""}, {"shelf/north/aisle-2", ""}, {"shelf/north/aisle-2/023123", ""}},
			want: app.TransformCopied, there: 4, made: 1,
		},
		{
			name:   "everything there, the depth lowered since",
			subs:   [][2]string{{"shelf", ""}, {"shelf/north", ""}, {"shelf/north/aisle-2", ""}, {"shelf/north/aisle-2/023123", ""}, {"shelf/north/aisle-2/023123/photos", ""}},
			change: func(t *testing.T, f *transformFixture) { f.setDepth(t, 1) }, want: app.TransformCopied, there: 4, made: 0,
		},
		{
			name: "the suffix too deep for a depth lowered since", subs: [][2]string{{"shelf", ""}},
			change: func(t *testing.T, f *transformFixture) { f.setDepth(t, 4) },
			want:   app.TransformSkipped, reason: app.ReasonSubBucketTooDeep, there: 3, made: 3,
		},
		{
			name: "the prefix too deep for a depth lowered since", subs: [][2]string{{"shelf", ""}},
			change: func(t *testing.T, f *transformFixture) { f.setDepth(t, 1) },
			want:   app.TransformSkipped, reason: app.ReasonSubBucketTooDeep, there: 0, made: 0,
		},
		{
			name: "the target sub-bucket was removed", subs: [][2]string{{"shelf", ""}},
			change: func(t *testing.T, f *transformFixture) {
				t.Helper()
				if err := f.subs.Delete(t.Context(), porttest.Root(), "catalogue", "shelf"); err != nil {
					t.Fatal(err)
				}
			},
			want: app.TransformSkipped, reason: app.ReasonNoTargetSubBucket,
		},
		{
			// alice may make a level only as one who writes its keys
			// (ADR-0038); the Deny of the prefix level there refuses its
			// level below, the second of the prefix: the prefix level is
			// kept, nothing below it is made, nothing copied.
			name:   "a Deny in the policy of the prefix level refuses the level below it",
			subs:   [][2]string{{"shelf", ""}, {"shelf/north", catalogueDeny("shelf/north")}},
			change: withoutPutSubBucket,
			want:   app.TransformSkipped, reason: app.ReasonAccessDenied, there: 1, made: 0, denied: 1,
		},
		{
			// The first level of the prefix is made; the Deny of the target
			// sub-bucket names the second, which is refused: the chain is
			// left one level deep.
			name:   "a Deny in the target sub-bucket refuses a middle level after the first is made",
			subs:   [][2]string{{"shelf", catalogueDeny("shelf/north/aisle-2")}},
			change: withoutPutSubBucket,
			want:   app.TransformSkipped, reason: app.ReasonAccessDenied, there: 1, made: 1, denied: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := nestedTransformFixture(t, 0, tt.subs...)
			// The records of the sub-buckets made go to the one trail, as
			// the real store appends them.
			f.meta.Audit = f.identities
			rules := f.set(t, alice(), aroundShelf("shelf", "north/aisle-2", "photos"))
			v := f.putObject(t, app.PutInput{Key: "0231231.jpg"})
			if tt.change != nil {
				tt.change(t, f)
			}
			from := len(f.trail(t))
			ref := v.Ref()
			result := f.apply(t, rules, "0231231.jpg", &ref)
			if result.Outcome != tt.want || result.Reason != tt.reason {
				t.Fatalf("Apply = %+v, want %s %s", result, tt.want, tt.reason)
			}
			if tt.want == app.TransformCopied && (result.TargetBucket != "catalogue" || !aroundCopyKey.MatchString(result.TargetKey)) {
				t.Errorf("the copy is %s/%s", result.TargetBucket, result.TargetKey)
			}
			for i, path := range chain {
				if _, err := f.meta.GetSubBucket(t.Context(), "catalogue", path); (i < tt.there) != (err == nil) {
					t.Errorf("%s: %v, want there %v", path, err, i < tt.there)
				}
			}
			// Each level is made once, as alice, outermost first; none
			// there is asked for again.
			var made []string
			denied := 0
			for _, r := range f.trail(t)[from:] {
				if r.Action != string(iam.ActionPutSubBucket) {
					continue
				}
				if r.Outcome == audit.Denied && r.Actor == "user/alice" {
					denied++
					continue
				}
				if r.Outcome != audit.Succeeded || r.Actor != "user/alice" {
					t.Errorf("a creation as %s came to %s: %+v", r.Actor, r.Outcome, r.Details)
					continue
				}
				made = append(made, r.Details["sub_bucket"])
			}
			before := 0
			for _, sub := range tt.subs {
				if slices.Contains(chain, sub[0]) {
					before++
				}
			}
			if want := chain[before : before+tt.made]; !slices.Equal(made, want) {
				t.Errorf("made %q, want %q", made, want)
			}
			if denied != tt.denied {
				t.Errorf("%d creations were denied, want %d", denied, tt.denied)
			}
			if tt.reason == app.ReasonNoTargetSubBucket {
				if _, err := f.meta.GetSubBucket(t.Context(), "catalogue", "shelf"); !errors.Is(err, domain.ErrSubBucketNotFound) {
					t.Errorf("the removed target sub-bucket: %v, want it not made again", err)
				}
			}
			if tt.want != app.TransformCopied {
				if listed := f.listAll(t, "catalogue"); len(listed) != 0 {
					t.Errorf("catalogue holds %d objects", len(listed))
				}
			}
		})
	}
}

// TestApplyWithAPrefixIntoTheBucket: a target prefix without a target
// sub-bucket is made in the bucket itself; with neither a prefix nor a
// suffix the copy is where it was before Goal AQ.
func TestApplyWithAPrefixIntoTheBucket(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		rule bucket.TransformRule
		key  *regexp.Regexp
		subs []string
	}{
		{"a prefix", aroundShelf("", "north", ""), regexp.MustCompile(`^north/023123/[0-9a-f-]{36}\.jpg$`), []string{"north", "north/023123"}},
		{"a suffix", aroundShelf("", "", "photos"), regexp.MustCompile(`^023123/photos/[0-9a-f-]{36}\.jpg$`), []string{"023123", "023123/photos"}},
		{"neither", albiesRule(), copyKey, []string{"023123"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := nestedTransformFixture(t, 0)
			rules := f.set(t, alice(), tt.rule)
			v := f.putObject(t, app.PutInput{Key: "0231231.jpg"})
			ref := v.Ref()
			result := f.apply(t, rules, "0231231.jpg", &ref)
			if result.Outcome != app.TransformCopied || !tt.key.MatchString(result.TargetKey) {
				t.Fatalf("Apply = %+v", result)
			}
			for _, path := range tt.subs {
				if _, err := f.meta.GetSubBucket(t.Context(), "catalogue", path); err != nil {
					t.Errorf("%s: %v", path, err)
				}
			}
		})
	}
}

// TestTryANameAroundTheItem: trying a name reports a rule's target prefix
// and suffix and a key with them around the item.
func TestTryANameAroundTheItem(t *testing.T) {
	t.Parallel()
	f := nestedTransformFixture(t, 0, [2]string{"shelf", ""})
	stored := f.set(t, alice(), aroundShelf("shelf", "north/aisle-2", "photos"), aroundShelf("", "", "raw"))
	got, err := f.svc.Test(t.Context(), alice(), "uploads", "incoming/0231231.jpg")
	if err != nil || len(got) != 2 {
		t.Fatalf("Test = %+v, %v", got, err)
	}
	placeholder := "/" + app.TransformPlaceholderUUID + ".jpg"
	for i, want := range []app.TransformTest{
		{TargetSubBucket: "shelf", TargetPrefix: "north/aisle-2", TargetSuffix: "photos", TargetKey: "shelf/north/aisle-2/023123/photos" + placeholder},
		{TargetSuffix: "raw", TargetKey: "023123/raw" + placeholder},
	} {
		rule := stored.Rules[i]
		want.RuleID, want.Label, want.TargetBucket = rule.ID, rule.Label, rule.TargetBucket
		want.Matched, want.Item, want.Sequence, want.Extension = true, "023123", "1", "jpg"
		if !reflect.DeepEqual(got[i], want) {
			t.Errorf("rule %d: %+v, want %+v", i, got[i], want)
		}
	}
	if listed := f.listAll(t, "catalogue"); len(listed) != 0 {
		t.Errorf("trying a name wrote %d objects", len(listed))
	}
	for _, path := range []string{"shelf/north", "raw", "023123"} {
		if _, err := f.meta.GetSubBucket(t.Context(), "catalogue", path); err == nil {
			t.Errorf("trying a name made %s", path)
		}
	}
}
