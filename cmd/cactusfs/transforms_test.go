package main

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// albiesRule is Albie's example (ADR-0044): an item of 6 digits, a sequence
// of 1, an extension, copied into target.
func albiesRule(target string) bucket.TransformRule {
	return bucket.TransformRule{
		Label: "Items by number", Enabled: true, TargetBucket: target,
		Pattern: bucket.NamePattern{ItemLength: 6, ItemClass: bucket.ItemDigits, SequenceLength: 1, Extension: bucket.ExtensionRequired},
	}
}

// rootOf is the root key of a node as the owner of rules must be: by its
// own access key ID, which the copies find again.
func rootOf(t *testing.T, n *node) iam.Principal {
	t.Helper()
	stored, err := n.meta.GetRootCredential(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return iam.Principal{AccessKeyID: stored.AccessKeyID, Root: true}
}

// copiesIn lists the keys of a bucket until it holds want of them, at most
// 30 s.
func copiesIn(ctx context.Context, t *testing.T, n *node, principal iam.Principal, bucketName string, want int) []string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		page, err := n.objects.List(ctx, principal, bucketName, object.ListOptions{MaxKeys: 100})
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(page.Objects) >= want || time.Now().After(deadline) {
			keys := make([]string, 0, len(page.Objects))
			for _, v := range page.Objects {
				keys = append(keys, v.Key)
			}
			return keys
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestANodeWiresTransformations (PLAN AJ.10): a node on its own applies the
// name transformations of a bucket to a new object from the outbox, through
// its delivery worker; the copy is in a sub-bucket of the target; the
// status is the worker's; the metrics count it and show what waits; a run
// over the objects there are finds it copied.
func TestANodeWiresTransformations(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cfg := nodeConfig(t.TempDir())
	n := mustStart(t, cfg).node
	root := rootOf(t, n)
	for _, name := range []string{"photos", "items"} {
		if err := n.buckets.Create(ctx, root, name); err != nil {
			t.Fatal(err)
		}
	}
	rules, err := n.transforms.Put(ctx, root, "photos", []bucket.TransformRule{albiesRule("items")})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	// Before the worker runs there is nobody to ask.
	if _, err := n.transforms.Status(ctx, root, "photos"); !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("Status before the worker runs = %v, want unavailable", err)
	}
	n.startBackground(ctx, cfg)
	if _, err := n.objects.Put(ctx, root, app.PutInput{Bucket: "photos", Key: "0231231.jpg", Body: strings.NewReader("a picture"), Size: 9}); err != nil {
		t.Fatal(err)
	}
	keys := copiesIn(ctx, t, n, root, "items", 1)
	if len(keys) != 1 || !strings.HasPrefix(keys[0], "023123/") || !strings.HasSuffix(keys[0], ".jpg") {
		t.Fatalf("the target holds %v", keys)
	}
	if _, err := n.subBuckets.Get(ctx, root, "items", "023123"); err != nil {
		t.Errorf("the sub-bucket of the item: %v", err)
	}
	var status ports.TransformStatus
	deadline := time.Now().Add(30 * time.Second)
	for {
		status, err = n.transforms.Status(ctx, root, "photos")
		if err == nil && status.Copied == 1 && status.Pending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Status = %+v, %v", status, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if status.Bucket != "photos" || status.State != ports.DeliveryOK {
		t.Errorf("Status = %+v", status)
	}
	metrics := samples(t, n.telemetry)
	for name, want := range map[string]float64{
		"cactusfs_transform_copies_total{outcome=copied,reason=none}": 1,
		"cactusfs_transform_pending{}":                                0,
	} {
		if got, ok := metrics[name]; !ok || got != want {
			t.Errorf("%s = %v (exposed: %v), want %v", name, got, ok, want)
		}
	}

	// Run now: the object is there and copied already.
	run, err := n.activities.StartTransformRun(ctx, root, app.TransformRunInput{Bucket: "photos", RuleID: rules.Rules[0].ID})
	if err != nil {
		t.Fatalf("StartTransformRun: %v", err)
	}
	deadline = time.Now().Add(30 * time.Second)
	for !run.State.Final() {
		if time.Now().After(deadline) {
			t.Fatalf("the run is still %+v", run.Activity)
		}
		time.Sleep(20 * time.Millisecond)
		if run, err = n.activities.Get(ctx, root, run.ID); err != nil {
			t.Fatal(err)
		}
	}
	if run.Copied != 0 || run.Already != 1 {
		t.Errorf("the run copied %d and found %d copied, want 0 and 1", run.Copied, run.Already)
	}
}

// TestANodeWiresTransformationsIntoASubBucket (PLAN AK.5, ADR-0045): the
// transformations of a node are given its sub-buckets and their settings,
// so a rule into a sub-bucket is saved only into one that is there and
// whose items are no deeper than the setting, and the worker copies under
// it, the item made as a nested sub-bucket.
func TestANodeWiresTransformationsIntoASubBucket(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cfg := nodeConfig(t.TempDir())
	n := mustStart(t, cfg).node
	root := rootOf(t, n)
	for _, name := range []string{"photos", "items"} {
		if err := n.buckets.Create(ctx, root, name); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"catalogue", "catalogue/2026"} {
		if _, err := n.subBuckets.Put(ctx, root, "items", path, nil); err != nil {
			t.Fatal(err)
		}
	}
	into := func(path string) []bucket.TransformRule {
		rule := albiesRule("items")
		rule.TargetSubBucket = path
		return []bucket.TransformRule{rule}
	}
	if _, err := n.transforms.Put(ctx, root, "photos", into("catalogue/2027")); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("a rule into no such sub-bucket = %v, want invalid", err)
	}
	if _, err := n.subBucketSettings.Put(ctx, root, bucket.SubBucketSettings{MaxDepth: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.transforms.Put(ctx, root, "photos", into("catalogue/2026")); !errors.Is(err, domain.ErrSubBucketTooDeep) {
		t.Errorf("a rule whose items would be too deep = %v, want too deep", err)
	}
	if _, err := n.subBucketSettings.Put(ctx, root, bucket.DefaultSubBucketSettings()); err != nil {
		t.Fatal(err)
	}
	kept, err := n.transforms.Put(ctx, root, "photos", into("catalogue/2026"))
	if err != nil || len(kept.Rules) != 1 || kept.Rules[0].TargetSubBucket != "catalogue/2026" {
		t.Fatalf("Put = %+v, %v", kept, err)
	}

	n.startBackground(ctx, cfg)
	if _, err := n.objects.Put(ctx, root, app.PutInput{Bucket: "photos", Key: "0231231.jpg", Body: strings.NewReader("a picture"), Size: 9}); err != nil {
		t.Fatal(err)
	}
	keys := copiesIn(ctx, t, n, root, "items", 1)
	if len(keys) != 1 || !strings.HasPrefix(keys[0], "catalogue/2026/023123/") || !strings.HasSuffix(keys[0], ".jpg") {
		t.Fatalf("the target holds %v", keys)
	}
	if _, err := n.subBuckets.Get(ctx, root, "items", "catalogue/2026/023123"); err != nil {
		t.Errorf("the sub-bucket of the item: %v", err)
	}
}

// TestEndingTheSessionsOfAUserStopsTheirRules (PLAN AJ.10): the IAM use
// cases and the resets of passwords of a node are told when the sessions of
// a user are ended, and turn off the rules the user set through the
// console.
func TestEndingTheSessionsOfAUserStopsTheirRules(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n := mustStart(t, nodeConfig(t.TempDir())).node
	root := rootOf(t, n)
	for _, name := range []string{"photos", "items"} {
		if err := n.buckets.Create(ctx, root, name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := n.iam.CreateUser(ctx, root, app.UserInput{Name: "carol", Roles: []string{iam.RoleClusterAdmin}, Password: "a password for carol"}); err != nil {
		t.Fatal(err)
	}
	// carol as a session of the console makes her: by her name and her
	// policies, with no key.
	identity, err := n.meta.ResolveUser(ctx, "carol")
	if err != nil {
		t.Fatal(err)
	}
	carol := iam.Principal{User: "carol", UserCreatedAt: identity.User.CreatedAt, Policies: identity.Policies}
	set, err := n.transforms.Put(ctx, carol, "photos", []bucket.TransformRule{albiesRule("items")})
	if err != nil {
		t.Fatalf("Put as a console user: %v", err)
	}
	if !set.Rules[0].Enabled || set.Owner.User != "carol" {
		t.Fatalf("the rules as set = %+v", set)
	}
	if _, err := n.iam.RevokeUser(ctx, root, "carol"); err != nil {
		t.Fatalf("RevokeUser: %v", err)
	}
	after, err := n.transforms.Get(ctx, root, "photos")
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Rules) != 1 || after.Rules[0].Enabled {
		t.Errorf("the rules of carol after her sessions were ended = %+v", after.Rules)
	}
	// The resets of passwords are told too: a reset with a link ends the
	// sessions as a change of the password does.
	field := reflect.ValueOf(n.passwordResets).Elem().FieldByName("sessionsEnded")
	if !field.IsValid() || field.IsNil() {
		t.Error("the resets of passwords are not told when they end the sessions of a user")
	}
}

// TestTransformStatusFromAnyNode: the status of a bucket's transformations
// answers from any node of a cluster - the one that leads from its worker,
// the others by asking it over node RPC.
func TestTransformStatusFromAnyNode(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t, fourNodes())
	c.start(c.all()...)
	admin := rootOf(t, c.node("n1"))
	for _, name := range []string{"photos", "items"} {
		if err := c.node("n2").buckets.Create(ctx, admin, name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.node("n2").transforms.Put(ctx, admin, "photos", []bucket.TransformRule{albiesRule("items")}); err != nil {
		t.Fatalf("Put through n2: %v", err)
	}
	for _, id := range c.all() {
		workerCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
		done := make(chan struct{})
		worker := c.node(id).delivery
		go func() {
			defer close(done)
			worker.Run(workerCtx)
		}()
		t.Cleanup(func() {
			stop()
			<-done
		})
	}
	for _, id := range c.all() {
		deadline := time.Now().Add(30 * time.Second)
		for {
			status, err := c.node(id).transforms.Status(ctx, admin, "photos")
			if err == nil {
				if status.Bucket != "photos" || status.State != ports.DeliveryOK {
					t.Errorf("the status through %s = %+v", id, status)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the status through %s: %v", id, err)
			}
			time.Sleep(50 * time.Millisecond)
		}
		if _, err := c.node(id).transforms.Status(ctx, admin, "items"); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("the status of a bucket without rules through %s = %v", id, err)
		}
	}
}

// TestTransformAttemptsGrowWithSize: an attempt at a row of transformations
// has the base for an object without bytes, and as long again as its size
// takes at the floor rate - a large object does not time out at the base -
// without overflowing.
func TestTransformAttemptsGrowWithSize(t *testing.T) {
	t.Parallel()
	base := deliveryAttemptTimeout(10 * time.Second)
	of := transformAttemptTimeout(base)
	for name, tt := range map[string]struct {
		size int64
		want time.Duration
	}{
		"no bytes":    {0, base},
		"a few bytes": {10, base + time.Second},
		"1 GiB":       {1 << 30, base + time.Duration((1<<30)/app.ReplicationFloorRate+1)*time.Second},
		"the most":    {1<<63 - 1, time.Duration(1<<63 - 1)},
	} {
		if got := of(delivery.Item{Size: tt.size}); got != tt.want {
			t.Errorf("%s: %s, want %s", name, got, tt.want)
		}
	}
}

// TestANodeGivesTransformsTimeToCopyLargeObjects: the delivery worker of a
// node gives an attempt at a row of transformations the time its object's
// size takes, not the deadline of a notification.
func TestANodeGivesTransformsTimeToCopyLargeObjects(t *testing.T) {
	t.Parallel()
	cfg := nodeConfig(t.TempDir())
	n := mustStart(t, cfg).node
	base := deliveryAttemptTimeout(cfg.DeliveryTimeout)
	small := n.delivery.AttemptTimeout(delivery.ConsumerTransform, delivery.Item{Size: 1})
	large := n.delivery.AttemptTimeout(delivery.ConsumerTransform, delivery.Item{Size: 10 << 30})
	if small <= base || large <= small || large < base+time.Duration((10<<30)/app.ReplicationFloorRate)*time.Second {
		t.Errorf("an attempt at a transformation of 1 byte has %s, of 10 GiB %s; the base is %s", small, large, base)
	}
	if got := n.delivery.AttemptTimeout(delivery.ConsumerNotification, delivery.Item{Size: 10 << 30}); got != base {
		t.Errorf("an attempt at a notification of 10 GiB has %s, want %s", got, base)
	}
}

// TestANodeWiresNumberedTransformations (PLAN AS.9, ADR-0049): a node gives
// its executor and its delivery worker the numbers of the metadata, so new
// objects are copied with numbers in the order they were written, the
// numbers are counted in the metrics, and a run over the objects there are
// finds every copy made.
func TestANodeWiresNumberedTransformations(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cfg := nodeConfig(t.TempDir())
	n := mustStart(t, cfg).node
	root := rootOf(t, n)
	for _, name := range []string{"photos", "items"} {
		if err := n.buckets.Create(ctx, root, name); err != nil {
			t.Fatal(err)
		}
	}
	rule := bucket.TransformRule{
		Label: "numbered", Enabled: true, Prefix: "in/", TargetBucket: "items", TargetTemplate: "{item}/{item}_{n:3}.{ext}",
		Name: &bucket.NameBuilder{
			Parts:     []bucket.NamePart{{Rest: true, Class: bucket.CharAny, Role: bucket.RoleIgnore}},
			Extension: bucket.ExtensionOptional, ItemFrom: bucket.ItemFromFolder,
		},
	}
	if _, err := n.transforms.Put(ctx, root, "photos", []bucket.TransformRule{rule}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	n.startBackground(ctx, cfg)
	for _, name := range []string{"z.jpg", "a.jpg", "m.jpg"} {
		if _, err := n.objects.Put(ctx, root, app.PutInput{Bucket: "photos", Key: "in/box-1/" + name, Body: strings.NewReader(name), Size: int64(len(name))}); err != nil {
			t.Fatal(err)
		}
	}
	keys := copiesIn(ctx, t, n, root, "items", 3)
	want := []string{"box-1/box-1_001.jpg", "box-1/box-1_002.jpg", "box-1/box-1_003.jpg"}
	if !slices.Equal(keys, want) {
		t.Fatalf("the target holds %v, want %v", keys, want)
	}
	for i, name := range []string{"z.jpg", "a.jpg", "m.jpg"} {
		v, err := n.objects.Head(ctx, root, "items", want[i])
		if err != nil || v.UserMetadata[bucket.MetaSourceName] != name {
			t.Errorf("%s holds the copy of %q, want %q (%v)", want[i], v.UserMetadata[bucket.MetaSourceName], name, err)
		}
	}
	if got := samples(t, n.telemetry)["cactusfs_transform_numbers_claimed_total{}"]; got < 3 {
		t.Errorf("cactusfs_transform_numbers_claimed_total = %v, want at least 3", got)
	}
	run, err := n.activities.StartTransformRun(ctx, root, app.TransformRunInput{Bucket: "photos"})
	if err != nil {
		t.Fatalf("StartTransformRun: %v", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for !run.State.Final() {
		if time.Now().After(deadline) {
			t.Fatalf("the run is still %+v", run.Activity)
		}
		time.Sleep(20 * time.Millisecond)
		if run, err = n.activities.Get(ctx, root, run.ID); err != nil {
			t.Fatal(err)
		}
	}
	if run.Copied != 0 || run.Already != 3 {
		t.Errorf("the run copied %d and found %d copied, want 0 and 3", run.Copied, run.Already)
	}
}
