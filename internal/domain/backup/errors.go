package backup

import (
	"fmt"

	"github.com/albievan/cactusfs/internal/domain"
)

// The refusals of the rules of backups. Each wraps the domain sentinel an
// inbound adapter already maps, so that none of them needs a mapping of its
// own; they are declared here rather than in internal/domain/errors.go
// until an adapter has to tell them apart (PLAN BQ.2, Decisions).
var (
	// ErrInvalid is a destination, a plan, a schedule, a retention or a
	// request that breaks its own rules.
	ErrInvalid = fmt.Errorf("%w: backup", domain.ErrInvalidArgument)
	// ErrTooMany is a destination or a plan beyond the deployment's bound.
	ErrTooMany = fmt.Errorf("%w: backup: as many as may be are defined", domain.ErrInvalidArgument)
	// ErrNotFound names a destination, a plan, a backup or a bucket of a
	// backup that does not exist.
	ErrNotFound = fmt.Errorf("%w: backup", domain.ErrEntityNotFound)
	// ErrInUse is a destination a plan names, removed or changed in kind.
	ErrInUse = fmt.Errorf("%w: backup", domain.ErrEntityInUse)
	// ErrNotHolder is a change of a run or a restore by a node that does
	// not hold it: another claimed it, or its epoch has passed.
	ErrNotHolder = fmt.Errorf("%w: backup: held by another node", domain.ErrConflict)
	// ErrEnded is a change of a run or a restore that has ended.
	ErrEnded = fmt.Errorf("%w: backup: it has ended", domain.ErrConflict)
	// ErrSlotTaken is a scheduled start of a slot of a plan that has
	// started already: a new leader proposing it again.
	ErrSlotTaken = fmt.Errorf("%w: backup: the slot has started already", domain.ErrConflict)
	// ErrTargetNotEmpty is a faithful restore into a bucket that holds
	// something: only a new or empty bucket takes one.
	ErrTargetNotEmpty = fmt.Errorf("%w: a faithful restore needs a new or empty bucket", domain.ErrBucketNotEmpty)
	// ErrTargetState is a restore into a bucket being restored into, or
	// one whose configuration cannot take what is restored.
	ErrTargetState = fmt.Errorf("%w: backup", domain.ErrInvalidBucketState)
)
