package throttle

import (
	"math"
	"slices"
	"testing"
	"time"
)

func TestLimiterBurstThenRate(t *testing.T) {
	tests := []struct {
		name     string
		interval time.Duration
		burst    int
		// at are offsets of arrivals; want the earliest start of each,
		// when each is reserved at its earliest.
		at, want []time.Duration
	}{
		{
			"one a second, burst 1", time.Second, 1,
			[]time.Duration{0, 0, 0, 5 * time.Second},
			[]time.Duration{0, time.Second, 2 * time.Second, 5 * time.Second},
		},
		{
			"burst 3", time.Second, 3,
			[]time.Duration{0, 0, 0, 0, 0},
			[]time.Duration{0, 0, 0, time.Second, 2 * time.Second},
		},
		{
			"half a request a second", 2 * time.Second, 1,
			[]time.Duration{0, 0, 3 * time.Second},
			[]time.Duration{0, 2 * time.Second, 4 * time.Second},
		},
		{
			"refilled after a quiet spell", time.Second, 2,
			[]time.Duration{0, 0, 0, 10 * time.Second, 10 * time.Second, 10 * time.Second},
			[]time.Duration{0, 0, time.Second, 10 * time.Second, 10 * time.Second, 11 * time.Second},
		},
		{
			"unlimited", 0, 1,
			[]time.Duration{0, 0, 0},
			[]time.Duration{0, 0, 0},
		},
	}
	for _, tt := range tests {
		l := NewLimiter(tt.interval, tt.burst)
		for i, at := range tt.at {
			now := t0.Add(at)
			got := l.Earliest(now)
			if want := t0.Add(tt.want[i]); !got.Equal(want) {
				t.Errorf("%s: arrival %d: Earliest = %v, want %v", tt.name, i, got.Sub(t0), tt.want[i])
			}
			if r := l.Reserve(got); !r.At().Equal(got) {
				t.Errorf("%s: Reserve(%v).At() = %v", tt.name, got.Sub(t0), r.At().Sub(t0))
			}
		}
	}
}

func TestLimiterAccessors(t *testing.T) {
	l := NewLimiter(time.Second, 5)
	if l.Interval() != time.Second || l.Burst() != 5 || l.Queued() != 0 || !l.Idle(t0) {
		t.Errorf("new limiter: interval %v burst %d queued %d idle %v", l.Interval(), l.Burst(), l.Queued(), l.Idle(t0))
	}
	l.Reserve(t0)
	if l.Idle(t0) || !l.Idle(t0.Add(time.Second)) {
		t.Error("Idle: want busy until the TAT passes")
	}
	if u := NewLimiter(0, 7); u.Burst() != 1 || u.Interval() != 0 {
		t.Errorf("unlimited limiter: burst %d interval %v", u.Burst(), u.Interval())
	}
	if huge := NewLimiter(time.Duration(math.MaxInt64/2), MaxBurst); huge.tau != math.MaxInt64 {
		t.Errorf("tau of a huge limit = %v, want saturated", huge.tau)
	}
}

func TestLimiterCancel(t *testing.T) {
	l := NewLimiter(time.Second, 1)
	l.Reserve(t0)                   // starts now
	r1 := l.Reserve(l.Earliest(t0)) // waits until 1 s
	r2 := l.Reserve(l.Earliest(t0)) // waits until 2 s
	if l.Cancel(t0, r1) {           // not the last
		t.Error("Cancel of a reservation that is not the last gave it back")
	}
	if !l.Cancel(t0, r2) {
		t.Error("Cancel of the last reservation gave nothing back")
	}
	if got := l.Earliest(t0); !got.Equal(t0.Add(2 * time.Second)) {
		t.Errorf("after cancels Earliest = %v, want 2s (r1 still held)", got.Sub(t0))
	}
	if l.Cancel(t0, r2) {
		t.Error("a second Cancel gave back again")
	}
	r3 := l.Reserve(l.Earliest(t0))
	if l.Cancel(r3.At(), r3) {
		t.Error("Cancel of a reservation that has started gave it back")
	}
	other := NewLimiter(time.Second, 1)
	r4 := l.Reserve(l.Earliest(t0))
	if other.Cancel(t0, r4) {
		t.Error("Cancel on another limiter gave back")
	}
}

func TestLimiterSetKeepsWhatIsOwed(t *testing.T) {
	l := NewLimiter(time.Second, 1)
	for range 4 {
		l.Reserve(l.Earliest(t0)) // TAT at 4 s: four requests owed
	}
	l.Set(t0, 500*time.Millisecond, 1)
	if got := l.Earliest(t0); !got.Equal(t0.Add(3 * time.Second)) {
		// FIFO: the last reservation was for 3 s.
		t.Errorf("after a faster rate Earliest = %v, want 3s (the last reservation)", got.Sub(t0))
	}
	now := t0.Add(3 * time.Second)
	if got := l.Earliest(now); !got.Equal(now) {
		t.Errorf("Earliest at 3s = %v, want now (2 s owed at the new rate)", got.Sub(t0))
	}
	l.Set(now, 0, 1)
	if got := l.Earliest(now); !got.Equal(now) {
		t.Errorf("unlimited: Earliest = %v", got.Sub(t0))
	}
	l.Set(now, time.Second, 3)
	if l.Burst() != 3 {
		t.Errorf("Burst = %d, want 3", l.Burst())
	}
}

// windowBound reports the first window over which starts (sorted) holds
// more than burst + W/interval requests.
func windowBound(starts []time.Time, interval time.Duration, burst int) (int, int, bool) {
	sorted := slices.Clone(starts)
	slices.SortFunc(sorted, func(a, b time.Time) int { return a.Compare(b) })
	for i := range sorted {
		for j := i; j < len(sorted); j++ {
			w := sorted[j].Sub(sorted[i])
			if int64(j-i+1) > int64(burst)+int64(w/interval) {
				return i, j, false
			}
		}
	}
	return 0, 0, true
}

// TestLimiterNeverPassesTheRate: over any window W at most burst + W/T
// requests start, whatever the arrivals, waits and cancels.
func TestLimiterNeverPassesTheRate(t *testing.T) {
	s := &sampler{state: 5}
	for round := range 200 {
		interval := time.Duration(1+s.IntN(2000)) * time.Millisecond
		burst := 1 + s.IntN(8)
		l := NewLimiter(interval, burst)
		now := t0
		var starts []time.Time
		var waiting []Reservation
		for range 150 {
			now = now.Add(time.Duration(s.IntN(int(2*interval/time.Millisecond)+1)) * time.Millisecond)
			// Waiting reservations whose time has come start.
			kept := waiting[:0]
			for _, r := range waiting {
				if r.At().After(now) {
					kept = append(kept, r)
				} else {
					starts = append(starts, r.At())
				}
			}
			waiting = kept
			switch {
			case s.IntN(4) == 0 && len(waiting) > 0:
				i := s.IntN(len(waiting))
				l.Cancel(now, waiting[i])
				waiting = slices.Delete(waiting, i, i+1)
			default:
				r := l.Reserve(l.Earliest(now))
				if r.At().After(now) {
					waiting = append(waiting, r)
				} else {
					starts = append(starts, r.At())
				}
			}
		}
		for _, r := range waiting {
			starts = append(starts, r.At())
		}
		if i, j, ok := windowBound(starts, interval, burst); !ok {
			t.Fatalf("round %d: interval %v burst %d: starts %d..%d pass the rate", round, interval, burst, i, j)
		}
	}
}

// TestCancelNeverRaisesTheRate: a limiter that took and cancelled extra
// reservations never lets a request start earlier than a twin that never
// saw them.
func TestCancelNeverRaisesTheRate(t *testing.T) {
	s := &sampler{state: 6}
	for range 200 {
		interval := time.Duration(1+s.IntN(1000)) * time.Millisecond
		burst := 1 + s.IntN(5)
		withCancels, twin := NewLimiter(interval, burst), NewLimiter(interval, burst)
		now := t0
		var extra []Reservation
		for range 100 {
			now = now.Add(time.Duration(s.IntN(int(interval/time.Millisecond)+1)) * time.Millisecond)
			switch s.IntN(3) {
			case 0:
				at := withCancels.Earliest(now)
				if e := twin.Earliest(now); e.After(at) {
					at = e
				}
				withCancels.Reserve(at)
				twin.Reserve(at)
			case 1:
				extra = append(extra, withCancels.Reserve(withCancels.Earliest(now)))
			default:
				if len(extra) > 0 {
					i := s.IntN(len(extra))
					withCancels.Cancel(now, extra[i])
					extra = slices.Delete(extra, i, i+1)
				}
			}
			if r, w := withCancels.Earliest(now), twin.Earliest(now); r.Before(w) {
				t.Fatalf("the limiter with cancels admits at %v, before its twin at %v", r.Sub(t0), w.Sub(t0))
			}
		}
	}
}

// TestNoCancelAfterAChangeOfLimit: a reservation made before Set is never
// given back, so the old state cannot come back under the new limit.
func TestNoCancelAfterAChangeOfLimit(t *testing.T) {
	l := NewLimiter(time.Second, 1)
	l.Reserve(t0)
	r := l.Reserve(l.Earliest(t0))
	l.Set(t0, time.Second, 1) // no change: still cancellable
	l.Set(t0, 2*time.Second, 1)
	if l.Cancel(t0, r) {
		t.Error("a reservation made before a change of limit was given back")
	}
}

// TestUnlimitedLimiterKeepsOrder: an unlimited limiter still keeps its
// reservations in order, and gives back only the last.
func TestUnlimitedLimiterKeepsOrder(t *testing.T) {
	l := NewLimiter(0, 1)
	later := t0.Add(time.Second)
	r1 := l.Reserve(later)
	r2 := l.Reserve(later)
	if l.Cancel(t0, r1) {
		t.Error("the first of two reservations at the same time was given back")
	}
	if got := l.Earliest(t0); !got.Equal(later) {
		t.Errorf("Earliest = %v, want 1s", got.Sub(t0))
	}
	if !l.Cancel(t0, r2) || !l.Earliest(t0).Equal(later) {
		t.Errorf("after the last is given back Earliest = %v, want 1s (r1 still held)", l.Earliest(t0).Sub(t0))
	}
}

// TestLoweringARateCarriesABoundedBacklog: a backlog owed at a fast rate
// is carried over to a slow one only up to the new tolerance and the
// longest queue wait, never as hours of lock-out.
func TestLoweringARateCarriesABoundedBacklog(t *testing.T) {
	tests := []struct {
		name          string
		from, to      time.Duration
		fromB, toB    int
		backlog       time.Duration
		wantTATAfter0 time.Duration
	}{
		{"1000/s burst 1000 with a 60 s queue lowered to 1/s", time.Millisecond, time.Second, 1000, 1, 60 * time.Second, maxCarry},
		{"lowered with a burst: tolerance plus the carry", time.Millisecond, time.Second, 1000, 10, 60 * time.Second, 9*time.Second + maxCarry},
		{"small backlog carried whole", time.Second, 2 * time.Second, 1, 1, 3 * time.Second, 6 * time.Second},
		{"raised rate shrinks the backlog", 2 * time.Second, time.Second, 1, 1, 10 * time.Second, 5 * time.Second},
		{"burst only changes: capped too", time.Second, time.Second, 1, 2, 120 * time.Second, time.Second + maxCarry},
	}
	for _, tt := range tests {
		l := NewLimiter(tt.from, tt.fromB)
		l.tat = t0.Add(tt.backlog)
		l.Set(t0, tt.to, tt.toB)
		if got := l.tat.Sub(t0); got != tt.wantTATAfter0 {
			t.Errorf("%s: TAT %v ahead, want %v", tt.name, got, tt.wantTATAfter0)
		}
	}
}

// TestExtremeChangesOfLimitSaturate: changes between the extremes of
// Divide (most rate on one gateway, least on 2^20) never wrap the TAT into
// the past or overflow.
func TestExtremeChangesOfLimitSaturate(t *testing.T) {
	fastT, fastB := Divide(MaxRate, MaxBurst, 1)
	slowT, slowB := Divide(1, MaxBurst, 1<<30)
	hugeT := time.Duration(math.MaxInt64 / 4)
	tests := []struct {
		name     string
		interval time.Duration
		burst    int
		backlog  time.Duration
		to       time.Duration
		toBurst  int
	}{
		{"fastest to slowest", fastT, fastB, maxAhead, slowT, slowB},
		{"slowest to fastest", slowT, slowB, maxAhead, fastT, fastB},
		{"to a saturated tolerance", time.Nanosecond, 1, maxAhead, hugeT, MaxBurst},
		{"from a saturated tolerance", hugeT, MaxBurst, maxAhead, time.Nanosecond, 1},
		{"a nanosecond to the most", time.Nanosecond, 1, time.Duration(math.MaxInt64 / 2), hugeT, 1},
	}
	for _, tt := range tests {
		l := NewLimiter(tt.interval, tt.burst)
		l.tat = t0.Add(tt.backlog)
		l.Set(t0, tt.to, tt.toBurst)
		if ahead := l.tat.Sub(t0); ahead < 0 || ahead > maxAhead {
			t.Errorf("%s: TAT %v ahead of now, want 0..%v", tt.name, ahead, maxAhead)
		}
		if e := l.Earliest(t0); e.Before(t0) {
			t.Errorf("%s: Earliest %v before now", tt.name, e.Sub(t0))
		}
	}
}
