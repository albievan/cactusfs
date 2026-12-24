package app_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// transformFixture is a node with name transformations, every decision made
// by the real authorizer over the fixture's stores.
type transformFixture struct {
	*fixture
	identities *porttest.MemIAM
	auditor    *app.Auditor
	authz      *app.Authorizer
	buckets    *app.BucketService
	subs       *app.SubBucketService
	users      *activityIdentities
	sessions   *activitySessions
	rootKey    string
	svc        *app.TransformService
	exec       *app.TransformExecutor
}

var transformUserCreated = testNow.Add(-time.Hour)

// testDigest stands for the inbound adapter's entity tag.
func testDigest(body io.Reader) (io.Reader, func() (string, error)) {
	h := sha256.New()
	return io.TeeReader(body, h), func() (string, error) { return hex.EncodeToString(h.Sum(nil)[:16]), nil }
}

func newTransformFixture(t *testing.T, level int) *transformFixture {
	t.Helper()
	base := newFixture(t)
	if level != 0 {
		base.meta.Level = level
	}
	logger := slog.New(slog.NewJSONHandler(base.logs, nil))
	f := &transformFixture{fixture: base, identities: porttest.NewMemIAM(), rootKey: porttest.Root().AccessKeyID}
	f.auditor = app.NewAuditor(f.identities, f.clock, logger)
	f.authz = app.NewAuthorizer(logger, f.clock, f.auditor).WithBucketPolicies(f.meta)
	// alice is held to the upload limit her record says (ADR-0046): none
	// of her own, so the default, until a test gives her one.
	if err := f.identities.PutUser(t.Context(), iam.User{Name: "alice", CreatedAt: transformUserCreated}, true, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	f.objects = f.objectServiceWith(t, func(cfg *app.ObjectServiceConfig) { cfg.Authz, cfg.UploadLimits = f.authz, f.identities })
	f.buckets = app.NewBucketService(f.meta, f.authz, f.clock)
	f.subs = app.NewSubBucketService(f.meta, f.authz, f.auditor, f.clock, logger)
	f.users = &activityIdentities{users: map[string]iam.Identity{}, keys: map[string]iam.Identity{}}
	f.sessions = &activitySessions{marks: map[string]ports.Session{}}
	admin := iam.BuiltInPolicies()[iam.RoleBucketAdmin]
	alice := iam.User{Name: "alice", CreatedAt: transformUserCreated}
	f.users.users["alice"] = iam.Identity{User: alice, Policies: []iam.Document{admin}}
	f.users.keys["AKALICE"] = iam.Identity{User: alice, Key: iam.APIKey{AccessKeyID: "AKALICE"}, Policies: []iam.Document{admin}}
	f.svc = app.NewTransformService(app.TransformServiceConfig{
		Buckets: f.meta, Authz: f.authz, Auditor: f.auditor, IAM: f.users, Clock: f.clock, Entropy: rand.Reader,
		SubBuckets: f.meta, SubBucketSettings: f.meta,
	})
	exec, err := app.NewTransformExecutor(app.TransformExecutorConfig{
		Objects: f.objects, SubBuckets: f.subs, Lookup: f.meta, IAM: f.users, Sessions: f.sessions,
		RootKey: func(context.Context) (string, error) {
			return f.rootKey, nil
		},
		Governor: app.NewGovernor(0), Clock: f.clock, Digest: testDigest, Numbers: f.meta,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.exec = exec
	for _, name := range []string{"uploads", "catalogue"} {
		if err := f.buckets.Create(t.Context(), porttest.Root(), name); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// alice signs in to the console and holds bucket-admin (s3:*).
func alice(extra ...iam.Document) iam.Principal {
	return iam.Principal{
		User: "alice", UserCreatedAt: transformUserCreated,
		Policies: append([]iam.Document{iam.BuiltInPolicies()[iam.RoleBucketAdmin]}, extra...), Session: session("10.0.0.7"),
	}
}

// alicesKey is alice signed with her API key.
func alicesKey() iam.Principal {
	p := alice()
	p.AccessKeyID = "AKALICE"
	return p
}

// albiesRule is Albie's example: an item of 6 digits, a sequence of 1
// digit, an extension, into "catalogue".
func albiesRule() bucket.TransformRule {
	return bucket.TransformRule{
		Label: "items", Enabled: true, TargetBucket: "catalogue",
		Pattern: bucket.NamePattern{ItemLength: 6, ItemClass: bucket.ItemDigits, SequenceLength: 1, Extension: bucket.ExtensionRequired},
	}
}

// set puts rules as alice and returns them as stored.
func (f *transformFixture) set(t *testing.T, p iam.Principal, rules ...bucket.TransformRule) bucket.Transformations {
	t.Helper()
	stored, err := f.svc.Put(t.Context(), p, "uploads", rules)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	return stored
}

// putObject puts an object as root.
func (f *transformFixture) putObject(t *testing.T, in app.PutInput) object.Version {
	t.Helper()
	if in.Bucket == "" {
		in.Bucket = "uploads"
	}
	if in.Body == nil {
		in.Body, in.Size = strings.NewReader("bytes of "+in.Key), int64(len("bytes of "+in.Key))
	}
	v, err := f.objects.Put(t.Context(), porttest.Root(), in)
	if err != nil {
		t.Fatalf("Put(%s): %v", in.Key, err)
	}
	return v
}

func (f *transformFixture) apply(t *testing.T, rules bucket.Transformations, key string, ref *object.VersionRef) app.TransformResult {
	t.Helper()
	result, err := f.exec.Apply(t.Context(), app.TransformApply{Bucket: "uploads", Key: key, Version: ref, Rules: rules, Rule: rules.Rules[0]})
	if err != nil {
		t.Fatalf("Apply(%s): %v", key, err)
	}
	return result
}

// listAll lists every key of a bucket.
func (f *transformFixture) listAll(t *testing.T, bucketName string) []object.Version {
	t.Helper()
	page, err := f.objects.List(t.Context(), porttest.Root(), bucketName, object.ListOptions{MaxKeys: 1000})
	if err != nil {
		t.Fatal(err)
	}
	return page.Objects
}

func (f *transformFixture) trail(t *testing.T) []audit.Record {
	t.Helper()
	f.auditor.Flush(t.Context())
	records, err := f.identities.ListAudit(t.Context(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return records
}

var copyKey = regexp.MustCompile(`^023123/[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\.jpg$`)

// TestAlbiesExample: 0231231.jpg and 0231232.jpg in "uploads" become one
// sub-bucket 023123 in "catalogue" with two copies under GUIDs, the
// extension kept, with their lineage, their bytes, type and tags; applied
// again, nothing more is made.
func TestAlbiesExample(t *testing.T) {
	t.Parallel()
	f := newTransformFixture(t, 0)
	rules := f.set(t, alice(), albiesRule())
	sources := map[string]object.Version{}
	for _, name := range []string{"0231231.jpg", "0231232.jpg"} {
		sources[name] = f.putObject(t, app.PutInput{
			Key: name, ContentType: "image/jpeg", UserMetadata: map[string]string{"camera": "x100"},
			Tags: []object.Tag{{Key: "shoot", Value: "spring"}},
		})
	}
	copies := map[string]string{}
	for name, source := range sources {
		ref := source.Ref()
		result := f.apply(t, rules, name, &ref)
		if result.Outcome != app.TransformCopied || result.TargetBucket != "catalogue" || !copyKey.MatchString(result.TargetKey) {
			t.Fatalf("%s: %+v", name, result)
		}
		copies[name] = result.TargetKey
		// The same version again: the same key, found made.
		again := f.apply(t, rules, name, &ref)
		if again.Outcome != app.TransformAlready || again.TargetKey != result.TargetKey {
			t.Errorf("%s applied twice: %+v", name, again)
		}
	}
	if copies["0231231.jpg"] == copies["0231232.jpg"] {
		t.Fatalf("two sources, one copy: %v", copies)
	}
	subs, err := f.meta.ListSubBuckets(t.Context(), "catalogue")
	if err != nil || len(subs) != 1 || subs[0].Name != "023123" {
		t.Fatalf("sub-buckets of catalogue = %+v, %v", subs, err)
	}
	if listed := f.listAll(t, "catalogue"); len(listed) != 2 {
		t.Fatalf("catalogue holds %d objects, want 2", len(listed))
	}
	for name, key := range copies {
		data, out, err := f.get("catalogue", key, nil)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != "bytes of "+name {
			t.Errorf("%s: the copy holds %q", name, data)
		}
		v := out.Version
		seq := name[6:7]
		want := map[string]string{
			"camera": "x100", bucket.MetaTransformRule: rules.Rules[0].ID, bucket.MetaSourceVersion: "null",
			bucket.MetaSourceName: name, bucket.MetaSequence: seq,
		}
		for k, value := range want {
			if v.UserMetadata[k] != value {
				t.Errorf("%s: metadata %s = %q, want %q", name, k, v.UserMetadata[k], value)
			}
		}
		if v.ContentType != "image/jpeg" || v.Tags["shoot"] != "spring" || v.CreatedBy != "user/alice" {
			t.Errorf("%s: the copy is %+v", name, v)
		}
		if !bucket.IsTransformOutput(v.UserMetadata) {
			t.Errorf("%s: the copy is not known as a transformation's", name)
		}
	}
}

// TestAnOverwriteIsCopiedAgain: in a bucket that keeps no versions every
// write has the version "null"; an overwrite is a new write and is copied
// again, under a key of its own.
func TestAnOverwriteIsCopiedAgain(t *testing.T) {
	t.Parallel()
	f := newTransformFixture(t, 0)
	rules := f.set(t, alice(), albiesRule())
	null := object.VersionRef{Null: true}
	f.putObject(t, app.PutInput{Key: "0231231.jpg", Body: strings.NewReader("first"), Size: 5})
	first := f.apply(t, rules, "0231231.jpg", &null)
	f.putObject(t, app.PutInput{Key: "0231231.jpg", Body: strings.NewReader("second"), Size: 6})
	second := f.apply(t, rules, "0231231.jpg", &null)
	if first.Outcome != app.TransformCopied || second.Outcome != app.TransformCopied || first.TargetKey == second.TargetKey {
		t.Fatalf("first %+v, second %+v", first, second)
	}
	for key, want := range map[string]string{first.TargetKey: "first", second.TargetKey: "second"} {
		if data, _, err := f.get("catalogue", key, nil); err != nil || string(data) != want {
			t.Errorf("%s = %q, %v; want %q", key, data, err, want)
		}
	}
}

// TestARuleIntoItsOwnBucketDoesNotLoop: a copy into the source bucket is
// never the input of a transformation; nor is a version a client marked so.
func TestARuleIntoItsOwnBucketDoesNotLoop(t *testing.T) {
	t.Parallel()
	f := newTransformFixture(t, 0)
	rule := albiesRule()
	rule.TargetBucket = "uploads"
	rules := f.set(t, alice(), rule)
	f.putObject(t, app.PutInput{Key: "0231231.jpg"})
	made := f.apply(t, rules, "0231231.jpg", nil)
	if made.Outcome != app.TransformCopied {
		t.Fatalf("Apply = %+v", made)
	}
	if again := f.apply(t, rules, made.TargetKey, nil); again.Outcome != app.TransformSkipped {
		t.Errorf("the copy was transformed: %+v", again)
	}
	// Even with a rule whose pattern the copy's name could fit, the
	// metadata keeps it out.
	f.putObject(t, app.PutInput{Key: "7654321.jpg", UserMetadata: map[string]string{"Cactusfs-Transform-Rule": "mine"}})
	if marked := f.apply(t, rules, "7654321.jpg", nil); marked.Outcome != app.TransformSkipped || marked.Reason != app.ReasonTransformOutput {
		t.Errorf("a marked version: %+v", marked)
	}
	if listed := f.listAll(t, "uploads"); len(listed) != 3 {
		t.Errorf("uploads holds %d objects, want 3", len(listed))
	}
}

// TestApplySkips: each refusal that cannot heal by itself is skipped with
// its fixed reason, and makes nothing.
func TestApplySkips(t *testing.T) {
	t.Parallel()
	denyTarget := mustPolicyDoc(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Action":"s3:PutObject","Resource":"arn:aws:s3:::catalogue/*"}]}`)
	tests := []struct {
		name string
		// owner sets the rules.
		owner iam.Principal
		key   string
		put   app.PutInput
		// change is made after the rules are set and the object put.
		change func(t *testing.T, f *transformFixture, rules *bucket.Transformations, v object.Version) *object.VersionRef
		want   app.TransformReason
	}{
		{name: "a name that does not fit", owner: alice(), key: "photo.jpg", want: app.ReasonNoMatch},
		{name: "a name without its extension", owner: alice(), key: "0231231", want: app.ReasonNoMatch},
		{
			name: "a rule that is off", owner: alice(), key: "0231231.jpg", want: app.ReasonNoMatch,
			change: func(_ *testing.T, _ *transformFixture, rules *bucket.Transformations, _ object.Version) *object.VersionRef {
				rules.Rules[0].Enabled = false
				return nil
			},
		},
		// The owner is who they are now: a Deny given after the rules
		// were set holds.
		{
			name: "a Deny on the target", owner: alice(), key: "0231231.jpg", want: app.ReasonAccessDenied,
			change: func(_ *testing.T, f *transformFixture, _ *bucket.Transformations, _ object.Version) *object.VersionRef {
				f.users.set(func() {
					id := f.users.users["alice"]
					id.Policies = append(id.Policies, denyTarget)
					f.users.users["alice"] = id
				})
				return nil
			},
		},
		{
			name: "a revoked key", owner: alicesKey(), key: "0231231.jpg", want: app.ReasonOwnerGone,
			change: func(_ *testing.T, f *transformFixture, _ *bucket.Transformations, _ object.Version) *object.VersionRef {
				f.users.set(func() { delete(f.users.keys, "AKALICE") })
				return nil
			},
		},
		// A key's bound holds for its copies: the key may read the source
		// and make the sub-bucket, and not write into the target.
		{
			name: "beyond the key's bound", owner: alicesKey(), key: "0231231.jpg", want: app.ReasonAccessDenied,
			change: func(t *testing.T, f *transformFixture, _ *bucket.Transformations, _ object.Version) *object.VersionRef {
				t.Helper()
				bound := mustPolicyDoc(t, `{"Version":"2012-10-17","Statement":[
					{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::uploads/*"},
					{"Effect":"Allow","Action":"s3:PutSubBucket","Resource":"arn:aws:s3:::catalogue"}]}`)
				f.users.set(func() {
					id := f.users.keys["AKALICE"]
					id.Key.InlinePolicy = &bound
					f.users.keys["AKALICE"] = id
				})
				return nil
			},
		},
		{
			name: "an expired key", owner: alicesKey(), key: "0231231.jpg", want: app.ReasonOwnerGone,
			change: func(_ *testing.T, f *transformFixture, _ *bucket.Transformations, _ object.Version) *object.VersionRef {
				f.users.set(func() {
					id := f.users.keys["AKALICE"]
					id.Key.ExpiresAt = testNow.Add(-time.Minute)
					f.users.keys["AKALICE"] = id
				})
				return nil
			},
		},
		{
			name: "a disabled user", owner: alice(), key: "0231231.jpg", want: app.ReasonOwnerGone,
			change: func(_ *testing.T, f *transformFixture, _ *bucket.Transformations, _ object.Version) *object.VersionRef {
				f.users.set(func() {
					id := f.users.users["alice"]
					id.User.Disabled = true
					f.users.users["alice"] = id
				})
				return nil
			},
		},
		{
			name: "a user made again", owner: alice(), key: "0231231.jpg", want: app.ReasonOwnerGone,
			change: func(_ *testing.T, f *transformFixture, _ *bucket.Transformations, _ object.Version) *object.VersionRef {
				f.users.set(func() {
					id := f.users.users["alice"]
					id.User.CreatedAt = testNow
					f.users.users["alice"] = id
				})
				return nil
			},
		},
		{
			name: "the user's sessions ended since", owner: alice(), key: "0231231.jpg", want: app.ReasonOwnerGone,
			change: func(_ *testing.T, f *transformFixture, _ *bucket.Transformations, _ object.Version) *object.VersionRef {
				f.sessions.mu.Lock()
				defer f.sessions.mu.Unlock()
				f.sessions.marks[app.PasswordChangeMarkKey("alice")] = ports.Session{User: "alice", CreatedAt: testNow.Add(time.Minute)}
				return nil
			},
		},
		{
			name: "a root key replaced", owner: porttest.Root(), key: "0231231.jpg", want: app.ReasonOwnerGone,
			change: func(_ *testing.T, f *transformFixture, _ *bucket.Transformations, _ object.Version) *object.VersionRef {
				f.rootKey = "ANOTHERROOTKEY"
				return nil
			},
		},
		{
			name: "an object under a customer's key", owner: alice(), key: "0231231.jpg", want: app.ReasonSSEC,
			put: app.PutInput{SSE: object.SSE{Mode: object.SSEC, CustomerKey: bytes.Repeat([]byte{7}, 32)}},
		},
		{
			name: "a version no longer the object's", owner: alice(), key: "0231231.jpg", want: app.ReasonSourceGone,
			change: func(_ *testing.T, _ *transformFixture, _ *bucket.Transformations, _ object.Version) *object.VersionRef {
				return &object.VersionRef{ID: object.ID{1}}
			},
		},
		{
			name: "an object deleted", owner: alice(), key: "0231231.jpg", want: app.ReasonSourceGone,
			change: func(t *testing.T, f *transformFixture, _ *bucket.Transformations, _ object.Version) *object.VersionRef {
				t.Helper()
				if _, err := f.objects.Delete(t.Context(), porttest.Root(), app.DeleteInput{Bucket: "uploads", Key: "0231231.jpg"}); err != nil {
					t.Fatal(err)
				}
				return nil
			},
		},
		{
			name: "no target bucket", owner: alice(), key: "0231231.jpg", want: app.ReasonNoTargetBucket,
			change: func(t *testing.T, f *transformFixture, _ *bucket.Transformations, _ object.Version) *object.VersionRef {
				t.Helper()
				if err := f.buckets.Delete(t.Context(), porttest.Root(), "catalogue"); err != nil {
					t.Fatal(err)
				}
				return nil
			},
		},
		{
			name: "an owner held to a smaller upload limit", owner: alice(), key: "0231231.jpg", want: app.ReasonTooLarge,
			change: func(t *testing.T, f *transformFixture, _ *bucket.Transformations, _ object.Version) *object.VersionRef {
				t.Helper()
				u := iam.User{Name: "alice", CreatedAt: transformUserCreated, MaxUploadBytes: 1}
				if err := f.identities.PutUser(t.Context(), u, false, audit.Record{}); err != nil {
					t.Fatal(err)
				}
				return nil
			},
		},
		{
			name: "a root owner held to a smaller default", owner: porttest.Root(), key: "0231231.jpg", want: app.ReasonTooLarge,
			change: func(t *testing.T, f *transformFixture, _ *bucket.Transformations, _ object.Version) *object.VersionRef {
				t.Helper()
				if err := f.identities.PutUploadSettings(t.Context(), object.UploadSettings{DefaultMaxBytes: 1}, audit.Record{}); err != nil {
					t.Fatal(err)
				}
				return nil
			},
		},
		{
			name: "a target without room", owner: alice(), key: "0231231.jpg", want: app.ReasonQuota,
			change: func(t *testing.T, f *transformFixture, _ *bucket.Transformations, _ object.Version) *object.VersionRef {
				t.Helper()
				record := f.auditor.Record(porttest.Root(), iam.ActionPutBucketQuota, iam.Resource{Bucket: "catalogue"}, audit.Succeeded, nil)
				if err := f.meta.SetBucketQuota(t.Context(), "catalogue", 1, record); err != nil {
					t.Fatal(err)
				}
				return nil
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newTransformFixture(t, 0)
			rules := f.set(t, tt.owner, albiesRule())
			put := tt.put
			put.Key = tt.key
			v := f.putObject(t, put)
			var ref *object.VersionRef
			if tt.change != nil {
				ref = tt.change(t, f, &rules, v)
			}
			result := f.apply(t, rules, tt.key, ref)
			if result.Outcome != app.TransformSkipped || result.Reason != tt.want {
				t.Errorf("Apply = %+v, want skipped %s", result, tt.want)
			}
			if tt.want != app.ReasonNoTargetBucket {
				if listed := f.listAll(t, "catalogue"); len(listed) != 0 {
					t.Errorf("catalogue holds %d objects", len(listed))
				}
			}
		})
	}
}

// TestApplyRetriesWhatMayHeal: an owner who cannot be told now is an error
// to try again, not a skip.
func TestApplyRetriesWhatMayHeal(t *testing.T) {
	t.Parallel()
	f := newTransformFixture(t, 0)
	rules := f.set(t, porttest.Root(), albiesRule())
	f.putObject(t, app.PutInput{Key: "0231231.jpg"})
	exec, err := app.NewTransformExecutor(app.TransformExecutorConfig{
		Objects: f.objects, SubBuckets: f.subs, Lookup: f.meta, IAM: f.users, Sessions: f.sessions, Clock: f.clock, Digest: testDigest,
		RootKey: func(context.Context) (string, error) { return "", domain.ErrUnavailable },
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = exec.Apply(t.Context(), app.TransformApply{Bucket: "uploads", Key: "0231231.jpg", Rules: rules, Rule: rules.Rules[0]})
	if !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("Apply = %v, want an ErrUnavailable", err)
	}
	if _, err := app.NewTransformExecutor(app.TransformExecutorConfig{}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("NewTransformExecutor without its dependencies = %v", err)
	}
}

// TestAnExistingSubBucketIsReused: a sub-bucket that is there is used as
// it is, its policy kept.
func TestAnExistingSubBucketIsReused(t *testing.T) {
	t.Parallel()
	f := newTransformFixture(t, 0)
	rules := f.set(t, alice(), albiesRule())
	policy := []byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":"*","Action":"s3:DeleteObject","Resource":"arn:aws:s3:::catalogue/023123/*"}]}`)
	if _, err := f.subs.Create(t.Context(), porttest.Root(), "catalogue", "023123", policy); err != nil {
		t.Fatal(err)
	}
	f.putObject(t, app.PutInput{Key: "0231231.jpg"})
	if result := f.apply(t, rules, "0231231.jpg", nil); result.Outcome != app.TransformCopied {
		t.Fatalf("Apply = %+v", result)
	}
	sub, err := f.meta.GetSubBucket(t.Context(), "catalogue", "023123")
	if err != nil || !bytes.Equal(sub.Policy, policy) {
		t.Errorf("the sub-bucket is %+v, %v", sub, err)
	}
}

// TestPutTransformations: who sets the rules owns them; IDs are the
// server's and are kept; every target is checked.
func TestPutTransformations(t *testing.T) {
	t.Parallel()
	onlyRules := mustPolicyDoc(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:PutBucketTransformation","s3:GetBucketTransformation"],"Resource":"arn:aws:s3:::uploads"}]}`)
	bob := iam.Principal{User: "bob", UserCreatedAt: transformUserCreated, Policies: []iam.Document{onlyRules}, Session: session("10.0.0.8")}
	tests := []struct {
		name    string
		p       iam.Principal
		level   int
		rules   func() []bucket.TransformRule
		wantErr error
		owner   activity.Initiator
	}{
		{
			name: "a console user", p: alice(), rules: func() []bucket.TransformRule { return []bucket.TransformRule{albiesRule()} },
			owner: activity.Initiator{User: "alice", UserCreatedAt: transformUserCreated, Via: activity.ViaConsole},
		},
		{
			name: "an API key", p: alicesKey(), rules: func() []bucket.TransformRule { return []bucket.TransformRule{albiesRule()} },
			owner: activity.Initiator{User: "alice", UserCreatedAt: transformUserCreated, AccessKeyID: "AKALICE", Via: activity.ViaAPIKey},
		},
		{
			name: "the root key", p: porttest.Root(), rules: func() []bucket.TransformRule { return []bucket.TransformRule{albiesRule()} },
			owner: activity.Initiator{AccessKeyID: porttest.Root().AccessKeyID, Via: activity.ViaRoot},
		},
		{
			name: "without s3:PutObject on the target", p: bob, wantErr: domain.ErrAccessDenied,
			rules: func() []bucket.TransformRule { return []bucket.TransformRule{albiesRule()} },
		},
		{
			name: "without the action on the source", p: iam.Principal{User: "carol", Session: session("10.0.0.9")}, wantErr: domain.ErrAccessDenied,
			rules: func() []bucket.TransformRule { return []bucket.TransformRule{albiesRule()} },
		},
		{
			name: "a node's service", p: iam.Principal{Service: "lifecycle", Root: false, User: "x", Policies: alice().Policies}, wantErr: domain.ErrAccessDenied,
			rules: func() []bucket.TransformRule { return []bucket.TransformRule{albiesRule()} },
		},
		{name: "no target bucket", p: alice(), wantErr: domain.ErrInvalidArgument, rules: func() []bucket.TransformRule {
			rule := albiesRule()
			rule.TargetBucket = "nowhere"
			return []bucket.TransformRule{rule}
		}},
		{name: "an ID the bucket's rules do not have", p: alice(), wantErr: domain.ErrInvalidArgument, rules: func() []bucket.TransformRule {
			rule := albiesRule()
			rule.ID = strings.Repeat("ab", 16)
			return []bucket.TransformRule{rule}
		}},
		{name: "no rules", p: alice(), wantErr: domain.ErrInvalidArgument, rules: func() []bucket.TransformRule { return nil }},
		{name: "a pattern that cannot be", p: alice(), wantErr: domain.ErrInvalidArgument, rules: func() []bucket.TransformRule {
			rule := albiesRule()
			rule.Pattern.ItemLength = 0
			return []bucket.TransformRule{rule}
		}},
		{
			name: "below level 11", p: alice(), level: 10, wantErr: domain.ErrUnavailable,
			rules: func() []bucket.TransformRule { return []bucket.TransformRule{albiesRule()} },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newTransformFixture(t, tt.level)
			stored, err := f.svc.Put(t.Context(), tt.p, "uploads", tt.rules())
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("Put = %v, want %v", err, tt.wantErr)
				}
				if got, err := f.svc.Get(t.Context(), porttest.Root(), "uploads"); err == nil && len(got.Rules) != 0 {
					t.Errorf("a refused Put stored %+v", got)
				}
				if errors.Is(tt.wantErr, domain.ErrAccessDenied) && tt.p.Service == "" && !denied(f.trail(t)) {
					t.Errorf("the refusal was not audited")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if stored.Owner != tt.owner || !stored.SetAt.Equal(testNow) || len(stored.Rules) != 1 || len(stored.Rules[0].ID) != 32 {
				t.Errorf("stored %+v", stored)
			}
			got, err := f.svc.Get(t.Context(), tt.p, "uploads")
			if err != nil || got.Owner != tt.owner || len(got.Rules) != 1 || got.Rules[0] != stored.Rules[0] {
				t.Errorf("Get = %+v, %v", got, err)
			}
			if !recorded(f.trail(t), iam.ActionPutBucketTransformation, audit.Succeeded) {
				t.Errorf("the change was not audited")
			}
		})
	}
}

// denied reports whether the trail holds a refusal.
func denied(records []audit.Record) bool {
	for _, r := range records {
		if r.Outcome == audit.Denied {
			return true
		}
	}
	return false
}

// recorded reports whether the trail holds a record of an action with an
// outcome.
func recorded(records []audit.Record, action iam.Action, outcome audit.Outcome) bool {
	for _, r := range records {
		if r.Action == string(action) && r.Outcome == outcome {
			return true
		}
	}
	return false
}

// TestRuleIDsAreKept: an edited rule keeps its ID - and so the names of its
// copies - and a new one is given another.
func TestRuleIDsAreKept(t *testing.T) {
	t.Parallel()
	f := newTransformFixture(t, 0)
	first := f.set(t, alice(), albiesRule())
	edited := first.Rules[0]
	edited.Label = "renamed"
	added := albiesRule()
	added.Prefix = "incoming/"
	second := f.set(t, alicesKey(), edited, added)
	if len(second.Rules) != 2 || second.Rules[0].ID != first.Rules[0].ID || second.Rules[0].Label != "renamed" {
		t.Fatalf("second = %+v", second.Rules)
	}
	if second.Rules[1].ID == "" || second.Rules[1].ID == first.Rules[0].ID {
		t.Errorf("the new rule's ID is %q", second.Rules[1].ID)
	}
	if second.Owner.Via != activity.ViaAPIKey {
		t.Errorf("the owner is %+v, want who set them last", second.Owner)
	}
}

// TestDeleteTransformations: removed, audited, and asked as a change.
func TestDeleteTransformations(t *testing.T) {
	t.Parallel()
	f := newTransformFixture(t, 0)
	f.set(t, alice(), albiesRule())
	if err := f.svc.Delete(t.Context(), iam.Principal{User: "carol", Session: session("10.0.0.9")}, "uploads"); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("Delete without the action = %v", err)
	}
	if err := f.svc.Delete(t.Context(), alice(), "uploads"); err != nil {
		t.Fatal(err)
	}
	got, err := f.svc.Get(t.Context(), alice(), "uploads")
	if err != nil || len(got.Rules) != 0 {
		t.Errorf("Get after Delete = %+v, %v", got, err)
	}
	if !recorded(f.trail(t), iam.ActionPutBucketTransformation, audit.Succeeded) {
		t.Errorf("the removal was not audited")
	}
	if _, err := f.svc.Get(t.Context(), alice(), "nowhere"); !errors.Is(err, domain.ErrBucketNotFound) {
		t.Errorf("Get of a missing bucket = %v", err)
	}
}

// TestTryAName: what each enabled rule makes of a name, from the rules
// alone.
func TestTryAName(t *testing.T) {
	t.Parallel()
	f := newTransformFixture(t, 0)
	off := albiesRule()
	off.Enabled = false
	under := albiesRule()
	under.Prefix = "incoming/"
	alnum := albiesRule()
	alnum.Pattern = bucket.NamePattern{ItemLength: 4, ItemClass: bucket.ItemAlnum, SequenceLength: 0, Extension: bucket.ExtensionOptional}
	stored := f.set(t, alice(), albiesRule(), off, under, alnum)
	tests := []struct {
		name string
		want []app.TransformTest
	}{
		{name: "0231231.jpg", want: []app.TransformTest{
			{Matched: true, Item: "023123", Sequence: "1", Extension: "jpg", TargetKey: "023123/" + app.TransformPlaceholderUUID + ".jpg"},
			{Reason: app.TestNotUnderPrefix},
			{Reason: app.TestNoPatternMatch},
		}},
		{name: "incoming/0231239.png", want: []app.TransformTest{
			{Matched: true, Item: "023123", Sequence: "9", Extension: "png", TargetKey: "023123/" + app.TransformPlaceholderUUID + ".png"},
			{Matched: true, Item: "023123", Sequence: "9", Extension: "png", TargetKey: "023123/" + app.TransformPlaceholderUUID + ".png"},
			{Reason: app.TestNoPatternMatch},
		}},
		{name: "AB12", want: []app.TransformTest{
			{Reason: app.TestNoPatternMatch},
			{Reason: app.TestNotUnderPrefix},
			{Matched: true, Item: "ab12", TargetKey: "ab12/" + app.TransformPlaceholderUUID},
		}},
	}
	enabled := []bucket.TransformRule{stored.Rules[0], stored.Rules[2], stored.Rules[3]}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := f.svc.Test(t.Context(), alice(), "uploads", tt.name)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("Test = %+v", got)
			}
			for i, want := range tt.want {
				want.RuleID, want.Label, want.TargetBucket = enabled[i].ID, enabled[i].Label, enabled[i].TargetBucket
				if !reflect.DeepEqual(got[i], want) {
					t.Errorf("rule %d: %+v, want %+v", i, got[i], want)
				}
			}
		})
	}
	if _, err := f.svc.Test(t.Context(), alice(), "uploads", ""); !errors.Is(err, domain.ErrInvalidObjectKey) {
		t.Errorf("Test of no name = %v", err)
	}
	if _, err := f.svc.Test(t.Context(), iam.Principal{User: "carol", Session: session("10.0.0.9")}, "uploads", "0231231.jpg"); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("Test without the action = %v", err)
	}
	if listed := f.listAll(t, "catalogue"); len(listed) != 0 {
		t.Errorf("trying a name wrote %d objects", len(listed))
	}
}

// TestTheGovernorCountsACopyAsBackground: a copy gives way and is counted
// as background work, never as an upload.
func TestTheGovernorCountsACopyAsBackground(t *testing.T) {
	t.Parallel()
	g := app.NewGovernor(8)
	release, err := g.Background(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, connections := g.Running(); connections != 1 {
		t.Errorf("connections = %d, want 1", connections)
	}
	if uploads, _ := g.InFlight(); uploads != 0 {
		t.Errorf("uploads = %d", uploads)
	}
	release()
	release()
	if _, connections := g.Running(); connections != 0 {
		t.Errorf("connections after release = %d", connections)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := g.Background(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Background of an ended context = %v", err)
	}
	var none *app.Governor
	if release, err := none.Background(t.Context()); err != nil {
		t.Errorf("a nil governor: %v", err)
	} else {
		release()
	}
}

// TestCopiesCarryTheirOriginalFilename (Albie, 2026-12-20, PLAN Goal AW):
// every copy carries the tag original_filename with the name of the file it
// was copied from, beside the source's own tags, and a source whose tags
// leave no room for it is copied without it (PLAN BS.10). A source whose
// original_filename is the store's own account of an upload (PLAN Goal BS:
// the key exactly, once, the last segment of the source's original_filepath
// or the source key's name) gives the copy that value; any other - a client's from before the key was reserved, of
// another case or two cases, or without its path - is replaced by the
// source key's name, in place, so the copy holds exactly one. The tag asks
// for no s3:PutObjectTagging; the source's tags do.
func TestCopiesCarryTheirOriginalFilename(t *testing.T) {
	t.Parallel()
	tenTags := make([]object.Tag, 0, object.MaxObjectTags)
	for i := range object.MaxObjectTags {
		tenTags = append(tenTags, object.Tag{Key: fmt.Sprintf("t%d", i), Value: "v"})
	}
	mayNotTag := []iam.Document{{Version: iam.PolicyVersion, Statements: []iam.Statement{{
		Effect: iam.Deny, Actions: []string{"s3:PutObjectTagging"}, Resources: []string{"arn:aws:s3:::catalogue/*"},
	}}}}
	tests := []struct {
		name    string
		tags    []object.Tag
		outcome app.TransformOutcome
		reason  app.TransformReason
		want    map[string]string
		owner   []iam.Document
		// stored replaces the source's tags in the metadata store, as a
		// client could set them before the key was reserved.
		stored map[string]string
	}{
		{"without tags", nil, app.TransformCopied, "", map[string]string{bucket.TagOriginalFilename: "0231231.jpg"}, nil, nil},
		{
			"beside the source's",
			[]object.Tag{{Key: "shoot", Value: "spring"}},
			app.TransformCopied, "",
			map[string]string{"shoot": "spring", bucket.TagOriginalFilename: "0231231.jpg"},
			nil, nil,
		},
		{
			"the store's name kept",
			nil,
			app.TransformCopied, "",
			map[string]string{"original_filepath": "D:/shoots/first.jpg", bucket.TagOriginalFilename: "first.jpg"},
			nil,
			map[string]string{"original_filepath": "D:/shoots/first.jpg", bucket.TagOriginalFilename: "first.jpg"},
		},
		{
			"a client's of another case from before: replaced",
			nil,
			app.TransformCopied, "",
			map[string]string{"shoot": "spring", bucket.TagOriginalFilename: "0231231.jpg"},
			nil,
			map[string]string{"Original_Filename": "older.jpg", "shoot": "spring"},
		},
		{
			"a name without its path: replaced",
			nil,
			app.TransformCopied, "",
			map[string]string{bucket.TagOriginalFilename: "0231231.jpg"},
			nil,
			map[string]string{bucket.TagOriginalFilename: "first.jpg"},
		},
		{
			"a name that is not its path's: replaced",
			nil,
			app.TransformCopied, "",
			map[string]string{"original_filepath": "shoots/first.jpg", bucket.TagOriginalFilename: "0231231.jpg"},
			nil,
			map[string]string{"original_filepath": "shoots/first.jpg", bucket.TagOriginalFilename: "other.jpg"},
		},
		{
			"the path's name under another case of the key: replaced",
			nil,
			app.TransformCopied, "",
			map[string]string{"original_filepath": "shoots/first.jpg", bucket.TagOriginalFilename: "0231231.jpg"},
			nil,
			map[string]string{"original_filepath": "shoots/first.jpg", "Original_FileName": "first.jpg"},
		},
		{
			"two cases of the key: replaced by one",
			nil,
			app.TransformCopied, "",
			map[string]string{"original_filepath": "shoots/first.jpg", bucket.TagOriginalFilename: "0231231.jpg"},
			nil,
			map[string]string{"original_filepath": "shoots/first.jpg", bucket.TagOriginalFilename: "first.jpg", "ORIGINAL_FILENAME": "forged.jpg"},
		},
		{
			// Ten of its own and no name: the copy is made without one
			// (PLAN BS.10; it was rejected before), the name in its
			// lineage metadata.
			"no room left for it: made without it", tenTags, app.TransformCopied, "",
			map[string]string{"t0": "v", "t1": "v", "t2": "v", "t3": "v", "t4": "v", "t5": "v", "t6": "v", "t7": "v", "t8": "v", "t9": "v"},
			nil, nil,
		},
		{
			// The value an upload without a path is given (PLAN BS.8): the
			// key's name, which is what the copy would be given anyway.
			"the key's name, without a path: kept",
			nil,
			app.TransformCopied, "",
			map[string]string{"filetype": "text", bucket.TagOriginalFilename: "0231231.jpg"},
			nil,
			map[string]string{"filetype": "text", bucket.TagOriginalFilename: "0231231.jpg"},
		},
		{
			"the key's name beside another case of the key: replaced by one",
			nil,
			app.TransformCopied, "",
			map[string]string{bucket.TagOriginalFilename: "0231231.jpg"},
			nil,
			map[string]string{bucket.TagOriginalFilename: "0231231.jpg", "Original_Filename": "forged.jpg"},
		},
		{
			// Ten tags, the store's name among them: nothing is added, so
			// it fits.
			"ten tags, the store's name among them",
			nil,
			app.TransformCopied, "",
			map[string]string{
				"t0": "v", "t1": "v", "t2": "v", "t3": "v", "t4": "v", "t5": "v", "t6": "v", "t7": "v",
				"original_filepath": "first.jpg", bucket.TagOriginalFilename: "first.jpg",
			},
			nil,
			map[string]string{
				"t0": "v", "t1": "v", "t2": "v", "t3": "v", "t4": "v", "t5": "v", "t6": "v", "t7": "v",
				"original_filepath": "first.jpg", bucket.TagOriginalFilename: "first.jpg",
			},
		},
		{
			// Ten tags, a name not trusted among them: replaced in its
			// place, so it fits too.
			"ten tags, a client's name among them",
			nil,
			app.TransformCopied, "",
			map[string]string{
				"t0": "v", "t1": "v", "t2": "v", "t3": "v", "t4": "v", "t5": "v", "t6": "v", "t7": "v", "t8": "v",
				bucket.TagOriginalFilename: "0231231.jpg",
			},
			nil,
			map[string]string{
				"t0": "v", "t1": "v", "t2": "v", "t3": "v", "t4": "v", "t5": "v", "t6": "v", "t7": "v", "t8": "v",
				bucket.TagOriginalFilename: "first.jpg",
			},
		},
		{
			// The tag is lineage, as the metadata is (Albie, 2026-12-21,
			// open question 121): an owner who may not tag the target
			// still gets a copy that carries it.
			"an owner who may not tag the target", nil, app.TransformCopied, "",
			map[string]string{bucket.TagOriginalFilename: "0231231.jpg"},
			mayNotTag, nil,
		},
		{
			// Nor for the source's name, which is an automatic tag.
			"an owner who may not tag the target, of a source with the store's name", nil, app.TransformCopied, "",
			map[string]string{"original_filepath": "shoots/first.jpg", bucket.TagOriginalFilename: "first.jpg"},
			mayNotTag,
			map[string]string{"original_filepath": "shoots/first.jpg", bucket.TagOriginalFilename: "first.jpg"},
		},
		{
			// The source's own tags are given as any tag is: they still
			// need s3:PutObjectTagging on the target.
			"an owner who may not tag the target, of a source with tags",
			[]object.Tag{{Key: "shoot", Value: "spring"}},
			app.TransformSkipped, app.ReasonAccessDenied, nil,
			mayNotTag, nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newTransformFixture(t, 0)
			rules := f.set(t, alice(), albiesRule())
			// The owner is who they are in the store when the copy is made.
			f.users.set(func() {
				id := f.users.users["alice"]
				id.Policies = append(id.Policies, tt.owner...)
				f.users.users["alice"] = id
			})
			source := f.putObject(t, app.PutInput{Key: "0231231.jpg", Tags: tt.tags})
			ref := source.Ref()
			if tt.stored != nil {
				if _, err := f.meta.SetTags(t.Context(), "uploads", "0231231.jpg", ref, tt.stored); err != nil {
					t.Fatal(err)
				}
			}
			result := f.apply(t, rules, "0231231.jpg", &ref)
			if result.Outcome != tt.outcome || result.Reason != tt.reason {
				t.Fatalf("Apply = %+v, want %s %s", result, tt.outcome, tt.reason)
			}
			if tt.outcome != app.TransformCopied {
				return
			}
			_, out, err := f.get("catalogue", result.TargetKey, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(out.Version.Tags, tt.want) {
				t.Errorf("the copy's tags = %v, want %v", out.Version.Tags, tt.want)
			}
		})
	}
}
