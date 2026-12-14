package activity

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// A bulk deletion that survives its node (PLAN AG.11, ADR-0041): a Record of
// the replicated state. Its owner runs it and writes a checkpoint at least
// every CheckpointEvery, which renews its lease; a node that restarts takes
// its own records back at once, and once a lease has run out any gateway may
// claim the record and go on from its cursor. Every change after its
// creation names the owner and the epoch it holds, and is refused when they
// are no longer the record's: only one node moves a deletion on.

// The timing and the bounds of stored deletions.
const (
	// Lease is how long a record stays its owner's after its last
	// checkpoint (Albie, 2026-12-14: 60 seconds).
	Lease = 60 * time.Second
	// CheckpointEvery and CheckpointObjects are how often an owner writes a
	// checkpoint: whichever comes first.
	CheckpointEvery   = 5 * time.Second
	CheckpointObjects = 1000
	// FenceAfter is how long an owner goes on without a checkpoint that was
	// taken: then it begins no new delete. A delete it began ends within
	// its own bound (20 s), before Lease is over.
	FenceAfter = 30 * time.Second
	// MaxStoredPerInitiator, MaxStoredUnderWay and MaxStoredKeyBytes bound
	// what is under way across the cluster; MaxStoredFinished how many
	// finished records are kept.
	MaxStoredPerInitiator = 8
	MaxStoredUnderWay     = 1024
	MaxStoredKeyBytes     = 64 << 20
	MaxStoredFinished     = 1000
	// MaxTextBytes bounds a prefix, a cursor and a stop reason.
	MaxTextBytes = 1024
)

// The refusals of the rules of records.
var (
	// ErrNotOwner is a change by a node that does not hold the record: it
	// was claimed by another, or its epoch has passed.
	ErrNotOwner = errors.New("activity: the record is held by another node")
	// ErrEnded is a change of a record that has ended.
	ErrEnded = errors.New("activity: the record has ended")
	// ErrTooMany is a creation beyond the bounds of what is under way.
	ErrTooMany = errors.New("activity: as many deletions are under way as may be")
	// ErrInvalid is a record that breaks its own bounds.
	ErrInvalid = errors.New("activity: invalid record")
)

// Cursor is how far a deletion has come, over the objects it has finished
// with one after the other: Next keys of a delete-keys, or every key up to
// and including After of a delete-all.
type Cursor struct {
	Next  int
	After string
}

// Conditions are what the request that started a deletion said of itself,
// for the policies it is judged by when it is resumed.
type Conditions struct {
	SourceIP        string
	SecureTransport bool
}

// Progress is what a checkpoint or an end records: the cursor and the counts
// up to it.
type Progress struct {
	Cursor                  Cursor
	Listed, Deleted, Failed int64
	Total                   int64
	Refusals                []Refusal
}

// Record is a stored deletion.
type Record struct {
	// Activity is the deletion as it is shown, but for what only its
	// runner knows now (threads, connections, bytes).
	Activity
	// Owner is the node that runs it, and Epoch the claim it holds: one
	// more each time the record is claimed.
	Owner string
	Epoch uint64
	// LeaseUntil is when another node may claim it.
	LeaseUntil time.Time
	// Cursor is how far it has come.
	Cursor Cursor
	// CancelRequested says that it was asked to stop: its owner ends it at
	// its next checkpoint.
	CancelRequested bool
	// KeyBytes is the size of the keys of a delete-keys, which are stored
	// beside the record until it ends.
	KeyBytes int
	// Conditions are those of the request that started it.
	Conditions Conditions
}

// Validate checks a record against its bounds.
func (r Record) Validate() error {
	switch {
	case !ValidID(r.ID):
		return fmt.Errorf("%w: the ID", ErrInvalid)
	case !r.Kind.Deletion():
		return fmt.Errorf("%w: only a deletion is stored", ErrInvalid)
	case len(r.Prefix) > MaxTextBytes, len(r.Cursor.After) > MaxTextBytes, len(r.StopReason) > MaxTextBytes,
		len(r.CancelledBy) > MaxTextBytes, len(r.Owner) > MaxTextBytes:
		return fmt.Errorf("%w: a text is too long", ErrInvalid)
	case r.Owner == "":
		return fmt.Errorf("%w: no owner", ErrInvalid)
	case len(r.Refusals) > MaxRefusalReasons:
		return fmt.Errorf("%w: too many reasons", ErrInvalid)
	case r.Cursor.Next < 0, r.KeyBytes < 0, r.KeyBytes > MaxStoredKeyBytes:
		return fmt.Errorf("%w: a count", ErrInvalid)
	}
	return nil
}

// Create admits a new record among those of the state, at the time of its
// entry: the first claim is its creator's, epoch 1.
func Create(stored []Record, r Record, at time.Time) (Record, error) {
	if err := r.Validate(); err != nil {
		return Record{}, err
	}
	mine, all, keyBytes := 0, 0, 0
	for _, other := range stored {
		if other.ID == r.ID {
			return Record{}, fmt.Errorf("%w: the ID is taken", ErrInvalid)
		}
		if other.State.Final() {
			continue
		}
		all++
		keyBytes += other.KeyBytes
		if SameInitiator(other.Initiator, r.Initiator) {
			mine++
		}
	}
	if mine >= MaxStoredPerInitiator || all >= MaxStoredUnderWay || keyBytes+r.KeyBytes > MaxStoredKeyBytes {
		return Record{}, ErrTooMany
	}
	r.State, r.Epoch, r.LeaseUntil = StateRunning, 1, at.Add(Lease)
	if r.StartedAt.IsZero() {
		r.StartedAt = at
	}
	return r, nil
}

// Claim gives a record to a node: back to its owner, which restarted, or to
// another once its lease has run out. fromEpoch is the epoch the claimer
// saw; a claim of one that has moved on since is refused, so that of two
// claims of one epoch at most one is taken.
func Claim(r Record, node string, fromEpoch uint64, at time.Time) (Record, error) {
	switch {
	case r.State.Final():
		return Record{}, ErrEnded
	case fromEpoch != r.Epoch:
		return Record{}, ErrNotOwner
	case node != r.Owner && at.Before(r.LeaseUntil):
		return Record{}, ErrNotOwner
	}
	r.Owner, r.Epoch, r.LeaseUntil = node, r.Epoch+1, at.Add(Lease)
	return r, nil
}

// Checkpoint records how far the owner has come, and renews its lease.
func Checkpoint(r Record, node string, epoch uint64, p Progress, at time.Time) (Record, error) {
	if err := held(r, node, epoch); err != nil {
		return Record{}, err
	}
	r = progressed(r, p)
	r.LeaseUntil = at.Add(Lease)
	return r, nil
}

// RequestCancel asks a record to stop. One that no live owner holds - its
// lease has run out - ends now, cancelled; the owner of another ends it at
// its next checkpoint. Asking a record that has ended changes nothing.
func RequestCancel(r Record, by string, at time.Time) Record {
	if r.State.Final() || r.CancelRequested {
		return r
	}
	r.CancelRequested, r.CancelledBy = true, by
	r.StopReason = "stopped by " + by
	if !at.Before(r.LeaseUntil) {
		r.State, r.EndedAt = StateCancelled, at
		r.Skipped = max(0, r.Listed-r.Deleted-r.Failed)
	}
	return r
}

// End ends a record in a final state, by its owner.
func End(r Record, node string, epoch uint64, final State, reason string, p Progress, at time.Time) (Record, error) {
	if err := held(r, node, epoch); err != nil {
		return Record{}, err
	}
	if !final.Final() {
		return Record{}, fmt.Errorf("%w: %s is no end", ErrInvalid, final)
	}
	if r.CancelRequested && final == StateDone {
		final = StateCancelled
	}
	from := r.State
	if final == StateCancelled && from == StateRunning {
		from = StateCancelling
	}
	if err := Transition(from, final); err != nil {
		return Record{}, err
	}
	r = progressed(r, p)
	r.State, r.EndedAt = final, at
	if reason != "" && r.StopReason == "" {
		r.StopReason = reason
	}
	r.Skipped = max(0, r.Listed-r.Deleted-r.Failed)
	return r, nil
}

// Prune returns the IDs of the finished records to forget at the time: those
// that ended longer than KeepFinished ago, and the oldest beyond
// MaxStoredFinished.
func Prune(stored []Record, at time.Time) []string {
	var forget []string
	var finished []Record
	for _, r := range stored {
		switch {
		case !r.State.Final():
		case at.Sub(r.EndedAt) > KeepFinished:
			forget = append(forget, r.ID)
		default:
			finished = append(finished, r)
		}
	}
	if len(finished) > MaxStoredFinished {
		// By the time of the end, then the ID: every member forgets the same.
		slices.SortFunc(finished, func(x, y Record) int {
			if c := x.EndedAt.Compare(y.EndedAt); c != 0 {
				return c
			}
			return strings.Compare(x.ID, y.ID)
		})
		for _, r := range finished[:len(finished)-MaxStoredFinished] {
			forget = append(forget, r.ID)
		}
	}
	return forget
}

// SameInitiator reports whether two activities count against one
// initiator's limit: the same user, whatever key or session; the root key.
func SameInitiator(a, b Initiator) bool {
	if a.User == "" || b.User == "" {
		return a.User == b.User && a.Via == b.Via
	}
	return a.User == b.User
}

// held checks that a node holds a record that goes on.
func held(r Record, node string, epoch uint64) error {
	switch {
	case r.State.Final():
		return ErrEnded
	case r.Owner != node || r.Epoch != epoch:
		return ErrNotOwner
	}
	return nil
}

// progressed takes the progress of a checkpoint, which only goes forward.
func progressed(r Record, p Progress) Record {
	if p.Cursor.Next >= r.Cursor.Next {
		r.Cursor.Next = p.Cursor.Next
	}
	if p.Cursor.After > r.Cursor.After {
		r.Cursor.After = p.Cursor.After
	}
	r.Listed, r.Deleted, r.Failed = max(r.Listed, p.Listed), max(r.Deleted, p.Deleted), max(r.Failed, p.Failed)
	if p.Total >= 0 {
		r.Total = p.Total
	}
	if len(p.Refusals) > 0 {
		r.Refusals = append([]Refusal(nil), p.Refusals[:min(len(p.Refusals), MaxRefusalReasons)]...)
	}
	return r
}
