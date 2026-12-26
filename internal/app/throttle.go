package app

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/throttle"
	"github.com/albievan/cactusfs/internal/ports"
)

// The bounds of a node's throttle (ADR-0059 items 17, 38 and 39).
const (
	// ThrottleRefreshEvery is how often a node reads the settings and the
	// number of gateways, and compiles them when either changed.
	ThrottleRefreshEvery = time.Second
	// ThrottleEvictEvery is how often idle limiters are forgotten.
	ThrottleEvictEvery = 30 * time.Second
	// MaxThrottleLimiters is how many limiters a node keeps at most. Each
	// scope has its own share of them (throttleScopes): addresses that
	// fail to authenticate can never crowd the limiters of users and keys
	// out. Beyond its share, the keys of a scope without a limiter share
	// that scope's overflow limiter, held to that scope's default.
	MaxThrottleLimiters = 200_000
	// throttleScopes is how many scopes share MaxLimiters.
	throttleScopes = int(throttle.ScopeSubBucket-throttle.ScopeUser) + 1
	// throttleStripes is how many locks the limiters are spread over.
	throttleStripes = 64
	// throttleNodeTimeout bounds how long a node is waited for when the
	// status of every node is gathered.
	throttleNodeTimeout = 3 * time.Second
	// throttleWaitWindow is how far back the waits a status reports go.
	throttleWaitWindow = 5 * time.Minute
	// throttleWaitSamples bounds how many waits are kept for it.
	throttleWaitSamples = 4096
	// throttleStoppingRetry is what a request refused because the node
	// stops is told to wait.
	throttleStoppingRetry = time.Second
	// throttleResolvedOnStack is how many applied limits an admission
	// holds without allocating.
	throttleResolvedOnStack = 8
)

// overflowKey is the key of a scope's overflow limiter: no key of any
// scope is empty, so it names no real key. entryOverflowPrefix begins the
// key of an address entry's overflow limiter, followed by the entry's
// key: no address key begins with a NUL byte.
const (
	overflowKey         = ""
	entryOverflowPrefix = "\x00"
)

// isOverflow reports whether a limiter key names an overflow limiter, of
// a scope or of an address entry.
func isOverflow(key string) bool {
	return key == overflowKey || strings.HasPrefix(key, entryOverflowPrefix)
}

// route is where an admission takes a limit's limiter from.
type route uint8

const (
	// routeShared: the key's own limiter, counted in its scope's share.
	routeShared route = iota
	// routeEntry: the key's own limiter outside the share - a key an exact
	// entry limits (user, access key, bucket, sub-bucket), one per entry
	// at most, so MaxEntries bounds them.
	routeEntry
	// routeScopeOverflow: past the share, the scope's overflow limiter,
	// for a key its default limits.
	routeScopeOverflow
	// routeEntryOverflow: past the share of addresses, the overflow
	// limiter of the address entry that matched, held to its limit.
	routeEntryOverflow
	// routeSkip: past the share of addresses, an authenticated request
	// from an address its default limits and without a limiter of its own
	// is held by its user's and key's limits only.
	routeSkip
)

// ThrottlerConfig is what a Throttler is made of.
type ThrottlerConfig struct {
	// Settings is where the document is read from: this node's own copy.
	Settings ports.ThrottleSettingsStore
	// Cluster says how many gateways the deployment has (mode divided);
	// nil is one, a standalone node.
	Cluster ports.ClusterView
	// Timers is the clock admissions are decided on and waits wait on.
	Timers ports.Timers
	// Enforce is false on a node started with --throttle-enforce=false
	// (break glass): it decides nothing and lets every request through.
	Enforce bool
	// NodeID is this node's ID, for its status.
	NodeID string
	// Peers and Authz serve the status of every node; without Peers only
	// this node's is gathered.
	Peers ports.ThrottlePeers
	Authz ports.Authorizer
	// Logger, when set, says when the settings applied change.
	Logger *slog.Logger
	// MaxLimiters bounds the limiters kept, each scope at most its share
	// (MaxLimiters / 5, at least 1); 0 is MaxThrottleLimiters.
	MaxLimiters int
}

// limiterKey is a limiter's identity: its scope and its key. A key is unique
// only within its scope - a user may be named like an access key ID - so a
// limiter is never found by its key alone.
type limiterKey struct {
	scope throttle.Scope
	key   string
}

// limiterSlot is a limiter and what the status says of it.
type limiterSlot struct {
	limiter *throttle.Limiter
	// requests counts the admissions decided on it since the last sweep.
	requests int64
	// shared says it is counted in its scope's share.
	shared bool
}

// throttleStripe is one lock and the limiters under it.
type throttleStripe struct {
	mu       sync.Mutex
	limiters map[limiterKey]*limiterSlot
}

// waitSample is one granted wait.
type waitSample struct {
	at   time.Time
	wait time.Duration
}

// Throttler admits requests by the deployment's throttling settings
// (ADR-0059): every limit of the request's user, access key, address,
// bucket and sub-buckets at once, waiting in their queues when every limit
// that holds a request back allows it. It is the inbound adapters' single
// point of admission; it refuses or delays and never authorizes. It is safe
// for concurrent use.
type Throttler struct {
	cfg      ThrottlerConfig
	seed     maphash.Seed
	compiled atomic.Pointer[throttle.Compiled]
	stripes  [throttleStripes]throttleStripe
	// limiters counts the limiters kept, overflow limiters aside, and
	// scopeLimiters those of each scope.
	limiters      atomic.Int64
	scopeLimiters [throttle.ScopeSubBucket + 1]atomic.Int64
	queued        atomic.Int64
	byScope       [throttle.ScopeNode + 1]atomic.Int64
	counters      struct {
		admitted, afterWait, queueOff, wait, full, cancelled, overflow atomic.Int64
	}
	waitsMu sync.Mutex
	waits   []waitSample
	// stop ends every wait when the node stops.
	stop     context.Context
	stopNow  context.CancelFunc
	stopping atomic.Bool
	// refreshMu serialises refreshes; viewFailed, under it, says the last
	// refresh could not read the topology.
	refreshMu  sync.Mutex
	viewFailed bool
}

// NewThrottler returns a Throttler that admits everything until its first
// Refresh.
func NewThrottler(cfg ThrottlerConfig) *Throttler {
	if cfg.MaxLimiters <= 0 {
		cfg.MaxLimiters = MaxThrottleLimiters
	}
	t := &Throttler{cfg: cfg, seed: maphash.MakeSeed()}
	t.stop, t.stopNow = context.WithCancel(context.Background())
	for i := range t.stripes {
		t.stripes[i].limiters = map[limiterKey]*limiterSlot{}
	}
	return t
}

// Enforcing reports whether the node enforces throttling at all.
func (t *Throttler) Enforcing() bool { return t.cfg.Enforce }

// Applied returns the compiled settings the node applies, or nil before
// the first Refresh.
func (t *Throttler) Applied() *throttle.Compiled { return t.compiled.Load() }

// GatewayCount returns how many nodes of the deployment serve the APIs, as
// this node's copy of the state records them: at least 1, and 1 without a
// view (a node on its own). The error is the view's, when it could not be
// read; the count is then 1.
func GatewayCount(ctx context.Context, view ports.ClusterView) (int, error) {
	if view == nil {
		return 1, nil
	}
	nodes, err := view.Nodes(ctx)
	if err != nil {
		return 1, fmt.Errorf("throttle.GatewayCount: %w", err)
	}
	n := 0
	for _, node := range nodes {
		if node.Roles.Has(cluster.RoleGateway) {
			n++
		}
	}
	return max(n, 1), nil
}

// Refresh reads the settings and the number of gateways and compiles them
// when the revision or the number changed. A document that cannot be read
// or compiled leaves the one applied in force.
func (t *Throttler) Refresh(ctx context.Context) error {
	t.refreshMu.Lock()
	defer t.refreshMu.Unlock()
	settings, err := t.cfg.Settings.LocalThrottleSettings(ctx)
	if err != nil {
		return fmt.Errorf("throttle.Refresh: %w", err)
	}
	gateways, err := GatewayCount(ctx, t.cfg.Cluster)
	t.viewFailing(ctx, err)
	current := t.compiled.Load()
	if err != nil && current != nil {
		// The topology could not be read: the number of gateways in force
		// stays, so that a passing failure never multiplies every divided
		// limit by G. Only before the first compile is it taken as 1.
		gateways = current.Gateways()
	}
	if current != nil && current.Revision() == settings.Revision && current.Gateways() == gateways {
		return nil
	}
	compiled, err := throttle.Compile(settings, gateways)
	if err != nil {
		return fmt.Errorf("throttle.Refresh: %w", err)
	}
	t.compiled.Store(compiled)
	if t.cfg.Logger != nil {
		t.cfg.Logger.InfoContext(ctx, "throttling settings applied",
			slog.Uint64("revision", settings.Revision), slog.Bool("enabled", settings.Enabled), slog.Int("gateways", gateways), slog.Bool("enforcing", t.cfg.Enforce))
	}
	return nil
}

// viewFailing logs when the topology starts or stops failing to be read -
// on a change of state, not on every refresh. The caller holds refreshMu.
func (t *Throttler) viewFailing(ctx context.Context, err error) {
	failing := err != nil
	if failing == t.viewFailed {
		return
	}
	t.viewFailed = failing
	if t.cfg.Logger == nil {
		return
	}
	if failing {
		t.cfg.Logger.WarnContext(ctx, "throttle cannot read the topology; the number of gateways in force stays",
			slog.String("error_kind", errorKind(err)))
		return
	}
	t.cfg.Logger.InfoContext(ctx, "throttle reads the topology again")
}

// Run refreshes the settings every ThrottleRefreshEvery and forgets idle
// limiters every ThrottleEvictEvery, until ctx ends or the node stops.
func (t *Throttler) Run(ctx context.Context) {
	clock := t.cfg.Timers
	nextEvict := clock.Now().Add(ThrottleEvictEvery)
	for {
		if err := clock.Wait(ctx, clock.Now().Add(ThrottleRefreshEvery)); err != nil || t.stopping.Load() {
			return
		}
		if err := t.Refresh(ctx); err != nil && t.cfg.Logger != nil && ctx.Err() == nil {
			t.cfg.Logger.WarnContext(ctx, "the throttling settings could not be refreshed", slog.String("reason", errorKind(err)))
		}
		if now := clock.Now(); !now.Before(nextEvict) {
			t.Evict(now)
			nextEvict = now.Add(ThrottleEvictEvery)
		}
	}
}

// Evict forgets every limiter that is as a new one would be at now, and
// starts a new window of the busiest keys.
func (t *Throttler) Evict(now time.Time) {
	for i := range t.stripes {
		s := &t.stripes[i]
		s.mu.Lock()
		for key, slot := range s.limiters {
			if slot.limiter.Idle(now) {
				delete(s.limiters, key)
				if !isOverflow(key.key) {
					t.limiters.Add(-1)
				}
				if slot.shared {
					t.scopeLimiters[key.scope].Add(-1)
				}
				continue
			}
			slot.requests = 0
		}
		s.mu.Unlock()
	}
}

// ThrottleFacts returns what a request of a principal from an address is
// limited by: its user - RootKey for root, AnonymousKey for no one - and
// the access key it was signed with. The caller adds the bucket and the key.
func ThrottleFacts(p iam.Principal, addr netip.Addr) throttle.Facts {
	f := throttle.Facts{Address: addr, AccessKey: p.AccessKeyID}
	switch {
	case p.Root:
		f.User = throttle.RootKey
	case p.User != "":
		f.User = p.User
	default:
		f.User = throttle.AnonymousKey
	}
	return f
}

// ThrottleRequestFacts returns what a request is limited by: the facts of
// ThrottleFacts and, for a request someone authenticated, the bucket, the
// key and the prefix of a listing it names. An anonymous request is limited
// by AnonymousKey and its address only: charged to a bucket's or a
// sub-bucket's limits before it is authorized, unsigned requests from
// anyone could use up a private bucket's limit, and fill its queues, for
// its owners (review of BR.10, ADR-0059 question 173).
func ThrottleRequestFacts(p iam.Principal, addr netip.Addr, bucketName, key, listPrefix string) throttle.Facts {
	f := ThrottleFacts(p, addr)
	if f.User == throttle.AnonymousKey {
		return f
	}
	f.Bucket, f.Key, f.ListPrefix = bucketName, key, listPrefix
	return f
}

// stripeOf returns the index of the stripe of a limiter.
func (t *Throttler) stripeOf(k limiterKey) int {
	var h maphash.Hash
	h.SetSeed(t.seed)
	_ = h.WriteByte(byte(k.scope))
	_, _ = h.WriteString(k.key)
	return int(h.Sum64() % throttleStripes)
}

// locked holds the stripes of one admission, in ascending order.
type locked struct {
	n       int
	stripes [throttleResolvedOnStack]int
	more    []int
}

func (l *locked) add(i int) {
	if l.n < len(l.stripes) {
		if !slices.Contains(l.stripes[:l.n], i) {
			l.stripes[l.n] = i
			l.n++
		}
		return
	}
	if !slices.Contains(l.stripes[:], i) && !slices.Contains(l.more, i) {
		l.more = append(l.more, i)
	}
}

func (l *locked) all() []int {
	out := append(l.stripes[:l.n:l.n], l.more...)
	slices.Sort(out)
	return out
}

func (t *Throttler) lock(stripes []int) {
	for _, i := range stripes {
		t.stripes[i].mu.Lock()
	}
}

func (t *Throttler) unlock(stripes []int) {
	for i := len(stripes) - 1; i >= 0; i-- {
		t.stripes[stripes[i]].mu.Unlock()
	}
}

// scopeCap is how many limiters one scope may keep.
func (t *Throttler) scopeCap() int64 {
	return int64(max(1, t.cfg.MaxLimiters/throttleScopes))
}

// atCap reports whether a scope keeps as many limiters as it may.
func (t *Throttler) atCap(scope throttle.Scope) bool {
	if scope < throttle.ScopeUser || scope > throttle.ScopeSubBucket {
		return false
	}
	return t.scopeLimiters[scope].Load() >= t.scopeCap()
}

// anyAtCap reports whether some scope keeps as many limiters as it may.
func (t *Throttler) anyAtCap() bool {
	for scope := throttle.ScopeUser; scope <= throttle.ScopeSubBucket; scope++ {
		if t.atCap(scope) {
			return true
		}
	}
	return false
}

// overflowSlot returns an overflow limiter - a scope's (key overflowKey)
// or an address entry's - made when it is not there, held to its limit:
// the scope's overflow limit or the entry's, the same for every key that
// reaches it, so that no key's own limit rescales it. The caller holds its
// stripe.
func (t *Throttler) overflowSlot(over limiterKey, limit throttle.Effective, now time.Time) *limiterSlot {
	home := &t.stripes[t.stripeOf(over)]
	slot, ok := home.limiters[over]
	if !ok {
		slot = &limiterSlot{limiter: throttle.NewLimiter(limit.Interval, limit.Burst)}
		home.limiters[over] = slot
	}
	slot.limiter.Set(now, limit.Interval, limit.Burst)
	return slot
}

// routeOf says where a limit takes its limiter from, by its scope's share
// and whether an entry set it; routeSkip and the overflows apply only to a
// key without a limiter of its own, which the caller checks under its
// stripe.
func (t *Throttler) routeOf(a throttle.Applied, anonymous bool) route {
	switch {
	case a.Entry != "" && a.Scope != throttle.ScopeAddress:
		return routeEntry
	case !t.atCap(a.Scope):
		return routeShared
	case a.Entry != "":
		return routeEntryOverflow
	case a.Scope == throttle.ScopeAddress && !anonymous:
		return routeSkip
	}
	return routeScopeOverflow
}

// overflowOf returns the key of the overflow limiter of a route, and
// false for a route without one.
func overflowOf(a throttle.Applied, r route) (limiterKey, bool) {
	switch r {
	case routeScopeOverflow:
		return limiterKey{scope: a.Scope, key: overflowKey}, true
	case routeEntryOverflow:
		return limiterKey{scope: a.Scope, key: entryOverflowPrefix + a.Entry}, true
	}
	return limiterKey{}, false
}

// slot returns the limiter of a key and the limit it is held to: the
// key's own, made when it is not there - or, for a key without one past
// its scope's share, the overflow limiter of its route: the scope's, held
// to the scope's overflow limit, or its address entry's, held to the
// entry's limit. It returns nil for routeSkip when the key has no limiter
// of its own. The caller holds the key's stripe and the overflow
// limiter's. Admissions that began before the scope reached its share may
// still make limiters: the share is exceeded by at most the admissions in
// flight.
func (t *Throttler) slot(stripe int, k limiterKey, a throttle.Applied, compiled *throttle.Compiled, now time.Time, r route) (*limiterSlot, throttle.Applied) {
	s := &t.stripes[stripe]
	if slot, ok := s.limiters[k]; ok {
		slot.limiter.Set(now, a.Limit.Interval, a.Limit.Burst)
		return slot, a
	}
	switch r {
	case routeSkip:
		return nil, a
	case routeScopeOverflow, routeEntryOverflow:
		t.counters.overflow.Add(1)
		if r == routeScopeOverflow {
			if limit := compiled.OverflowLimit(k.scope); limit.Interval > 0 {
				a.Limit = limit
			}
		}
		over, _ := overflowOf(a, r)
		return t.overflowSlot(over, a.Limit, now), a
	}
	slot := &limiterSlot{limiter: throttle.NewLimiter(a.Limit.Interval, a.Limit.Burst), shared: r == routeShared}
	s.limiters[k] = slot
	t.limiters.Add(1)
	if slot.shared {
		t.scopeLimiters[k.scope].Add(1)
	}
	return slot, a
}

// Admit admits a request with the facts it is limited by: at once, after
// a wait in the queues of the limits that held it back, or not at all. It
// returns how long the request waited. onWait, when not nil, is told how
// long a request is to wait before it waits: the admin adapter moves the
// deadlines of its connection by as much, so that a granted wait never
// times the connection out. A refusal is a
// *throttle.RefusedError, which wraps domain.ErrThrottled - and
// domain.ErrShuttingDown when the node stopped during the wait; a request
// whose ctx ended during its wait returns ctx's error, and its place in the
// queues is given back. A request no limit applies to takes no lock and
// allocates nothing.
func (t *Throttler) Admit(ctx context.Context, f throttle.Facts, onWait func(wait time.Duration)) (time.Duration, error) {
	compiled := t.compiled.Load()
	if !t.cfg.Enforce || compiled == nil || !compiled.Enabled() {
		return 0, nil
	}
	// Appended to nothing: a request no limit applies to allocates nothing
	// and zeroes no buffer; one that is limited allocates its list.
	applied := compiled.AppendResolved(nil, f)
	if len(applied) == 0 {
		return 0, nil
	}
	return t.admit(ctx, compiled, applied, f.User == throttle.AnonymousKey, onWait)
}

// admit decides a request against the limits that apply to it. anonymous
// says nobody authenticated it.
func (t *Throttler) admit(ctx context.Context, compiled *throttle.Compiled, applied []throttle.Applied, anonymous bool, onWait func(time.Duration)) (time.Duration, error) {
	keys := make([]limiterKey, len(applied))
	stripeOf := make([]int, len(applied))
	var hold locked
	for i, a := range applied {
		keys[i] = limiterKey{scope: a.Scope, key: a.Key}
		stripeOf[i] = t.stripeOf(keys[i])
		hold.add(stripeOf[i])
	}
	// Once a scope keeps as many limiters as it may, a key of it without
	// one takes an overflow limiter, whose stripe is held too.
	routes := make([]route, len(applied))
	for i, a := range applied {
		routes[i] = t.routeOf(a, anonymous)
		if over, ok := overflowOf(a, routes[i]); ok {
			hold.add(t.stripeOf(over))
		}
	}
	stripes := hold.all()
	now := t.cfg.Timers.Now()
	t.lock(stripes)
	held := make([]throttle.Held, 0, len(applied))
	slots := make([]*limiterSlot, 0, len(applied))
	for i, a := range applied {
		slot, limited := t.slot(stripeOf[i], keys[i], a, compiled, now, routes[i])
		if slot == nil {
			// Past the share of addresses, an authenticated request from
			// an address its default limits, without a limiter of its own,
			// is held by its user's and key's limits only: anonymous
			// floods fill that share and use the address overflow, and
			// must never hold back a newcomer with the right credentials.
			// An address an entry limits is held to it whatever happens.
			continue
		}
		if slices.Contains(slots, slot) {
			// Two keys share one overflow limiter: it is passed once.
			continue
		}
		slot.requests++
		slots = append(slots, slot)
		held = append(held, throttle.HeldOf(limited, slot.limiter))
	}
	decision := throttle.Admit(now, held, throttle.Rules{NodeQueued: int(t.queued.Load()), NodeCapacity: compiled.NodeCapacity()})
	if decision.Verdict == throttle.VerdictWait {
		// The node's capacity is taken here, exactly: two admissions under
		// other locks cannot both take its last place.
		if t.queued.Add(1) > int64(compiled.NodeCapacity()) || t.stopping.Load() {
			t.queued.Add(-1)
			decision.Ticket.Cancel(now)
			stopping := t.stopping.Load()
			decision = throttle.Decision{Verdict: throttle.VerdictRefuse, Scope: throttle.ScopeNode, Reason: throttle.ReasonFull, RetryAfter: decision.Until.Sub(now)}
			if stopping {
				t.unlock(stripes)
				return 0, &throttle.RefusedError{Scope: throttle.ScopeNode, RetryAfter: throttleStoppingRetry, Stopping: true}
			}
		}
	}
	t.unlock(stripes)
	switch decision.Verdict {
	case throttle.VerdictAdmit:
		t.counters.admitted.Add(1)
		return 0, nil
	case throttle.VerdictRefuse:
		t.countRefusal(decision.Reason)
		return 0, &throttle.RefusedError{Scope: decision.Scope, Reason: decision.Reason, RetryAfter: decision.RetryAfter}
	}
	if onWait != nil {
		onWait(decision.Until.Sub(now))
	}
	return t.wait(ctx, stripes, now, decision)
}

// countRefusal counts a refusal by its reason.
func (t *Throttler) countRefusal(reason throttle.Reason) {
	switch reason {
	case throttle.ReasonQueueOff:
		t.counters.queueOff.Add(1)
	case throttle.ReasonWait:
		t.counters.wait.Add(1)
	default:
		t.counters.full.Add(1)
	}
}

// wait waits for a request's start, which takes it out of the queues; a
// request whose ctx ends, or whose node stops, first gives its place back.
func (t *Throttler) wait(ctx context.Context, stripes []int, arrived time.Time, decision throttle.Decision) (time.Duration, error) {
	t.byScope[decision.Scope].Add(1)
	defer t.byScope[decision.Scope].Add(-1)
	defer t.queued.Add(-1)
	// The wait ends with the request, or when the node stops.
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func(stopped <-chan struct{}) {
		select {
		case <-stopped:
			cancel()
		case <-waitCtx.Done():
		}
	}(t.stop.Done())
	err := t.cfg.Timers.Wait(waitCtx, decision.Until)
	t.lock(stripes)
	if err == nil {
		decision.Ticket.Start()
		t.unlock(stripes)
		t.counters.afterWait.Add(1)
		waited := decision.Until.Sub(arrived)
		t.recordWait(arrived, waited)
		return waited, nil
	}
	decision.Ticket.Cancel(t.cfg.Timers.Now())
	t.unlock(stripes)
	t.counters.cancelled.Add(1)
	if ctx.Err() == nil && t.stop.Err() != nil {
		return 0, &throttle.RefusedError{Scope: throttle.ScopeNode, RetryAfter: throttleStoppingRetry, Stopping: true}
	}
	return 0, fmt.Errorf("throttle.Admit: %w", err)
}

// recordWait keeps a granted wait for the status.
func (t *Throttler) recordWait(at time.Time, wait time.Duration) {
	t.waitsMu.Lock()
	defer t.waitsMu.Unlock()
	if len(t.waits) == throttleWaitSamples {
		t.waits = slices.Delete(t.waits, 0, 1)
	}
	t.waits = append(t.waits, waitSample{at: at, wait: wait})
}

// Peek reports, without taking anything, whether a request from addr would
// be refused by its address's own limiter alone: what the S3 adapter asks
// before it computes a signature (ADR-0059 item 21). It returns the
// refusal, or nil - nil for an address its default limits without a
// limiter of its own; an address an entry limits is checked, past the
// share of addresses, against its entry's overflow limiter.
func (t *Throttler) Peek(addr netip.Addr) error {
	compiled := t.compiled.Load()
	if !t.cfg.Enforce || compiled == nil || !compiled.Enabled() || !addr.IsValid() {
		return nil
	}
	var buf [1]throttle.Applied
	applied := compiled.AppendResolved(buf[:0], throttle.Facts{Address: addr})
	if len(applied) == 0 {
		return nil
	}
	a := applied[0]
	k := limiterKey{scope: a.Scope, key: a.Key}
	s := &t.stripes[t.stripeOf(k)]
	now := t.cfg.Timers.Now()
	s.mu.Lock()
	slot, ok := s.limiters[k]
	var wait time.Duration
	if ok {
		wait = slot.limiter.Earliest(now).Sub(now)
	}
	s.mu.Unlock()
	if !ok && a.Entry != "" && t.atCap(a.Scope) {
		// An address an entry limits, without a limiter of its own past
		// the share, is held to its entry's overflow limiter, as Admit
		// will hold it whether it authenticates or not.
		over := limiterKey{scope: a.Scope, key: entryOverflowPrefix + a.Entry}
		home := &t.stripes[t.stripeOf(over)]
		home.mu.Lock()
		if slot, found := home.limiters[over]; found {
			wait = slot.limiter.Earliest(now).Sub(now)
		}
		home.mu.Unlock()
	}
	// An address its default limits, without a limiter of its own, is let
	// through: whether it shares the address overflow depends on whether
	// it authenticates, which Admit decides.
	switch {
	case wait <= 0:
		return nil
	case !a.Limit.Queue:
		return &throttle.RefusedError{Scope: a.Scope, Reason: throttle.ReasonQueueOff, RetryAfter: wait}
	case wait > a.Limit.MaxWait:
		return &throttle.RefusedError{Scope: a.Scope, Reason: throttle.ReasonWait, RetryAfter: wait}
	}
	return nil
}

// ChargeFailedAuth takes one request from the limit of the address of a
// request that failed authentication (ADR-0059 item 21), when the limit
// would let one through now; a limit that holds requests back already is
// left as it is, and the next request from the address is refused by Peek.
// Once addresses keep as many limiters as they may, an address without one
// is charged to its entry's overflow limiter when an entry matches it, and
// not at all when its default limits it.
func (t *Throttler) ChargeFailedAuth(addr netip.Addr) {
	compiled := t.compiled.Load()
	if !t.cfg.Enforce || compiled == nil || !compiled.Enabled() || !addr.IsValid() {
		return
	}
	var buf [1]throttle.Applied
	applied := compiled.AppendResolved(buf[:0], throttle.Facts{Address: addr})
	if len(applied) == 0 {
		return
	}
	a := applied[0]
	k := limiterKey{scope: a.Scope, key: a.Key}
	stripe := t.stripeOf(k)
	var hold locked
	hold.add(stripe)
	// An address an entry matches shares, past the share of addresses, its
	// entry's overflow limiter: its stripe is held too, in order.
	var entryOver limiterKey
	held := a.Entry != "" && t.atCap(a.Scope)
	if held {
		entryOver = limiterKey{scope: a.Scope, key: entryOverflowPrefix + a.Entry}
		hold.add(t.stripeOf(entryOver))
	}
	stripes := hold.all()
	now := t.cfg.Timers.Now()
	t.lock(stripes)
	defer t.unlock(stripes)
	slot, ok := t.stripes[stripe].limiters[k]
	switch {
	case ok:
		slot.limiter.Set(now, a.Limit.Interval, a.Limit.Burst)
	case t.atCap(a.Scope) && held:
		// Past the share, a failed authentication from an entry's network
		// is charged to the entry's overflow, held to the entry's limit:
		// it holds back only that network, as the entry does.
		slot = t.overflowSlot(entryOver, a.Limit, now)
	case t.atCap(a.Scope):
		// Past the share of addresses, a failed authentication from an
		// address the default limits makes no limiter and charges nothing:
		// charged to the overflow limiter that every such address shares,
		// failures from many addresses would hold back every new address
		// that has the right credentials.
		return
	default:
		slot, _ = t.slot(stripe, k, a, compiled, now, routeShared)
	}
	if !slot.limiter.Earliest(now).After(now) {
		slot.limiter.Reserve(now)
		slot.requests++
	}
}

// Close ends every wait at once with a refusal that says the node stops
// (503, Retry-After 1, on both APIs); a request that would wait from now on
// is refused so too. Requests admitted are not touched. It is called before
// the listeners drain.
func (t *Throttler) Close() {
	t.stopping.Store(true)
	t.stopNow()
}

// Queued is how many requests wait on the node now.
func (t *Throttler) Queued() int { return int(t.queued.Load()) }

// LocalStatus returns how throttling stands on this node, with the busiest
// keys of each scope when top is set.
func (t *Throttler) LocalStatus(top bool) throttle.NodeStatus {
	status := throttle.NodeStatus{
		Node: t.cfg.NodeID, Enforcing: t.cfg.Enforce, Queued: int(t.queued.Load()), Capacity: throttle.DefaultNodeCapacity,
		QueuedByScope: map[throttle.Scope]int{},
		Counters: throttle.Counters{
			Admitted: t.counters.admitted.Load(), AdmittedAfterWait: t.counters.afterWait.Load(),
			RefusedQueueOff: t.counters.queueOff.Load(), RefusedWait: t.counters.wait.Load(),
			RefusedFull: t.counters.full.Load(), Cancelled: t.counters.cancelled.Load(),
		},
		Limiters: int(t.limiters.Load()), Overflow: t.anyAtCap(), OverflowRequests: t.counters.overflow.Load(),
	}
	if compiled := t.compiled.Load(); compiled != nil {
		status.Enabled, status.Revision, status.Gateways, status.Capacity = compiled.Enabled(), compiled.Revision(), compiled.Gateways(), compiled.NodeCapacity()
	}
	for s := throttle.ScopeUser; s <= throttle.ScopeNode; s++ {
		if n := t.byScope[s].Load(); n > 0 {
			status.QueuedByScope[s] = int(n)
		}
	}
	status.WaitP50, status.WaitP95, status.WaitMax = t.waitPercentiles(t.cfg.Timers.Now())
	if top {
		status.Top = t.topKeys()
	}
	return status
}

// waitPercentiles are the p50, p95 and largest wait granted in the last
// throttleWaitWindow.
func (t *Throttler) waitPercentiles(now time.Time) (p50, p95, most time.Duration) {
	t.waitsMu.Lock()
	recent := make([]time.Duration, 0, len(t.waits))
	for _, w := range t.waits {
		if now.Sub(w.at) <= throttleWaitWindow {
			recent = append(recent, w.wait)
		}
	}
	t.waitsMu.Unlock()
	if len(recent) == 0 {
		return 0, 0, 0
	}
	slices.Sort(recent)
	at := func(q int) time.Duration { return recent[(len(recent)-1)*q/100] }
	return at(50), at(95), recent[len(recent)-1]
}

// topKeys returns the throttle.TopKeysPerScope busiest keys of each scope
// since the last sweep, busiest first, the overflow limiters left out.
func (t *Throttler) topKeys() []throttle.TopKey {
	byScope := map[throttle.Scope][]throttle.TopKey{}
	for i := range t.stripes {
		s := &t.stripes[i]
		s.mu.Lock()
		for k, slot := range s.limiters {
			if isOverflow(k.key) || slot.requests == 0 && slot.limiter.Queued() == 0 {
				continue
			}
			byScope[k.scope] = append(byScope[k.scope], throttle.TopKey{Scope: k.scope, Key: k.key, Requests: slot.requests, Queued: slot.limiter.Queued()})
		}
		s.mu.Unlock()
	}
	out := []throttle.TopKey{}
	for scope := throttle.ScopeUser; scope <= throttle.ScopeSubBucket; scope++ {
		keys := byScope[scope]
		slices.SortFunc(keys, func(a, b throttle.TopKey) int {
			switch {
			case a.Requests != b.Requests:
				return int(b.Requests - a.Requests)
			case a.Queued != b.Queued:
				return b.Queued - a.Queued
			}
			return compareStrings(a.Key, b.Key)
		})
		out = append(out, keys[:min(len(keys), throttle.TopKeysPerScope)]...)
	}
	return out
}

func compareStrings(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// ThrottleStatus is how throttling stands on every node that answered.
type ThrottleStatus struct {
	// Nodes are the nodes that answered, this one first, then by ID.
	Nodes []throttle.NodeStatus
	// Unanswered are the nodes that did not answer in time.
	Unanswered []string
}

// Status returns how throttling stands on every node of the deployment
// (ADR-0059 item 31), asking the others at once and no node longer than a
// few seconds; a node that does not answer is named. The caller must hold
// admin:GetThrottleStatus on "throttling", asked first. The busiest keys
// (top) are users, access keys and addresses: personal data, told only to
// whoever holds the action.
func (t *Throttler) Status(ctx context.Context, p iam.Principal, top bool) (ThrottleStatus, error) {
	if t.cfg.Authz == nil {
		return ThrottleStatus{}, errors.New("throttle.Status: no authorizer")
	}
	if err := t.cfg.Authz.Authorize(ctx, iam.Request{Principal: p, Action: iam.ActionGetThrottleStatus, Resource: throttleResource()}); err != nil {
		return ThrottleStatus{}, fmt.Errorf("throttle.Status: %w", err)
	}
	out := ThrottleStatus{Nodes: []throttle.NodeStatus{t.LocalStatus(top)}, Unanswered: []string{}}
	if t.cfg.Peers == nil || t.cfg.Cluster == nil {
		return out, nil
	}
	nodes, err := t.cfg.Cluster.Nodes(ctx)
	if err != nil {
		if t.cfg.Logger != nil {
			t.cfg.Logger.WarnContext(ctx, "the nodes could not be listed for the throttling status", slog.String("reason", errorKind(err)))
		}
		return out, nil
	}
	var ids []string
	for _, n := range nodes {
		if n.ID != t.cfg.NodeID && n.Roles.Has(cluster.RoleGateway) {
			ids = append(ids, n.ID)
		}
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	answers := make([]*throttle.NodeStatus, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() {
			nodeCtx, cancel := context.WithTimeout(ctx, throttleNodeTimeout)
			defer cancel()
			status, err := t.cfg.Peers.NodeThrottleStatus(nodeCtx, id, top)
			if err != nil {
				if t.cfg.Logger != nil && ctx.Err() == nil {
					t.cfg.Logger.WarnContext(ctx, "a node did not report its throttling status", slog.String("node", id), slog.String("reason", errorKind(err)))
				}
				return
			}
			status.Node = id
			answers[i] = &status
		})
	}
	wg.Wait()
	for i, answer := range answers {
		if answer == nil {
			out.Unanswered = append(out.Unanswered, ids[i])
			continue
		}
		out.Nodes = append(out.Nodes, *answer)
	}
	return out, nil
}
