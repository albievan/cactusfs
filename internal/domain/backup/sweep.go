package backup

import (
	"fmt"
	"time"
)

// The fence of a sweep (review of PLAN BQ.16-BQ.19, ADR-0058 item 6).
const (
	// SweepLease is how long a sweep holds its fence without renewing it.
	SweepLease = 15 * time.Minute
	// SweepMargin is how long before its lease ends the holder of a
	// sweep stops deleting, for the clocks of two nodes to differ by.
	SweepMargin = time.Minute
	// ConnectHolder holds the fence a connect takes (TakeOver). It is no
	// node's ID - a node's ID is lowercase letters, digits and inner
	// hyphens (cluster.ValidateNodeID) - so no node renews or ends that
	// fence, and BeginSweep and EndSweep refuse it besides.
	ConnectHolder = "@connect"
)

// Sweep is the fence of a sweep of a destination's repository, kept on the
// destination's record. A sweep deletes what no manifest names; a backup
// that started while one ran, or a node that remembers a chunk the sweep
// deleted, would name what is gone. So a sweep begins only when no backup
// into the repository is queued or running, no backup into it starts while
// the fence is held, and every sweep raises Epoch, which keys what nodes
// remember of the repository: a sweep makes every node forget.
type Sweep struct {
	// Epoch counts the sweeps begun; 0 before the first.
	Epoch uint64
	// Holder is the node that sweeps, and Until when its fence ends; no
	// holder is no sweep.
	Holder string
	Until  time.Time
}

// Held reports whether a sweep holds the fence at a time.
func (s Sweep) Held(at time.Time) bool {
	return s.Holder != "" && at.Before(s.Until)
}

// MayDelete reports whether the holder of the sweep of an epoch may still
// delete at its own time: until SweepMargin before its fence ends.
func (s Sweep) MayDelete(node string, epoch uint64, at time.Time) bool {
	return s.Holder == node && s.Epoch == epoch && at.Before(s.Until.Add(-SweepMargin))
}

// usesRepo reports whether a run writes to a repository, or will.
func usesRepo(r Run, repoID string) bool {
	return !r.State.Final() && repoID != "" && (r.DataRepo == repoID || r.ConfigRepo == repoID)
}

// BeginSweep returns a destination whose fence a node holds from a time:
// a new epoch, or - asked by the node that holds it - the same one renewed.
// It is refused (ErrSweeping) while a run into the repository is queued or
// running, or another node holds the fence; a destination without a
// repository has nothing to sweep (ErrInvalid).
func BeginSweep(d Destination, runs []Run, node string, at time.Time) (Destination, error) {
	switch {
	case node == "":
		return Destination{}, invalid("a sweep names its node")
	case node == ConnectHolder:
		return Destination{}, invalid("a node does not sweep as " + ConnectHolder)
	case d.RepoID == "":
		return Destination{}, invalid("the destination has no repository to sweep")
	case d.Sweep.Held(at) && d.Sweep.Holder != node:
		return Destination{}, fmt.Errorf("%w: node %s sweeps it", ErrSweeping, d.Sweep.Holder)
	}
	for _, r := range runs {
		if usesRepo(r, d.RepoID) {
			return Destination{}, fmt.Errorf("%w: backup %s writes to it", ErrSweeping, r.ID)
		}
	}
	if !d.Sweep.Held(at) {
		d.Sweep.Epoch++
	}
	d.Sweep.Holder, d.Sweep.Until = node, at.Add(SweepLease)
	return d, nil
}

// EndSweep returns a destination whose sweep of an epoch, by a node, has
// ended; the epoch stays. One the node does not hold is ErrNotHolder.
func EndSweep(d Destination, node string, epoch uint64) (Destination, error) {
	if node == ConnectHolder || d.Sweep.Holder != node || d.Sweep.Epoch != epoch {
		return Destination{}, fmt.Errorf("%w: the sweep of destination %s", ErrNotHolder, d.Name)
	}
	d.Sweep.Holder, d.Sweep.Until = "", time.Time{}
	return d, nil
}

// CheckNotSwept refuses a run (ErrSweeping) whose destination's fence a
// sweep holds at a time.
func CheckNotSwept(destinations []Destination, r Run, at time.Time) error {
	for _, d := range destinations {
		if (d.Name == r.DataDestination || d.Name == r.ConfigDestination) && d.Sweep.Held(at) {
			return fmt.Errorf("%w: destination %s", ErrSweeping, d.Name)
		}
	}
	return nil
}

// TakeOver returns the destination a put that writes another deployment
// slot than the stored one leaves (stored, the record before; d, the
// record put): a connect with the recovery key took the repository's slot
// (Destination.Slot). The deployment that held the slot may be sweeping
// the repository, and stops deleting only when it next sees the header
// (at its next page or renewal) - at the latest when its fence would have
// ended, SweepLease after it last renewed. So the put takes the fence
// itself, for SweepLease and SweepMargin more - the budget of the clocks
// of the two deployments, which must agree within it - under
// ConnectHolder and a new epoch (every node
// forgets what it remembers of the repository): no backup into the
// repository starts (CheckNotSwept) and no sweep begins (BeginSweep)
// until any sweep of the other deployment must have stopped (ADR-0058
// item 9). A put that keeps the slot, or names none, keeps the fence.
func TakeOver(stored, d Destination, at time.Time) Destination {
	if d.Slot == "" || d.Slot == stored.Slot {
		return d
	}
	d.Sweep = Sweep{Epoch: stored.Sweep.Epoch + 1, Holder: ConnectHolder, Until: at.Add(SweepLease + SweepMargin)}
	return d
}
