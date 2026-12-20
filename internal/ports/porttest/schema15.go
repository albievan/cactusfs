package porttest

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/ports"
)

// What entry schema 15 adds (PLAN Goal AS, ADR-0049), in memory and with the
// rules of the real store: transformations documents of version 4 (refused
// below ports.Level15 in SetBucketConfig, beside versions 2 and 3), and the
// numbers of numbered copies (ports.TransformNumbers).

var _ ports.TransformNumbers = (*MemMetadata)(nil)

// transformsOfVersion4 is what needs level 15, in the words of a
// ports.BelowLevelError.
const transformsOfVersion4 = "name builders, target templates and numbered copies of transformations"

// memTransformNumber is the number given to a source key under a rule, with
// the write - its data ID - and the item it was given for.
type memTransformNumber struct {
	dataID, item string
	n            uint64
}

// transformationsOfVersion4 reports whether a transformations document is
// one of version 4 (PLAN Goal AS), which is entry schema 15's.
func transformationsOfVersion4(document []byte) bool {
	version, err := bucket.TransformationsDocumentVersion(document)
	return err == nil && version == bucket.TransformationsVersion4
}

// transformRow is the key of a counter ("<bucket>\x00<rule>\x00<item>") or
// of a number ("<bucket>\x00<rule>\x00<key>").
func transformRow(bucketName, ruleID, last string) string {
	return bucketName + "\x00" + ruleID + "\x00" + last
}

// belowLevel15 is a ports.BelowLevelError below level 15; the caller holds
// mu.
func (m *MemMetadata) belowLevel15() error {
	if level := m.level(); level < ports.Level15 {
		return &ports.BelowLevelError{At: level, Needs: ports.Level15, What: transformsOfVersion4}
	}
	return nil
}

// ClaimTransformNumbers implements ports.TransformNumbers.
func (m *MemMetadata) ClaimTransformNumbers(_ context.Context, sourceBucket string, claims []bucket.TransformClaim) ([]uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailWrites != nil {
		return nil, m.FailWrites
	}
	if err := m.belowLevel15(); err != nil {
		return nil, err
	}
	if err := bucket.ValidateTransformClaims(claims); err != nil {
		return nil, err
	}
	if _, ok := m.buckets[sourceBucket]; !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrBucketNotFound, sourceBucket)
	}
	if m.transformCounters == nil {
		m.transformCounters, m.transformNumbers = map[string]uint64{}, map[string]memTransformNumber{}
	}
	numbers := make([]uint64, len(claims))
	for i, claim := range claims {
		at := transformRow(sourceBucket, claim.RuleID, claim.Key)
		if given, ok := m.transformNumbers[at]; ok && given.dataID == claim.DataID && given.item == claim.Item {
			numbers[i] = given.n
			continue
		}
		counter := transformRow(sourceBucket, claim.RuleID, claim.Item)
		m.transformCounters[counter]++
		numbers[i] = m.transformCounters[counter]
		m.transformNumbers[at] = memTransformNumber{dataID: claim.DataID, item: claim.Item, n: numbers[i]}
	}
	return numbers, nil
}

// SweepTransformNumbers implements ports.TransformNumbers: the counters, then
// the numbers, each in the order of their keys, as the real store sweeps.
func (m *MemMetadata) SweepTransformNumbers(_ context.Context, sourceBucket string, keepRuleIDs []string, limit int) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailWrites != nil {
		return false, m.FailWrites
	}
	if err := m.belowLevel15(); err != nil {
		return false, err
	}
	if err := bucket.ValidateTransformSweep(keepRuleIDs, limit); err != nil {
		return false, err
	}
	if sourceBucket == "" || len(sourceBucket) > bucket.MaxNameLength || strings.IndexByte(sourceBucket, 0) >= 0 {
		return false, fmt.Errorf("%w: a sweep names a bucket", domain.ErrInvalidBucketName)
	}
	// The rules the bucket's transformations have now are kept as well,
	// as the real store keeps them.
	keep := slices.Clone(keepRuleIDs)
	if document := m.config[sourceBucket][bucket.ConfigTransformations]; len(document) > 0 {
		current, err := bucket.ParseTransformations(document)
		if err != nil {
			return false, fmt.Errorf("%w: the stored transformations of a bucket cannot be read", domain.ErrIntegrity)
		}
		for _, rule := range current.Rules {
			keep = append(keep, rule.ID)
		}
	}
	swept := func(row string) bool {
		rest, found := strings.CutPrefix(row, sourceBucket+"\x00")
		rule, _, _ := strings.Cut(rest, "\x00")
		return found && !slices.Contains(keep, rule)
	}
	var rows []string
	for row := range m.transformCounters {
		if swept(row) {
			rows = append(rows, "c"+row)
		}
	}
	for row := range m.transformNumbers {
		if swept(row) {
			rows = append(rows, "n"+row)
		}
	}
	slices.Sort(rows)
	for _, row := range rows[:min(limit, len(rows))] {
		if row[0] == 'c' {
			delete(m.transformCounters, row[1:])
		} else {
			delete(m.transformNumbers, row[1:])
		}
	}
	return len(rows) > limit, nil
}
