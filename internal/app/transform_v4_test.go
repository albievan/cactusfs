package app_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// Rules of version 4 (PLAN AS.6, ADR-0049): a name builder, the item from
// the folder, nested sub-buckets left out and a target template, saved at
// metadata level 15 and tried as drafts.

// lastThree is Albie's "the last 3 characters are a sub-bucket": the rest
// is the item, then 3 letters or digits as {sub1}, an extension.
func lastThree() *bucket.NameBuilder {
	return &bucket.NameBuilder{
		Parts: []bucket.NamePart{
			{Rest: true, Class: bucket.CharAlnum, Role: bucket.RoleItem},
			{Length: 3, Class: bucket.CharAlnum, Role: bucket.RoleSub},
		},
		Extension: bucket.ExtensionRequired,
	}
}

// folderItem takes the item from the sub-bucket below the prefix and
// ignores the file name.
func folderItem() *bucket.NameBuilder {
	return &bucket.NameBuilder{
		Parts:     []bucket.NamePart{{Rest: true, Class: bucket.CharAny, Role: bucket.RoleIgnore}},
		Extension: bucket.ExtensionOptional, ItemFrom: bucket.ItemFromFolder,
	}
}

// numberedRule copies the objects of every folder of "photos/" into
// "catalogue" as "<item>/<item>_<n:4>.<ext>".
func numberedRule() bucket.TransformRule {
	return bucket.TransformRule{
		Label: "numbered", Enabled: true, Prefix: "photos/", Name: folderItem(), TargetBucket: "catalogue",
		TargetTemplate: "{item}/{item}_{n:4}.{ext}",
	}
}

// TestPutRulesOfVersion4: rules with a name builder, a template or nested
// sub-buckets left out are kept as a document of version 4 and read back
// as they were given; a rule of the documents before beside them keeps its
// pattern.
func TestPutRulesOfVersion4(t *testing.T) {
	t.Parallel()
	nested := albiesRule()
	nested.Prefix, nested.ExcludeNested = "incoming/", true
	builder := albiesRule()
	builder.Pattern, builder.Name, builder.TargetTemplate = bucket.NamePattern{}, lastThree(), "{sub1}/{item}/{uuid}.{ext}"
	tests := []struct {
		name    string
		rules   []bucket.TransformRule
		wantErr error
	}{
		{name: "nested sub-buckets left out", rules: []bucket.TransformRule{nested}},
		{name: "a name builder and a template", rules: []bucket.TransformRule{builder}},
		{name: "numbered copies of a folder's item", rules: []bucket.TransformRule{numberedRule()}},
		{name: "beside a rule of version 1", rules: []bucket.TransformRule{albiesRule(), numberedRule()}},
		{
			name: "a template with a target prefix", wantErr: domain.ErrInvalidArgument,
			rules: []bucket.TransformRule{func() bucket.TransformRule { r := builder; r.TargetPrefix = "north"; return r }()},
		},
		{
			name: "both a pattern and a name", wantErr: domain.ErrInvalidArgument,
			rules: []bucket.TransformRule{func() bucket.TransformRule { r := builder; r.Pattern = albiesRule().Pattern; return r }()},
		},
		{
			name: "a numbered file name without the item", wantErr: domain.ErrInvalidArgument,
			rules: []bucket.TransformRule{func() bucket.TransformRule { r := numberedRule(); r.TargetTemplate = "{n}.{ext}"; return r }()},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newTransformFixture(t, 0)
			stored, err := f.svc.Put(t.Context(), alice(), "uploads", tt.rules)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("Put = %v, want %v", err, tt.wantErr)
				}
				if got, err := f.svc.Get(t.Context(), porttest.Root(), "uploads"); err != nil || len(got.Rules) != 0 {
					t.Errorf("a refused Put stored %+v, %v", got, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if stored.Version != bucket.TransformationsVersion4 {
				t.Errorf("the document is of version %d", stored.Version)
			}
			got, err := f.svc.Get(t.Context(), alice(), "uploads")
			if err != nil || len(got.Rules) != len(tt.rules) || got.Version != bucket.TransformationsVersion4 {
				t.Fatalf("Get = %+v, %v", got, err)
			}
			for i, rule := range got.Rules {
				want := tt.rules[i]
				want.ID = rule.ID
				if !reflect.DeepEqual(rule, want) {
					t.Errorf("rule %d kept as %+v, want %+v", i, rule, want)
				}
			}
		})
	}
}

// TestPutVersion4BelowLevel15: below metadata level 15 a document of
// version 4 is refused with a BelowLevelError that says the level it needs,
// and nothing is kept; a rule of the documents before is still kept.
func TestPutVersion4BelowLevel15(t *testing.T) {
	t.Parallel()
	nested := albiesRule()
	nested.ExcludeNested = true
	for _, rules := range [][]bucket.TransformRule{{numberedRule()}, {nested}, {albiesRule(), numberedRule()}} {
		f := newTransformFixture(t, int(ports.Level14))
		_, err := f.svc.Put(t.Context(), alice(), "uploads", rules)
		var below *ports.BelowLevelError
		if !errors.As(err, &below) || below.Needs != ports.Level15 || !errors.Is(err, domain.ErrUnavailable) {
			t.Fatalf("Put = %v, want a BelowLevelError of level 15", err)
		}
		if got, err := f.svc.Get(t.Context(), porttest.Root(), "uploads"); err != nil || len(got.Rules) != 0 {
			t.Errorf("a refused Put stored %+v, %v", got, err)
		}
		if stored, err := f.svc.Put(t.Context(), alice(), "uploads", []bucket.TransformRule{albiesRule()}); err != nil || stored.Version != bucket.TransformationsVersion {
			t.Errorf("a rule of version 1 at level 14: %+v, %v", stored, err)
		}
	}
}

// TestTryADraftRule: a draft is judged and tried, whatever it was given as
// its ID or whether it is enabled, and nothing is kept or written; a draft
// that could not be stored, a name that cannot be a key, a bucket that is
// not there and a caller without the action are refused.
func TestTryADraftRule(t *testing.T) {
	t.Parallel()
	f := newTransformFixture(t, 0)
	builder := bucket.TransformRule{Enabled: false, Prefix: "in/", Name: lastThree(), TargetBucket: "catalogue", TargetTemplate: "{sub1}/{item}/{uuid}.{ext}"}
	nested := albiesRule()
	nested.Prefix, nested.ExcludeNested = "in/", true
	placeholder := app.TransformPlaceholderUUID
	tests := []struct {
		name    string
		rule    bucket.TransformRule
		key     string
		want    app.TransformTest
		wantErr error
	}{
		{
			name: "the last three a sub-bucket", rule: builder, key: "in/023123ABC.png",
			want: app.TransformTest{
				Matched: true, Item: "023123", Extension: "png", Subs: []string{"abc"}, TargetKey: "abc/023123/" + placeholder + ".png",
			},
		},
		{name: "not under the prefix", rule: builder, key: "out/023123ABC.png", want: app.TransformTest{Reason: app.TestNotUnderPrefix}},
		{name: "no match", rule: builder, key: "in/AB.png", want: app.TransformTest{Reason: app.TestNoPatternMatch}},
		{name: "a nested key left out", rule: nested, key: "in/2026/0231231.jpg", want: app.TransformTest{Reason: app.TestOutOfScope}},
		{
			name: "a key of the scope itself", rule: nested, key: "in/0231231.jpg",
			want: app.TransformTest{Matched: true, Item: "023123", Sequence: "1", Extension: "jpg", TargetKey: "023123/" + placeholder + ".jpg"},
		},
		{
			name: "a numbered copy", rule: numberedRule(), key: "photos/box-7/IMG 0001.JPG",
			want: app.TransformTest{Matched: true, Item: "box-7", Extension: "JPG", Numbered: true, TargetKey: "box-7/box-7_0000.JPG"},
		},
		{
			name: "a draft that cannot be stored", key: "in/x.png", wantErr: domain.ErrInvalidArgument,
			rule: func() bucket.TransformRule { r := builder; r.TargetPrefix = "x"; return r }(),
		},
		{name: "a name that is no key", rule: builder, key: "", wantErr: domain.ErrInvalidObjectKey},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := f.svc.TestDraft(t.Context(), alice(), "uploads", tt.key, tt.rule)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("TestDraft = %+v, %v, want %v", got, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := tt.want
			want.Label, want.TargetBucket, want.TargetTemplate = tt.rule.Label, tt.rule.TargetBucket, tt.rule.TargetTemplate
			if !reflect.DeepEqual(got, want) {
				t.Errorf("TestDraft = %+v, want %+v", got, want)
			}
		})
	}
	if _, err := f.svc.TestDraft(t.Context(), alice(), "nowhere", "in/x.png", builder); !errors.Is(err, domain.ErrBucketNotFound) {
		t.Errorf("a draft of a bucket that is not there = %v", err)
	}
	if _, err := f.svc.TestDraft(t.Context(), iam.Principal{User: "carol", Session: session("10.0.0.9")}, "uploads", "in/x.png", builder); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("a draft without the action = %v", err)
	}
	// A draft that names an ID keeps it in what it is told, and is kept
	// nowhere.
	withID := builder
	withID.ID = "0123456789abcdef0123456789abcdef"
	if got, err := f.svc.TestDraft(t.Context(), alice(), "uploads", "in/023123ABC.png", withID); err != nil || got.RuleID != withID.ID {
		t.Errorf("a draft with an ID = %+v, %v", got, err)
	}
	if got, err := f.svc.Get(t.Context(), porttest.Root(), "uploads"); err != nil || len(got.Rules) != 0 {
		t.Errorf("a draft stored %+v, %v", got, err)
	}
	if listed := f.listAll(t, "catalogue"); len(listed) != 0 {
		t.Errorf("trying a draft wrote %d objects", len(listed))
	}
}

// TestTryANameInAFolderItem: a stored rule that takes the item from the
// folder is tried as Test tries every rule: the folder below the prefix is
// the item, a key with no folder is out of the scope, and a numbered copy
// is shown with the placeholder number.
func TestTryANameInAFolderItem(t *testing.T) {
	t.Parallel()
	f := newTransformFixture(t, 0)
	stored := f.set(t, alice(), numberedRule())
	rule := stored.Rules[0]
	tests := []struct {
		key  string
		want app.TransformTest
	}{
		{"photos/box-7/a.jpg", app.TransformTest{Matched: true, Item: "box-7", Extension: "jpg", Numbered: true, TargetKey: "box-7/box-7_0000.jpg"}},
		{"photos/box-7/2026/a.jpg", app.TransformTest{Matched: true, Item: "box-7", Extension: "jpg", Numbered: true, TargetKey: "box-7/box-7_0000.jpg"}},
		{
			"photos/aux/a.jpg",
			app.TransformTest{Matched: true, Item: "aux", Extension: "jpg", Numbered: true, TargetKey: "aux/aux_0000.jpg", Warnings: []string{app.TestWarnWindowsReserved}},
		},
		{"photos/a.jpg", app.TransformTest{Numbered: true, Reason: app.TestOutOfScope}},
		{"photos/Box 7/a.jpg", app.TransformTest{Numbered: true, Reason: app.TestOutOfScope}},
		{"other/box-7/a.jpg", app.TransformTest{Numbered: true, Reason: app.TestNotUnderPrefix}},
	}
	for _, tt := range tests {
		got, err := f.svc.Test(t.Context(), alice(), "uploads", tt.key)
		if err != nil || len(got) != 1 {
			t.Fatalf("%s: Test = %+v, %v", tt.key, got, err)
		}
		want := tt.want
		want.RuleID, want.Label, want.TargetBucket, want.TargetTemplate = rule.ID, rule.Label, rule.TargetBucket, rule.TargetTemplate
		if !reflect.DeepEqual(got[0], want) {
			t.Errorf("%s: %+v, want %+v", tt.key, got[0], want)
		}
	}
}

// TestTemplateDepthIsJudged: the directories of a template, below the
// target sub-bucket, are judged against the deployment's depth; a template
// into the target itself needs no sub-bucket at all.
func TestTemplateDepthIsJudged(t *testing.T) {
	t.Parallel()
	under := func(path, template string) bucket.TransformRule {
		rule := numberedRule()
		rule.TargetSubBucket, rule.TargetTemplate = path, template
		return rule
	}
	tests := []struct {
		name    string
		depth   int
		rule    bucket.TransformRule
		wantErr error
	}{
		{name: "into the target itself", depth: 1, rule: under("", "{item}_{n}.{ext}")},
		{name: "two levels at a depth of 2", depth: 2, rule: under("", "x/{item}/{item}_{n}.{ext}")},
		{name: "two levels at a depth of 1", depth: 1, rule: under("", "x/{item}/{item}_{n}.{ext}"), wantErr: domain.ErrSubBucketTooDeep},
		{name: "under a sub-bucket, three levels at 3", depth: 3, rule: under("shelf", "x/{item}/{item}_{n}.{ext}")},
		{name: "under a sub-bucket, three levels at 2", depth: 2, rule: under("shelf", "x/{item}/{item}_{n}.{ext}"), wantErr: domain.ErrSubBucketTooDeep},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := nestedTransformFixture(t, 0, [2]string{"shelf", ""})
			f.setDepth(t, tt.depth)
			_, err := f.svc.Put(t.Context(), alice(), "uploads", []bucket.TransformRule{tt.rule})
			if !errors.Is(err, tt.wantErr) || (tt.wantErr == nil && err != nil) {
				t.Fatalf("Put = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

// TestTheLegacyFormRefusesVersion4: the form of the rules before version 4
// reads and sets rules of a pattern as before, and answers a conflict for
// rules of version 4 - which it cannot show, and would drop unseen -
// changing nothing; who may not set the rules learns nothing of them.
func TestTheLegacyFormRefusesVersion4(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		stored  []bucket.TransformRule
		caller  iam.Principal
		wantGet error
		wantPut error
	}{
		{name: "none", caller: alice()},
		{name: "rules of a pattern", stored: []bucket.TransformRule{albiesRule()}, caller: alice()},
		{name: "rules of version 4", stored: []bucket.TransformRule{numberedRule()}, caller: alice(), wantGet: domain.ErrConflict, wantPut: domain.ErrConflict},
		{
			name: "rules of version 4, a caller without the actions", stored: []bucket.TransformRule{numberedRule()},
			caller: iam.Principal{User: "carol", Session: session("10.0.0.9")}, wantGet: domain.ErrAccessDenied, wantPut: domain.ErrAccessDenied,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newTransformFixture(t, 0)
			var stored bucket.Transformations
			if len(tt.stored) > 0 {
				stored = f.set(t, alice(), tt.stored...)
			}
			if _, err := f.svc.GetLegacy(t.Context(), tt.caller, "uploads"); !errors.Is(err, tt.wantGet) || (tt.wantGet == nil && err != nil) {
				t.Errorf("GetLegacy = %v, want %v", err, tt.wantGet)
			}
			_, err := f.svc.PutLegacy(t.Context(), tt.caller, "uploads", []bucket.TransformRule{albiesRule()})
			if !errors.Is(err, tt.wantPut) || (tt.wantPut == nil && err != nil) {
				t.Fatalf("PutLegacy = %v, want %v", err, tt.wantPut)
			}
			if tt.wantPut != nil {
				got, err := f.svc.Get(t.Context(), porttest.Root(), "uploads")
				if err != nil || !reflect.DeepEqual(got.Rules, stored.Rules) {
					t.Errorf("a refused PutLegacy changed the rules: %+v, %v", got.Rules, err)
				}
			}
		})
	}
}
