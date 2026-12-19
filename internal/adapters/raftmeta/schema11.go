package raftmeta

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/delivery"
)

// Entry schema 11 (ADR-0043, ADR-0044): sub-buckets without a limit, name
// transformations, and a put made only if its key holds no live object.
//
// What schema 11 changes:
//
//   - In a state of schema 11 a subbucket.put creates a sub-bucket whatever
//     the number its bucket has (subbuckets.go); in a state below it the
//     eleventh is refused, whatever the schema byte of the entry.
//   - bucket.config.put of schema 11 takes the kind "transformations": a
//     document in the canonical form of bucket.ParseTransformations, of a
//     bucket whose name an outbox row can carry. The first one a bucket is
//     given makes the cursor "t:<bucket>" in "outboxcursor", where the rows
//     of the transformations begin; removing the document removes it, and
//     so does deleting the bucket.
//   - object.put and upload.complete of a version that is no replica, in a
//     bucket that has transformations, append to the outbox a row with the
//     consumer "t:<bucket>" (outbox.go, commitVersion), whatever their
//     schema byte: such a document exists only in a state of schema 11. A
//     delete marker, a delete and a change of tags or of a lock append none
//     for it.
//   - outbox.ack of schema 11 takes the cursor "t:<bucket>": no results, no
//     audit trail.
//   - object.put of schema 11 says "if_absent": the version is committed
//     only if its key holds no live object - no current version, or a
//     delete marker as the newest - otherwise domain.ErrPreconditionFailed
//     (versions.go).
//
// What follows the state's schema rather than the entry's is deterministic:
// the state's schema is replicated, raised in log order by the first entry
// of schema 11 before that entry is applied, and the release of schema 10
// cannot open a state of schema 11 - every member that applies an entry to
// such a state decides alike. It also means that an entry a proposer, or a
// leader that has not yet applied all that was committed, wrote in an older
// schema is applied by the rules of 11 once the state is of 11.
//
// The first entry of schema 11 a state applies marks the state as schema 11
// (enterSchema11): the release of schema 10 refuses to open it. Schema 9 is
// reserved and never written.

// stateSchema11 is the state of ADR-0043: one that may hold more than
// bucket.MaxSubBuckets sub-buckets a bucket, transformations and their
// cursors.
const stateSchema11 = 11

// ofSchema11 reports whether an entry says what only schema 11 can: a put
// if absent, the kind of configuration of the transformations, or an
// acknowledgement of their cursor.
func ofSchema11(e entry) bool {
	switch {
	case e.PutObject != nil && e.PutObject.IfAbsent,
		e.SetBucketConfig != nil && e.SetBucketConfig.Kind == bucket.ConfigTransformations,
		e.AckOutbox != nil && transformCursor(e.AckOutbox.Target):
		return true
	}
	return false
}

// transformConsumer returns the consumer of the rows of a bucket's
// transformations; its String is the name of their cursor.
func transformConsumer(bucketName string) delivery.Consumer {
	return delivery.Consumer{Kind: delivery.ConsumerTransform, Target: bucketName}
}

// transformCursor reports whether the name of a cursor is that of the
// transformations of a bucket: "t:<bucket>". No target can be so named
// (delivery.ValidateTargetName).
func transformCursor(name string) bool {
	consumer, err := delivery.ParseConsumer(name)
	return err == nil && consumer.Kind == delivery.ConsumerTransform
}

// cursorOf returns the name of the cursor of a consumer: its target, or for
// the transformations of a bucket "t:<bucket>".
func cursorOf(c delivery.Consumer) string {
	if c.Kind == delivery.ConsumerTransform {
		return c.String()
	}
	return c.Target
}

// transformationsOf returns the transformations document of a bucket, or
// nil. In a state no entry of schema 11 was applied to there is none,
// whatever the record of the bucket holds: such a document is made by a
// bucket.config.put of schema 11 and by nothing else, and what a
// bucket.create of an older schema carried under the name is bytes the
// release of that schema stored and never read (enterSchema11 removes them).
func transformationsOf(tx *bbolt.Tx, b *bucketRecord) []byte {
	document := b.Config[bucket.ConfigTransformations]
	if len(document) == 0 || readStateSchema(tx) < stateSchema11 {
		return nil
	}
	return document
}

// checkTransformations reports, as a refusal, whether a transformations
// document cannot become the bucket's: one that bucket.ParseTransformations
// does not read, or does not write back byte for byte, or of a bucket whose
// name a row of the outbox cannot carry, or of version 2 (a rule into a
// sub-bucket, ADR-0045) in an entry or a state below schema 12, or of
// version 3 (a rule with a target prefix or suffix, PLAN Goal AQ) in an
// entry or a state below schema 14, or of version 4 (a name builder, a
// target template or nested sub-buckets left out, PLAN Goal AS) in an entry
// or a state below schema 15. No document removes them and is always
// allowed. All of it is part of the replicated format.
func checkTransformations(tx *bbolt.Tx, b *bucketRecord, document []byte, now applied) *applyResult {
	if len(document) == 0 {
		return nil
	}
	if _, err := delivery.ParseConsumer(transformConsumer(b.Name).String()); err != nil {
		return refusal(domain.ErrInvalidArgument, "bucket %s cannot have transformations", b.Name)
	}
	parsed, err := bucket.ParseTransformations(document)
	if err != nil {
		return unreadDocument(bucket.ConfigTransformations, err)
	}
	if canonical, err := parsed.Document(); err != nil || !bytes.Equal(canonical, document) {
		return refusal(domain.ErrInvalidArgument, "a %s document that is not in its canonical form", bucket.ConfigTransformations)
	}
	if parsed.Version == bucket.TransformationsVersion2 && (now.schema < entrySchema12 || readStateSchema(tx) < stateSchema12) {
		// A document of version 2 - a rule into a sub-bucket - is entry
		// schema 12's (ADR-0045): below it every member refuses it alike,
		// as a member of schema 11 does. (An entry of schema 12 raised the
		// state before it is applied; the state is asked as well, so that
		// the rule reads as it is said.)
		return refusal(domain.ErrInvalidArgument, "a %s document of version %d needs metadata entry schema %d", bucket.ConfigTransformations, parsed.Version, entrySchema12)
	}
	if parsed.Version == bucket.TransformationsVersion3 && (now.schema < entrySchema14 || readStateSchema(tx) < stateSchema14) {
		// And a document of version 3 - a rule with a target prefix or
		// suffix - is entry schema 14's (PLAN Goal AQ): a member of 13
		// does not read it, so below 14 every member refuses it alike.
		return refusal(domain.ErrInvalidArgument, "a %s document of version %d needs metadata entry schema %d", bucket.ConfigTransformations, parsed.Version, entrySchema14)
	}
	if parsed.Version == bucket.TransformationsVersion4 && (now.schema < entrySchema15 || readStateSchema(tx) < stateSchema15) {
		// And a document of version 4 - a name builder, a target template
		// or nested sub-buckets left out - is entry schema 15's (PLAN Goal
		// AS): a member of 14 does not read it, so below 15 every member
		// refuses it alike.
		return refusal(domain.ErrInvalidArgument, "a %s document of version %d needs metadata entry schema %d", bucket.ConfigTransformations, parsed.Version, entrySchema15)
	}
	return nil
}

// keepTransformCursor makes the cursor of a bucket's transformations when it
// is given its first document, beginning at this entry, and removes it - and
// cuts the outbox, as the deletion of a target does - when the document is
// removed.
func keepTransformCursor(tx *bbolt.Tx, bucketName string, document []byte, now applied) error {
	name := transformConsumer(bucketName).String()
	_, defined, err := readCursor(tx, name)
	if err != nil {
		return err
	}
	switch {
	case len(document) > 0 && !defined:
		here := delivery.Seq{Index: now.index}
		return writeCursor(tx, delivery.Cursor{Target: name, From: here, Acked: here})
	case len(document) == 0 && defined:
		return dropTransformCursor(tx, bucketName)
	}
	return nil
}

// dropTransformCursor removes the cursor of a bucket's transformations, if
// it has one, and cuts the rows no cursor waits for any more.
func dropTransformCursor(tx *bbolt.Tx, bucketName string) error {
	cursors := tx.Bucket(outboxCursorBucket())
	if cursors == nil {
		return nil
	}
	name := []byte(transformConsumer(bucketName).String())
	if cursors.Get(name) == nil {
		return nil
	}
	if err := cursors.Delete(name); err != nil {
		return err
	}
	return trimOutbox(tx)
}

// applyAckTransform is outbox.ack of the cursor of a bucket's
// transformations (schema 11): refused for a cursor that is not there, and
// for results, which are of replication; an acknowledgement beyond the
// newest row counts as that row; the cursor moves forward only; then the
// rows every cursor has passed are cut.
func applyAckTransform(tx *bbolt.Tx, cmd ackOutboxCmd) (applyResult, error) {
	cursor, defined, err := readCursor(tx, cmd.Target)
	switch {
	case err != nil:
		return applyResult{}, err
	case !defined:
		return refuse(domain.ErrEntityNotFound, "the cursor %s", cmd.Target)
	case len(cmd.Results) > 0:
		return refuse(domain.ErrInvalidArgument, "results are of replication, and %s is not another deployment", cmd.Target)
	}
	upto, err := delivery.ParseSeq(cmd.Upto)
	if err != nil {
		return applyResult{err: err}, nil
	}
	last, rows, err := lastRow(tx)
	if err != nil {
		return applyResult{}, err
	}
	if !rows {
		last = cursor.Acked
	}
	if upto.After(last) {
		upto = last
	}
	if next := cursor.Advanced(upto, 0); next != cursor {
		if err := writeCursor(tx, next); err != nil {
			return applyResult{}, err
		}
	}
	return applyResult{}, trimOutbox(tx)
}

// enterSchema11 marks the state as holding what only schema 11 can express,
// when the first entry of schema 11 is applied to it. From here on the kind
// "transformations" means something, so whatever a bucket record holds under
// its name goes first: no bucket.config.put below schema 11 stores it, but a
// bucket.create of schema 2 to 10 stores the configuration its entry
// carries, of any kind, and the release of schema 10 applies such an entry
// alike. No proposer ever wrote one. It reads every bucket record once, in
// the one transaction that makes the state schema 11, as enterSchema5 does.
func enterSchema11(tx *bbolt.Tx) error {
	if readStateSchema(tx) >= stateSchema11 {
		return nil
	}
	buckets := tx.Bucket(bucketsBucket())
	cleaned := map[string][]byte{}
	err := buckets.ForEach(func(name, raw []byte) error {
		var b bucketRecord
		if err := json.Unmarshal(raw, &b); err != nil {
			return fmt.Errorf("%w: stored bucket: %w", domain.ErrIntegrity, err)
		}
		if !stripTransformations(&b) {
			return nil
		}
		data, err := json.Marshal(b)
		if err != nil {
			return err
		}
		cleaned[string(name)] = data
		return nil
	})
	if err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(cleaned)) {
		if err := buckets.Put([]byte(name), cleaned[name]); err != nil {
			return err
		}
	}
	return raiseStateSchema(tx, stateSchema11)
}

// stripTransformations takes the kind of schema 11 out of the configuration
// of a bucket record, and reports whether it was there.
func stripTransformations(b *bucketRecord) bool {
	if _, there := b.Config[bucket.ConfigTransformations]; !there {
		return false
	}
	delete(b.Config, bucket.ConfigTransformations)
	if len(b.Config) == 0 {
		b.Config = nil
	}
	return true
}

// transformedBy reports whether a row is for the cursor named: the
// transformations of its bucket, when the name is "t:<bucket>".
func transformedBy(item delivery.Item, cursor string) bool {
	bucketName, found := strings.CutPrefix(cursor, string(delivery.ConsumerTransform)+":")
	return found && item.Bucket == bucketName && item.Transformed()
}
