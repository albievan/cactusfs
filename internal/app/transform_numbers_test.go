package app_test

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// Numbered copies (PLAN AS.7, ADR-0049 item 5): a number per rule and item,
// claimed through the metadata - new objects in the order of their rows,
// those already there in key order at a Run now - the same write keeping
// its number, a new write taking the next, never one used before.

// numbering returns, by the file name of each source, the key of its copy
// in "catalogue", read from the copies' lineage.
func (f *transformFixture) numbering(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, c := range f.listAll(t, "catalogue") {
		v, err := f.objects.Head(t.Context(), porttest.Root(), "catalogue", c.Key)
		if err != nil {
			t.Fatalf("Head(%s): %v", c.Key, err)
		}
		out[v.UserMetadata[bucket.MetaSourceName]] = c.Key
	}
	return out
}

// applyNumbered applies the first rule to the current version of key.
func (f *transformFixture) applyNumbered(t *testing.T, rules bucket.Transformations, key string, number *app.TransformNumber) app.TransformResult {
	t.Helper()
	result, err := f.exec.Apply(t.Context(), app.TransformApply{Bucket: "uploads", Key: key, Rules: rules, Rule: rules.Rules[0], Number: number})
	if err != nil {
		t.Fatalf("Apply(%s): %v", key, err)
	}
	return result
}

// TestNumbersFollowTheUploadOrder: new objects are numbered in the order
// they were written - the order of their rows - not of their keys.
func TestNumbersFollowTheUploadOrder(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newTransformFixture(t, 0)
		f.set(t, alice(), numberedRule())
		_, stop := transformWorker(t, f, f.exec)
		defer stop()
		names := []string{"z.jpg", "c.jpg", "m.jpg", "a.jpg", "q.jpg", "b.jpg", "y.jpg"}
		for _, name := range names {
			f.putObject(t, app.PutInput{Key: "photos/box-1/" + name})
		}
		time.Sleep(10 * time.Second)
		synctest.Wait()
		got := f.numbering(t)
		for i, name := range names {
			if want := fmt.Sprintf("box-1/box-1_%04d.jpg", i+1); got[name] != want {
				t.Errorf("%s was copied to %q, want %q", name, got[name], want)
			}
		}
		if behind := rowsBehind(t, f); behind != 0 {
			t.Errorf("%d rows behind the cursor", behind)
		}
	})
}

// TestARedeliveryKeepsItsNumber: the same write applied again - from the
// outbox again, or by Run now - keeps its number and finds its copy made;
// a number given for another write, or another item, is not used.
func TestARedeliveryKeepsItsNumber(t *testing.T) {
	t.Parallel()
	f := newTransformFixture(t, 0)
	rules := f.set(t, alice(), numberedRule())
	v := f.putObject(t, app.PutInput{Key: "photos/box-1/a.jpg"})
	first := f.applyNumbered(t, rules, "photos/box-1/a.jpg", nil)
	if first.Outcome != app.TransformCopied || first.TargetKey != "box-1/box-1_0001.jpg" {
		t.Fatalf("first = %+v", first)
	}
	for name, number := range map[string]*app.TransformNumber{
		"claimed again":                 nil,
		"the number of the same write":  {DataID: v.DataID.String(), Item: "box-1", N: 1},
		"a number of another write":     {DataID: strings.Repeat("ab", 16), Item: "box-1", N: 7},
		"a number of another item":      {DataID: v.DataID.String(), Item: "box-2", N: 7},
		"a number that is not a number": {DataID: v.DataID.String(), Item: "box-1", N: 0},
	} {
		again := f.applyNumbered(t, rules, "photos/box-1/a.jpg", number)
		if again.Outcome != app.TransformAlready || again.TargetKey != "box-1/box-1_0001.jpg" {
			t.Errorf("%s: %+v", name, again)
		}
	}
	if copies := f.listAll(t, "catalogue"); len(copies) != 1 {
		t.Errorf("%d copies", len(copies))
	}
}

// TestRunNowNumbersInKeyOrder: the objects already there are numbered in
// the order of their keys at their first Run now, whatever the order they
// were written in; a second run finds every copy made.
func TestRunNowNumbersInKeyOrder(t *testing.T) {
	t.Parallel()
	f := newTransformFixture(t, 0)
	names := []string{"d.jpg", "b.jpg", "e.jpg", "a.jpg", "c.jpg"}
	for _, name := range names {
		f.putObject(t, app.PutInput{Key: "photos/box-1/" + name})
	}
	f.putObject(t, app.PutInput{Key: "photos/box-2/z.jpg"})
	f.set(t, alice(), numberedRule())
	svc := runNowService(t, f, nil)
	run, err := svc.StartTransformRun(t.Context(), alice(), app.TransformRunInput{Bucket: "uploads"})
	if err != nil {
		t.Fatal(err)
	}
	if ended := settleRun(t, svc, run.ID); ended.Copied != 6 || ended.Failed != 0 {
		t.Fatalf("first run = %+v", ended)
	}
	got := f.numbering(t)
	sorted := slices.Sorted(slices.Values(names))
	for i, name := range sorted {
		if want := fmt.Sprintf("box-1/box-1_%04d.jpg", i+1); got[name] != want {
			t.Errorf("%s was copied to %q, want %q", name, got[name], want)
		}
	}
	if got["z.jpg"] != "box-2/box-2_0001.jpg" {
		t.Errorf("the other item's first was copied to %q", got["z.jpg"])
	}
	again, err := svc.StartTransformRun(t.Context(), alice(), app.TransformRunInput{Bucket: "uploads"})
	if err != nil {
		t.Fatal(err)
	}
	if ended := settleRun(t, svc, again.ID); ended.Copied != 0 || ended.Already != 6 {
		t.Errorf("second run = %+v", ended)
	}
}

// TestAnOverwriteTakesANewNumber: a new write of a key takes the next
// number of its item; the copy of the write before keeps its own, and no
// number is used twice.
func TestAnOverwriteTakesANewNumber(t *testing.T) {
	t.Parallel()
	f := newTransformFixture(t, 0)
	rules := f.set(t, alice(), numberedRule())
	keys := []string{}
	for range 3 {
		f.putObject(t, app.PutInput{Key: "photos/box-1/a.jpg", Body: strings.NewReader("new bytes"), Size: 9})
		result := f.applyNumbered(t, rules, "photos/box-1/a.jpg", nil)
		if result.Outcome != app.TransformCopied {
			t.Fatalf("Apply = %+v", result)
		}
		keys = append(keys, result.TargetKey)
	}
	if want := []string{"box-1/box-1_0001.jpg", "box-1/box-1_0002.jpg", "box-1/box-1_0003.jpg"}; !slices.Equal(keys, want) {
		t.Errorf("copies %v, want %v", keys, want)
	}
	if copies := f.listAll(t, "catalogue"); len(copies) != 3 {
		t.Errorf("%d copies", len(copies))
	}
}

// TestATakenNameIsNotAlready: a numbered name can be predicted; an object
// put there before the copy is never overwritten, and it is not counted as
// the copy unless its lineage names the rule and the source's version.
func TestATakenNameIsNotAlready(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		metadata func(rule string, source object.Version) map[string]string
		want     app.TransformOutcome
	}{
		"somebody's object": {
			metadata: func(string, object.Version) map[string]string { return map[string]string{"camera": "x100"} },
			want:     app.TransformSkipped,
		},
		"a forged lineage of another version": {
			metadata: func(rule string, _ object.Version) map[string]string {
				return map[string]string{bucket.MetaTransformRule: rule, bucket.MetaSourceVersion: "null"}
			},
			want: app.TransformSkipped,
		},
		"a lineage without the write": {
			metadata: func(rule string, source object.Version) map[string]string {
				return map[string]string{bucket.MetaTransformRule: rule, bucket.MetaSourceVersion: source.Ref().String()}
			},
			want: app.TransformSkipped,
		},
		"the copy's own lineage": {
			metadata: func(rule string, source object.Version) map[string]string {
				copyID := bucket.TransformRule{ID: rule}.CopyID("uploads", "photos/box-1/a.jpg", source.DataID.String())
				return map[string]string{
					"Cactusfs-Transform-Rule": rule, bucket.MetaSourceVersion: source.Ref().String(), "CACTUSFS-COPY-ID": copyID,
				}
			},
			want: app.TransformAlready,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTransformFixture(t, 0)
			rules := f.set(t, alice(), numberedRule())
			source := f.putObject(t, app.PutInput{Key: "photos/box-1/a.jpg"})
			if _, err := f.subs.Create(t.Context(), porttest.Root(), "catalogue", "box-1", nil); err != nil {
				t.Fatal(err)
			}
			taken := f.putObject(t, app.PutInput{
				Bucket: "catalogue", Key: "box-1/box-1_0001.jpg", Body: strings.NewReader("mine"), Size: 4,
				UserMetadata: tt.metadata(rules.Rules[0].ID, source),
			})
			result := f.applyNumbered(t, rules, "photos/box-1/a.jpg", nil)
			if result.Outcome != tt.want || (tt.want == app.TransformSkipped && result.Reason != app.ReasonTargetTaken) {
				t.Fatalf("Apply = %+v, want %s", result, tt.want)
			}
			there, err := f.objects.Head(t.Context(), porttest.Root(), "catalogue", "box-1/box-1_0001.jpg")
			if err != nil || there.DataID != taken.DataID {
				t.Errorf("the object there was replaced: %+v, %v", there, err)
			}
		})
	}
}

// TestFolderItemCopies: the item is the folder below the rule's prefix, and
// each item counts its own numbers from 1.
func TestFolderItemCopies(t *testing.T) {
	t.Parallel()
	f := newTransformFixture(t, 0)
	rules := f.set(t, alice(), numberedRule())
	for _, key := range []string{"photos/box-1/a.jpg", "photos/box-2/a.jpg", "photos/box-1/b.png", "photos/box-2/b", "photos/box-1/2026/c.jpg"} {
		f.putObject(t, app.PutInput{Key: key})
		f.applyNumbered(t, rules, key, nil)
	}
	got := []string{}
	for _, c := range f.listAll(t, "catalogue") {
		got = append(got, c.Key)
	}
	want := []string{"box-1/box-1_0001.jpg", "box-1/box-1_0002.png", "box-1/box-1_0003.jpg", "box-2/box-2_0001.jpg", "box-2/box-2_0002"}
	if !slices.Equal(got, want) {
		t.Errorf("copies %v, want %v", got, want)
	}
	for _, path := range []string{"box-1", "box-2"} {
		if _, err := f.meta.GetSubBucket(t.Context(), "catalogue", path); err != nil {
			t.Errorf("the sub-bucket %s: %v", path, err)
		}
	}
	// A key with no folder below the prefix is no item's.
	f.putObject(t, app.PutInput{Key: "photos/loose.jpg"})
	if result := f.applyNumbered(t, rules, "photos/loose.jpg", nil); result.Outcome != app.TransformSkipped || result.Reason != app.ReasonNoMatch {
		t.Errorf("a key without a folder = %+v", result)
	}
}

// TestNestedSubBucketsLeftOut: a rule that leaves out nested sub-buckets
// copies the keys of its scope and not those below it.
func TestNestedSubBucketsLeftOut(t *testing.T) {
	t.Parallel()
	f := newTransformFixture(t, 0)
	rule := numberedRule()
	rule.ExcludeNested = true
	rules := f.set(t, alice(), rule)
	for key, want := range map[string]app.TransformOutcome{
		"photos/box-1/a.jpg":      app.TransformCopied,
		"photos/box-1/2026/b.jpg": app.TransformSkipped,
		"photos/box-1/x/y/c.jpg":  app.TransformSkipped,
	} {
		f.putObject(t, app.PutInput{Key: key})
		if result := f.applyNumbered(t, rules, key, nil); result.Outcome != want {
			t.Errorf("%s: %+v, want %s", key, result, want)
		}
	}
}

// TestATemplateIntoAMissingTargetSubBucket: a template into the target
// sub-bucket itself, with no directory of its own, needs that sub-bucket
// there, and never makes it.
func TestATemplateIntoAMissingTargetSubBucket(t *testing.T) {
	t.Parallel()
	f := nestedTransformFixture(t, 0, [2]string{"shelf", ""})
	rule := numberedRule()
	rule.TargetSubBucket, rule.TargetTemplate = "shelf", "{item}_{n}.{ext}"
	rules := f.set(t, alice(), rule)
	f.putObject(t, app.PutInput{Key: "photos/box-1/a.jpg"})
	if result := f.applyNumbered(t, rules, "photos/box-1/a.jpg", nil); result.Outcome != app.TransformCopied || result.TargetKey != "shelf/box-1_1.jpg" {
		t.Fatalf("Apply = %+v", result)
	}
	// The copy is removed, then the sub-bucket: the next copy is skipped,
	// and the sub-bucket is not made again.
	if _, err := f.objects.Delete(t.Context(), porttest.Root(), app.DeleteInput{Bucket: "catalogue", Key: "shelf/box-1_1.jpg"}); err != nil {
		t.Fatal(err)
	}
	if err := f.subs.Delete(t.Context(), porttest.Root(), "catalogue", "shelf"); err != nil {
		t.Fatal(err)
	}
	f.putObject(t, app.PutInput{Key: "photos/box-1/b.jpg"})
	if result := f.applyNumbered(t, rules, "photos/box-1/b.jpg", nil); result.Outcome != app.TransformSkipped || result.Reason != app.ReasonNoTargetSubBucket {
		t.Errorf("into a target sub-bucket that is gone = %+v", result)
	}
	if _, err := f.meta.GetSubBucket(t.Context(), "catalogue", "shelf"); err == nil {
		t.Error("the target sub-bucket was made again")
	}
}

// TestSweepAfterARuleIsRemoved: once a numbered rule is removed - replaced
// by another, or every rule removed - the leader sweeps its numbers; those
// of a rule that stays are kept.
func TestSweepAfterARuleIsRemoved(t *testing.T) {
	t.Parallel()
	for name, remove := range map[string]func(t *testing.T, f *transformFixture){
		"replaced by another rule": func(t *testing.T, f *transformFixture) { f.set(t, alice(), albiesRule()) },
		"every rule removed": func(t *testing.T, f *transformFixture) {
			if err := f.svc.Delete(t.Context(), alice(), "uploads"); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				f := newTransformFixture(t, 0)
				stored := f.set(t, alice(), numberedRule())
				ruleID := stored.Rules[0].ID
				w := app.NewDeliveryWorker(app.DeliveryWorkerConfig{
					Targets: f.meta, Outbox: f.meta, Clock: bubbleClock{}, Logger: slog.New(slog.NewJSONHandler(f.logs, nil)),
					Transforms: &app.TransformDeliveryConfig{Rules: f.meta, Applier: f.exec, Numbers: f.meta},
				})
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan struct{})
				go func() {
					defer close(done)
					w.Run(ctx)
				}()
				defer func() {
					cancel()
					<-done
				}()
				for _, key := range []string{"photos/box-1/a.jpg", "photos/box-1/b.jpg"} {
					f.putObject(t, app.PutInput{Key: key})
				}
				time.Sleep(10 * time.Second)
				synctest.Wait()
				// The rule is there: its numbers are kept.
				claim := bucket.TransformClaim{RuleID: ruleID, Item: "box-1", Key: "photos/box-1/z.jpg", DataID: strings.Repeat("cd", 16)}
				if got, err := f.meta.ClaimTransformNumbers(t.Context(), "uploads", []bucket.TransformClaim{claim}); err != nil || !slices.Equal(got, []uint64{3}) {
					t.Fatalf("a claim of the rule while it is there = %v, %v", got, err)
				}
				remove(t, f)
				time.Sleep(30 * time.Second)
				synctest.Wait()
				// Swept: the rule's item counts from 1 again.
				claim.Key = "photos/box-1/y.jpg"
				if got, err := f.meta.ClaimTransformNumbers(t.Context(), "uploads", []bucket.TransformClaim{claim}); err != nil || !slices.Equal(got, []uint64{1}) {
					t.Errorf("a claim of the removed rule = %v, %v: its numbers were not swept", got, err)
				}
			})
		})
	}
}
