package throttle

import "time"

// TopKeysPerScope is how many of the busiest keys of each scope a node
// reports when asked for them (ADR-0059 item 31).
const TopKeysPerScope = 10

// Counters are what a node's throttle decided since it started.
type Counters struct {
	// Admitted counts requests let through at once.
	Admitted int64
	// AdmittedAfterWait counts requests let through after a wait.
	AdmittedAfterWait int64
	// RefusedQueueOff counts requests refused because a limit holding them
	// back does not queue.
	RefusedQueueOff int64
	// RefusedWait counts requests refused because the wait would have been
	// longer than the max wait.
	RefusedWait int64
	// RefusedFull counts requests refused because a queue was full.
	RefusedFull int64
	// Cancelled counts waiting requests whose client left or whose node
	// stopped.
	Cancelled int64
}

// TopKey is one of the busiest keys of a scope on a node: personal data
// (a user, an address), told only to holders of admin:GetThrottleStatus.
type TopKey struct {
	// Scope and Key name the limiter.
	Scope Scope
	Key   string
	// Requests counts the requests the limiter decided in the window.
	Requests int64
	// Queued is how many wait for it now.
	Queued int
}

// NodeStatus is how throttling stands on one node.
type NodeStatus struct {
	// Node is the node's ID.
	Node string
	// Enforcing is false when the node was started with
	// --throttle-enforce=false (break glass).
	Enforcing bool
	// Enabled, Revision and Gateways are of the settings the node applies.
	Enabled  bool
	Revision uint64
	Gateways int
	// Queued is how many requests wait on the node; Capacity how many may.
	Queued   int
	Capacity int
	// QueuedByScope is how many wait, by the scope of the limiter that
	// held them back longest.
	QueuedByScope map[Scope]int
	// Counters are what the node decided since it started.
	Counters Counters
	// WaitP50, WaitP95 and WaitMax are of the waits granted in the last
	// five minutes.
	WaitP50, WaitP95, WaitMax time.Duration
	// Limiters is how many limiters the node keeps; Overflow whether it
	// keeps as many as it may, so that new keys share an overflow limiter
	// of their scope; OverflowRequests how many requests such limiters
	// decided since the node started.
	Limiters         int
	Overflow         bool
	OverflowRequests int64
	// Top are the busiest keys, when asked for; nil otherwise.
	Top []TopKey
}
