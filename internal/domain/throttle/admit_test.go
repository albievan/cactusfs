package throttle

import (
	"fmt"
	"math"
	"slices"
	"testing"
	"time"
)

func TestAdmit(t *testing.T) {
	type setup struct {
		scope    Scope
		interval time.Duration
		burst    int
		used     int // requests already reserved at t0
		queue    bool
		maxWait  time.Duration
		depth    int
		queued   int
	}
	tests := []struct {
		name       string
		limiters   []setup
		rules      Rules
		want       Verdict
		wantScope  Scope
		wantReason Reason
		wantWait   time.Duration
	}{
		{"nothing applies", nil, Rules{}, VerdictAdmit, 0, ReasonNone, 0},
		{"within burst", []setup{{ScopeUser, time.Second, 2, 1, false, 0, 0, 0}}, Rules{}, VerdictAdmit, 0, ReasonNone, 0},
		{"every limit must admit", []setup{
			{ScopeUser, time.Second, 5, 0, false, 0, 0, 0},
			{ScopeBucket, time.Second, 1, 1, false, 0, 0, 0},
		}, Rules{}, VerdictRefuse, ScopeBucket, ReasonQueueOff, time.Second},
		{"queued", []setup{
			{ScopeUser, time.Second, 1, 1, true, 5 * time.Second, 10, 0},
		}, Rules{NodeCapacity: 10}, VerdictWait, ScopeUser, ReasonNone, time.Second},
		{"one holding back does not queue", []setup{
			{ScopeUser, time.Second, 1, 1, true, 5 * time.Second, 10, 0},
			{ScopeAccessKey, time.Second, 1, 1, false, 5 * time.Second, 10, 0},
		}, Rules{NodeCapacity: 10}, VerdictRefuse, ScopeUser, ReasonQueueOff, time.Second},
		{"one not holding back need not queue", []setup{
			{ScopeUser, time.Second, 1, 1, true, 5 * time.Second, 10, 0},
			{ScopeAccessKey, time.Second, 5, 1, false, 0, 0, 0},
		}, Rules{NodeCapacity: 10}, VerdictWait, ScopeUser, ReasonNone, time.Second},
		{"the smallest max wait", []setup{
			{ScopeUser, time.Second, 1, 3, true, 5 * time.Second, 10, 0},
			{ScopeBucket, time.Second, 1, 1, true, 2 * time.Second, 10, 0},
		}, Rules{NodeCapacity: 10}, VerdictRefuse, ScopeUser, ReasonWait, 3 * time.Second},
		{"wait equal to max wait", []setup{
			{ScopeUser, time.Second, 1, 2, true, 2 * time.Second, 10, 0},
		}, Rules{NodeCapacity: 10}, VerdictWait, ScopeUser, ReasonNone, 2 * time.Second},
		{"key queue full", []setup{
			{ScopeUser, time.Second, 1, 1, true, 5 * time.Second, 2, 2},
		}, Rules{NodeCapacity: 10}, VerdictRefuse, ScopeUser, ReasonFull, time.Second},
		{"node queue full", []setup{
			{ScopeUser, time.Second, 1, 1, true, 5 * time.Second, 2, 0},
		}, Rules{NodeQueued: 10, NodeCapacity: 10}, VerdictRefuse, ScopeNode, ReasonFull, time.Second},
		{"tie goes to the first scope", []setup{
			{ScopeSubBucket, time.Second, 1, 1, false, 0, 0, 0},
			{ScopeAddress, time.Second, 1, 1, false, 0, 0, 0},
			{ScopeBucket, time.Second, 1, 1, false, 0, 0, 0},
		}, Rules{}, VerdictRefuse, ScopeAddress, ReasonQueueOff, time.Second},
		{"longest wait reported", []setup{
			{ScopeUser, time.Second, 1, 1, false, 0, 0, 0},
			{ScopeSubBucket, 3 * time.Second, 1, 1, false, 0, 0, 0},
		}, Rules{}, VerdictRefuse, ScopeSubBucket, ReasonQueueOff, 3 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var held []Held
			for _, s := range tt.limiters {
				l := NewLimiter(s.interval, s.burst)
				for range s.used {
					l.Reserve(l.Earliest(t0))
				}
				l.queued = s.queued
				held = append(held, Held{Scope: s.scope, Limiter: l, Queue: s.queue, MaxWait: s.maxWait, Depth: s.depth})
			}
			before := snapshot(held)
			d := Admit(t0, held, tt.rules)
			if d.Verdict != tt.want || d.Scope != tt.wantScope || d.Reason != tt.wantReason {
				t.Fatalf("Admit = %+v, want %v scope %v reason %v", d, tt.want, tt.wantScope, tt.wantReason)
			}
			switch d.Verdict {
			case VerdictRefuse:
				if d.RetryAfter != tt.wantWait {
					t.Errorf("RetryAfter = %v, want %v", d.RetryAfter, tt.wantWait)
				}
				if after := snapshot(held); !slices.Equal(before, after) {
					t.Errorf("a refusal changed the limiters:\n%v\n%v", before, after)
				}
				if d.Ticket != nil {
					t.Error("a refusal has a ticket")
				}
			case VerdictWait:
				if !d.Until.Equal(t0.Add(tt.wantWait)) || d.Ticket == nil || !d.Ticket.Until().Equal(d.Until) {
					t.Errorf("Until = %v, ticket %v; want %v", d.Until.Sub(t0), d.Ticket, tt.wantWait)
				}
			case VerdictAdmit:
				if d.Ticket != nil {
					t.Error("an admission has a ticket")
				}
			}
		})
	}
}

func snapshot(held []Held) []Limiter {
	out := make([]Limiter, len(held))
	for i, h := range held {
		out[i] = *h.Limiter
	}
	return out
}

func TestTicketStartAndCancel(t *testing.T) {
	user, bucket := NewLimiter(time.Second, 1), NewLimiter(time.Second, 5)
	user.Reserve(t0)
	held := []Held{
		{Scope: ScopeUser, Limiter: user, Queue: true, MaxWait: 10 * time.Second, Depth: 5},
		{Scope: ScopeBucket, Limiter: bucket, Queue: true, MaxWait: 10 * time.Second, Depth: 5},
	}
	d := Admit(t0, held, Rules{NodeCapacity: 10})
	if d.Verdict != VerdictWait || user.Queued() != 1 || bucket.Queued() != 0 {
		t.Fatalf("Admit = %+v, queued %d/%d; want a wait counted in the user's queue only", d, user.Queued(), bucket.Queued())
	}
	if given := d.Ticket.Cancel(t0); given != 2 {
		t.Errorf("Cancel gave back %d, want 2", given)
	}
	if user.Queued() != 0 || !user.Earliest(t0).Equal(t0.Add(time.Second)) || !bucket.Idle(t0) {
		t.Errorf("after Cancel: queued %d, earliest %v, bucket idle %v", user.Queued(), user.Earliest(t0).Sub(t0), bucket.Idle(t0))
	}
	if d.Ticket.Cancel(t0) != 0 {
		t.Error("a second Cancel gave back again")
	}
	d.Ticket.Start() // after Cancel: nothing
	if user.Queued() != 0 {
		t.Errorf("Start after Cancel: queued %d", user.Queued())
	}

	d = Admit(t0, held, Rules{NodeCapacity: 10})
	d.Ticket.Start()
	d.Ticket.Start()
	if user.Queued() != 0 {
		t.Errorf("after Start: queued %d", user.Queued())
	}
	if d.Ticket.Cancel(t0) != 0 {
		t.Error("Cancel after Start gave back")
	}
}

func TestRetryAfterSeconds(t *testing.T) {
	tests := []struct {
		d    time.Duration
		want int64
	}{
		{0, 1},
		{-time.Second, 1},
		{time.Millisecond, 1},
		{time.Second, 1},
		{time.Second + 1, 2},
		{59500 * time.Millisecond, 60},
		{math.MaxInt64, math.MaxInt64/int64(time.Second) + 1},
		{math.MaxInt64 - time.Second/2, math.MaxInt64/int64(time.Second) + 1},
		{math.MinInt64, 1},
	}
	for _, tt := range tests {
		if got := RetryAfterSeconds(tt.d); got != tt.want {
			t.Errorf("RetryAfterSeconds(%v) = %d, want %d", tt.d, got, tt.want)
		}
	}
}

func TestVerdictAndReasonNames(t *testing.T) {
	names := map[fmt.Stringer]string{
		VerdictAdmit: "admit", VerdictWait: "wait", VerdictRefuse: "refuse", Verdict(0): "unknown",
		ReasonNone: "none", ReasonQueueOff: "queue_off", ReasonWait: "wait", ReasonFull: "full",
	}
	for v, want := range names {
		if got := v.String(); got != want {
			t.Errorf("%#v.String() = %q, want %q", v, got, want)
		}
	}
}

func TestHeldOf(t *testing.T) {
	l := NewLimiter(time.Second, 1)
	a := Applied{Scope: ScopeBucket, Key: "b", Limit: Effective{Interval: time.Second, Burst: 1, Queue: true, MaxWait: time.Second, Depth: 3}}
	if h := HeldOf(a, l); h != (Held{Scope: ScopeBucket, Limiter: l, Queue: true, MaxWait: time.Second, Depth: 3}) {
		t.Errorf("HeldOf = %+v", h)
	}
}

// sim drives limiters through admissions, starts and cancels, and checks
// every property of admission after each step.
type sim struct {
	t        testing.TB
	held     []Held
	now      time.Time
	rules    Rules
	waiting  []simTicket
	starts   [][]simStart // per limiter, in reservation order
	admitted int
}

type simTicket struct {
	ticket  *Ticket
	members []int // indexes into held
	places  []int // indexes into starts[member]
}

type simStart struct {
	at        time.Time
	cancelled bool
}

func newSim(t testing.TB, held []Held, nodeCapacity int) *sim {
	return &sim{t: t, held: held, now: t0, rules: Rules{NodeCapacity: nodeCapacity}, starts: make([][]simStart, len(held))}
}

// advance moves time on and starts every waiting request whose time came.
func (s *sim) advance(d time.Duration) {
	s.now = s.now.Add(d)
	kept := s.waiting[:0]
	for _, w := range s.waiting {
		if w.ticket.Until().After(s.now) {
			kept = append(kept, w)
			continue
		}
		w.ticket.Start()
		s.rules.NodeQueued--
	}
	s.waiting = kept
	s.checkQueues()
}

// admit admits a request held by the limiters whose bit is set in mask.
func (s *sim) admit(mask uint) {
	var members []int
	var held []Held
	for i := range s.held {
		if mask&(1<<i) != 0 {
			members = append(members, i)
			held = append(held, s.held[i])
		}
	}
	want := oracleAdmit(s.now, held, s.rules)
	before := snapshot(s.held)
	d := Admit(s.now, held, s.rules)
	if d.Verdict != want.Verdict || d.Reason != want.Reason || d.Scope != want.Scope ||
		!d.Until.Equal(want.Until) || d.RetryAfter != want.RetryAfter {
		s.t.Fatalf("Admit = %+v, oracle %+v", d, want)
	}
	switch d.Verdict {
	case VerdictRefuse:
		if after := snapshot(s.held); !slices.Equal(before, after) {
			s.t.Fatalf("a refusal changed the limiters")
		}
	case VerdictAdmit:
		s.admitted++
		for _, m := range members {
			s.starts[m] = append(s.starts[m], simStart{at: s.now})
		}
	case VerdictWait:
		s.rules.NodeQueued++
		w := simTicket{ticket: d.Ticket, members: members}
		for _, m := range members {
			w.places = append(w.places, len(s.starts[m]))
			s.starts[m] = append(s.starts[m], simStart{at: d.Until})
		}
		s.waiting = append(s.waiting, w)
	}
	s.checkQueues()
}

// cancel cancels the i-th waiting request.
func (s *sim) cancel(i int) {
	if len(s.waiting) == 0 {
		return
	}
	i %= len(s.waiting)
	w := s.waiting[i]
	w.ticket.Cancel(s.now)
	s.rules.NodeQueued--
	for k, m := range w.members {
		s.starts[m][w.places[k]].cancelled = true
	}
	s.waiting = slices.Delete(s.waiting, i, i+1)
	s.checkQueues()
}

// checkQueues checks the counts of the queues against the waiting
// requests, and their bounds.
func (s *sim) checkQueues() {
	if s.rules.NodeQueued != len(s.waiting) || s.rules.NodeQueued > s.rules.NodeCapacity {
		s.t.Fatalf("node queued %d, waiting %d, capacity %d", s.rules.NodeQueued, len(s.waiting), s.rules.NodeCapacity)
	}
	for i, h := range s.held {
		if h.Limiter.Queued() < 0 || h.Limiter.Queued() > h.Depth || h.Limiter.Queued() > len(s.waiting) {
			s.t.Fatalf("limiter %d queued %d, depth %d, waiting %d", i, h.Limiter.Queued(), h.Depth, len(s.waiting))
		}
	}
}

// finish checks the rate and FIFO of every limiter over what started.
func (s *sim) finish() {
	for i, h := range s.held {
		var starts []time.Time
		for _, st := range s.starts[i] {
			if st.cancelled {
				continue
			}
			if n := len(starts); n > 0 && st.at.Before(starts[n-1]) {
				s.t.Fatalf("limiter %d: a request starts at %v, before one reserved earlier at %v", i, st.at.Sub(t0), starts[n-1].Sub(t0))
			}
			starts = append(starts, st.at)
		}
		if h.Limiter.Interval() <= 0 {
			continue
		}
		if a, b, ok := windowBound(starts, h.Limiter.Interval(), h.Limiter.Burst()); !ok {
			s.t.Fatalf("limiter %d (interval %v, burst %d): starts %d..%d pass the rate", i, h.Limiter.Interval(), h.Limiter.Burst(), a, b)
		}
	}
}

// oracleAdmit restates the rules of Admit without changing anything.
func oracleAdmit(now time.Time, held []Held, rules Rules) Decision {
	start, scope, longest := now, Scope(0), time.Duration(0)
	for _, h := range held {
		e := h.Limiter.Earliest(now)
		if e.After(start) {
			start = e
		}
		if w := e.Sub(now); w > longest || (w == longest && w > 0 && h.Scope < scope) {
			scope, longest = h.Scope, w
		}
	}
	if !start.After(now) {
		return Decision{Verdict: VerdictAdmit}
	}
	wait := start.Sub(now)
	refuse := func(s Scope, r Reason) Decision {
		return Decision{Verdict: VerdictRefuse, Scope: s, Reason: r, RetryAfter: wait}
	}
	var blocking []Held
	for _, h := range held {
		if h.Limiter.Earliest(now).After(now) {
			blocking = append(blocking, h)
		}
	}
	if slices.ContainsFunc(blocking, func(h Held) bool { return !h.Queue }) {
		return refuse(scope, ReasonQueueOff)
	}
	least := slices.MinFunc(blocking, func(a, b Held) int { return int(a.MaxWait - b.MaxWait) }).MaxWait
	if wait > least {
		return refuse(scope, ReasonWait)
	}
	if slices.ContainsFunc(blocking, func(h Held) bool { return h.Limiter.Queued() >= h.Depth }) {
		return refuse(scope, ReasonFull)
	}
	if rules.NodeQueued >= rules.NodeCapacity {
		return refuse(ScopeNode, ReasonFull)
	}
	return Decision{Verdict: VerdictWait, Scope: scope, Until: start}
}

// randomHeld draws n limiters with random limits and queue rules.
func randomHeld(r *sampler, n int) []Held {
	held := make([]Held, n)
	for i := range held {
		var interval time.Duration
		if r.IntN(6) != 0 {
			interval = time.Duration(1+r.IntN(1500)) * time.Millisecond
		}
		held[i] = Held{
			Scope:   pick(r, ScopeUser, ScopeAccessKey, ScopeAddress, ScopeBucket, ScopeSubBucket),
			Limiter: NewLimiter(interval, 1+r.IntN(4)),
			Queue:   r.IntN(4) != 0,
			MaxWait: time.Duration(100+r.IntN(5000)) * time.Millisecond,
			Depth:   1 + r.IntN(6),
		}
	}
	return held
}

// TestAdmissionProperties: over random arrivals, starts and cancels, the
// decision is the oracle's, a refusal changes nothing, queues stay within
// their depth and the node's capacity, requests of one key start in the
// order they were reserved, and no limiter lets more than burst + W/T
// start over any window W.
func TestAdmissionProperties(t *testing.T) {
	r := &sampler{state: 7}
	verdicts := map[Verdict]int{}
	for range 300 {
		n := 1 + r.IntN(5)
		s := newSim(t, randomHeld(r, n), 1+r.IntN(8))
		for range 200 {
			switch r.IntN(6) {
			case 0, 1:
				s.advance(time.Duration(r.IntN(800)) * time.Millisecond)
			case 2:
				s.cancel(r.IntN(64))
			default:
				before := len(s.waiting)
				s.admit(uint(1 + r.IntN(1<<n-1)))
				switch {
				case len(s.waiting) > before:
					verdicts[VerdictWait]++
				default:
					verdicts[VerdictAdmit]++
				}
			}
		}
		s.finish()
	}
	if verdicts[VerdictWait] == 0 || verdicts[VerdictAdmit] == 0 {
		t.Errorf("the sample never waited or never admitted: %v", verdicts)
	}
}

// FuzzAdmit drives three limiters by the fuzzer's bytes and checks the
// properties of TestAdmissionProperties.
func FuzzAdmit(f *testing.F) {
	f.Add(uint64(1), []byte{3, 3, 3, 0, 9, 3, 2, 1, 3, 3})
	f.Add(uint64(2), []byte{7, 7, 7, 7, 7, 2, 0, 200, 7, 7, 2, 1})
	f.Add(uint64(3), []byte{})
	f.Fuzz(func(t *testing.T, seed uint64, ops []byte) {
		r := &sampler{state: seed}
		s := newSim(t, randomHeld(r, 3), 1+r.IntN(5))
		if len(ops) > 400 {
			ops = ops[:400]
		}
		for i := 0; i+1 < len(ops); i += 2 {
			op, arg := ops[i], ops[i+1]
			switch op % 3 {
			case 0:
				s.advance(time.Duration(arg) * 10 * time.Millisecond)
			case 1:
				s.admit(uint(arg%7) + 1)
			default:
				s.cancel(int(arg))
			}
		}
		s.finish()
	})
}
