package app_test

import (
	"crypto/rand"
	"errors"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// intoShelf is Albie's rule into the sub-bucket path of "catalogue".
func intoShelf(path string) bucket.TransformRule {
	rule := albiesRule()
	rule.TargetSubBucket = path
	return rule
}

// nestedTransformFixture is a transform fixture whose authorizer judges the
// policies of sub-buckets (ADR-0039), with the sub-buckets of "catalogue"
// made by root, each with its policy.
func nestedTransformFixture(t *testing.T, level int, subs ...[2]string) *transformFixture {
	t.Helper()
	f := newTransformFixture(t, level)
	f.authz.WithSubBuckets(f.meta)
	for _, sub := range subs {
		if _, err := f.subs.Create(t.Context(), porttest.Root(), "catalogue", sub[0], []byte(sub[1])); err != nil {
			t.Fatalf("Create(%s): %v", sub[0], err)
		}
	}
	return f
}

// setDepth sets the deployment's depth of sub-buckets.
func (f *transformFixture) setDepth(t *testing.T, depth int) {
	t.Helper()
	record := f.auditor.Record(porttest.Root(), iam.ActionPutSubBucketSettings, iam.Resource{Admin: "sub-bucket-settings"}, audit.Succeeded, nil)
	if err := f.meta.PutSubBucketSettings(t.Context(), bucket.SubBucketSettings{MaxDepth: depth}, record); err != nil {
		t.Fatal(err)
	}
}

// catalogueDeny is a policy of the catalogue's sub-bucket path that denies
// alice to write its keys.
func catalogueDeny(path string) string {
	return `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"AWS":"arn:aws:iam:::user/alice"},` +
		`"Action":"s3:PutObject","Resource":"arn:aws:s3:::catalogue/` + path + `/*"}]}`
}

// catalogueAllow is a policy of the catalogue's sub-bucket path that lets
// alice write its keys.
func catalogueAllow(path string) string {
	return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam:::user/alice"},` +
		`"Action":"s3:PutObject","Resource":"arn:aws:s3:::catalogue/` + path + `/*"}]}`
}

// TestPutTransformationsIntoASubBucket (PLAN AK.4, ADR-0045 item 5): saving
// a rule into a sub-bucket asks s3:PutObject on its keys with the chain
// judged, then the bucket, then the sub-bucket - never made - then the
// depth of the item's sub-bucket; the document is of version 2 and the
// audit names "<bucket>/<path>".
func TestPutTransformationsIntoASubBucket(t *testing.T) {
	t.Parallel()
	writesElsewhere := mustPolicyDoc(t, `{"Version":"2012-10-17","Statement":[`+
		`{"Effect":"Allow","Action":["s3:PutBucketTransformation","s3:GetBucketTransformation"],"Resource":"arn:aws:s3:::uploads"},`+
		`{"Effect":"Allow","Action":"s3:PutObject","Resource":"arn:aws:s3:::catalogue/other/*"}]}`)
	dora := iam.Principal{User: "dora", UserCreatedAt: transformUserCreated, Policies: []iam.Document{writesElsewhere}, Session: session("10.0.0.10")}
	tests := []struct {
		name      string
		level     int
		subs      [][2]string
		depth     int
		noLimit   bool
		p         iam.Principal
		rules     []bucket.TransformRule
		noStores  bool
		wantErr   error
		wantAudit string
	}{
		{
			name: "into a sub-bucket", subs: [][2]string{{"shelf", ""}}, p: alice(),
			rules: []bucket.TransformRule{intoShelf("shelf")}, wantAudit: "catalogue/shelf",
		},
		{
			name: "into a nested one, and one into the bucket", subs: [][2]string{{"shelf", ""}, {"shelf/top", ""}}, p: alice(),
			rules: []bucket.TransformRule{intoShelf("shelf/top"), albiesRule()}, wantAudit: "catalogue,catalogue/shelf/top",
		},
		{
			name: "no target sub-bucket: never made", p: alice(),
			rules: []bucket.TransformRule{intoShelf("shelf")}, wantErr: domain.ErrInvalidArgument,
		},
		{
			name: "a Deny in the target sub-bucket", subs: [][2]string{{"shelf", catalogueDeny("shelf")}}, p: alice(),
			rules: []bucket.TransformRule{intoShelf("shelf")}, wantErr: domain.ErrAccessDenied,
		},
		{
			name: "a Deny in a sub-bucket the target is in", subs: [][2]string{{"shelf", catalogueDeny("shelf")}, {"shelf/top", ""}}, p: alice(),
			rules: []bucket.TransformRule{intoShelf("shelf/top")}, wantErr: domain.ErrAccessDenied,
		},
		{
			name: "who may not write learns nothing of what is there", p: dora,
			rules: []bucket.TransformRule{intoShelf("missing")}, wantErr: domain.ErrAccessDenied,
		},
		{
			name: "who may write a sub-bucket that is not there", p: dora,
			rules: []bucket.TransformRule{intoShelf("other")}, wantErr: domain.ErrInvalidArgument,
		},
		{
			name: "the items would be too deep", subs: [][2]string{{"shelf", ""}, {"shelf/top", ""}}, depth: 2, p: alice(),
			rules: []bucket.TransformRule{intoShelf("shelf/top")}, wantErr: domain.ErrSubBucketTooDeep,
		},
		{
			name: "the items at the depth allowed", subs: [][2]string{{"shelf", ""}}, depth: 2, p: alice(),
			rules: []bucket.TransformRule{intoShelf("shelf")}, wantAudit: "catalogue/shelf",
		},
		{
			name: "no limit of depth (ADR-0047)", subs: [][2]string{{"shelf", ""}, {"shelf/top", ""}}, noLimit: true, p: alice(),
			rules: []bucket.TransformRule{intoShelf("shelf/top")}, wantAudit: "catalogue/shelf/top",
		},
		{
			name: "no target bucket", subs: [][2]string{{"shelf", ""}}, p: alice(), wantErr: domain.ErrInvalidArgument,
			rules: []bucket.TransformRule{func() bucket.TransformRule { r := intoShelf("shelf"); r.TargetBucket = "nowhere"; return r }()},
		},
		{
			name: "below level 12", level: 11, subs: [][2]string{{"shelf", ""}}, p: alice(),
			rules: []bucket.TransformRule{intoShelf("shelf")}, wantErr: domain.ErrUnavailable,
		},
		{
			name: "a node that cannot judge a sub-bucket", subs: [][2]string{{"shelf", ""}}, p: alice(), noStores: true,
			rules: []bucket.TransformRule{intoShelf("shelf")}, wantErr: domain.ErrUnavailable,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := nestedTransformFixture(t, tt.level, tt.subs...)
			if tt.depth != 0 || tt.noLimit {
				f.setDepth(t, tt.depth)
			}
			svc := f.svc
			if tt.noStores {
				svc = app.NewTransformService(app.TransformServiceConfig{
					Buckets: f.meta, Authz: f.authz, Auditor: f.auditor, IAM: f.users, Clock: f.clock, Entropy: rand.Reader,
				})
			}
			stored, err := svc.Put(t.Context(), tt.p, "uploads", tt.rules)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("Put = %v, want %v", err, tt.wantErr)
				}
				if got, err := f.svc.Get(t.Context(), porttest.Root(), "uploads"); err != nil || len(got.Rules) != 0 {
					t.Errorf("a refused Put stored %+v, %v", got, err)
				}
				if errors.Is(tt.wantErr, domain.ErrAccessDenied) && !denied(f.trail(t)) {
					t.Errorf("the refusal was not audited")
				}
				if _, err := f.meta.GetSubBucket(t.Context(), "catalogue", tt.rules[0].TargetSubBucket); len(tt.subs) == 0 && err == nil {
					t.Errorf("Put made the target sub-bucket")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if stored.Version != bucket.TransformationsVersion2 {
				t.Errorf("the document is of version %d", stored.Version)
			}
			got, err := f.svc.Get(t.Context(), alice(), "uploads")
			if err != nil || len(got.Rules) != len(tt.rules) || got.Rules[0].TargetSubBucket != tt.rules[0].TargetSubBucket {
				t.Errorf("Get = %+v, %v", got, err)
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

var shelfCopyKey = regexp.MustCompile(`^shelf/023123/[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\.jpg$`)

// TestApplyIntoANestedSubBucket (PLAN AK.4, ADR-0045 items 3 and 6): a copy
// goes under the target sub-bucket, its item made as the nested sub-bucket
// "<path>/<item>" when missing and reused when there - however deep; a
// target sub-bucket that is gone is never made again; an item too deep for
// a depth lowered later is skipped; a Deny in the chain holds.
func TestApplyIntoANestedSubBucket(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		subs [][2]string
		// change is made once the rules are set.
		change func(t *testing.T, f *transformFixture)
		want   app.TransformOutcome
		reason app.TransformReason
		// made says that shelf/023123 is there afterwards.
		made bool
	}{
		{name: "the item's sub-bucket is made", subs: [][2]string{{"shelf", ""}}, want: app.TransformCopied, made: true},
		{
			name: "the item's sub-bucket is reused, the depth lowered since", subs: [][2]string{{"shelf", ""}, {"shelf/023123", ""}},
			change: func(t *testing.T, f *transformFixture) { f.setDepth(t, 1) }, want: app.TransformCopied, made: true,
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
			// Review of 488b2c0: the owner's right to write there was in the
			// removed sub-bucket's own policy. The item's sub-bucket is not
			// asked for - no refusal audited, no proposal refused - at every
			// write.
			name: "the target sub-bucket was removed, the owner's right was in it",
			subs: [][2]string{{"shelf", catalogueAllow("shelf")}},
			change: func(t *testing.T, f *transformFixture) {
				t.Helper()
				if err := f.subs.Delete(t.Context(), porttest.Root(), "catalogue", "shelf"); err != nil {
					t.Fatal(err)
				}
				// alice now reads the source and nothing else of her own:
				// her right to write under shelf was its policy's.
				readsUploads := iam.Document{Version: iam.PolicyVersion, Statements: []iam.Statement{{
					Effect: iam.Allow, Actions: []string{"s3:GetObject", "s3:GetObjectTagging"}, Resources: []string{"arn:aws:s3:::uploads/*"},
				}}}
				identity := f.users.users["alice"]
				identity.Policies = []iam.Document{readsUploads}
				f.users.users["alice"] = identity
			},
			want: app.TransformSkipped, reason: app.ReasonNoTargetSubBucket,
		},
		{
			name: "the depth lowered under a new item", subs: [][2]string{{"shelf", ""}},
			change: func(t *testing.T, f *transformFixture) { f.setDepth(t, 1) }, want: app.TransformSkipped, reason: app.ReasonSubBucketTooDeep,
		},
		{
			name: "a Deny put in the target sub-bucket since", subs: [][2]string{{"shelf", ""}},
			change: func(t *testing.T, f *transformFixture) {
				t.Helper()
				if _, err := f.subs.Put(t.Context(), porttest.Root(), "catalogue", "shelf", []byte(catalogueDeny("shelf"))); err != nil {
					t.Fatal(err)
				}
			},
			// alice holds s3:PutSubBucket, so the item's sub-bucket is made
			// (ADR-0038); its keys are refused by the Deny of its parent.
			want: app.TransformSkipped, reason: app.ReasonAccessDenied, made: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := nestedTransformFixture(t, 0, tt.subs...)
			rules := f.set(t, alice(), intoShelf("shelf"))
			v := f.putObject(t, app.PutInput{Key: "0231231.jpg"})
			if tt.change != nil {
				tt.change(t, f)
			}
			from := len(f.trail(t))
			ref := v.Ref()
			result := f.apply(t, rules, "0231231.jpg", &ref)
			if tt.reason == app.ReasonNoTargetSubBucket {
				for _, r := range f.trail(t)[from:] {
					if r.Action == string(iam.ActionPutSubBucket) {
						t.Errorf("the item's sub-bucket was asked for under a removed target: %+v", r)
					}
				}
			}
			if result.Outcome != tt.want || result.Reason != tt.reason {
				t.Fatalf("Apply = %+v, want %s %s", result, tt.want, tt.reason)
			}
			if tt.want == app.TransformCopied && (result.TargetBucket != "catalogue" || !shelfCopyKey.MatchString(result.TargetKey)) {
				t.Errorf("the copy is %s/%s", result.TargetBucket, result.TargetKey)
			}
			_, err := f.meta.GetSubBucket(t.Context(), "catalogue", "shelf/023123")
			if tt.made != (err == nil) {
				t.Errorf("the item's sub-bucket: %v, want made %v", err, tt.made)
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

// TestTryANameUnderASubBucket (PLAN AK.4, ADR-0045 item 7): trying a name
// reports the target sub-bucket of each rule and a key that begins with it.
func TestTryANameUnderASubBucket(t *testing.T) {
	t.Parallel()
	f := nestedTransformFixture(t, 0, [2]string{"shelf", ""}, [2]string{"shelf/top", ""})
	stored := f.set(t, alice(), albiesRule(), intoShelf("shelf"), intoShelf("shelf/top"))
	placeholder := "023123/" + app.TransformPlaceholderUUID + ".jpg"
	tests := []struct {
		name string
		rule int
		want app.TransformTest
	}{
		{name: "into the bucket", rule: 0, want: app.TransformTest{TargetKey: placeholder}},
		{name: "into a sub-bucket", rule: 1, want: app.TransformTest{TargetSubBucket: "shelf", TargetKey: "shelf/" + placeholder}},
		{name: "into a nested one", rule: 2, want: app.TransformTest{TargetSubBucket: "shelf/top", TargetKey: "shelf/top/" + placeholder}},
	}
	got, err := f.svc.Test(t.Context(), alice(), "uploads", "0231231.jpg")
	if err != nil || len(got) != len(tests) {
		t.Fatalf("Test = %+v, %v", got, err)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			want := tt.want
			rule := stored.Rules[tt.rule]
			want.RuleID, want.Label, want.TargetBucket = rule.ID, rule.Label, rule.TargetBucket
			want.Matched, want.Item, want.Sequence, want.Extension = true, "023123", "1", "jpg"
			if !reflect.DeepEqual(got[tt.rule], want) {
				t.Errorf("%+v, want %+v", got[tt.rule], want)
			}
			if !strings.HasPrefix(got[tt.rule].TargetKey, rule.TargetSubBucket) {
				t.Errorf("the key %q does not begin with the target sub-bucket", got[tt.rule].TargetKey)
			}
		})
	}
	if listed := f.listAll(t, "catalogue"); len(listed) != 0 {
		t.Errorf("trying a name wrote %d objects", len(listed))
	}
}
