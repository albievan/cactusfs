package raftmeta

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"

	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/ports"
)

// Entry schema 15 (PLAN Goal AS, ADR-0049): name builders, target templates
// and numbered copies of transformations.
//
//	transformcounters   "<bucket>\x00<rule>\x00<item>" -> the last number given (8 bytes, big-endian)
//	transformnumbers    "<bucket>\x00<rule>\x00<key>"  -> transformNumberRecord (JSON)
//
// What schema 15 changes:
//
//   - bucket.config.put may set a transformations document of version 4
//     (bucket.TransformationsVersion4): a rule with a name builder, a target
//     template or nested sub-buckets left out. The release of schema 14 does
//     not read such a document, so the entry is of schema 15 (versionOf), it
//     is proposed only at level 15 (belowLevel15 in SetBucketConfig,
//     ErrUnavailable), and checkTransformations refuses it in an entry or a
//     state below 15 on every member alike. What the domain's reader and the
//     template's grammar accept is part of the replicated format.
//   - transform.numbers.claim gives the copies of a numbered rule their
//     numbers: 1 to bucket.MaxTransformClaims claims, each of a rule, an
//     item, a source key and a data ID, answered in order. The number of a
//     (rule, key) is kept with the write (data ID) and item it was given
//     for: the same write keeps it; another write takes the next of its
//     item's counter. Only the shape of the claims is judged
//     (bucket.ValidateTransformClaims), and that the bucket is there - not
//     the rules, which change by entries of their own; the sweep keeps the
//     rows to the rules there are.
//   - transform.numbers.sweep removes at most bucket.MaxTransformSweep rows
//     of a bucket's rules not named to keep, counters first, each in key
//     order, and says whether more are left. The bucket need not be there.
//
// The first entry of schema 15 a state applies marks the state as schema 15:
// the release of schema 14 refuses to open it. No record of an older schema
// holds anything 15 reads differently, so nothing is rewritten.

// stateSchema15 is the state of ADR-0049: one that may hold transformations
// of version 4 and the numbers of numbered copies.
const stateSchema15 = 15

// The commands of schema 15.
const (
	cmdClaimTransformNumbers = "transform.numbers.claim"
	cmdSweepTransformNumbers = "transform.numbers.sweep"
)

// transformsOfVersion4 is what needs level 15, in the words of a
// ports.BelowLevelError.
const transformsOfVersion4 = "name builders, target templates and numbered copies of transformations"

func transformCountersBucket() []byte { return []byte("transformcounters") }
func transformNumbersBucket() []byte  { return []byte("transformnumbers") }

// transformClaimRecord is a claim of a number as it is replicated.
type transformClaimRecord struct {
	RuleID string `json:"rule_id"`
	Item   string `json:"item"`
	Key    string `json:"key"`
	DataID string `json:"data_id"`
}

// transformClaimsCmd claims the numbers of writes of a bucket, in order.
type transformClaimsCmd struct {
	Bucket string                 `json:"bucket"`
	Claims []transformClaimRecord `json:"claims"`
}

// transformSweepCmd removes the numbers of a bucket's rules not kept.
type transformSweepCmd struct {
	Bucket string   `json:"bucket"`
	Keep   []string `json:"keep,omitempty"`
	Limit  int      `json:"limit"`
}

// transformNumberRecord is the number given to a source key under a rule,
// as it is stored: with the write and the item it was given for.
type transformNumberRecord struct {
	DataID string `json:"data_id"`
	Item   string `json:"item"`
	N      uint64 `json:"n"`
}

// ofSchema15 reports whether an entry says what only schema 15 can: a claim
// or a sweep of numbers, or a transformations document of version 4.
func ofSchema15(e entry) bool {
	switch {
	case e.Type == cmdClaimTransformNumbers, e.Type == cmdSweepTransformNumbers,
		e.SetBucketConfig != nil && e.SetBucketConfig.Kind == bucket.ConfigTransformations && transformationsOfVersion4(e.SetBucketConfig.Document):
		return true
	}
	return false
}

// transformationsOfVersion4 reports whether a transformations document is
// one of version 4 (PLAN Goal AS). A document that is not read is none: it
// is refused where it is applied, at any schema.
func transformationsOfVersion4(document []byte) bool {
	version, err := bucket.TransformationsDocumentVersion(document)
	return err == nil && version == bucket.TransformationsVersion4
}

// transformRowPrefix is the prefix of the rows of a bucket: "<bucket>\x00".
func transformRowPrefix(bucketName string) []byte {
	return append([]byte(bucketName), 0)
}

// transformRow is the key of a counter ("<bucket>\x00<rule>\x00<item>") or
// of a number ("<bucket>\x00<rule>\x00<key>").
func transformRow(bucketName, ruleID, last string) []byte {
	row := append(transformRowPrefix(bucketName), ruleID...)
	row = append(row, 0)
	return append(row, last...)
}

// claimsOf returns the claims of a command in the domain's words.
func claimsOf(records []transformClaimRecord) []bucket.TransformClaim {
	claims := make([]bucket.TransformClaim, len(records))
	for i, r := range records {
		claims[i] = bucket.TransformClaim{RuleID: r.RuleID, Item: r.Item, Key: r.Key, DataID: r.DataID}
	}
	return claims
}

// applyTransformClaims is transform.numbers.claim: refused for claims that
// cannot be asked and for a bucket that is not there; otherwise each claim,
// in order, is answered with the number kept for its write, or the next of
// its item's counter, which is then kept for it.
func applyTransformClaims(tx *bbolt.Tx, cmd transformClaimsCmd) (applyResult, error) {
	if err := bucket.ValidateTransformClaims(claimsOf(cmd.Claims)); err != nil {
		return applyResult{err: err}, nil
	}
	if tx.Bucket(bucketsBucket()).Get([]byte(cmd.Bucket)) == nil {
		return refuse(domain.ErrBucketNotFound, "%s", cmd.Bucket)
	}
	counters, err := tx.CreateBucketIfNotExists(transformCountersBucket())
	if err != nil {
		return applyResult{}, err
	}
	numbers, err := tx.CreateBucketIfNotExists(transformNumbersBucket())
	if err != nil {
		return applyResult{}, err
	}
	given := make([]uint64, len(cmd.Claims))
	for i, claim := range cmd.Claims {
		at := transformRow(cmd.Bucket, claim.RuleID, claim.Key)
		if raw := numbers.Get(at); raw != nil {
			var kept transformNumberRecord
			if err := json.Unmarshal(raw, &kept); err != nil {
				return applyResult{}, fmt.Errorf("%w: stored number of a transformation: %w", domain.ErrIntegrity, err)
			}
			if kept.DataID == claim.DataID && kept.Item == claim.Item {
				given[i] = kept.N
				continue
			}
		}
		counter := transformRow(cmd.Bucket, claim.RuleID, claim.Item)
		var last uint64
		switch raw := counters.Get(counter); {
		case raw == nil:
		case len(raw) != 8:
			return applyResult{}, fmt.Errorf("%w: stored counter of a transformation of %d bytes", domain.ErrIntegrity, len(raw))
		default:
			last = binary.BigEndian.Uint64(raw)
		}
		if last == math.MaxUint64 {
			// Never reached by any number of writes; refused rather
			// than given again.
			return refuse(domain.ErrInvalidArgument, "the numbers of an item are used up")
		}
		given[i] = last + 1
		if err := counters.Put(counter, binary.BigEndian.AppendUint64(nil, given[i])); err != nil {
			return applyResult{}, err
		}
		data, err := json.Marshal(transformNumberRecord{DataID: claim.DataID, Item: claim.Item, N: given[i]})
		if err != nil {
			return applyResult{}, err
		}
		if err := numbers.Put(at, data); err != nil {
			return applyResult{}, err
		}
	}
	return applyResult{numbers: given}, nil
}

// applyTransformSweep is transform.numbers.sweep: refused for a sweep that
// cannot be asked; otherwise at most its limit of the rows of the bucket's
// rules not kept are removed, the counters first, each in key order, and
// the answer says whether more are left. A rule is kept when the sweep
// names it or when the bucket's transformations, as they stand when the
// sweep is applied, have it: a sweep proposed before a rule was added - or
// before the bucket was made again - never removes the numbers of a rule
// there is, so a number is never given twice. The rows of a rule that is
// kept are skipped by one seek, so a sweep reads no more than it removes,
// and one row more, besides a seek for each rule kept.
func applyTransformSweep(tx *bbolt.Tx, cmd transformSweepCmd) (applyResult, error) {
	if err := bucket.ValidateTransformSweep(cmd.Keep, cmd.Limit); err != nil {
		return applyResult{err: err}, nil
	}
	if cmd.Bucket == "" || len(cmd.Bucket) > bucket.MaxNameLength || bytes.IndexByte([]byte(cmd.Bucket), 0) >= 0 {
		return refuse(domain.ErrInvalidBucketName, "a sweep names a bucket")
	}
	keep := make(map[string]bool, len(cmd.Keep))
	for _, id := range cmd.Keep {
		keep[id] = true
	}
	b, err := readBucket(tx, cmd.Bucket)
	if err != nil {
		return applyResult{}, err
	}
	if b != nil && len(b.Config[bucket.ConfigTransformations]) > 0 {
		current, err := bucket.ParseTransformations(b.Config[bucket.ConfigTransformations])
		if err != nil {
			// Never stored so: nothing is swept that a rule there might own.
			return refuse(domain.ErrIntegrity, "the stored transformations of a bucket cannot be read")
		}
		for _, rule := range current.Rules {
			keep[rule.ID] = true
		}
	}
	prefix := transformRowPrefix(cmd.Bucket)
	left := cmd.Limit
	more := false
	for _, name := range [][]byte{transformCountersBucket(), transformNumbersBucket()} {
		holder := tx.Bucket(name)
		if holder == nil {
			continue
		}
		var doomed [][]byte
		doomed, more = sweptRows(holder.Cursor(), prefix, keep, left)
		for _, row := range doomed {
			if err := holder.Delete(row); err != nil {
				return applyResult{}, err
			}
		}
		left -= len(doomed)
		if more {
			break
		}
	}
	return applyResult{more: more}, nil
}

// rowCursor is what sweptRows walks the rows with: a *bbolt.Cursor.
type rowCursor interface {
	Seek(seek []byte) (key, value []byte)
	Next() (key, value []byte)
}

// sweptRows returns at most limit rows under prefix whose rule is not kept,
// in key order, read through c, and whether more such rows follow.
func sweptRows(c rowCursor, prefix []byte, keep map[string]bool, limit int) (doomed [][]byte, more bool) {
	for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); {
		rule, _, found := bytes.Cut(k[len(prefix):], []byte{0})
		if found && keep[string(rule)] {
			// Past every row of the rule: its rule ID and a byte above
			// the separator.
			next := append(append(bytes.Clone(prefix), rule...), 1)
			k, _ = c.Seek(next)
			continue
		}
		if len(doomed) == limit {
			return doomed, true
		}
		doomed = append(doomed, bytes.Clone(k))
		k, _ = c.Next()
	}
	return doomed, false
}

// belowLevel15 is a ports.BelowLevelError, which wraps domain.ErrUnavailable,
// while a member of the metadata group does not know entry schema 15.
func (s *Store) belowLevel15() error {
	level, err := s.level()
	if err != nil {
		return err
	}
	if level < entrySchema15 {
		return &ports.BelowLevelError{At: int(level), Needs: ports.Level15, What: transformsOfVersion4}
	}
	return nil
}

var _ ports.TransformNumbers = (*Store)(nil)

// ClaimTransformNumbers implements ports.TransformNumbers.
func (s *Store) ClaimTransformNumbers(ctx context.Context, sourceBucket string, claims []bucket.TransformClaim) ([]uint64, error) {
	if err := s.belowLevel15(); err != nil {
		return nil, fmt.Errorf("raftmeta.ClaimTransformNumbers: %w", err)
	}
	if err := bucket.ValidateTransformClaims(claims); err != nil {
		return nil, fmt.Errorf("raftmeta.ClaimTransformNumbers: %w", err)
	}
	cmd := &transformClaimsCmd{Bucket: sourceBucket, Claims: make([]transformClaimRecord, len(claims))}
	for i, c := range claims {
		cmd.Claims[i] = transformClaimRecord{RuleID: c.RuleID, Item: c.Item, Key: c.Key, DataID: c.DataID}
	}
	result, err := s.propose(ctx, entry{Type: cmdClaimTransformNumbers, ClaimTransformNumbers: cmd})
	if err != nil {
		return nil, fmt.Errorf("raftmeta.ClaimTransformNumbers: %w", err)
	}
	if len(result.numbers) != len(claims) {
		return nil, fmt.Errorf("raftmeta.ClaimTransformNumbers: %w: %d numbers for %d claims", domain.ErrIntegrity, len(result.numbers), len(claims))
	}
	return result.numbers, nil
}

// SweepTransformNumbers implements ports.TransformNumbers.
func (s *Store) SweepTransformNumbers(ctx context.Context, sourceBucket string, keepRuleIDs []string, limit int) (bool, error) {
	if err := s.belowLevel15(); err != nil {
		return false, fmt.Errorf("raftmeta.SweepTransformNumbers: %w", err)
	}
	if err := bucket.ValidateTransformSweep(keepRuleIDs, limit); err != nil {
		return false, fmt.Errorf("raftmeta.SweepTransformNumbers: %w", err)
	}
	cmd := &transformSweepCmd{Bucket: sourceBucket, Keep: keepRuleIDs, Limit: limit}
	result, err := s.propose(ctx, entry{Type: cmdSweepTransformNumbers, SweepTransformNumbers: cmd})
	if err != nil {
		return false, fmt.Errorf("raftmeta.SweepTransformNumbers: %w", err)
	}
	return result.more, nil
}
