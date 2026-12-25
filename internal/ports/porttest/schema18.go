package porttest

import (
	"context"

	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/ports"
)

// What entry schema 18 adds (ADR-0056, ADR-0057), in memory and with the
// rules of the real store: targets scoped to sub-buckets, refused below
// ports.Level18 with a *ports.BelowLevelError; notification consumers whose
// target does not admit the key of a change given no row; and the audit
// records of the notifications an acknowledgement reports, appended to
// Audit when it is set.

// scopedTargets is what needs metadata level 18, in the words of the error.
const scopedTargets = "targets list sub-buckets"

// scopedBelowLevel18 refuses a target that lists a sub-bucket below level
// 18; the caller holds mu.
func (m *MemMetadata) scopedBelowLevel18(t delivery.Target) error {
	if level := m.level(); t.HasSubBucketScope() && level < ports.Level18 {
		return &ports.BelowLevelError{At: level, Needs: ports.Level18, What: scopedTargets}
	}
	return nil
}

// admitted returns the consumers without the notification consumers whose
// target does not admit the key, or is not there - from level 18; the caller
// holds mu.
func (m *MemMetadata) admitted(bucketName, key string, to []delivery.Consumer) []delivery.Consumer {
	if m.level() < ports.Level18 {
		return to
	}
	kept := to[:0:0]
	for _, consumer := range to {
		target, ok := m.targets[consumer.Target]
		if consumer.Kind != delivery.ConsumerNotification || ok && target.AdmitsKey(bucketName, key) {
			kept = append(kept, consumer)
		}
	}
	return kept
}

// recordDeliveries appends to Audit the record of each item of a report that
// is a row in (was, upto] for the target as a notification consumer, or a
// row that is gone; in mode delivery.ReportFailures not those delivered.
// Nothing of a target of kind s3. The caller holds mu, before the outbox is
// trimmed.
func (m *MemMetadata) recordDeliveries(ctx context.Context, target delivery.Target, report delivery.AckReport, was, upto delivery.Seq) error {
	if m.Audit == nil || !target.Kind.Serves(delivery.ConsumerNotification) {
		return nil
	}
	for _, item := range report.Items {
		if !item.Seq.After(was) || item.Seq.After(upto) || report.Mode == delivery.ReportFailures && item.Class == delivery.ClassNone {
			continue
		}
		var row *delivery.Item
		for i := range m.outbox {
			if m.outbox[i].Seq == item.Seq {
				stored := m.outbox[i].Clone()
				row = &stored
				break
			}
		}
		if row != nil {
			if consumer, mine := row.For(target.Name); !mine || consumer != delivery.ConsumerNotification {
				continue
			}
		}
		record := delivery.NotificationRecord(target, row, item, report.Node, m.now())
		if record.Validate() != nil {
			continue
		}
		if err := m.Audit.AppendAudit(ctx, record); err != nil {
			return err
		}
	}
	return nil
}
