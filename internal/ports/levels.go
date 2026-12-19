package ports

import (
	"fmt"

	"github.com/albievan/cactusfs/internal/domain"
)

// BelowLevelError is a change refused because a member of the metadata
// group does not know the entry schema the change needs: a rolling upgrade
// is under way, and the change can be made once every node runs the newer
// release. It wraps domain.ErrUnavailable. What it says names nothing
// secret - the level the cluster is at, the level the change needs and
// what needs it - so an inbound adapter may tell the caller, which the
// console uses to say why the change waits (ADR-0047).
type BelowLevelError struct {
	// At is the metadata level the cluster is at.
	At int
	// Needs is the metadata level the change needs.
	Needs int
	// What is what needs the level, in words: "sub-buckets nest".
	What string
}

// Detail is what the caller is told: "the cluster is at metadata level 13,
// <What> from 14".
func (e *BelowLevelError) Detail() string {
	return fmt.Sprintf("the cluster is at metadata level %d, %s from %d", e.At, e.What, e.Needs)
}

// Error implements error: domain.ErrUnavailable's words, then the detail.
func (e *BelowLevelError) Error() string {
	return domain.ErrUnavailable.Error() + ": " + e.Detail()
}

// Unwrap is domain.ErrUnavailable: a refusal that a later request, once the
// upgrade is done, gets past.
func (e *BelowLevelError) Unwrap() error {
	return domain.ErrUnavailable
}
