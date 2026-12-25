package raftmeta

import (
	"fmt"
	"strings"

	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/ports"
)

// Entry schema 18 (ADR-0056, ADR-0057): targets scoped to sub-buckets, and
// the audit records of notifications, made from the delivery report an
// acknowledgement of the outbox carries. One rise for both, so that no
// binary knows a part of it.
//
// What schema 18 changes:
//
//   - target.put may carry a target whose buckets list sub-buckets
//     ("<bucket>/<path>", delivery.ScopeEntry). The release of schema 17
//     refuses an entry with a slash (validPattern), so such an entry is of
//     schema 18 (versionOf), it is proposed only at level 18 (belowLevel18
//     in PutTarget, ErrUnavailable), and in an entry below 18 it is refused
//     where it is applied, as the release of schema 17 refuses it - every
//     member decides alike, and none stops. No new field was added for
//     them: one the release of 17 does not know would be dropped by its
//     decoder, and the target held as admitting its whole bucket.
//   - In a state of schema 18 a notification consumer whose target does not
//     admit the key of a change (delivery.Target.AdmitsKey) is given no row
//     (consumersOf): one read of the target record per matched target and
//     change. Below 18 no target lists a sub-bucket, and AdmitsKey answers
//     as Admits, which every document's targets do for their bucket; so the
//     rows are those schema 17 appends, and nothing is read.
//   - outbox.ack may carry a delivery report (ackReportRecord,
//     delivery.AckReport): one audit record is appended for each reported
//     item that is a row in (acked, upto] of the target as a notification
//     consumer, in the transaction that moves the cursor - exactly once,
//     however often the acknowledgement is made again, since the cursor
//     moved with the first. The record's time is the entry's, the leader's,
//     so every member computes the same chain. The release of schema 17
//     would drop the report and its trail would part from the others, so
//     such an entry is of schema 18, and one that claims an older schema
//     stops the state machine (decodeEntry).
//
// The first entry of schema 18 a state applies marks the state as schema 18:
// the release of schema 17 refuses to open it. No record of an older schema
// holds anything 18 reads differently, so nothing is rewritten.

// stateSchema18 is the state of ADR-0056 and ADR-0057: one that may hold
// targets scoped to sub-buckets and the audit records of notifications.
const stateSchema18 = 18

// scopedTargets is what needs level 18, in the words of a
// ports.BelowLevelError.
const scopedTargets = "targets list sub-buckets"

// ackReportRecord is a delivery.AckReport as an outbox.ack carries it: every
// field of an item but the class and the status, which are left out when
// empty, is always written.
type ackReportRecord struct {
	Node  string             `json:"node"`
	Mode  string             `json:"mode"`
	Items []reportItemRecord `json:"items"`
}

// reportItemRecord is a delivery.ReportItem; Seq is a place as
// delivery.Seq.String() writes it.
type reportItemRecord struct {
	Seq      string `json:"seq"`
	Attempts int    `json:"attempts"`
	Class    string `json:"class,omitempty"`
	Status   string `json:"status,omitempty"`
}

func reportToRecord(r delivery.AckReport) *ackReportRecord {
	record := &ackReportRecord{Node: r.Node, Mode: r.Mode, Items: make([]reportItemRecord, len(r.Items))}
	for i, item := range r.Items {
		record.Items[i] = reportItemRecord{Seq: item.Seq.String(), Attempts: item.Attempts, Class: string(item.Class), Status: item.Status}
	}
	return record
}

// toDomain reads the report; a place that is not written as one is an
// error that wraps domain.ErrInvalidArgument.
func (r ackReportRecord) toDomain() (delivery.AckReport, error) {
	report := delivery.AckReport{Node: r.Node, Mode: r.Mode, Items: make([]delivery.ReportItem, len(r.Items))}
	for i, item := range r.Items {
		seq, err := delivery.ParseSeq(item.Seq)
		if err != nil {
			return delivery.AckReport{}, fmt.Errorf("%w: delivery report: item %d names no row", domain.ErrInvalidArgument, i)
		}
		report.Items[i] = delivery.ReportItem{Seq: seq, Attempts: item.Attempts, Class: delivery.Class(item.Class), Status: item.Status}
	}
	return report, nil
}

// targetScoped reports whether a target record lists an entry with a slash
// (delivery.Target.HasSubBucketScope, by bytes).
func targetScoped(r *targetRecord) bool {
	if r == nil {
		return false
	}
	for _, entry := range r.Buckets {
		if strings.IndexByte(entry, '/') >= 0 {
			return true
		}
	}
	return false
}

// ofSchema18 reports whether an entry says what only schema 18 can: a target
// that lists a sub-bucket, or an acknowledgement with a delivery report.
func ofSchema18(e entry) bool {
	return e.PutTarget != nil && targetScoped(&e.PutTarget.Target) || e.AckOutbox != nil && e.AckOutbox.Report != nil
}

// refusedBelow18 is the refusal, where a target.put is applied, of a target
// that lists an entry with a slash in an entry below schema 18: the words of
// the refusal of the release of schema 17, which refuses it by
// delivery.Target.Validate.
func refusedBelow18(r *targetRecord) *applyResult {
	for i, entry := range r.Buckets {
		if strings.IndexByte(entry, '/') >= 0 {
			return refusal(domain.ErrInvalidArgument, "target: bucket %d of the list is no name or pattern of a bucket, or is there twice", i)
		}
	}
	return nil
}

// admittedConsumers returns the consumers of a change of key in the bucket
// named, without the notification consumers whose target does not admit the
// key (delivery.Target.AdmitsKey) - or is not there: in a state of schema 18
// only. Each target is read once.
func admittedConsumers(tx *bbolt.Tx, bucketName, key string, to []delivery.Consumer) ([]delivery.Consumer, error) {
	if len(to) == 0 || readStateSchema(tx) < stateSchema18 {
		return to, nil
	}
	kept := to[:0:0]
	for _, consumer := range to {
		if consumer.Kind != delivery.ConsumerNotification {
			kept = append(kept, consumer)
			continue
		}
		record, err := readTarget(tx, consumer.Target)
		if err != nil {
			return nil, err
		}
		if record != nil && record.toDomain().AdmitsKey(bucketName, key) {
			kept = append(kept, consumer)
		}
	}
	return kept, nil
}

// recordDeliveries appends the audit records of a delivery report to an
// acknowledgement of target that moved its cursor from was to upto: one for
// each item that is a row in (was, upto] which is still in the outbox and was
// for the target as a notification consumer, or that is gone from it -
// dropped at the bound while it was in hand, recorded as such
// (delivery.NotificationRecord with no row). In mode delivery.ReportFailures
// an item that was delivered is not recorded. Nothing of a target of kind s3,
// nor of the export of the audit trail (ADR-0057 items 5 and 6).
//
// It runs before the outbox is trimmed, in the transaction that moves the
// cursor. All of it is part of the replicated format.
func recordDeliveries(tx *bbolt.Tx, target *targetRecord, report delivery.AckReport, was, upto delivery.Seq, now applied) (applyResult, error) {
	var result applyResult
	kind := delivery.Kind(target.Kind)
	if !kind.Serves(delivery.ConsumerNotification) {
		return result, nil
	}
	domainTarget := target.toDomain()
	rows := tx.Bucket(outboxBucket())
	for _, item := range report.Items {
		if !item.Seq.After(was) || item.Seq.After(upto) {
			continue
		}
		if report.Mode == delivery.ReportFailures && item.Class == delivery.ClassNone {
			continue
		}
		var row *delivery.Item
		if rows != nil {
			at := item.Seq.Key()
			if raw := rows.Get(at[:]); raw != nil {
				stored, err := decodeItem(at[:], raw)
				if err != nil {
					return applyResult{}, err
				}
				if consumer, mine := stored.For(target.Name); !mine || consumer != delivery.ConsumerNotification {
					continue
				}
				row = &stored
			}
		}
		record := delivery.NotificationRecord(domainTarget, row, item, report.Node, now.at)
		if record.Validate() != nil {
			// NotificationRecord bounds every value; a record it could
			// not make valid is left out, by every member alike.
			continue
		}
		event, err := appendAudit(tx, *auditToRecord(record))
		if err != nil {
			return applyResult{}, err
		}
		result.events = append(result.events, event)
	}
	return result, nil
}

// belowLevel18 is a ports.BelowLevelError, which wraps domain.ErrUnavailable,
// while a member of the metadata group does not know entry schema 18.
func (s *Store) belowLevel18(what string) error {
	level, err := s.level()
	if err != nil {
		return err
	}
	if level < entrySchema18 {
		return &ports.BelowLevelError{At: int(level), Needs: ports.Level18, What: what}
	}
	return nil
}

// targetBelowLevel18 refuses a target that lists a sub-bucket below level
// 18; a target of whole buckets is not asked about the level.
func (s *Store) targetBelowLevel18(t delivery.Target) error {
	if !t.HasSubBucketScope() {
		return nil
	}
	return s.belowLevel18(scopedTargets)
}
