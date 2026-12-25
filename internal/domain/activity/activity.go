// Package activity describes the work a node does in the background for a
// caller - a bulk deletion - after the request that started it has been
// answered: who started it, how far it is, how many workers and deletes in
// flight it holds, and how it may move from one state to the next
// (PLAN Goal AG, ADR-0040). An activity lives in the memory of the node that
// runs it; nothing here is stored or replicated.
package activity

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"
)

// Kind is what an activity does.
type Kind string

// The kinds of activity.
const (
	// KindDeleteKeys deletes the objects named by the request.
	KindDeleteKeys Kind = "delete-keys"
	// KindDeleteAll deletes every object of a bucket, or every one under a
	// prefix, as a listing walks them.
	KindDeleteAll Kind = "delete-all"
	// KindUpload is an object, or a part of one, being uploaded: foreground
	// work, shown so that it can be seen and stopped.
	KindUpload Kind = "upload"
	// The node's own background work, one pass at a time.
	KindScrub     Kind = "scrub"
	KindHeal      Kind = "heal"
	KindLifecycle Kind = "lifecycle"
	KindGC        Kind = "gc"
	KindResync    Kind = "replication-resync"
	// KindTransform is a pass of the leader's delivery worker over the new
	// objects of a bucket with name transformations (PLAN Goal AJ,
	// ADR-0044): the node's own work, done as whoever set the rules.
	KindTransform Kind = "transform"
	// KindTransformRun runs the transformations of a bucket over the
	// objects it already holds, when a caller asks: "Run now". It lives in
	// the memory of the node that runs it, as a pass of the node's own work
	// does; it is no deletion and is not a durable record.
	KindTransformRun Kind = "transform-run"
	// KindBackup is this node's part of a backup run, and KindRestore its
	// part of a restore (ADR-0058): the record of each is in the metadata
	// store, and what is shown here is only that this node works on it.
	// Stopping one stops this node's part; the lease of the run passes on
	// and another node goes on from its checkpoint.
	KindBackup  Kind = "backup"
	KindRestore Kind = "restore"
)

// Deletion reports whether the kind is a bulk deletion: what callers start,
// what is queued and limited, and what is audited when it ends.
func (k Kind) Deletion() bool {
	return k == KindDeleteKeys || k == KindDeleteAll
}

// State is where an activity stands.
type State string

// The states of an activity. Queued and running are under way; cancelling
// waits for the deletes in flight; the others are final.
const (
	StateQueued      State = "queued"
	StateRunning     State = "running"
	StateCancelling  State = "cancelling"
	StateCancelled   State = "cancelled"
	StateDone        State = "done"
	StateFailed      State = "failed"
	StateInterrupted State = "interrupted"
)

// Final reports whether nothing more happens to an activity in this state.
func (s State) Final() bool {
	switch s {
	case StateCancelled, StateDone, StateFailed, StateInterrupted:
		return true
	}
	return false
}

// ErrIllegalTransition reports a move between two states that may not follow
// each other: a final state never changes, and nothing goes back.
var ErrIllegalTransition = errors.New("activity: illegal transition")

// Transition checks that an activity may move from one state to another.
func Transition(from, to State) error {
	legal := false
	switch from {
	case StateQueued:
		legal = to == StateRunning || to == StateCancelled || to == StateFailed || to == StateInterrupted
	case StateRunning:
		legal = to == StateCancelling || to == StateDone || to == StateFailed || to == StateInterrupted
	case StateCancelling:
		legal = to == StateCancelled || to == StateInterrupted
	}
	if !legal {
		return fmt.Errorf("%w: %s to %s", ErrIllegalTransition, from, to)
	}
	return nil
}

// Via is how the initiator was signed in.
type Via string

// The ways an activity is started.
const (
	// ViaConsole is a console session of a user.
	ViaConsole Via = "console"
	// ViaAPIKey is an API key of a user.
	ViaAPIKey Via = "api-key"
	// ViaRoot is the deployment's root key.
	ViaRoot Via = "root"
	// ViaService is the node itself: its scrubber, healer, lifecycle
	// worker, garbage collector or replication resync.
	ViaService Via = "service"
)

// Initiator is who started an activity. It names a user and, for an API key,
// the key's public ID - never a secret.
type Initiator struct {
	// User is the user's name, or empty for the root key.
	User string
	// UserCreatedAt tells a user apart from a later one of the same name.
	UserCreatedAt time.Time
	// AccessKeyID is the key's public half, for an API key or the root key.
	AccessKeyID string
	// Via is how the initiator was signed in.
	Via Via
	// Service names the node's service, for ViaService.
	Service string
}

// Owner is the name the authorizer compares with the principal's: "user/<name>",
// or empty for the root key, which owns nothing but may do everything.
func (i Initiator) Owner() string {
	if i.User == "" {
		return ""
	}
	return "user/" + i.User
}

// Refusal counts the objects that were not deleted for one reason.
type Refusal struct {
	// Reason is a fixed sentence: never a key or a message of an error.
	Reason string
	// Count is how many objects it stopped.
	Count int64
}

// The limits of activities.
const (
	// MaxKeysPerRequest is how many keys one request may name: S3
	// DeleteObjects' bound.
	MaxKeysPerRequest = 1000
	// MaxRefusalReasons bounds the reasons kept.
	MaxRefusalReasons = 8
	// MaxRunningPerNode is how many activities a node runs at once; more
	// wait, queued.
	MaxRunningPerNode = 16
	// MaxPerInitiator is how many activities one initiator may have under
	// way on a node.
	MaxPerInitiator = 8
	// MaxPerNode is how many activities a node holds under way.
	MaxPerNode = 256
	// MaxFinished is how many finished deletions a node remembers, and
	// MaxFinishedOther how many finished uploads and passes of its own work
	// besides: each has a budget of its own, so that neither pushes the
	// other out.
	MaxFinished      = 200
	MaxFinishedOther = 100
	// KeepFinished is how long a node remembers a finished activity.
	KeepFinished = 24 * time.Hour
)

// Activity is one piece of background work and how it stands.
type Activity struct {
	// ID names the activity across the deployment.
	ID string
	// Node is the node that runs it.
	Node string
	// Kind is what it does.
	Kind Kind
	// Bucket is the bucket it works in.
	Bucket string
	// Prefix limits a KindDeleteAll or a KindTransformRun to the keys
	// under it; empty is all.
	Prefix string
	// Initiator is who started it.
	Initiator Initiator
	// State is where it stands.
	State State
	// CreatedAt, StartedAt and EndedAt are when it was accepted, began
	// and ended; the last two are zero until then.
	CreatedAt, StartedAt, EndedAt time.Time
	// Total is how many objects it has to delete, or -1 while a listing
	// has not reached its end.
	Total int64
	// Listed is how many objects it has been handed so far.
	Listed int64
	// Deleted, Failed and Skipped count the objects deleted, refused, and
	// never begun because the activity was stopped - of a service, the
	// objects it dealt with, failed on and did not reach.
	Deleted, Failed, Skipped int64
	// Refusals say why objects were refused, at most MaxRefusalReasons.
	Refusals []Refusal
	// StopReason says why it ended other than done, or is empty.
	StopReason string
	// CancelledBy names who stopped it, as a principal's name, or is empty.
	CancelledBy string
	// Threads is how many workers it has alive now.
	Threads int
	// Connections is how many operations it has in flight now: deletes, an
	// upload's request, a service's object.
	Connections int
	// Durable says that it is a record of the replicated state: it resumes
	// when its node stops (ADR-0041).
	Durable bool
	// Bytes is how many bytes it has moved: of an upload, those received;
	// of a scrub, those verified. BytesTotal is how many there are to move,
	// or -1 when it is not known.
	Bytes, BytesTotal int64
	// Copied and Already count, of a KindTransformRun, the copies it made
	// and those it found made before (ADR-0044). Its Deleted counts the
	// objects it dealt with - every rule gave an outcome, none a refusal -
	// and Refusals why the others were not.
	Copied, Already int64
}

// Refuse counts one object refused for a reason; past MaxRefusalReasons
// distinct reasons the last one counts the rest.
func (a *Activity) Refuse(reason string) {
	a.Failed++
	for i := range a.Refusals {
		if a.Refusals[i].Reason == reason {
			a.Refusals[i].Count++
			return
		}
	}
	if len(a.Refusals) >= MaxRefusalReasons {
		a.Refusals[len(a.Refusals)-1].Count++
		return
	}
	a.Refusals = append(a.Refusals, Refusal{Reason: reason, Count: 1})
}

// Load is how busy a node is: what the governor weighs (PLAN Goal AG).
type Load struct {
	// Node is the node.
	Node string
	// Uploads and Downloads are the objects being written and read now.
	Uploads, Downloads int
	// Budget is how many background workers the node allows now, and Max
	// how many it allows when nothing else is going on.
	Budget, Max int
	// Threads and Connections are the background workers alive and their
	// deletes in flight, over every activity.
	Threads, Connections int
}

// NodeReport is what a node says of its activities.
type NodeReport struct {
	// Load is how busy it is.
	Load Load
	// Activities are the ones it runs or remembers.
	Activities []Activity
}

// NewID returns a new activity ID: 16 random bytes, in hex.
func NewID(entropy io.Reader) (string, error) {
	var b [16]byte
	if _, err := io.ReadFull(entropy, b[:]); err != nil {
		return "", fmt.Errorf("activity.NewID: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// ValidID reports whether s has the form of an activity ID.
func ValidID(s string) bool {
	if len(s) != 32 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// Resource is the admin resource of an activity, as policies name it:
// "activity/<id>".
func Resource(id string) string {
	return "activity/" + id
}
