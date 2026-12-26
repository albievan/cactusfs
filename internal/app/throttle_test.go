package app_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/throttle"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// throttleRig is a Throttler over a document in memory and timers moved by
// hand.
type throttleRig struct {
	store  *porttest.MemThrottleSettings
	timers *porttest.Timers
	nodes  *nodeList
	peers  *porttest.ThrottlePeers
	t      *app.Throttler
}

// newThrottleRig stores s as the first document and applies it.
func newThrottleRig(ctx context.Context, t *testing.T, s throttle.Settings, configure ...func(*app.ThrottlerConfig)) *throttleRig {
	t.Helper()
	r := &throttleRig{store: &porttest.MemThrottleSettings{}, timers: porttest.NewTimers(testNow), nodes: gateways(1), peers: &porttest.ThrottlePeers{}}
	if _, err := r.store.PutThrottleSettings(ctx, s, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	cfg := app.ThrottlerConfig{
		Settings: r.store, Cluster: r.nodes, Timers: r.timers, Enforce: true, NodeID: "node1", Peers: r.peers,
		Authz: app.NewAuthorizer(slog.New(slog.DiscardHandler), r.timers, nil),
	}
	for _, c := range configure {
		c(&cfg)
	}
	r.t = app.NewThrottler(cfg)
	if err := r.t.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	return r
}

// limited is an enabled document with the queues switched as queue says
// and the entries given.
func limited(queue bool, entries ...throttle.Entry) throttle.Settings {
	s := throttle.DefaultSettings()
	s.Enabled = true
	s.Queue.Enabled = queue
	s.Queue.MaxWaitMS = throttle.MaxMaxWaitMS
	s.Entries = entries
	return s
}

// oneASecond is a limit of 1 request a second with a burst of 1.
func oneASecond(scope throttle.Scope, key string) throttle.Entry {
	return throttle.Entry{Scope: scope, Key: key, Limit: throttle.Limit{Rate: 1000, Burst: 1}}
}

// refused returns the refusal err is, or fails the test.
func refused(t *testing.T, err error) *throttle.RefusedError {
	t.Helper()
	var r *throttle.RefusedError
	if !errors.As(err, &r) || !errors.Is(err, domain.ErrThrottled) {
		t.Fatalf("Admit = %v, want a refusal", err)
	}
	return r
}

// TestThrottlerAdmits (PLAN BR.8): a request passes every limit that
// applies to it at once or is refused, and the limit that held it back
// longest is the scope reported; nothing is limited while the document is
// off, before one is applied, or on a node that does not enforce.
func TestThrottlerAdmits(t *testing.T) {
	t.Parallel()
	alice := throttle.Facts{User: "alice", AccessKey: "AKIAALICE0000000", Address: netip.MustParseAddr("10.0.0.1"), Bucket: "site", Key: "a/b.jpg"}
	tests := []struct {
		name      string
		settings  throttle.Settings
		enforce   bool
		second    throttle.Facts
		wantScope throttle.Scope
	}{
		{name: "a user's limit", settings: limited(false, oneASecond(throttle.ScopeUser, "alice")), enforce: true, second: alice, wantScope: throttle.ScopeUser},
		{name: "an access key's limit", settings: limited(false, oneASecond(throttle.ScopeAccessKey, "AKIAALICE0000000")), enforce: true, second: alice, wantScope: throttle.ScopeAccessKey},
		{name: "an address's limit", settings: limited(false, oneASecond(throttle.ScopeAddress, "10.0.0.0/8")), enforce: true, second: alice, wantScope: throttle.ScopeAddress},
		{name: "a bucket's limit", settings: limited(false, oneASecond(throttle.ScopeBucket, "site")), enforce: true, second: alice, wantScope: throttle.ScopeBucket},
		{name: "a sub-bucket's limit", settings: limited(false, oneASecond(throttle.ScopeSubBucket, "site/a")), enforce: true, second: alice, wantScope: throttle.ScopeSubBucket},
		{name: "another user is not held by alice's limit", settings: limited(false, oneASecond(throttle.ScopeUser, "alice")), enforce: true, second: throttle.Facts{User: "bob"}},
		{name: "the document off", settings: func() throttle.Settings {
			s := limited(false, oneASecond(throttle.ScopeUser, "alice"))
			s.Enabled = false
			return s
		}(), enforce: true, second: alice},
		{name: "a node that does not enforce", settings: limited(false, oneASecond(throttle.ScopeUser, "alice")), second: alice},
		{name: "a rate of 0 is no limit", settings: limited(false, throttle.Entry{Scope: throttle.ScopeUser, Key: "alice"}), enforce: true, second: alice},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newThrottleRig(t.Context(), t, tt.settings, func(c *app.ThrottlerConfig) { c.Enforce = tt.enforce })
			if _, err := r.t.Admit(t.Context(), alice, nil); err != nil {
				t.Fatalf("the first request = %v", err)
			}
			_, err := r.t.Admit(t.Context(), tt.second, nil)
			if tt.wantScope == 0 {
				if err != nil {
					t.Fatalf("the second request = %v", err)
				}
				return
			}
			refusal := refused(t, err)
			if refusal.Scope != tt.wantScope || refusal.Reason != throttle.ReasonQueueOff || refusal.RetryAfter != time.Second || refusal.RetryAfterSeconds() != 1 {
				t.Errorf("the refusal = %+v", refusal)
			}
			r.timers.Advance(time.Second)
			if _, err := r.t.Admit(t.Context(), tt.second, nil); err != nil {
				t.Errorf("a second later = %v", err)
			}
			status := r.t.LocalStatus(false)
			if status.Counters.Admitted != 2 || status.Counters.RefusedQueueOff != 1 || !status.Enforcing || !status.Enabled || status.Revision != 1 {
				t.Errorf("the status = %+v", status)
			}
		})
	}
}

// TestThrottlerKeysLimitersByScopeAndKey (reviewer, 2026-12-24): a user
// named like another's access key ID has a limiter of their own; limits
// apply to each user and to each API key, independently.
func TestThrottlerKeysLimitersByScopeAndKey(t *testing.T) {
	t.Parallel()
	s := limited(false)
	s.Defaults.User = throttle.Limit{Rate: 1000, Burst: 1}
	s.Defaults.AccessKey = throttle.Limit{Rate: 1000, Burst: 1}
	r := newThrottleRig(t.Context(), t, s)
	ctx := t.Context()
	// The user "AKIASHARED000000" and the key of that ID of bob: two
	// limiters, each untouched by the other.
	if _, err := r.t.Admit(ctx, throttle.Facts{User: "AKIASHARED000000", AccessKey: "AKIAOWN000000000"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.t.Admit(ctx, throttle.Facts{User: "bob", AccessKey: "AKIASHARED000000"}, nil); err != nil {
		t.Fatalf("bob's key shares a limiter with a user of its name: %v", err)
	}
	// Two keys of one user: the user's limit holds both, each key its own.
	if refusal := refused(t, func() error {
		_, err := r.t.Admit(ctx, throttle.Facts{User: "bob", AccessKey: "AKIABOBSECOND000"}, nil)
		return err
	}()); refusal.Scope != throttle.ScopeUser {
		t.Errorf("bob's second key = %+v, want his user's limit", refusal)
	}
	if _, err := r.t.Admit(ctx, throttle.Facts{User: "carol", AccessKey: "AKIASHARED000000"}, nil); err == nil || refused(t, err).Scope != throttle.ScopeAccessKey {
		t.Errorf("a key used again within its second = %v, want its own limit", err)
	}
	if got := r.t.LocalStatus(false).Limiters; got != 6 {
		t.Errorf("%d limiters, want 6", got)
	}
}

// TestThrottlerQueues (PLAN BR.9): with the queues on, a request held back
// waits for its start in order and is let through then; a client that
// leaves gives its place back; the node's capacity and a queue's depth
// are refusals at once.
func TestThrottlerQueues(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	alice := throttle.Facts{User: "alice"}

	t.Run("waits and is let through in order", func(t *testing.T) {
		t.Parallel()
		r := newThrottleRig(ctx, t, limited(true, oneASecond(throttle.ScopeUser, "alice")))
		if _, err := r.t.Admit(ctx, alice, nil); err != nil {
			t.Fatal(err)
		}
		waited := make([]time.Duration, 3)
		var wg sync.WaitGroup
		for i := range waited {
			if err := r.timers.AwaitWaiting(ctx, i); err != nil {
				t.Fatal(err)
			}
			wg.Go(func() {
				var err error
				if waited[i], err = r.t.Admit(ctx, alice, nil); err != nil {
					t.Errorf("request %d = %v", i, err)
				}
			})
		}
		if err := r.timers.AwaitWaiting(ctx, 3); err != nil {
			t.Fatal(err)
		}
		if got := r.t.LocalStatus(false); got.Queued != 3 || got.QueuedByScope[throttle.ScopeUser] != 3 {
			t.Errorf("while waiting the status = %+v", got)
		}
		for range 3 {
			r.timers.Advance(time.Second)
		}
		wg.Wait()
		for i, w := range waited {
			if w != time.Duration(i+1)*time.Second {
				t.Errorf("request %d waited %v, want %v", i, w, time.Duration(i+1)*time.Second)
			}
		}
		status := r.t.LocalStatus(false)
		if status.Queued != 0 || status.Counters.AdmittedAfterWait != 3 || status.WaitMax != 3*time.Second || status.WaitP50 != 2*time.Second {
			t.Errorf("after the waits the status = %+v", status)
		}
	})

	t.Run("a client that leaves gives its place back", func(t *testing.T) {
		t.Parallel()
		r := newThrottleRig(ctx, t, limited(true, oneASecond(throttle.ScopeUser, "alice")))
		if _, err := r.t.Admit(ctx, alice, nil); err != nil {
			t.Fatal(err)
		}
		leaving, leave := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			_, err := r.t.Admit(leaving, alice, nil)
			done <- err
		}()
		if err := r.timers.AwaitWaiting(ctx, 1); err != nil {
			t.Fatal(err)
		}
		leave()
		if err := <-done; !errors.Is(err, context.Canceled) || errors.Is(err, domain.ErrThrottled) {
			t.Fatalf("a request whose client left = %v", err)
		}
		status := r.t.LocalStatus(false)
		if status.Queued != 0 || status.Counters.Cancelled != 1 {
			t.Errorf("after the client left the status = %+v", status)
		}
		// Its reservation was the last: given back, the next request waits
		// one second, not two.
		go func() {
			waited, err := r.t.Admit(ctx, alice, nil)
			if err != nil || waited != time.Second {
				done <- errors.Join(err, errors.New("waited "+waited.String()))
				return
			}
			done <- nil
		}()
		if err := r.timers.AwaitWaiting(ctx, 1); err != nil {
			t.Fatal(err)
		}
		r.timers.Advance(time.Second)
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	t.Run("the node stops", func(t *testing.T) {
		t.Parallel()
		r := newThrottleRig(ctx, t, limited(true, oneASecond(throttle.ScopeUser, "alice")))
		if _, err := r.t.Admit(ctx, alice, nil); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := r.t.Admit(ctx, alice, nil)
			done <- err
		}()
		if err := r.timers.AwaitWaiting(ctx, 1); err != nil {
			t.Fatal(err)
		}
		r.t.Close()
		err := <-done
		refusal := refused(t, err)
		if !errors.Is(err, domain.ErrShuttingDown) || !refusal.Stopping || refusal.RetryAfterSeconds() != 1 || refusal.Scope != throttle.ScopeNode {
			t.Errorf("a request waiting when the node stops = %+v", refusal)
		}
		if _, err := r.t.Admit(ctx, alice, nil); !errors.Is(err, domain.ErrShuttingDown) {
			t.Errorf("a request that would wait once the node stops = %v", err)
		}
		r.timers.Advance(time.Hour)
		if _, err := r.t.Admit(ctx, alice, nil); err != nil {
			t.Errorf("a request let through at once while the node stops = %v", err)
		}
	})

	t.Run("a queue's depth and the node's capacity", func(t *testing.T) {
		t.Parallel()
		s := limited(true, oneASecond(throttle.ScopeUser, "alice"), throttle.Entry{Scope: throttle.ScopeUser, Key: "bob", Limit: throttle.Limit{Rate: 1000, Burst: 1, QueueDepth: 2}})
		s.Defaults.User = throttle.Limit{Rate: 1000, Burst: 1}
		s.Queue.NodeCapacity = throttle.MinNodeCapacity
		r := newThrottleRig(ctx, t, s)
		waitCtx, stop := context.WithCancel(ctx)
		var wg sync.WaitGroup
		defer func() { stop(); wg.Wait() }()
		bob := throttle.Facts{User: "bob"}
		if _, err := r.t.Admit(ctx, bob, nil); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			wg.Go(func() { _, _ = r.t.Admit(waitCtx, bob, nil) })
		}
		if err := r.timers.AwaitWaiting(ctx, 2); err != nil {
			t.Fatal(err)
		}
		if refusal := refused(t, func() error { _, err := r.t.Admit(ctx, bob, nil); return err }()); refusal.Reason != throttle.ReasonFull || refusal.Scope != throttle.ScopeUser {
			t.Errorf("a third request of bob's = %+v, want his queue full", refusal)
		}
		if _, err := r.t.Admit(ctx, alice, nil); err != nil {
			t.Fatal(err)
		}
		for i := range throttle.MinNodeCapacity - 2 {
			wg.Go(func() { _, _ = r.t.Admit(waitCtx, alice, nil) })
			if err := r.timers.AwaitWaiting(ctx, 3+i); err != nil {
				t.Fatal(err)
			}
		}
		if refusal := refused(t, func() error { _, err := r.t.Admit(ctx, alice, nil); return err }()); refusal.Reason != throttle.ReasonFull || refusal.Scope != throttle.ScopeNode {
			t.Errorf("a request when the node is full = %+v, want scope node", refusal)
		}
		if _, err := r.t.Admit(ctx, throttle.Facts{User: "dave"}, nil); err != nil {
			t.Errorf("a request let through at once when the node is full = %v", err)
		}
	})

	t.Run("the caller is told the wait before it waits", func(t *testing.T) {
		t.Parallel()
		r := newThrottleRig(ctx, t, limited(true, oneASecond(throttle.ScopeUser, "alice")))
		if _, err := r.t.Admit(ctx, alice, func(time.Duration) { t.Error("a request let through at once was told of a wait") }); err != nil {
			t.Fatal(err)
		}
		told := make(chan time.Duration, 1)
		done := make(chan error, 1)
		go func() {
			_, err := r.t.Admit(ctx, alice, func(wait time.Duration) { told <- wait })
			done <- err
		}()
		if wait := <-told; wait != time.Second {
			t.Errorf("told of a wait of %v, want 1 s", wait)
		}
		if err := r.timers.AwaitWaiting(ctx, 1); err != nil {
			t.Fatal(err)
		}
		r.timers.Advance(time.Second)
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	t.Run("a wait longer than the max wait", func(t *testing.T) {
		t.Parallel()
		s := limited(true, throttle.Entry{Scope: throttle.ScopeUser, Key: "alice", Limit: throttle.Limit{Rate: 1000, Burst: 1, MaxWaitMS: 500}})
		r := newThrottleRig(ctx, t, s)
		if _, err := r.t.Admit(ctx, alice, nil); err != nil {
			t.Fatal(err)
		}
		if refusal := refused(t, func() error { _, err := r.t.Admit(ctx, alice, nil); return err }()); refusal.Reason != throttle.ReasonWait || refusal.RetryAfter != time.Second {
			t.Errorf("a request over the max wait = %+v", refusal)
		}
		if got := r.t.LocalStatus(false).Counters.RefusedWait; got != 1 {
			t.Errorf("%d refused for the wait", got)
		}
	})
}

// TestThrottlerBeforeAuthentication: the address's limit is looked at
// without being taken before a signature is computed, and a failed
// authentication takes one request from it.
func TestThrottlerBeforeAuthentication(t *testing.T) {
	t.Parallel()
	addr := netip.MustParseAddr("192.0.2.7")
	r := newThrottleRig(t.Context(), t, limited(false, oneASecond(throttle.ScopeAddress, "192.0.2.0/24")))
	for range 3 {
		if err := r.t.Peek(addr); err != nil {
			t.Fatalf("Peek of a fresh address = %v", err)
		}
	}
	r.t.ChargeFailedAuth(addr)
	if refusal := refused(t, r.t.Peek(addr)); refusal.Scope != throttle.ScopeAddress {
		t.Errorf("Peek after a failed authentication = %+v", refusal)
	}
	if err := r.t.Peek(netip.MustParseAddr("198.51.100.1")); err != nil {
		t.Errorf("Peek of an address no limit applies to = %v", err)
	}
	r.timers.Advance(time.Second)
	if err := r.t.Peek(addr); err != nil {
		t.Errorf("Peek a second later = %v", err)
	}
	if got := r.t.LocalStatus(false).Counters.Admitted; got != 0 {
		t.Errorf("Peek and a charge counted %d admissions", got)
	}
}

// TestThrottlerForgetsAndBoundsLimiters: idle limiters are forgotten at a
// sweep; beyond the bound, keys share an overflow limiter of their scope.
func TestThrottlerForgetsAndBoundsLimiters(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := limited(false)
	s.Defaults.User = throttle.Limit{Rate: 1000, Burst: 1}
	// Each scope keeps a fifth: two limiters of users.
	r := newThrottleRig(t.Context(), t, s, func(c *app.ThrottlerConfig) { c.MaxLimiters = 10 })
	for _, user := range []string{"u1", "u2", "u3"} {
		if _, err := r.t.Admit(ctx, throttle.Facts{User: user}, nil); err != nil {
			t.Fatalf("%s = %v", user, err)
		}
	}
	if _, err := r.t.Admit(ctx, throttle.Facts{User: "u4"}, nil); err == nil {
		t.Error("u4 was let through: the overflow limiter u3 took is not shared")
	}
	status := r.t.LocalStatus(false)
	if status.Limiters != 2 || !status.Overflow || status.OverflowRequests != 2 {
		t.Errorf("the status = %+v", status)
	}
	r.t.Evict(r.timers.Now())
	if got := r.t.LocalStatus(false).Limiters; got != 2 {
		t.Errorf("%d limiters after a sweep while they are busy", got)
	}
	r.timers.Advance(time.Second)
	r.t.Evict(r.timers.Now())
	if got := r.t.LocalStatus(false).Limiters; got != 0 {
		t.Errorf("%d limiters after a sweep once they are idle", got)
	}
}

// TestThrottlerRefresh: a document is compiled again when its revision or
// the number of gateways changes, and only then; in mode divided each
// gateway enforces its share.
func TestThrottlerRefresh(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := limited(false, throttle.Entry{Scope: throttle.ScopeUser, Key: "alice", Limit: throttle.Limit{Rate: 2000, Burst: 2}})
	r := newThrottleRig(t.Context(), t, s)
	first := r.t.Applied()
	if err := r.t.Refresh(ctx); err != nil || r.t.Applied() != first {
		t.Fatalf("a refresh without a change compiled again: %v", err)
	}
	r.nodes.nodes = gateways(2).nodes
	if err := r.t.Refresh(ctx); err != nil || r.t.Applied() == first || r.t.Applied().Gateways() != 2 {
		t.Fatalf("a refresh after a gateway joined = %v, %d gateways", err, r.t.Applied().Gateways())
	}
	alice := throttle.Facts{User: "alice"}
	if _, err := r.t.Admit(ctx, alice, nil); err != nil {
		t.Fatal(err)
	}
	if refusal := refused(t, func() error { _, err := r.t.Admit(ctx, alice, nil); return err }()); refusal.RetryAfter != time.Second {
		t.Errorf("with 2 gateways of 2 a second each, the refusal = %+v, want 1 s", refusal)
	}
	next := r.t.Applied().Settings()
	next.Enabled = false
	if _, err := r.store.PutThrottleSettings(ctx, next, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := r.t.Refresh(ctx); err != nil || r.t.Applied().Revision() != 2 || r.t.Applied().Enabled() {
		t.Fatalf("a refresh after a change = %v", err)
	}
	if _, err := r.t.Admit(ctx, alice, nil); err != nil {
		t.Errorf("a request once the document is off = %v", err)
	}
	r.store.Fail = errors.New("the state is closed")
	if err := r.t.Refresh(ctx); err == nil || r.t.Applied().Revision() != 2 {
		t.Errorf("a refresh that fails = %v; the document applied is revision %d", err, r.t.Applied().Revision())
	}
}

// TestThrottlerRun: the loop refreshes every second and sweeps every 30.
func TestThrottlerRun(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	s := limited(false)
	s.Defaults.User = throttle.Limit{Rate: 1000, Burst: 1}
	r := newThrottleRig(t.Context(), t, s)
	if _, err := r.t.Admit(ctx, throttle.Facts{User: "u1"}, nil); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { r.t.Run(ctx); close(done) }()
	reads := r.store.LocalReads()
	for range 31 {
		if err := r.timers.AwaitWaiting(ctx, 1); err != nil {
			t.Fatal(err)
		}
		r.timers.Advance(time.Second)
	}
	if err := r.timers.AwaitWaiting(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if got := r.store.LocalReads() - reads; got < 30 {
		t.Errorf("%d refreshes in 31 s", got)
	}
	if got := r.t.LocalStatus(false).Limiters; got != 0 {
		t.Errorf("%d limiters after 31 s", got)
	}
	cancel()
	<-done
}

// TestThrottlerStatus: every gateway is asked, a node that does not answer
// is named, the busiest keys are told only when asked for, and only to
// whoever holds admin:GetThrottleStatus.
func TestThrottlerStatus(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r := newThrottleRig(t.Context(), t, limited(false, oneASecond(throttle.ScopeUser, "alice")))
	r.nodes.nodes = gateways(3).nodes
	r.peers.Set("node2", throttle.NodeStatus{Enforcing: true, Top: []throttle.TopKey{{Scope: throttle.ScopeUser, Key: "zed", Requests: 4}}}, nil)
	if _, err := r.t.Admit(ctx, throttle.Facts{User: "alice"}, nil); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name      string
		principal iam.Principal
		top       bool
		wantErr   error
	}{
		{"the auditor, with the busiest keys", throttleAuditor, true, nil},
		{"a cluster admin", throttleAdmin, false, nil},
		{"a bucket admin", throttleBucketAdmin, false, domain.ErrAccessDenied},
	} {
		got, err := r.t.Status(ctx, tt.principal, tt.top)
		if !errors.Is(err, tt.wantErr) || (err == nil) != (tt.wantErr == nil) {
			t.Fatalf("%s: Status = %v, want %v", tt.name, err, tt.wantErr)
		}
		if err != nil {
			continue
		}
		if len(got.Nodes) != 2 || got.Nodes[0].Node != "node1" || got.Nodes[1].Node != "node2" || len(got.Unanswered) != 1 || got.Unanswered[0] != "node3" {
			t.Fatalf("%s: Status = %+v", tt.name, got)
		}
		self, peer := got.Nodes[0], got.Nodes[1]
		if tt.top != (len(self.Top) == 1 && self.Top[0].Key == "alice" && self.Top[0].Requests == 1) || tt.top != (len(peer.Top) == 1) {
			t.Errorf("%s: the busiest keys = %+v and %+v", tt.name, self.Top, peer.Top)
		}
	}
}

// TestThrottleFacts: root and no one have names of their own.
func TestThrottleFacts(t *testing.T) {
	t.Parallel()
	addr := netip.MustParseAddr("10.0.0.1")
	for _, tt := range []struct {
		name string
		p    iam.Principal
		user string
	}{
		{"root", iam.Principal{AccessKeyID: "ROOT", Root: true}, throttle.RootKey},
		{"a user", iam.Principal{AccessKeyID: "K", User: "alice"}, "alice"},
		{"no one", iam.Principal{}, throttle.AnonymousKey},
	} {
		f := app.ThrottleFacts(tt.p, addr)
		if f.User != tt.user || f.AccessKey != tt.p.AccessKeyID || f.Address != addr {
			t.Errorf("%s: %+v", tt.name, f)
		}
	}
}

// TestThrottleRequestFacts (review of BR.10, MAJOR 2): a request someone
// authenticated is limited by the bucket, key and prefix it names; an
// anonymous one by AnonymousKey and its address only - unsigned requests
// from anyone never use up a bucket's or a sub-bucket's limit.
func TestThrottleRequestFacts(t *testing.T) {
	t.Parallel()
	addr := netip.MustParseAddr("10.0.0.1")
	for _, tt := range []struct {
		name string
		p    iam.Principal
		want throttle.Facts
	}{
		{"root", iam.Principal{AccessKeyID: "ROOT", Root: true}, throttle.Facts{User: throttle.RootKey, AccessKey: "ROOT", Address: addr, Bucket: "photos", Key: "a/b", ListPrefix: "a/"}},
		{"a user", iam.Principal{AccessKeyID: "K", User: "alice"}, throttle.Facts{User: "alice", AccessKey: "K", Address: addr, Bucket: "photos", Key: "a/b", ListPrefix: "a/"}},
		{"no one", iam.Principal{}, throttle.Facts{User: throttle.AnonymousKey, Address: addr}},
	} {
		if got := app.ThrottleRequestFacts(tt.p, addr, "photos", "a/b", "a/"); got != tt.want {
			t.Errorf("%s: %+v, want %+v", tt.name, got, tt.want)
		}
	}
}

// TestThrottlerUnlimitedAllocatesNothing (ADR-0059 item 39).
func TestThrottlerUnlimitedAllocatesNothing(t *testing.T) {
	r := newThrottleRig(t.Context(), t, limited(false, oneASecond(throttle.ScopeUser, "alice")))
	ctx := t.Context()
	bob := throttle.Facts{User: "bob", AccessKey: "AKIABOB000000000", Address: netip.MustParseAddr("10.0.0.2"), Bucket: "site", Key: "a"}
	if allocs := testing.AllocsPerRun(100, func() { _, _ = r.t.Admit(ctx, bob, nil) }); allocs != 0 {
		t.Errorf("an unlimited admission allocates %v times", allocs)
	}
}

func BenchmarkThrottlerAdmitUnlimited(b *testing.B) {
	r := &throttleRig{store: &porttest.MemThrottleSettings{}, timers: porttest.NewTimers(testNow)}
	if _, err := r.store.PutThrottleSettings(b.Context(), limited(false, oneASecond(throttle.ScopeUser, "alice")), audit.Record{}); err != nil {
		b.Fatal(err)
	}
	r.t = app.NewThrottler(app.ThrottlerConfig{Settings: r.store, Timers: r.timers, Enforce: true})
	if err := r.t.Refresh(b.Context()); err != nil {
		b.Fatal(err)
	}
	ctx := b.Context()
	bob := throttle.Facts{User: "bob", AccessKey: "AKIABOB000000000", Address: netip.MustParseAddr("10.0.0.2"), Bucket: "site", Key: "a"}
	b.ReportAllocs()
	for b.Loop() {
		_, _ = r.t.Admit(ctx, bob, nil)
	}
}

func BenchmarkThrottlerAdmitFiveLimiters(b *testing.B) {
	r := &throttleRig{store: &porttest.MemThrottleSettings{}, timers: porttest.NewTimers(testNow)}
	s := limited(false)
	for _, d := range []*throttle.Limit{&s.Defaults.User, &s.Defaults.AccessKey, &s.Defaults.Address, &s.Defaults.Bucket} {
		*d = throttle.Limit{Rate: throttle.MaxRate, Burst: throttle.MaxBurst}
	}
	s.Entries = []throttle.Entry{{Scope: throttle.ScopeSubBucket, Key: "site/a", Limit: throttle.Limit{Rate: throttle.MaxRate, Burst: throttle.MaxBurst}}}
	if _, err := r.store.PutThrottleSettings(b.Context(), s, audit.Record{}); err != nil {
		b.Fatal(err)
	}
	r.t = app.NewThrottler(app.ThrottlerConfig{Settings: r.store, Timers: r.timers, Enforce: true})
	if err := r.t.Refresh(b.Context()); err != nil {
		b.Fatal(err)
	}
	ctx := b.Context()
	alice := throttle.Facts{User: "alice", AccessKey: "AKIAALICE0000000", Address: netip.MustParseAddr("10.0.0.1"), Bucket: "site", Key: "a/b.jpg"}
	b.ReportAllocs()
	for b.Loop() {
		r.timers.Advance(time.Millisecond)
		if _, err := r.t.Admit(ctx, alice, nil); err != nil {
			b.Fatal(err)
		}
	}
}

// TestFailedAuthenticationsNeverCrowdOutUsersAndKeys (review of BR.8,
// MAJOR 1): each scope has its own share of the node's limiters. Failed
// authentications from more addresses than the share of addresses fill
// that share and, past it, make no limiter and charge nothing, while two
// users and two access keys each keep a limiter, and a limit, of their own
// (Albie, 2026-12-24: "individually for user and api keys").
func TestFailedAuthenticationsNeverCrowdOutUsersAndKeys(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := limited(false)
	s.Defaults.Address = throttle.Limit{Rate: 1000, Burst: 1}
	s.Defaults.User = throttle.Limit{Rate: 1000, Burst: 1}
	s.Defaults.AccessKey = throttle.Limit{Rate: 1000, Burst: 1}
	// 20 limiters a scope.
	r := newThrottleRig(ctx, t, s, func(c *app.ThrottlerConfig) { c.MaxLimiters = 100 })
	for i := range 100 {
		r.t.ChargeFailedAuth(netip.AddrFrom4([4]byte{10, 0, byte(i / 256), byte(i)}))
	}
	if got := r.t.LocalStatus(false).Limiters; got != 20 {
		t.Fatalf("failed authentications made %d limiters, want the share of addresses: 20", got)
	}
	callers := []throttle.Facts{
		{User: "alice", Address: netip.MustParseAddr("192.0.2.1")},
		{User: "bob", Address: netip.MustParseAddr("192.0.2.2")},
		{User: "carol", AccessKey: "AKIACAROL0000001", Address: netip.MustParseAddr("192.0.2.3")},
		{User: "dave", AccessKey: "AKIADAVE00000001", Address: netip.MustParseAddr("192.0.2.4")},
	}
	for _, f := range callers {
		if err := r.t.Peek(f.Address); err != nil {
			t.Errorf("Peek of %s = %v: failed authentications past the share held it back", f.Address, err)
		}
		if _, err := r.t.Admit(ctx, f, nil); err != nil {
			t.Errorf("%s/%s, first request = %v: another caller's use held it back", f.User, f.AccessKey, err)
		}
	}
	for _, f := range callers {
		if refusal := refused(t, func() error { _, err := r.t.Admit(ctx, f, nil); return err }()); refusal.Scope != throttle.ScopeUser && refusal.Scope != throttle.ScopeAccessKey {
			t.Errorf("%s/%s, second request refused by scope %s", f.User, f.AccessKey, refusal.Scope)
		}
	}
	if status := r.t.LocalStatus(false); status.Limiters != 26 || !status.Overflow {
		t.Errorf("the status = %+v, want 20 limiters of addresses and 6 of users and keys", status)
	}
}

// TestAnAnonymousFloodNeverLocksOutNewcomers (second review of BR.8):
// anonymous requests from more addresses (IPv6 /64s) than the share of
// addresses fill that share, and past it share the address overflow - held
// to the address default, not to a ban entry made for one network. A
// newcomer that authenticates is held by its user's limit only: Peek lets
// it through before the signature and Admit after; another anonymous
// newcomer waits for the overflow.
func TestAnAnonymousFloodNeverLocksOutNewcomers(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	ban := throttle.Entry{Scope: throttle.ScopeAddress, Key: "203.0.113.0/24", Limit: throttle.Limit{Rate: 1, Burst: 1}}
	s := limited(false, ban, oneASecond(throttle.ScopeUser, "alice"))
	s.Defaults.Address = throttle.Limit{Rate: 1000, Burst: 1}
	r := newThrottleRig(ctx, t, s, func(c *app.ThrottlerConfig) { c.MaxLimiters = 100 })
	for i := range 21 {
		a := netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 0, byte(i), 15: 1})
		if _, err := r.t.Admit(ctx, throttle.Facts{User: throttle.AnonymousKey, Address: a}, nil); err != nil {
			t.Fatalf("anonymous %s = %v", a, err)
		}
	}
	if got := r.t.Applied().OverflowLimit(throttle.ScopeAddress); got.Interval != time.Second {
		t.Errorf("the address overflow is held to %+v, want the default of 1 a second, not the ban", got)
	}
	anonymous := throttle.Facts{User: throttle.AnonymousKey, Address: netip.MustParseAddr("2001:db8:ff::1")}
	if refusal := refused(t, func() error { _, err := r.t.Admit(ctx, anonymous, nil); return err }()); refusal.Scope != throttle.ScopeAddress || refusal.RetryAfter != time.Second {
		t.Errorf("an anonymous newcomer after the flood = %+v, want the address overflow, 1 s", refusal)
	}
	alice := throttle.Facts{User: "alice", Address: netip.MustParseAddr("198.51.100.7")}
	if err := r.t.Peek(alice.Address); err != nil {
		t.Errorf("Peek of a newcomer after the flood = %v", err)
	}
	if _, err := r.t.Admit(ctx, alice, nil); err != nil {
		t.Errorf("an authenticated newcomer after the flood = %v", err)
	}
	if refusal := refused(t, func() error { _, err := r.t.Admit(ctx, alice, nil); return err }()); refusal.Scope != throttle.ScopeUser {
		t.Errorf("alice's second request refused by scope %s, want her own user limit", refusal.Scope)
	}
}

// TestTheOverflowLimiterHasOneLimit (reviews of BR.8): the keys a scope's
// default limits share, past the scope's share, one overflow limiter held
// to that default, whichever comes first.
func TestTheOverflowLimiterHasOneLimit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := limited(false)
	s.Defaults.User = throttle.Limit{Rate: 500, Burst: 1}
	// One limiter of users, taken by u1.
	r := newThrottleRig(ctx, t, s, func(c *app.ThrottlerConfig) { c.MaxLimiters = 5 })
	for _, user := range []string{"u1", "u2"} {
		if _, err := r.t.Admit(ctx, throttle.Facts{User: user}, nil); err != nil {
			t.Fatalf("%s = %v", user, err)
		}
	}
	if refusal := refused(t, func() error { _, err := r.t.Admit(ctx, throttle.Facts{User: "u3"}, nil); return err }()); refusal.RetryAfter != 2*time.Second {
		t.Errorf("u3 after u2 through the overflow: retry after %v, want the default's 2 s", refusal.RetryAfter)
	}
	if status := r.t.LocalStatus(false); status.Limiters != 1 || status.OverflowRequests != 2 {
		t.Errorf("the status = %+v", status)
	}
}

// TestEntriesHoldPastEveryShare (third review of BR.8): once every scope
// keeps as many limiters as its share allows, a key an entry limits is
// still held to that entry - a user, an access key, a bucket and a
// sub-bucket keep a limiter of their own outside the share, and an address
// an entry matches, authenticated or anonymous, shares its entry's
// overflow limiter, held to the entry's limit, which Peek consults and a
// failed signature from the network is charged to. An administrator's
// entry can never be switched off by a flood.
func TestEntriesHoldPastEveryShare(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	slow := throttle.Limit{Rate: 1000, Burst: 1}
	s := limited(false,
		throttle.Entry{Scope: throttle.ScopeUser, Key: "slowuser", Limit: slow},
		throttle.Entry{Scope: throttle.ScopeAccessKey, Key: "AKIASLOW00000001", Limit: slow},
		throttle.Entry{Scope: throttle.ScopeBucket, Key: "slowbucket", Limit: slow},
		throttle.Entry{Scope: throttle.ScopeSubBucket, Key: "photos/a", Limit: slow},
		throttle.Entry{Scope: throttle.ScopeAddress, Key: "203.0.113.0/24", Limit: slow},
	)
	fast := throttle.Limit{Rate: 1_000_000, Burst: 1000}
	s.Defaults = throttle.Defaults{User: fast, AccessKey: fast, Address: fast, Bucket: fast}
	// Two limiters a scope, every share filled by keys the defaults limit.
	r := newThrottleRig(ctx, t, s, func(c *app.ThrottlerConfig) { c.MaxLimiters = 10 })
	for i := range 3 {
		f := throttle.Facts{
			User: fmt.Sprintf("filler%d", i), AccessKey: fmt.Sprintf("AKIAFILLER00000%d", i),
			Address: netip.AddrFrom4([4]byte{10, 0, 0, byte(i)}), Bucket: fmt.Sprintf("filler%d", i),
		}
		if _, err := r.t.Admit(ctx, f, nil); err != nil {
			t.Fatalf("filler %d = %v", i, err)
		}
	}
	if status := r.t.LocalStatus(false); status.Limiters != 8 || !status.Overflow {
		t.Fatalf("after the fillers the status = %+v, want every share of 2 full", status)
	}
	other := netip.MustParseAddr("192.0.2.50")
	for _, tt := range []struct {
		name  string
		facts func(n int) throttle.Facts
		scope throttle.Scope
	}{
		{"a user", func(int) throttle.Facts { return throttle.Facts{User: "slowuser", Address: other} }, throttle.ScopeUser},
		{"an access key", func(n int) throttle.Facts {
			return throttle.Facts{User: fmt.Sprintf("k%d", n), AccessKey: "AKIASLOW00000001", Address: other}
		}, throttle.ScopeAccessKey},
		{"a bucket", func(n int) throttle.Facts {
			return throttle.Facts{User: fmt.Sprintf("b%d", n), Address: other, Bucket: "slowbucket", Key: "x"}
		}, throttle.ScopeBucket},
		{"a sub-bucket", func(n int) throttle.Facts {
			return throttle.Facts{User: fmt.Sprintf("s%d", n), Address: other, Bucket: "photos", Key: "a/x.jpg"}
		}, throttle.ScopeSubBucket},
		{"an authenticated address", func(n int) throttle.Facts {
			return throttle.Facts{User: fmt.Sprintf("m%d", n), Address: netip.MustParseAddr(fmt.Sprintf("203.0.113.%d", 9+n))}
		}, throttle.ScopeAddress},
	} {
		if _, err := r.t.Admit(ctx, tt.facts(0), nil); err != nil {
			t.Errorf("%s, first request = %v", tt.name, err)
			continue
		}
		if refusal := refused(t, func() error { _, err := r.t.Admit(ctx, tt.facts(1), nil); return err }()); refusal.Scope != tt.scope {
			t.Errorf("%s, second request refused by scope %s, want its entry's %s", tt.name, refusal.Scope, tt.scope)
		}
	}
	// The entry's overflow holds anonymous requests and Peek as well.
	anonymous := throttle.Facts{User: throttle.AnonymousKey, Address: netip.MustParseAddr("203.0.113.77")}
	if refusal := refused(t, func() error { _, err := r.t.Admit(ctx, anonymous, nil); return err }()); refusal.Scope != throttle.ScopeAddress {
		t.Errorf("an anonymous request from the entry's network refused by %s", refusal.Scope)
	}
	if refusal := refused(t, r.t.Peek(netip.MustParseAddr("203.0.113.78"))); refusal.Scope != throttle.ScopeAddress {
		t.Errorf("Peek of an address of the entry's network = %+v", refusal)
	}
	if err := r.t.Peek(netip.MustParseAddr("198.51.100.1")); err != nil {
		t.Errorf("Peek of an address the default limits = %v", err)
	}
	// A failed signature from the entry's network, past the share, is
	// charged to the entry's overflow (fourth review): the next address of
	// the network is held back before its signature is computed. One from
	// an address the default limits is charged to nothing.
	r.timers.Advance(2 * time.Second)
	if err := r.t.Peek(netip.MustParseAddr("203.0.113.91")); err != nil {
		t.Fatalf("Peek of the entry's network once its overflow refilled = %v", err)
	}
	r.t.ChargeFailedAuth(netip.MustParseAddr("203.0.113.90"))
	if refusal := refused(t, r.t.Peek(netip.MustParseAddr("203.0.113.91"))); refusal.Scope != throttle.ScopeAddress {
		t.Errorf("Peek after a failed signature from the entry's network = %+v", refusal)
	}
	r.t.ChargeFailedAuth(netip.MustParseAddr("198.51.100.2"))
	if err := r.t.Peek(netip.MustParseAddr("198.51.100.3")); err != nil {
		t.Errorf("Peek after a failed signature from an address the default limits = %v", err)
	}
	// The limiters of entries are kept outside the shares; an idle one is
	// forgotten like any other.
	if status := r.t.LocalStatus(false); status.Limiters != 12 {
		t.Errorf("the status = %+v, want 8 shared limiters and 4 of entries", status)
	}
	r.timers.Advance(time.Minute)
	r.t.Evict(r.timers.Now())
	if status := r.t.LocalStatus(false); status.Limiters != 0 || status.Overflow {
		t.Errorf("after a sweep once idle the status = %+v", status)
	}
}

// TestAnOwnAddressLimiterHoldsPastTheShare (third review of BR.8): an
// authenticated client whose address kept a limiter of its own when the
// share of addresses filled is still held to it - only an address without
// one skips the address scope.
func TestAnOwnAddressLimiterHoldsPastTheShare(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := limited(false)
	s.Defaults.Address = throttle.Limit{Rate: 1000, Burst: 1}
	r := newThrottleRig(ctx, t, s, func(c *app.ThrottlerConfig) { c.MaxLimiters = 10 })
	alice := throttle.Facts{User: "alice", Address: netip.MustParseAddr("198.51.100.7")}
	if _, err := r.t.Admit(ctx, alice, nil); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		a := netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 0, byte(i), 15: 1})
		_, _ = r.t.Admit(ctx, throttle.Facts{User: throttle.AnonymousKey, Address: a}, nil)
	}
	if refusal := refused(t, func() error { _, err := r.t.Admit(ctx, alice, nil); return err }()); refusal.Scope != throttle.ScopeAddress || refusal.RetryAfter != time.Second {
		t.Errorf("alice past the share = %+v, want her own address limiter, 1 s", refusal)
	}
	if refusal := refused(t, r.t.Peek(alice.Address)); refusal.Scope != throttle.ScopeAddress {
		t.Errorf("Peek of alice's address = %+v", refusal)
	}
}

// TestThrottlerKeepsTheGatewaysWhenTheViewFails (review of BR.8, minor a):
// a topology that cannot be read leaves the number of gateways in force -
// a passing failure must not multiply every divided limit - and only a
// node that never compiled takes it as 1. An explanation is refused rather
// than given by a guessed number.
func TestThrottlerKeepsTheGatewaysWhenTheViewFails(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := limited(false, oneASecond(throttle.ScopeUser, "alice"))
	var logs bytes.Buffer
	r := newThrottleRig(ctx, t, s, func(c *app.ThrottlerConfig) { c.Logger = slog.New(slog.NewJSONHandler(&logs, nil)) })
	r.nodes.nodes = gateways(2).nodes
	if err := r.t.Refresh(ctx); err != nil || r.t.Applied().Gateways() != 2 {
		t.Fatalf("with two gateways: %v, G %d", err, r.t.Applied().Gateways())
	}
	r.nodes.err = fmt.Errorf("raft: node 10.1.2.3 secret-ish detail: %w", domain.ErrUnavailable)
	s.Revision = 1
	if _, err := r.store.PutThrottleSettings(ctx, s, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := r.t.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := r.t.Applied(); got.Revision() != 2 || got.Gateways() != 2 {
		t.Errorf("a refresh while the view fails compiled revision %d with G %d, want revision 2 with G 2", got.Revision(), got.Gateways())
	}
	r.nodes.err = nil
	for range 2 {
		if err := r.t.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// Once when the view starts failing, once when it is read again - not
	// every refresh - and by kind, without the error's text.
	if warns, back := strings.Count(logs.String(), `"level":"WARN","msg":"throttle cannot read the topology`), strings.Count(logs.String(), "throttle reads the topology again"); warns != 1 || back != 1 {
		t.Errorf("%d warnings and %d recoveries logged, want 1 and 1:\n%s", warns, back, logs.String())
	}
	if !strings.Contains(logs.String(), `"error_kind":"unavailable"`) || strings.Contains(logs.String(), "10.1.2.3") {
		t.Errorf("the warning does not say the kind alone:\n%s", logs.String())
	}

	s.Revision = 0
	fresh := newThrottleRig(ctx, t, s, func(c *app.ThrottlerConfig) { c.Cluster = &nodeList{err: domain.ErrUnavailable} })
	if got := fresh.t.Applied(); got == nil || got.Gateways() != 1 {
		t.Errorf("a first compile while the view fails = %+v, want G 1", got)
	}

	f := newThrottleFixture(t)
	f.nodes.err = domain.ErrUnavailable
	if _, err := f.settings.Explain(ctx, throttleAdmin, throttle.Facts{User: "alice"}); !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("Explain while the view fails = %v, want ErrUnavailable", err)
	}
}
