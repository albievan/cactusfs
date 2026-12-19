package bucket

import (
	"fmt"

	"github.com/albievan/cactusfs/internal/domain/object"
)

// The numbers of numbered copies (PLAN Goal AS, ADR-0049 item 5): a rule
// whose target template holds {n} gives each write it copies a number of its
// item, claimed through the metadata so that every node and every leader
// gives the same write the same number. A claim is keyed by the rule, the
// source key and the write's data ID: the same write keeps its number, a new
// write of the key takes the next of its item, and numbers are never used
// again - a deletion leaves a gap, and an overwrite takes a new number.

// Bounds of the claims and sweeps of numbers.
const (
	// MaxTransformClaims is how many claims one change of the metadata
	// holds: a wave of the outbox, or a page of Run now, is claimed in
	// changes of at most this many.
	MaxTransformClaims = 100
	// MaxTransformSweep is how many rows of numbers one sweep removes.
	MaxTransformSweep = 1000
)

// TransformClaim asks for the number of one write under a numbered rule.
type TransformClaim struct {
	// RuleID is the ID of the rule, which numbers the copies.
	RuleID string
	// Item is the item the write belongs to (TransformMatch.Item): the
	// numbers of each item of a rule count from 1.
	Item string
	// Key is the source key of the write.
	Key string
	// DataID is the data ID of the write (object.Version.DataID): what
	// tells a write of the key from another.
	DataID string
}

// Validate reports whether a claim can be asked: the ID of a rule, an item
// that names a sub-bucket, a key S3 allows, and the form of a data ID. It is
// all the state machine asks of a claim - not the rules, which the sweep
// keeps to - and so part of the replicated format. The error wraps
// domain.ErrInvalidArgument.
func (c TransformClaim) Validate() error {
	switch {
	case !validTransformRuleID(c.RuleID):
		return invalidTransformations("a claim names a rule by its ID")
	case ValidateSubBucketName(c.Item) != nil:
		return invalidTransformations("a claim's item is the name of a sub-bucket")
	case object.ValidateKey(c.Key) != nil:
		return invalidTransformations("a claim's key is 1 to %d bytes of UTF-8", object.MaxKeyLength)
	}
	if id, err := object.ParseID(c.DataID); err != nil || id.IsZero() {
		return invalidTransformations("a claim's data ID is the ID of the data of a write")
	}
	return nil
}

// ValidateTransformClaims reports whether claims can be asked together: 1 to
// MaxTransformClaims valid claims. They are answered in order, so a key
// claimed twice - two writes of it in one wave - takes its numbers in the
// order of the claims. The error wraps domain.ErrInvalidArgument.
func ValidateTransformClaims(claims []TransformClaim) error {
	if len(claims) == 0 || len(claims) > MaxTransformClaims {
		return invalidTransformations("1 to %d claims at a time", MaxTransformClaims)
	}
	for i, claim := range claims {
		if err := claim.Validate(); err != nil {
			return fmt.Errorf("claim %d: %w", i, err)
		}
	}
	return nil
}

// ValidateTransformSweep reports whether a sweep of numbers can be asked:
// at most MaxTransformRules IDs of rules to keep, each the ID of a rule, and
// a limit of 1 to MaxTransformSweep rows. The error wraps
// domain.ErrInvalidArgument.
func ValidateTransformSweep(keepRuleIDs []string, limit int) error {
	switch {
	case len(keepRuleIDs) > MaxTransformRules:
		return invalidTransformations("a sweep keeps at most %d rules", MaxTransformRules)
	case limit < 1 || limit > MaxTransformSweep:
		return invalidTransformations("a sweep removes 1 to %d rows", MaxTransformSweep)
	}
	for _, id := range keepRuleIDs {
		if !validTransformRuleID(id) {
			return invalidTransformations("a sweep keeps rules by their IDs")
		}
	}
	return nil
}
