package ports

import (
	"context"
	"time"

	"github.com/albievan/cactusfs/internal/domain/bucket"
)

// TransformStatus is how the name transformations of one bucket stand
// (ADR-0044), as the node that leads the metadata group has them in memory
// since it came to lead, with the count the metadata keeps of rows lost.
// Neither a key, a name nor the words of an error are part of it.
type TransformStatus struct {
	// Bucket is the source bucket, whose rules are applied.
	Bucket string
	// State is DeliveryOK, DeliveryRetrying or DeliveryStalled - the
	// last when a row has failed so many times in a row that somebody has
	// to look - or a word of a newer release.
	State string
	// Pending counts the rows of the outbox for the bucket's
	// transformations that are not yet acknowledged.
	Pending uint64
	// OldestPendingAt is when the oldest of them was made; zero when
	// nothing waits.
	OldestPendingAt time.Time
	// LastSuccessAt is when a row was last done with; zero when none was
	// since this node came to lead.
	LastSuccessAt time.Time
	// Copied counts the copies made, Already the copies found made
	// before, since this node came to lead; Skipped and Failed as well.
	// Those of Run now are counted in its activity, not here.
	Copied, Already uint64
	// Skipped counts, by reason (the words of app.TransformReason), the
	// objects a rule did not copy and will not try again.
	Skipped map[string]uint64
	// Failed counts the attempts that failed and were tried again.
	Failed uint64
	// Lost counts the rows dropped at the bound of the outbox before they
	// were applied, as the metadata counts them (delivery.Cursor.Lost).
	Lost uint64
	// LastErrorClass says in a fixed word what the last failure was -
	// "unavailable", "timeout", "integrity", "key_unavailable",
	// "unsupported_format", "internal", or a word of a newer release -
	// and is empty when the last attempt succeeded. Never the words of an
	// error.
	LastErrorClass string
}

// Stalled reports whether the transformations are held at a row that keeps
// failing: somebody has to act.
func (s TransformStatus) Stalled() bool {
	return s.State == DeliveryStalled
}

// TransformStatusReader asks the node that leads the metadata group how the
// transformations of a bucket stand. Only that node applies them, so only it
// can say; nothing is kept of the answer.
type TransformStatusReader interface {
	// TransformStatus returns how the transformations of a bucket stand.
	// The error wraps domain.ErrEntityNotFound when the bucket has none,
	// and otherwise as DeliveryStatusReader.DeliveryStatus's does:
	// domain.ErrNotSupported, context.DeadlineExceeded,
	// domain.ErrUnavailable - or domain.ErrNotLeader, asked of a node
	// that does not lead.
	TransformStatus(ctx context.Context, bucket string) (TransformStatus, error)
}

// Level15 is the first metadata level (PLAN Goal AS, ADR-0049) at which a
// bucket's name transformations may have a name builder, a target template
// or leave nested sub-buckets out - a transformations document of version 4
// - and at which the numbers of numbered copies are claimed
// (TransformNumbers). Below it such a document and every claim and sweep are
// refused with a BelowLevelError, which wraps domain.ErrUnavailable,
// decided before anything is proposed.
const Level15 = 15

// TransformNumbers gives the copies of a numbered rule - one whose target
// template holds {n} - their numbers, through the metadata (ADR-0049 item
// 5): a number per rule and item, from 1, never used again. A claim is
// remembered by its rule, source key and data ID, so the same write always
// has the same number, on every node and under every leader; a new write of
// the key takes the next number of its item. The claims of one call are
// answered in order, in one change, so a wave of the outbox is numbered in
// the order of its rows.
type TransformNumbers interface {
	// ClaimTransformNumbers returns the number of each claim, in order,
	// for writes of the bucket sourceBucket. claims are 1 to
	// bucket.MaxTransformClaims claims bucket.ValidateTransformClaims
	// accepts; the rules they name are not asked - a number of a rule
	// removed since is given and swept later. The error wraps
	// domain.ErrInvalidArgument for claims that cannot be asked,
	// domain.ErrBucketNotFound when the bucket is not there, and is a
	// BelowLevelError below Level15.
	ClaimTransformNumbers(ctx context.Context, sourceBucket string, claims []bucket.TransformClaim) ([]uint64, error)
	// SweepTransformNumbers removes at most limit (1 to
	// bucket.MaxTransformSweep) of what is kept of the numbers of the
	// bucket sourceBucket's rules whose IDs are not among keepRuleIDs (at
	// most bucket.MaxTransformRules), and reports whether more of it is
	// left. The bucket need not be there: the numbers of a deleted bucket
	// are swept by keeping no rule. The error wraps
	// domain.ErrInvalidArgument for a limit or IDs that cannot be asked, and
	// is a BelowLevelError below Level15.
	SweepTransformNumbers(ctx context.Context, sourceBucket string, keepRuleIDs []string, limit int) (more bool, err error)
}
