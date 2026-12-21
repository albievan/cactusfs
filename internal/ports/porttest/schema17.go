package porttest

import (
	"github.com/albievan/cactusfs/internal/ports"
)

// What entry schema 17 adds to the identities (ADR-0053), in memory and with
// the rules of the real store: a user with sharing limits of their own.
// Below ports.Level17 making or changing such a user is a
// *ports.BelowLevelError and changes nothing.

// sharingLimits is what needs metadata level 17, in the words of the error.
const sharingLimits = "users have sharing limits of their own"

// belowLevel17 is a *ports.BelowLevelError below the level of a user's
// sharing limits; the caller holds mu.
func (m *MemIAM) belowLevel17() error {
	if level := m.iamLevel(); level < ports.Level17 {
		return &ports.BelowLevelError{At: level, Needs: ports.Level17, What: sharingLimits}
	}
	return nil
}
