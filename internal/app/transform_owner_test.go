package app_test

import (
	"context"
	"crypto/rand"
	"errors"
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

// executor returns an executor over the fixture's stores, with what change
// makes different.
func (f *transformFixture) executor(t *testing.T, change func(cfg *app.TransformExecutorConfig)) *app.TransformExecutor {
	t.Helper()
	cfg := app.TransformExecutorConfig{
		Objects: f.objects, SubBuckets: f.subs, Lookup: f.meta, IAM: f.users, Sessions: f.sessions,
		RootKey:  func(context.Context) (string, error) { return f.rootKey, nil },
		Governor: app.NewGovernor(0), Clock: f.clock, Digest: testDigest,
	}
	change(&cfg)
	exec, err := app.NewTransformExecutor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return exec
}

// TestEndedSessionsStopRulesForGood: the mark that ends a user's sessions
// is kept 48 hours; the rules a console user set must stay stopped after it
// is swept. Ending the sessions - a new password - turns them off first.
func TestEndedSessionsStopRulesForGood(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newTransformFixture(t, 0)
	store := porttest.NewMemIAM()
	transforms := app.NewTransformService(app.TransformServiceConfig{
		Buckets: f.meta, Authz: f.authz, Auditor: f.auditor, IAM: store, Clock: f.clock, Entropy: rand.Reader,
	})
	users := app.NewIAMService(app.IAMServiceConfig{
		Store: store, Trail: store, Authz: f.authz, Auditor: f.auditor, KMS: f.kms, Hasher: &porttest.Hasher{},
		Clock: f.clock, Entropy: rand.Reader, Sessions: store,
	}).WithSessionsEnded(transforms.StopOwner)
	created, err := users.CreateUser(ctx, porttest.Root(), app.UserInput{Name: "alice", Roles: []string{iam.RoleBucketAdmin}, Password: "a first password"})
	if err != nil {
		t.Fatal(err)
	}
	exec := f.executor(t, func(cfg *app.TransformExecutorConfig) { cfg.IAM, cfg.Sessions = store, store })
	owner := iam.Principal{User: "alice", UserCreatedAt: created.CreatedAt, Policies: alice().Policies, Session: session("10.0.0.7")}
	if _, err := transforms.Put(ctx, owner, "uploads", []bucket.TransformRule{albiesRule()}); err != nil {
		t.Fatal(err)
	}
	f.putObject(t, app.PutInput{Key: "0231231.jpg"})
	f.clock.Advance(time.Minute)
	if _, err := users.UpdateUser(ctx, porttest.Root(), app.UserInput{
		Name: "alice", Roles: []string{iam.RoleBucketAdmin}, Password: "a second password",
	}); err != nil {
		t.Fatal(err)
	}
	// The mark goes, as every mark does.
	f.clock.Advance(app.SessionsEndHorizon + time.Hour)
	if _, err := store.DeleteExpiredSessions(ctx, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetSession(ctx, app.PasswordChangeMarkKey("alice")); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Fatalf("the mark is still there: %v", err)
	}
	rules, err := transforms.Get(ctx, porttest.Root(), "uploads")
	if err != nil || len(rules.Rules) != 1 || rules.Rules[0].Enabled {
		t.Fatalf("the rules after the sessions ended = %+v, %v", rules, err)
	}
	stopped := false
	for _, r := range f.trail(t) {
		stopped = stopped || (r.Actor == "system" && r.Details["rules"] == "stopped" && r.Details["owner"] == "user/alice")
	}
	if !stopped {
		t.Errorf("the stop was not audited with its owner")
	}
	result, err := exec.Apply(ctx, app.TransformApply{Bucket: "uploads", Key: "0231231.jpg", Rules: rules, Rule: rules.Rules[0]})
	if err != nil || result.Outcome != app.TransformSkipped {
		t.Errorf("Apply after the mark was swept = %+v, %v", result, err)
	}
	// (While the mark is kept, rules read before they were turned off find
	// the owner gone: TestApplySkips, "the user's sessions ended since".)
	if listed := f.listAll(t, "catalogue"); len(listed) != 0 {
		t.Errorf("catalogue holds %d objects", len(listed))
	}
	// Rules an API key set, or another user, are not touched.
	f.set(t, alicesKey(), albiesRule())
	if err := transforms.StopOwner(ctx, "alice", f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if kept, err := transforms.Get(ctx, porttest.Root(), "uploads"); err != nil || !kept.Rules[0].Enabled {
		t.Errorf("rules of an API key = %+v, %v", kept, err)
	}
}

// TestAFailedStopStillEndsSessionsAndKeys: ending a user's sessions never
// waits on the rules - the mark is written and the keys deleted first - and
// a stop that fails is reported, audited, and leaves the rules to the mark.
func TestAFailedStopStillEndsSessionsAndKeys(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newTransformFixture(t, 0)
	store := porttest.NewMemIAM()
	stops := 0
	failing := func(context.Context, string, time.Time) error {
		stops++
		return domain.ErrUnavailable
	}
	users := app.NewIAMService(app.IAMServiceConfig{
		Store: store, Trail: store, Authz: f.authz, Auditor: f.auditor, KMS: f.kms, Hasher: &porttest.Hasher{},
		Clock: f.clock, Entropy: rand.Reader, Sessions: store,
	}).WithSessionsEnded(failing)
	if _, err := users.CreateUser(ctx, porttest.Root(), app.UserInput{Name: "alice", Roles: []string{iam.RoleBucketAdmin}}); err != nil {
		t.Fatal(err)
	}
	creds, _, err := users.CreateAPIKey(ctx, porttest.Root(), app.APIKeyInput{Owner: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	done, err := users.RevokeUser(ctx, porttest.Root(), "alice")
	if !errors.Is(err, domain.ErrUnavailable) || !strings.Contains(err.Error(), "not stopped") {
		t.Errorf("RevokeUser = %v, want the stop's error", err)
	}
	if !done.SessionsEnded || len(done.KeysRevoked) != 1 || done.KeysRevoked[0] != creds.AccessKeyID || len(done.KeysLeft) != 0 {
		t.Errorf("RevokeUser did %+v", done)
	}
	if _, err := store.GetSession(ctx, app.PasswordChangeMarkKey("alice")); err != nil {
		t.Errorf("no mark was written: %v", err)
	}
	if _, err := store.ResolveIdentity(ctx, creds.AccessKeyID); err == nil {
		t.Errorf("the key still works")
	}
	// A new password: set, the sessions ended, the stop said to have failed.
	f.clock.Advance(time.Minute)
	_, err = users.UpdateUser(ctx, porttest.Root(), app.UserInput{Name: "alice", Roles: []string{iam.RoleBucketAdmin}, Password: "a second password"})
	if !errors.Is(err, domain.ErrUnavailable) || !strings.Contains(err.Error(), "not stopped") {
		t.Errorf("UpdateUser = %v, want the stop's error", err)
	}
	if mark, err := store.GetSession(ctx, app.PasswordChangeMarkKey("alice")); err != nil || !mark.CreatedAt.Equal(f.clock.Now()) {
		t.Errorf("the mark of the new password = %+v, %v", mark, err)
	}
	if stops != 2 {
		t.Errorf("the rules were asked to stop %d times, want 2", stops)
	}
	failed := 0
	for _, r := range f.trail(t) {
		if r.Action == string(app.ActionEndSessions) && r.Outcome == audit.Failed && strings.Contains(r.Details["reason"], "not stopped") {
			failed++
		}
	}
	if failed != 2 {
		t.Errorf("%d failed stops audited, want 2", failed)
	}
}

// TestRulesSetAsTheSessionsEndAreStopped: rules set by a session at the
// moment its user's sessions are ended - or up to PasswordChangeMargin
// after, on another clock - are of a session the mark ended: their owner is
// gone, whether or not they were stopped, and StopOwner stops them.
func TestRulesSetAsTheSessionsEndAreStopped(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// mark is when the sessions ended, from when the rules were set.
		mark time.Duration
		want app.TransformOutcome
	}{
		{"the mark after the rules", time.Minute, app.TransformSkipped},
		{"the mark of the same moment", 0, app.TransformSkipped},
		{"the rules within the margin after the mark", -app.PasswordChangeMargin, app.TransformSkipped},
		{"the rules past the margin", -app.PasswordChangeMargin - time.Second, app.TransformCopied},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newTransformFixture(t, 0)
			rules := f.set(t, alice(), albiesRule())
			at := rules.SetAt.Add(tt.mark)
			f.sessions.mu.Lock()
			f.sessions.marks[app.PasswordChangeMarkKey("alice")] = ports.Session{User: "alice", CreatedAt: at}
			f.sessions.mu.Unlock()
			f.putObject(t, app.PutInput{Key: "0231231.jpg"})
			result := f.apply(t, rules, "0231231.jpg", nil)
			if result.Outcome != tt.want || (tt.want == app.TransformSkipped && result.Reason != app.ReasonOwnerGone) {
				t.Errorf("Apply = %+v, want %s", result, tt.want)
			}
			// StopOwner at the mark stops exactly the rules the mark ends.
			if err := f.svc.StopOwner(t.Context(), "alice", at); err != nil {
				t.Fatal(err)
			}
			got, err := f.svc.Get(t.Context(), porttest.Root(), "uploads")
			if err != nil || got.Rules[0].Enabled != (tt.want == app.TransformCopied) {
				t.Errorf("after StopOwner the rules are %+v, %v", got.Rules, err)
			}
		})
	}
}

// failingSessions cannot be read.
type failingSessions struct{}

func (failingSessions) GetSession(context.Context, string) (ports.Session, error) {
	return ports.Session{}, errors.New("the store did not answer")
}

// TestAMarkThatCannotBeReadIsRetried: only a mark that is not there is no
// mark; one that cannot be read stops the copy until it can be.
func TestAMarkThatCannotBeReadIsRetried(t *testing.T) {
	t.Parallel()
	f := newTransformFixture(t, 0)
	rules := f.set(t, alice(), albiesRule())
	f.putObject(t, app.PutInput{Key: "0231231.jpg"})
	exec := f.executor(t, func(cfg *app.TransformExecutorConfig) { cfg.Sessions = failingSessions{} })
	_, err := exec.Apply(t.Context(), app.TransformApply{Bucket: "uploads", Key: "0231231.jpg", Rules: rules, Rule: rules.Rules[0]})
	if !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("Apply = %v, want an ErrUnavailable", err)
	}
	if listed := f.listAll(t, "catalogue"); len(listed) != 0 {
		t.Errorf("catalogue holds %d objects", len(listed))
	}
}

// replacingLookup replaces the source when the sub-bucket is looked up:
// between the look-up of the source and its read.
type replacingLookup struct {
	app.TransformSubBuckets
	replace func()
}

func (l replacingLookup) GetSubBucket(ctx context.Context, bucketName, name string) (bucket.SubBucket, error) {
	l.replace()
	return l.TransformSubBuckets.GetSubBucket(ctx, bucketName, name)
}

// failingPuts refuses every put that is made only if its key is free.
type failingPuts struct {
	ports.ObjectIndex
}

func (i failingPuts) PutVersion(ctx context.Context, v object.Version) (ports.PutResult, error) {
	if v.IfAbsent {
		return ports.PutResult{}, domain.ErrUnavailable
	}
	return i.ObjectIndex.PutVersion(ctx, v)
}

// TestApplyAtTheEdges: a source replaced while it is copied, a store that
// fails the copy's commit, a target key that holds another object, and
// lineage a client set.
func TestApplyAtTheEdges(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// metadata is the source's.
		metadata map[string]string
		// setup returns the executor, given the source's version.
		setup   func(t *testing.T, f *transformFixture, rules bucket.Transformations, v object.Version) *app.TransformExecutor
		want    app.TransformOutcome
		reason  app.TransformReason
		wantErr error
		copies  int
	}{
		{
			name: "replaced between its look-up and its read", want: app.TransformSkipped, reason: app.ReasonSourceGone,
			setup: func(t *testing.T, f *transformFixture, _ bucket.Transformations, _ object.Version) *app.TransformExecutor {
				t.Helper()
				return f.executor(t, func(cfg *app.TransformExecutorConfig) {
					cfg.Lookup = replacingLookup{TransformSubBuckets: f.meta, replace: func() {
						f.putObject(t, app.PutInput{Key: "0231231.jpg", Body: strings.NewReader("newer"), Size: 5})
					}}
				})
			},
		},
		{
			name: "a commit that fails", wantErr: domain.ErrUnavailable,
			setup: func(t *testing.T, f *transformFixture, _ bucket.Transformations, _ object.Version) *app.TransformExecutor {
				t.Helper()
				objects := f.objectServiceWith(t, func(cfg *app.ObjectServiceConfig) {
					cfg.Authz, cfg.Index = f.authz, failingPuts{ObjectIndex: f.meta}
				})
				return f.executor(t, func(cfg *app.TransformExecutorConfig) { cfg.Objects = objects })
			},
		},
		{
			name: "a target key that holds another object", want: app.TransformAlready, copies: 1,
			setup: func(t *testing.T, f *transformFixture, rules bucket.Transformations, v object.Version) *app.TransformExecutor {
				t.Helper()
				key := rules.Rules[0].TargetKey("023123", "jpg", "uploads", "0231231.jpg", v.DataID.String())
				f.putObject(t, app.PutInput{Bucket: "catalogue", Key: key, Body: strings.NewReader("other"), Size: 5})
				return f.exec
			},
		},
		{
			name: "lineage a client set", want: app.TransformCopied, copies: 1,
			metadata: map[string]string{"Cactusfs-Sequence": "client", "cactusfs-source-name": "client", "camera": "x100"},
			setup: func(_ *testing.T, f *transformFixture, _ bucket.Transformations, _ object.Version) *app.TransformExecutor {
				return f.exec
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newTransformFixture(t, 0)
			rules := f.set(t, alice(), albiesRule())
			v := f.putObject(t, app.PutInput{Key: "0231231.jpg", UserMetadata: tt.metadata})
			exec := tt.setup(t, f, rules, v)
			result, err := exec.Apply(t.Context(), app.TransformApply{Bucket: "uploads", Key: "0231231.jpg", Rules: rules, Rule: rules.Rules[0]})
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) || strings.Count(err.Error(), "transform.Apply") != 1 {
					t.Fatalf("Apply = %+v, %v; want %v, wrapped once", result, err, tt.wantErr)
				}
			} else if err != nil || result.Outcome != tt.want || result.Reason != tt.reason {
				t.Fatalf("Apply = %+v, %v; want %s %s", result, err, tt.want, tt.reason)
			}
			listed := f.listAll(t, "catalogue")
			if len(listed) != tt.copies {
				t.Fatalf("catalogue holds %d objects, want %d", len(listed), tt.copies)
			}
			if tt.want != app.TransformCopied {
				return
			}
			_, out, err := f.get("catalogue", result.TargetKey, nil)
			if err != nil {
				t.Fatal(err)
			}
			for key, value := range out.Version.UserMetadata {
				for _, own := range []string{bucket.MetaSequence, bucket.MetaSourceName} {
					if strings.EqualFold(key, own) && (key != own || value == "client") {
						t.Errorf("the copy keeps %s=%q", key, value)
					}
				}
			}
			if out.Version.UserMetadata[bucket.MetaSequence] != "1" || out.Version.UserMetadata["camera"] != "x100" {
				t.Errorf("the copy's metadata = %v", out.Version.UserMetadata)
			}
		})
	}
}

// TestAConsoleOwnerIsNamedWithTheUsersAge: a session that does not say
// when its user was made has it read, so that the same name made again owns
// nothing.
func TestAConsoleOwnerIsNamedWithTheUsersAge(t *testing.T) {
	t.Parallel()
	f := newTransformFixture(t, 0)
	ageless := alice()
	ageless.UserCreatedAt = time.Time{}
	stored := f.set(t, ageless, albiesRule())
	want := activity.Initiator{User: "alice", UserCreatedAt: transformUserCreated, Via: activity.ViaConsole}
	if stored.Owner != want {
		t.Errorf("owner = %+v, want %+v", stored.Owner, want)
	}
	unknown := ageless
	unknown.User = "dave"
	if _, err := f.svc.Put(t.Context(), unknown, "uploads", []bucket.TransformRule{albiesRule()}); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("Put by a user who is not there = %v", err)
	}
}
