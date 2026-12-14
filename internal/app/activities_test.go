package app_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// activityObjects is the store an activity deletes from: keys in memory, a
// gate that holds every delete until it is opened, and the most deletes it
// saw in flight at once.
type activityObjects struct {
	mu   sync.Mutex
	keys []string
	gate chan struct{}
	// markers, when set, is a bucket that keeps versions: a key deleted
	// leaves a delete marker, counted in markerCount.
	markers     map[string]bool
	markerCount map[string]int
	// modified, when set, is when a key was last written.
	modified map[string]time.Time

	inFlight, peak atomic.Int64
	principals     []iam.Principal
}

func newActivityObjects(n int, prefix string) *activityObjects {
	o := &activityObjects{}
	for i := range n {
		o.keys = append(o.keys, fmt.Sprintf("%s%05d", prefix, i))
	}
	return o
}

func (o *activityObjects) Delete(ctx context.Context, p iam.Principal, in app.DeleteInput) (app.DeleteOutput, error) {
	n := o.inFlight.Add(1)
	defer o.inFlight.Add(-1)
	for {
		peak := o.peak.Load()
		if n <= peak || o.peak.CompareAndSwap(peak, n) {
			break
		}
	}
	o.mu.Lock()
	gate := o.gate
	o.principals = append(o.principals, p)
	o.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return app.DeleteOutput{}, ctx.Err()
		}
	}
	switch {
	case strings.HasPrefix(in.Key, "deny/"):
		return app.DeleteOutput{}, fmt.Errorf("object.Delete: %w", domain.ErrAccessDenied)
	case strings.HasPrefix(in.Key, "lock/"):
		return app.DeleteOutput{}, fmt.Errorf("object.Delete: %w: secret detail", domain.ErrObjectLocked)
	}
	o.mu.Lock()
	o.keys = slices.DeleteFunc(o.keys, func(k string) bool { return k == in.Key })
	if o.markers != nil {
		o.markers[in.Key] = true
		o.markerCount[in.Key]++
	}
	o.mu.Unlock()
	return app.DeleteOutput{}, nil
}

func (o *activityObjects) List(_ context.Context, _ iam.Principal, bucket string, opts object.ListOptions) (object.ListPage, error) {
	if bucket == "missing" {
		return object.ListPage{}, fmt.Errorf("object.List: %w", domain.ErrBucketNotFound)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	var page object.ListPage
	for _, k := range o.keys {
		if !strings.HasPrefix(k, opts.Prefix) || k <= opts.Continuation {
			continue
		}
		if len(page.Objects) == opts.MaxKeys {
			page.Truncated = true
			page.NextContinuation = page.Objects[len(page.Objects)-1].Key
			break
		}
		page.Objects = append(page.Objects, object.Version{Key: k, ModifiedAt: o.modified[k]})
	}
	return page, nil
}

func (o *activityObjects) Newest(_ context.Context, _ iam.Principal, _, key string) (object.Version, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if slices.Contains(o.keys, key) {
		return object.Version{Key: key}, nil
	}
	if o.markers[key] {
		return object.Version{Key: key, DeleteMarker: true}, nil
	}
	return object.Version{}, fmt.Errorf("object.Newest: %w", domain.ErrObjectNotFound)
}

func (o *activityObjects) left() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.keys)
}

// activityIdentities answers who a key and a user are now; a test changes
// them.
type activityIdentities struct {
	mu    sync.Mutex
	users map[string]iam.Identity
	keys  map[string]iam.Identity
}

func (i *activityIdentities) ResolveIdentity(_ context.Context, id string) (iam.Identity, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	identity, ok := i.keys[id]
	if !ok {
		return iam.Identity{}, domain.ErrCredentialNotFound
	}
	return identity, nil
}

func (i *activityIdentities) ResolveUser(_ context.Context, name string) (iam.Identity, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	identity, ok := i.users[name]
	if !ok {
		return iam.Identity{}, domain.ErrEntityNotFound
	}
	return identity, nil
}

func (i *activityIdentities) set(fn func()) {
	i.mu.Lock()
	defer i.mu.Unlock()
	fn()
}

// activitySessions holds the marks of password changes.
type activitySessions struct {
	mu    sync.Mutex
	marks map[string]ports.Session
}

func (s *activitySessions) GetSession(_ context.Context, hash string) (ports.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	mark, ok := s.marks[hash]
	if !ok {
		return ports.Session{}, domain.ErrEntityNotFound
	}
	return mark, nil
}

// activityFixture is a node with its activities.
type activityFixture struct {
	svc        *app.ActivityService
	objects    *activityObjects
	identities *activityIdentities
	sessions   *activitySessions
	governor   *app.Governor
	clock      *porttest.Clock
}

var activityEpoch = time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

func newActivityFixture(t *testing.T, objects *activityObjects, opts ...func(*app.ActivityServiceConfig)) *activityFixture {
	t.Helper()
	f := &activityFixture{
		objects:    objects,
		identities: &activityIdentities{users: map[string]iam.Identity{}, keys: map[string]iam.Identity{}},
		sessions:   &activitySessions{marks: map[string]ports.Session{}},
		governor:   app.NewGovernor(8),
		clock:      porttest.NewClock(activityEpoch),
	}
	rw := iam.BuiltInPolicies()[iam.RoleReadWrite]
	for _, name := range []string{"alice", "bob", "carol"} {
		f.identities.users[name] = iam.Identity{User: iam.User{Name: name, CreatedAt: activityEpoch.Add(-time.Hour)}, Policies: []iam.Document{rw}}
	}
	f.identities.keys["AKALICE"] = iam.Identity{
		User: iam.User{Name: "alice", CreatedAt: activityEpoch.Add(-time.Hour)}, Key: iam.APIKey{AccessKeyID: "AKALICE"}, Policies: []iam.Document{rw},
	}
	cfg := app.ActivityServiceConfig{
		NodeID: "n1", Objects: objects, Authz: &porttest.Authorizer{}, IAM: f.identities, Sessions: f.sessions,
		Governor: f.governor, Clock: f.clock, Entropy: porttest.Entropy(), Refresh: 10 * time.Millisecond,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	f.svc = app.NewActivityService(cfg)
	t.Cleanup(func() {
		objects.mu.Lock()
		if objects.gate != nil {
			select {
			case <-objects.gate:
			default:
				close(objects.gate)
			}
		}
		objects.mu.Unlock()
		if err := f.svc.Close(10 * time.Second); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return f
}

func consoleUser(name string) iam.Principal {
	return iam.Principal{
		User: name, UserCreatedAt: activityEpoch.Add(-time.Hour), Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleReadWrite]},
	}
}

// settle waits for an activity to end, and returns it.
func (f *activityFixture) settle(t *testing.T, id string) activity.Activity {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		view, err := f.svc.Get(t.Context(), porttest.Root(), id)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if view.State.Final() {
			return view.Activity
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("activity %s did not end", id)
	return activity.Activity{}
}

func balanced(t *testing.T, a activity.Activity) {
	t.Helper()
	if a.Deleted+a.Failed+a.Skipped != a.Listed {
		t.Errorf("deleted %d + failed %d + skipped %d != listed %d", a.Deleted, a.Failed, a.Skipped, a.Listed)
	}
}

func TestDeletionsRunToTheirEnd(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		objects *activityObjects
		in      app.DeletionInput
		deleted int64
		failed  int64
		left    int
		reasons []activity.Refusal
	}{
		{"named keys", newActivityObjects(50, "k/"), app.DeletionInput{Bucket: "b", Keys: []string{"k/00001", "k/00002", "k/00003"}}, 3, 0, 47, nil},
		{"all of a bucket, over pages", newActivityObjects(2500, "k/"), app.DeletionInput{Bucket: "b", All: true}, 2500, 0, 0, nil},
		{"all under a prefix", func() *activityObjects {
			o := newActivityObjects(30, "a/")
			o.keys = append(o.keys, newActivityObjects(20, "b/").keys...)
			return o
		}(), app.DeletionInput{Bucket: "b", All: true, Prefix: "b/"}, 20, 0, 30, nil},
		{"an empty bucket", newActivityObjects(0, ""), app.DeletionInput{Bucket: "b", All: true}, 0, 0, 0, nil},
		{"refusals counted by reason, never by key", func() *activityObjects {
			o := newActivityObjects(5, "ok/")
			o.keys = append(o.keys, newActivityObjects(3, "deny/").keys...)
			o.keys = append(o.keys, newActivityObjects(2, "lock/").keys...)
			slices.Sort(o.keys)
			return o
		}(), app.DeletionInput{Bucket: "b", All: true}, 5, 5, 5, []activity.Refusal{{Reason: "access denied", Count: 3}, {Reason: "the object is locked", Count: 2}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newActivityFixture(t, tt.objects)
			started, err := f.svc.StartDeletion(t.Context(), consoleUser("alice"), tt.in)
			if err != nil {
				t.Fatalf("StartDeletion: %v", err)
			}
			if !activity.ValidID(started.ID) || started.Node != "n1" || started.Initiator.User != "alice" || started.Initiator.Via != activity.ViaConsole {
				t.Errorf("started = %+v", started)
			}
			a := f.settle(t, started.ID)
			if a.State != activity.StateDone || a.Deleted != tt.deleted || a.Failed != tt.failed || a.Total != tt.deleted+tt.failed {
				t.Errorf("ended = %+v", a)
			}
			if f.objects.left() != tt.left {
				t.Errorf("%d keys left, want %d", f.objects.left(), tt.left)
			}
			slices.SortFunc(a.Refusals, func(x, y activity.Refusal) int { return strings.Compare(x.Reason, y.Reason) })
			if !slices.Equal(a.Refusals, tt.reasons) {
				t.Errorf("refusals = %+v", a.Refusals)
			}
			balanced(t, a)
			if a.Threads != 0 || a.Connections != 0 || f.governor.Load("n1").Threads != 0 {
				t.Errorf("workers left behind: %+v %+v", a, f.governor.Load("n1"))
			}
		})
	}
}

func TestDeletionsThatAreRefusedAtOnce(t *testing.T) {
	t.Parallel()
	locked := consoleUser("alice")
	locked.LockedSession = true
	nobody := iam.Principal{User: "dave"}
	tooMany := make([]string, activity.MaxKeysPerRequest+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("k%d", i)
	}
	tests := []struct {
		name string
		p    iam.Principal
		in   app.DeletionInput
		want error
	}{
		{"both keys and all", consoleUser("alice"), app.DeletionInput{Bucket: "b", Keys: []string{"k"}, All: true}, domain.ErrInvalidArgument},
		{"neither", consoleUser("alice"), app.DeletionInput{Bucket: "b"}, domain.ErrInvalidArgument},
		{"too many keys", consoleUser("alice"), app.DeletionInput{Bucket: "b", Keys: tooMany}, domain.ErrInvalidArgument},
		{"a prefix without all", consoleUser("alice"), app.DeletionInput{Bucket: "b", Keys: []string{"k"}, Prefix: "p"}, domain.ErrInvalidArgument},
		{"a key that is no key", consoleUser("alice"), app.DeletionInput{Bucket: "b", Keys: []string{""}}, domain.ErrInvalidObjectKey},
		{"a locked session", locked, app.DeletionInput{Bucket: "b", All: true}, domain.ErrSessionLocked},
		{"not allowed to delete the first key", nobody, app.DeletionInput{Bucket: "b", Keys: []string{"k"}}, domain.ErrAccessDenied},
		{"not allowed to list", nobody, app.DeletionInput{Bucket: "b", All: true}, domain.ErrAccessDenied},
		{"a key without a user", iam.Principal{AccessKeyID: "AKX", Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleReadWrite]}}, app.DeletionInput{Bucket: "b", All: true}, domain.ErrAccessDenied},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newActivityFixture(t, newActivityObjects(3, "k"))
			_, err := f.svc.StartDeletion(t.Context(), tt.p, tt.in)
			if !errors.Is(err, tt.want) {
				t.Fatalf("StartDeletion = %v, want %v", err, tt.want)
			}
			if list, _ := f.svc.List(t.Context(), porttest.Root(), app.ActivitiesAll); len(list.Activities) != 0 {
				t.Errorf("something was made: %+v", list.Activities)
			}
		})
	}
}

func TestDeletionsWaitTheirTurnWithinLimits(t *testing.T) {
	t.Parallel()
	objects := newActivityObjects(10, "k")
	objects.gate = make(chan struct{})
	f := newActivityFixture(t, objects)
	start := func(user string) (app.ActivityView, error) {
		return f.svc.StartDeletion(t.Context(), consoleUser(user), app.DeletionInput{Bucket: "b", Keys: []string{"k00001"}})
	}
	var ids []string
	for _, user := range []string{"alice", "bob"} {
		for range activity.MaxPerInitiator {
			a, err := start(user)
			if err != nil {
				t.Fatalf("start for %s: %v", user, err)
			}
			ids = append(ids, a.ID)
		}
	}
	if _, err := start("alice"); !errors.Is(err, domain.ErrTooManyRequests) {
		t.Fatalf("a ninth of alice's = %v", err)
	}
	// Sixteen run; carol's waits its turn.
	queued, err := start("carol")
	if err != nil {
		t.Fatal(err)
	}
	if view, _ := f.svc.Get(t.Context(), porttest.Root(), queued.ID); view.State != activity.StateQueued {
		t.Fatalf("the seventeenth is %s", view.State)
	}
	// Stopped while it waits, it ends without having begun.
	stopped, err := f.svc.Cancel(t.Context(), consoleUser("carol"), queued.ID)
	if err != nil || stopped.State != activity.StateCancelled || stopped.Deleted != 0 || stopped.Skipped != 1 || stopped.CancelledBy != "user/carol" {
		t.Fatalf("Cancel of the queued one = %+v, %v", stopped, err)
	}
	// Another waits, and runs when one ends.
	next, err := start("carol")
	if err != nil {
		t.Fatal(err)
	}
	if view, _ := f.svc.Get(t.Context(), porttest.Root(), next.ID); view.State != activity.StateQueued {
		t.Fatalf("the next is %s", view.State)
	}
	// A stopped one waits for its delete in flight; then it ends, and the
	// next takes its turn.
	if _, err := f.svc.Cancel(t.Context(), porttest.Root(), ids[0]); err != nil {
		t.Fatal(err)
	}
	close(objects.gate)
	if ended := f.settle(t, ids[0]); ended.State != activity.StateCancelled || ended.Deleted+ended.Skipped != 1 {
		t.Errorf("the stopped one = %+v", ended)
	}
	for _, id := range append(ids[1:], next.ID) {
		ended := f.settle(t, id)
		if ended.State != activity.StateDone {
			t.Errorf("%s ended %s", id, ended.State)
		}
		balanced(t, ended)
	}
}

func TestTheKillSwitch(t *testing.T) {
	t.Parallel()
	objects := newActivityObjects(5000, "k")
	objects.gate = make(chan struct{})
	f := newActivityFixture(t, objects)
	a, err := f.svc.StartDeletion(t.Context(), consoleUser("alice"), app.DeletionInput{Bucket: "b", All: true})
	if err != nil {
		t.Fatal(err)
	}
	// Workers are at their deletes.
	for objects.inFlight.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	view, err := f.svc.Get(t.Context(), consoleUser("alice"), a.ID)
	if err != nil || view.Threads < 1 || view.Connections < 1 || !view.MayCancel {
		t.Fatalf("running = %+v, %v", view, err)
	}
	// Another user may neither see nor stop it.
	if _, err := f.svc.Get(t.Context(), consoleUser("bob"), a.ID); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("bob's Get = %v", err)
	}
	if _, err := f.svc.Cancel(t.Context(), consoleUser("bob"), a.ID); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("bob's Cancel = %v", err)
	}
	stopping, err := f.svc.Cancel(t.Context(), consoleUser("alice"), a.ID)
	if err != nil || stopping.State != activity.StateCancelling {
		t.Fatalf("Cancel = %+v, %v", stopping, err)
	}
	// The deletes in flight finish, and count.
	close(objects.gate)
	ended := f.settle(t, a.ID)
	if ended.State != activity.StateCancelled || ended.CancelledBy != "user/alice" || ended.Skipped == 0 || ended.Deleted == 0 {
		t.Errorf("ended = %+v", ended)
	}
	balanced(t, ended)
	if int(ended.Deleted) != 5000-objects.left() {
		t.Errorf("deleted %d, the store lost %d", ended.Deleted, 5000-objects.left())
	}
	// Stopping it again changes nothing.
	again, err := f.svc.Cancel(t.Context(), consoleUser("alice"), a.ID)
	if err != nil || again.State != activity.StateCancelled || again.MayCancel {
		t.Errorf("a second Cancel = %+v, %v", again, err)
	}
	if _, err := f.svc.Cancel(t.Context(), porttest.Root(), "ffffffffffffffffffffffffffffffff"); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("Cancel of nothing = %v", err)
	}
	if _, err := f.svc.Get(t.Context(), porttest.Root(), "not an id"); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("Get of a malformed ID = %v", err)
	}
}

func TestADeletionEndsWithItsInitiatorsRights(t *testing.T) {
	t.Parallel()
	alicesKey := iam.Principal{AccessKeyID: "AKALICE", User: "alice", Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleReadWrite]}}
	tests := []struct {
		name   string
		p      iam.Principal
		change func(f *activityFixture)
		reason string
	}{
		{"the key is revoked", alicesKey, func(f *activityFixture) { delete(f.identities.keys, "AKALICE") }, "the API key that started it was revoked"},
		{"the key expires", alicesKey, func(f *activityFixture) {
			id := f.identities.keys["AKALICE"]
			id.Key.ExpiresAt = activityEpoch.Add(-time.Minute)
			f.identities.keys["AKALICE"] = id
		}, "the API key that started it has expired"},
		{"the key's owner is disabled", alicesKey, func(f *activityFixture) {
			id := f.identities.keys["AKALICE"]
			id.User.Disabled = true
			f.identities.keys["AKALICE"] = id
		}, "the user who started it is disabled"},
		{"the user is removed", consoleUser("alice"), func(f *activityFixture) { delete(f.identities.users, "alice") }, "the user who started it was removed"},
		{"the user is made again", consoleUser("alice"), func(f *activityFixture) {
			id := f.identities.users["alice"]
			id.User.CreatedAt = activityEpoch
			f.identities.users["alice"] = id
		}, "the user who started it was removed"},
		{"the user is disabled", consoleUser("alice"), func(f *activityFixture) {
			id := f.identities.users["alice"]
			id.User.Disabled = true
			f.identities.users["alice"] = id
		}, "the user who started it is disabled"},
		{"the user's sessions are ended", consoleUser("alice"), func(f *activityFixture) {
			f.sessions.mu.Lock()
			defer f.sessions.mu.Unlock()
			f.sessions.marks[app.PasswordChangeMarkKey("alice")] = ports.Session{User: "alice", CreatedAt: activityEpoch.Add(time.Minute)}
		}, "the sessions of the user who started it were ended"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			objects := newActivityObjects(3000, "k")
			objects.gate = make(chan struct{})
			f := newActivityFixture(t, objects)
			a, err := f.svc.StartDeletion(t.Context(), tt.p, app.DeletionInput{Bucket: "b", All: true})
			if err != nil {
				t.Fatal(err)
			}
			for objects.inFlight.Load() == 0 {
				time.Sleep(time.Millisecond)
			}
			f.identities.set(func() { tt.change(f) })
			// The deletes in flight are let finish once it has seen why it
			// must stop.
			for {
				view, err := f.svc.Get(t.Context(), porttest.Root(), a.ID)
				if err != nil {
					t.Fatal(err)
				}
				if view.StopReason != "" {
					break
				}
				time.Sleep(time.Millisecond)
			}
			close(objects.gate)
			ended := f.settle(t, a.ID)
			if ended.State != activity.StateFailed || ended.StopReason != tt.reason {
				t.Errorf("ended = %s %q", ended.State, ended.StopReason)
			}
			balanced(t, ended)
		})
	}
	// Until then, each delete is made as the initiator is now: a policy
	// taken away is taken away from what follows.
	t.Run("acts as the initiator is now", func(t *testing.T) {
		t.Parallel()
		objects := newActivityObjects(3000, "k")
		objects.gate = make(chan struct{})
		f := newActivityFixture(t, objects)
		a, err := f.svc.StartDeletion(t.Context(), consoleUser("alice"), app.DeletionInput{Bucket: "b", All: true})
		if err != nil {
			t.Fatal(err)
		}
		for objects.inFlight.Load() == 0 {
			time.Sleep(time.Millisecond)
		}
		f.identities.set(func() {
			id := f.identities.users["alice"]
			id.Policies, id.PolicyNames = nil, []string{"changed"}
			f.identities.users["alice"] = id
		})
		time.Sleep(50 * time.Millisecond)
		close(objects.gate)
		f.settle(t, a.ID)
		objects.mu.Lock()
		last := objects.principals[len(objects.principals)-1]
		objects.mu.Unlock()
		if last.User != "alice" || !slices.Equal(last.PolicyNames, []string{"changed"}) {
			t.Errorf("the last delete was made as %+v", last)
		}
	})
}

func TestADeletionOfABucketThatCannotBeListed(t *testing.T) {
	t.Parallel()
	f := newActivityFixture(t, newActivityObjects(1, "k"))
	a, err := f.svc.StartDeletion(t.Context(), consoleUser("alice"), app.DeletionInput{Bucket: "missing", All: true})
	if err != nil {
		t.Fatal(err)
	}
	ended := f.settle(t, a.ID)
	if ended.State != activity.StateFailed || ended.StopReason != "the bucket could not be listed: the bucket does not exist" {
		t.Errorf("ended = %+v", ended)
	}
}

// activityPeers stands for the other nodes of a cluster.
type activityPeers struct {
	mu        sync.Mutex
	reports   map[string]activity.NodeReport
	cancelled []string
}

func (p *activityPeers) NodeActivities(_ context.Context, node string) (activity.NodeReport, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	report, ok := p.reports[node]
	if !ok {
		return activity.NodeReport{}, fmt.Errorf("%w: the node could not be reached", domain.ErrUnavailable)
	}
	return report, nil
}

func (p *activityPeers) CancelNodeActivity(_ context.Context, node, id, by string) (activity.Activity, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cancelled = append(p.cancelled, node+":"+id+":"+by)
	for _, a := range p.reports[node].Activities {
		if a.ID == id {
			a.State, a.CancelledBy = activity.StateCancelling, by
			return a, nil
		}
	}
	return activity.Activity{}, domain.ErrEntityNotFound
}

// remade is a user made again under a name: another creation time.
func remade(name, key string) iam.Principal {
	p := consoleUser(name)
	p.AccessKeyID, p.UserCreatedAt = key, activityEpoch
	return p
}

func TestActivitiesOfEveryNode(t *testing.T) {
	t.Parallel()
	const remote = "0123456789abcdef0123456789abcdef"
	peers := &activityPeers{reports: map[string]activity.NodeReport{
		"n2": {
			Load: activity.Load{Uploads: 3, Budget: 1, Max: 8},
			Activities: []activity.Activity{{
				ID: remote, Node: "spoofed", Kind: activity.KindDeleteAll, Bucket: "b", State: activity.StateRunning,
				Initiator: activity.Initiator{User: "bob", UserCreatedAt: activityEpoch.Add(-time.Hour), AccessKeyID: "AKBOB", Via: activity.ViaAPIKey},
				CreatedAt: activityEpoch.Add(time.Minute),
				Threads:   1, Connections: 1,
			}},
		},
	}}
	objects := newActivityObjects(3, "k")
	objects.gate = make(chan struct{})
	f := newActivityFixture(t, objects, func(cfg *app.ActivityServiceConfig) {
		cfg.Peers = peers
		cfg.Nodes = func(context.Context) ([]string, error) { return []string{"n3", "n1", "n2", "n2"}, nil }
	})
	mine, err := f.svc.StartDeletion(t.Context(), consoleUser("alice"), app.DeletionInput{Bucket: "b", All: true})
	if err != nil {
		t.Fatal(err)
	}

	list, err := f.svc.List(t.Context(), porttest.Root(), app.ActivitiesRunning)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Activities) != 2 || list.Activities[0].ID != remote || list.Activities[0].Node != "n2" || list.Activities[1].ID != mine.ID {
		t.Fatalf("root's list = %+v", list.Activities)
	}
	if !slices.Equal(list.Unreachable, []string{"n3"}) || len(list.Nodes) != 2 || list.Nodes[1].Node != "n2" || list.Nodes[1].Uploads != 3 {
		t.Errorf("nodes = %+v, unreachable %v", list.Nodes, list.Unreachable)
	}
	// Alice sees hers; bob his; an auditor both, and may stop neither.
	for _, tt := range []struct {
		p    iam.Principal
		want []string
		stop bool
	}{
		{consoleUser("alice"), []string{mine.ID}, true},
		{consoleUser("bob"), []string{remote}, true},
		{iam.Principal{User: "audrey", Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleAuditor]}}, []string{remote, mine.ID}, false},
		// A user made again under the name owns nothing of the one before,
		// with an API key as with a session.
		{remade("alice", "AKNEW"), nil, false},
		{remade("alice", ""), nil, false},
		// Nor does a caller whose creation is not known.
		{iam.Principal{User: "alice", AccessKeyID: "AKOLD", Policies: consoleUser("alice").Policies}, nil, false},
	} {
		list, err := f.svc.List(t.Context(), tt.p, app.ActivitiesAll)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, a := range list.Activities {
			ids = append(ids, a.ID)
			if a.MayCancel != tt.stop {
				t.Errorf("%s: may_cancel of %s = %v", tt.p.User, a.ID, a.MayCancel)
			}
		}
		if !slices.Equal(ids, tt.want) {
			t.Errorf("%s sees %v, want %v", tt.p.User, ids, tt.want)
		}
	}
	if finished, _ := f.svc.List(t.Context(), porttest.Root(), app.ActivitiesFinished); len(finished.Activities) != 0 {
		t.Errorf("finished = %+v", finished.Activities)
	}
	// Another node's is found, and stopped where it runs.
	if view, err := f.svc.Get(t.Context(), consoleUser("bob"), remote); err != nil || view.Node != "n2" || !view.MayCancel {
		t.Errorf("Get of n2's = %+v, %v", view, err)
	}
	stopped, err := f.svc.Cancel(t.Context(), consoleUser("bob"), remote)
	if err != nil || stopped.State != activity.StateCancelling {
		t.Fatalf("Cancel of n2's = %+v, %v", stopped, err)
	}
	if !slices.Equal(peers.cancelled, []string{"n2:" + remote + ":user/bob"}) {
		t.Errorf("asked of n2: %v", peers.cancelled)
	}
	close(objects.gate)
	f.settle(t, mine.ID)
}

func TestActivitiesStopWithTheNode(t *testing.T) {
	t.Parallel()
	objects := newActivityObjects(3000, "k")
	objects.gate = make(chan struct{})
	f := newActivityFixture(t, objects)
	running, err := f.svc.StartDeletion(t.Context(), consoleUser("alice"), app.DeletionInput{Bucket: "b", All: true})
	if err != nil {
		t.Fatal(err)
	}
	for objects.inFlight.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	go func() {
		time.Sleep(20 * time.Millisecond)
		close(objects.gate)
	}()
	if err := f.svc.Close(10 * time.Second); err != nil {
		t.Fatal(err)
	}
	view, err := f.svc.Get(t.Context(), porttest.Root(), running.ID)
	if err != nil || view.State != activity.StateInterrupted || view.StopReason != "the node was stopped" {
		t.Errorf("after Close = %+v, %v", view, err)
	}
	balanced(t, view.Activity)
	if _, err := f.svc.StartDeletion(t.Context(), consoleUser("alice"), app.DeletionInput{Bucket: "b", All: true}); !errors.Is(err, domain.ErrShuttingDown) {
		t.Errorf("a start after Close = %v", err)
	}
}

func TestFinishedActivitiesAreForgotten(t *testing.T) {
	t.Parallel()
	f := newActivityFixture(t, newActivityObjects(1, "k"))
	a, err := f.svc.StartDeletion(t.Context(), consoleUser("alice"), app.DeletionInput{Bucket: "b", Keys: []string{"k00000"}})
	if err != nil {
		t.Fatal(err)
	}
	f.settle(t, a.ID)
	f.clock.Advance(activity.KeepFinished + time.Minute)
	if report := f.svc.Report(); len(report.Activities) != 0 {
		t.Errorf("kept after a day: %+v", report.Activities)
	}
}

// TestBackgroundWorkGivesWayToUploads: a deletion takes all the workers the
// node can spare while it serves nothing else, and fewer as uploads and
// downloads come.
func TestBackgroundWorkGivesWayToUploads(t *testing.T) {
	t.Parallel()
	objects := newActivityObjects(5000, "k")
	objects.gate = make(chan struct{})
	f := newActivityFixture(t, objects)
	a, err := f.svc.StartDeletion(t.Context(), consoleUser("alice"), app.DeletionInput{Bucket: "b", All: true})
	if err != nil {
		t.Fatal(err)
	}
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		// Generous: under -race with every parallel test of the package the
		// workers may wait long for the processor.
		deadline := time.Now().Add(20 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("%s: load %+v", what, f.governor.Load("n1"))
			}
			time.Sleep(time.Millisecond)
		}
	}
	waitFor("all eight workers", func() bool { return objects.inFlight.Load() == 8 })
	// Two uploads take everything but the one worker an activity keeps.
	release := []func(){
		f.governor.Foreground(consoleUser("bob"), app.LoadUpload),
		f.governor.Foreground(consoleUser("bob"), app.LoadUpload),
	}
	if f.governor.Budget() != 1 {
		t.Fatalf("budget = %d", f.governor.Budget())
	}
	// The workers leave as their deletes finish.
	objects.mu.Lock()
	close(objects.gate)
	objects.gate = make(chan struct{})
	objects.mu.Unlock()
	waitFor("one worker", func() bool { return f.governor.Load("n1").Threads == 1 })
	for _, r := range release {
		r()
	}
	waitFor("eight again", func() bool { return f.governor.Load("n1").Threads == 8 })
	objects.mu.Lock()
	close(objects.gate)
	objects.gate = nil
	objects.mu.Unlock()
	ended := f.settle(t, a.ID)
	if ended.State != activity.StateDone || ended.Deleted != 5000 {
		t.Errorf("ended = %+v", ended)
	}
	if objects.peak.Load() > 8 {
		t.Errorf("%d deletes at once, more than the node allows", objects.peak.Load())
	}
}
