package throttle

import (
	"math"
	"time"
)

// Limiter enforces one limit for one key with the generic cell rate
// algorithm (GCRA): a theoretical arrival time (TAT) moves on by one
// emission interval T for every request let through, and a request at t
// conforms while t >= TAT - (burst-1)T. Over any window of length W it lets
// through at most burst + W/T requests.
//
// It also keeps requests of one key in order: no request starts before
// one reserved earlier on the same limiter (FIFO), and it counts the
// requests waiting for it.
//
// A Limiter reads no clock and takes no lock: the caller passes the time
// and serialises every call on one Limiter.
type Limiter struct {
	interval time.Duration
	tau      time.Duration
	tat      time.Time
	last     time.Time
	queued   int
	// seq counts reservations and cancels; it never goes back, so that
	// only the last reservation can be given back, and only once.
	seq uint64
}

// Reservation is what Reserve took, for Cancel to give back.
type Reservation struct {
	limiter *Limiter
	at      time.Time
	prevTAT time.Time
	prev    time.Time
	seq     uint64
}

// At is the time the reservation lets its request start.
func (r Reservation) At() time.Time { return r.at }

// NewLimiter returns a limiter of one request every interval with the
// given burst (at least 1). An interval of 0 or less is unlimited: every
// request conforms at once.
func NewLimiter(interval time.Duration, burst int) *Limiter {
	l := &Limiter{}
	l.Set(time.Time{}, interval, burst)
	return l
}

// maxCarry bounds how far ahead of now a change of limit leaves the TAT
// beyond the new tolerance: the longest wait a queue allows. A backlog
// owed at a fast rate is not carried over whole to a much slower one,
// which would lock the key out for hours.
const maxCarry = time.Duration(MaxMaxWaitMS) * time.Millisecond

// maxAhead bounds any TAT set ahead of now, far from overflow.
const maxAhead = time.Duration(1 << 62)

// Set changes the limit at now and keeps what the limiter let through:
// the requests still owed at the old rate are owed at the new one, but
// the TAT is left at most the new tolerance plus maxCarry (60 s) ahead of
// now, so a change of settings applies to the next admission and lowering
// a rate never locks a key out for longer than a burst and a queue's
// longest wait. Waiting requests keep the times they were given; none of
// their reservations can be given back after a change.
func (l *Limiter) Set(now time.Time, interval time.Duration, burst int) {
	interval = max(interval, 0)
	tau := mulSat(interval, int64(max(burst, 1)-1))
	if interval == l.interval && tau == l.tau {
		return
	}
	l.seq++
	if l.interval > 0 && interval > 0 && l.tat.After(now) {
		limit := maxAhead
		if tau < maxAhead-maxCarry {
			limit = tau + maxCarry
		}
		ahead := limit
		if owed := float64(l.tat.Sub(now)) * float64(interval) / float64(l.interval); owed < float64(limit) {
			ahead = time.Duration(owed)
		}
		l.tat = now.Add(ahead)
	}
	l.interval, l.tau = interval, tau
}

// Interval is the limiter's emission interval; 0 is unlimited.
func (l *Limiter) Interval() time.Duration { return l.interval }

// Burst is the limiter's burst.
func (l *Limiter) Burst() int {
	if l.interval <= 0 {
		return 1
	}
	return int(l.tau/l.interval) + 1
}

// Earliest returns the earliest time at or after now a request may start:
// when the GCRA lets it through and no earlier reservation of this
// limiter is still to start.
func (l *Limiter) Earliest(now time.Time) time.Time {
	earliest := now
	if l.interval > 0 {
		if conform := l.tat.Add(-l.tau); conform.After(earliest) {
			earliest = conform
		}
	}
	if l.last.After(earliest) {
		earliest = l.last
	}
	return earliest
}

// Reserve takes one request starting at at, which must be no earlier than
// Earliest: the TAT moves on to max(TAT, at) + T.
func (l *Limiter) Reserve(at time.Time) Reservation {
	r := Reservation{limiter: l, at: at, prevTAT: l.tat, prev: l.last}
	if l.interval > 0 {
		base := l.tat
		if at.After(base) {
			base = at
		}
		l.tat = base.Add(l.interval)
	}
	if at.After(l.last) {
		l.last = at
	}
	l.seq++
	r.seq = l.seq
	return r
}

// Cancel gives back a reservation whose request will not start: one still
// to start at now (its time after now), and only while it is the last this
// limiter made - then the limiter is as if it had never been made. Any
// other cancel changes nothing, so a cancel never lets more requests
// through than the limit allows. It reports whether it gave anything back.
func (l *Limiter) Cancel(now time.Time, r Reservation) bool {
	if r.limiter != l || r.seq != l.seq || !r.at.After(now) {
		return false
	}
	l.tat, l.last = r.prevTAT, r.prev
	l.seq++
	return true
}

// Idle reports whether the limiter is as a new one would be at now: it
// may then be forgotten without letting more through.
func (l *Limiter) Idle(now time.Time) bool {
	return l.queued == 0 && !l.tat.After(now) && !l.last.After(now)
}

// Queued is how many requests wait for this limiter.
func (l *Limiter) Queued() int { return l.queued }

// mulSat multiplies a duration, saturating instead of overflowing.
func mulSat(d time.Duration, n int64) time.Duration {
	if n == 0 || d == 0 {
		return 0
	}
	if int64(d) > math.MaxInt64/n {
		return math.MaxInt64
	}
	return d * time.Duration(n)
}
