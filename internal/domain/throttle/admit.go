package throttle

import (
	"time"

	"github.com/albievan/cactusfs/internal/domain"
)

// Held is one limiter a request must pass, with the queue rules of its
// limit (from Applied.Limit).
type Held struct {
	// Scope is the limit's scope, reported when it holds the request back
	// longest.
	Scope Scope
	// Limiter is the limiter of the limit's key. Each limiter appears at
	// most once in one admission.
	Limiter *Limiter
	// Queue is whether a request this limiter holds back may wait.
	Queue bool
	// MaxWait is the longest such a request may wait.
	MaxWait time.Duration
	// Depth is how many requests may wait for this limiter.
	Depth int
}

// HeldOf returns the Held of an applied limit and the limiter the caller
// keeps for its key.
func HeldOf(a Applied, l *Limiter) Held {
	return Held{Scope: a.Scope, Limiter: l, Queue: a.Limit.Queue, MaxWait: a.Limit.MaxWait, Depth: a.Limit.Depth}
}

// Rules are the node-wide rules of one admission.
type Rules struct {
	// NodeQueued is how many requests wait on the node now.
	NodeQueued int
	// NodeCapacity is how many may wait on the node in all.
	NodeCapacity int
}

// Verdict is what Admit decided.
type Verdict uint8

// The verdicts of an admission.
const (
	// VerdictAdmit lets the request start now; every limiter took it.
	VerdictAdmit Verdict = iota + 1
	// VerdictWait lets it start at Decision.Until; every limiter reserved
	// it, and it counts in the queues of those that held it back.
	VerdictWait
	// VerdictRefuse refuses it; no limiter changed.
	VerdictRefuse
)

// String names the verdict.
func (v Verdict) String() string {
	switch v {
	case VerdictAdmit:
		return "admit"
	case VerdictWait:
		return "wait"
	case VerdictRefuse:
		return "refuse"
	}
	return "unknown"
}

// Reason is why a request was refused.
type Reason uint8

// The reasons of a refusal.
const (
	// ReasonNone is the reason of a request that was not refused.
	ReasonNone Reason = iota
	// ReasonQueueOff: a limiter holding the request back does not queue
	// (or the global switch is off).
	ReasonQueueOff
	// ReasonWait: the wait would be longer than the smallest max wait of
	// the limiters holding it back.
	ReasonWait
	// ReasonFull: the queue of a limiter holding it back, or the node's
	// (scope node), is full.
	ReasonFull
)

// String names the reason as the status counters do: queue_off, wait,
// full.
func (r Reason) String() string {
	switch r {
	case ReasonQueueOff:
		return "queue_off"
	case ReasonWait:
		return "wait"
	case ReasonFull:
		return "full"
	}
	return "none"
}

// Decision is the outcome of one admission.
type Decision struct {
	// Verdict is admit, wait or refuse.
	Verdict Verdict
	// Until is when a waiting request starts.
	Until time.Time
	// Scope is the scope of the limiter that held the request back
	// longest (a tie goes to the first of user, access key, address,
	// bucket, sub-bucket), or ScopeNode when the node's queue is full.
	// 0 for a request admitted at once.
	Scope Scope
	// RetryAfter is, for a refusal, how long until the limiters would
	// have let the request through.
	RetryAfter time.Duration
	// Reason is why a request was refused.
	Reason Reason
	// Ticket holds a waiting request's reservations; nil otherwise.
	Ticket *Ticket
}

// Ticket is a waiting request's place: the reservations of every limiter,
// and the queues it counts in.
type Ticket struct {
	held  []ticketHold
	until time.Time
	done  bool
}

type ticketHold struct {
	limiter     *Limiter
	reservation Reservation
	counted     bool
}

// Until is when the request starts.
func (t *Ticket) Until() time.Time { return t.until }

// Start ends the wait: the request leaves the queues it counted in. Call
// it once, holding the limiters' locks, when the request starts.
func (t *Ticket) Start() {
	if t.done {
		return
	}
	t.done = true
	for _, h := range t.held {
		if h.counted {
			h.limiter.queued--
		}
	}
}

// Cancel ends the wait of a request that will not start (its client left,
// the node stops): it leaves the queues and every reservation still the
// last of its limiter is given back (Limiter.Cancel). Call it once,
// holding the limiters' locks. It reports how many were given back.
func (t *Ticket) Cancel(now time.Time) int {
	if t.done {
		return 0
	}
	t.done = true
	given := 0
	for i := len(t.held) - 1; i >= 0; i-- {
		h := t.held[i]
		if h.counted {
			h.limiter.queued--
		}
		if h.limiter.Cancel(now, h.reservation) {
			given++
		}
	}
	return given
}

// Admit decides a request at now against every limiter in held, at once:
// each limiter's earliest time is found and t is the latest of them.
//   - t is now: every limiter takes the request and it starts (admit).
//   - Otherwise it may wait only when every limiter holding it back (whose
//     earliest is after now) queues, the wait is at most the smallest of
//     their MaxWait, none of their queues holds Depth requests and the
//     node's holds fewer than its capacity; then every limiter reserves it
//     at t (wait). Else it is refused at once, and no limiter changes.
//
// The caller holds the locks of every limiter in held and, on a wait,
// counts the request in the node's queue.
func Admit(now time.Time, held []Held, rules Rules) Decision {
	if len(held) == 0 {
		return Decision{Verdict: VerdictAdmit}
	}
	start := now
	var scope Scope
	var longestWait time.Duration
	for _, h := range held {
		earliest := h.Limiter.Earliest(now)
		wait := earliest.Sub(now)
		if wait > longestWait || (wait == longestWait && wait > 0 && h.Scope < scope) {
			scope, longestWait = h.Scope, wait
		}
		if earliest.After(start) {
			start = earliest
		}
	}
	if !start.After(now) {
		for _, h := range held {
			h.Limiter.Reserve(now)
		}
		return Decision{Verdict: VerdictAdmit}
	}
	wait := start.Sub(now)
	refuse := func(s Scope, reason Reason) Decision {
		return Decision{Verdict: VerdictRefuse, Scope: s, RetryAfter: wait, Reason: reason}
	}
	maxWait := time.Duration(-1)
	for _, h := range held {
		if !h.Limiter.Earliest(now).After(now) {
			continue
		}
		if !h.Queue {
			return refuse(scope, ReasonQueueOff)
		}
		if maxWait < 0 || h.MaxWait < maxWait {
			maxWait = h.MaxWait
		}
	}
	if wait > maxWait {
		return refuse(scope, ReasonWait)
	}
	for _, h := range held {
		if h.Limiter.Earliest(now).After(now) && h.Limiter.queued >= h.Depth {
			return refuse(scope, ReasonFull)
		}
	}
	if rules.NodeQueued >= rules.NodeCapacity {
		return refuse(ScopeNode, ReasonFull)
	}
	ticket := &Ticket{held: make([]ticketHold, len(held)), until: start}
	for i, h := range held {
		counted := h.Limiter.Earliest(now).After(now)
		ticket.held[i] = ticketHold{limiter: h.Limiter, reservation: h.Limiter.Reserve(start), counted: counted}
		if counted {
			h.Limiter.queued++
		}
	}
	return Decision{Verdict: VerdictWait, Until: start, Scope: scope, Ticket: ticket}
}

// RetryAfterSeconds is what a Retry-After header says of a wait: whole
// seconds, rounded up, at least 1; it never overflows.
func RetryAfterSeconds(d time.Duration) int64 {
	s := int64(d / time.Second)
	if d%time.Second > 0 {
		s++
	}
	return max(s, 1)
}

// RefusedError is a request the throttle refused (ADR-0059): what the
// inbound adapters answer it with - S3 503 SlowDown, the admin API 429
// Throttled - and how long until it may be sent again. It wraps
// domain.ErrThrottled; one refused because the node stops wraps
// domain.ErrShuttingDown too.
type RefusedError struct {
	// Scope is the kind of limit that held the request back longest, or
	// ScopeNode when the node's queue was full or the node stops. Only the
	// kind is ever told to the caller, never a rate or a key.
	Scope Scope
	// Reason is why it was refused.
	Reason Reason
	// RetryAfter is how long until the limits would have let it through.
	RetryAfter time.Duration
	// Stopping says the request waited and the node stops.
	Stopping bool
}

// Error says the request was throttled and by which kind of limit.
func (e *RefusedError) Error() string {
	if e.Stopping {
		return "throttled: the node stops"
	}
	return "throttled by a limit of scope " + e.Scope.String() + " (" + e.Reason.String() + ")"
}

// Unwrap returns domain.ErrThrottled, and domain.ErrShuttingDown for a
// request refused because the node stops.
func (e *RefusedError) Unwrap() []error {
	if e.Stopping {
		return []error{domain.ErrThrottled, domain.ErrShuttingDown}
	}
	return []error{domain.ErrThrottled}
}

// RetryAfterSeconds is what the Retry-After header of the refusal says:
// whole seconds, at least 1.
func (e *RefusedError) RetryAfterSeconds() int64 { return RetryAfterSeconds(e.RetryAfter) }
