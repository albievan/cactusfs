package porttest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/ports"
)

// Schema18 is everything the contract of entry schema 18 exercises
// (ADR-0056, ADR-0057): the targets, the outbox and the audit trail of
// schema 5, and the metadata level.
type Schema18 interface {
	Schema5
	Leveled
}

// schema18Scene is a store with the bucket "photos", the webhook "hook"
// scoped to its sub-bucket "2026" and the NATS server "bus" open to the
// whole bucket, both named by the bucket's notification rules.
func schema18Scene(t *testing.T, s Schema18) {
	t.Helper()
	ctx := context.Background()
	if err := s.CreateBucket(ctx, bucket.Bucket{Name: "photos", CreatedAt: contractTime}); err != nil {
		t.Fatal(err)
	}
	hook := SampleTarget("hook", delivery.KindWebhook)
	hook.Buckets = []string{"photos/2026", "logs"}
	bus := SampleTarget("bus", delivery.KindNATS)
	bus.Buckets = []string{"photos"}
	for _, target := range []delivery.Target{hook, bus} {
		if err := s.PutTarget(ctx, target, audit.Record{}); err != nil {
			t.Fatalf("PutTarget %s: %v", target.Name, err)
		}
	}
	document, err := bucket.NotificationConfig{Rules: []bucket.NotificationRule{
		{ID: "hook", Target: "hook", As: bucket.NotifyAsQueue, On: []delivery.Event{delivery.EventPut}},
		{ID: "bus", Target: "bus", As: bucket.NotifyAsQueue, On: []delivery.Event{delivery.EventPut}},
	}}.Document()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigNotification, document); err != nil {
		t.Fatalf("SetBucketConfig: %v", err)
	}
}

// notificationRecords returns the records of the trail of the actions of
// notifications after a sequence.
func notificationRecords(ctx context.Context, t *testing.T, s ports.AuditLog, after uint64) []audit.Record {
	t.Helper()
	records, err := s.ListAudit(ctx, after, ports.MaxAuditPage)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(records, func(r audit.Record) bool { return !strings.HasPrefix(r.Action, "notification:") })
}

// Schema18Contract is the behaviour every store of entry schema 18 must
// have. open returns a new, empty store every member of whose cluster knows
// entry schema 18.
func Schema18Contract(t *testing.T, open func(t *testing.T) Schema18) {
	t.Helper()
	ctx := context.Background()
	opened := func(t *testing.T) Schema18 {
		t.Helper()
		s := open(t)
		if level := levelOf(t, s); level < ports.Level18 {
			t.Fatalf("the store is at metadata level %d: this contract is of level %d", level, ports.Level18)
		}
		schema18Scene(t, s)
		return s
	}

	t.Run("a target scoped to a sub-bucket is told of the keys under it", func(t *testing.T) {
		t.Parallel()
		s := opened(t)
		got, err := s.GetTarget(ctx, "hook")
		if err != nil || !slices.Equal(got.Buckets, []string{"photos/2026", "logs"}) {
			t.Fatalf("GetTarget(hook) = %v, %v", got.Buckets, err)
		}
		for i, key := range []string{"2026/a.jpg", "2025/b.jpg", "2026", "2026x/c.jpg", "2026/june/d.jpg"} {
			if _, err := s.PutVersion(ctx, SampleVersion("photos", key, byte(i+1))); err != nil {
				t.Fatalf("PutVersion %s: %v", key, err)
			}
		}
		read := func(target string) []string {
			items, _, err := s.ReadOutbox(ctx, target, delivery.Seq{}, delivery.MaxOutboxRead)
			if err != nil {
				t.Fatal(err)
			}
			keys := make([]string, len(items))
			for i, item := range items {
				keys[i] = item.Key
			}
			return keys
		}
		if got := read("hook"); !slices.Equal(got, []string{"2026/a.jpg", "2026/june/d.jpg"}) {
			t.Errorf("the scoped webhook is told of %v", got)
		}
		if got := read("bus"); len(got) != 5 {
			t.Errorf("the target of the whole bucket is told of %v", got)
		}
		// Narrowed further while the bucket's rules name it: the documents
		// stay, and what comes after is judged by the new list.
		narrowed := SampleTarget("hook", delivery.KindWebhook)
		narrowed.Buckets = []string{"photos/2026/june"}
		if err := s.PutTarget(ctx, narrowed, audit.Record{}); err != nil {
			t.Fatalf("a narrowing to a deeper sub-bucket = %v", err)
		}
		moved := narrowed
		moved.Buckets = []string{"logs/2026"}
		if err := s.PutTarget(ctx, moved, audit.Record{}); !errors.Is(err, domain.ErrEntityInUse) {
			t.Errorf("a target scoped away from the bucket that names it = %v, want %v", err, domain.ErrEntityInUse)
		}
		if _, err := s.PutVersion(ctx, SampleVersion("photos", "2026/e.jpg", 9)); err != nil {
			t.Fatal(err)
		}
		if got := read("hook"); slices.Contains(got, "2026/e.jpg") {
			t.Errorf("after the narrowing the webhook is told of %v", got)
		}
		site := SampleTarget("site-b", delivery.KindS3)
		site.Buckets = []string{"photos/2026"}
		if err := s.PutTarget(ctx, site, audit.Record{}); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("another deployment scoped to a sub-bucket = %v, want %v", err, domain.ErrInvalidArgument)
		}
	})

	t.Run("each notification acknowledged is recorded once", func(t *testing.T) {
		t.Parallel()
		s := opened(t)
		for i, key := range []string{"2026/a.jpg", "2026/b.jpg", "2026/c.jpg"} {
			if _, err := s.PutVersion(ctx, SampleVersion("photos", key, byte(i+1))); err != nil {
				t.Fatal(err)
			}
		}
		items, _, err := s.ReadOutbox(ctx, "hook", delivery.Seq{}, delivery.MaxOutboxRead)
		if err != nil || len(items) != 3 {
			t.Fatalf("ReadOutbox(hook) = %d items, %v", len(items), err)
		}
		before, err := s.LatestAuditSequence(ctx)
		if err != nil {
			t.Fatal(err)
		}
		report := &delivery.AckReport{Node: "m1", Mode: delivery.ReportEach, Items: []delivery.ReportItem{
			{Seq: items[0].Seq, Attempts: 1, Status: delivery.Status2xx},
			{Seq: items[1].Seq, Attempts: 3, Class: delivery.ClassRejected, Status: delivery.Status4xx},
			{Seq: items[2].Seq, Attempts: 1, Status: delivery.Status2xx},
		}}
		// The first two only: the third is beyond what is acknowledged, and
		// is recorded with the acknowledgement that passes it.
		acked, err := s.AckOutbox(ctx, "hook", items[1].Seq, 0, nil, report)
		if err != nil || !acked.Recorded {
			t.Fatalf("AckOutbox with a report = %+v, %v", acked, err)
		}
		records := notificationRecords(ctx, t, s, before)
		if len(records) != 2 {
			t.Fatalf("%d records of notifications, want 2: %+v", len(records), records)
		}
		first, second := records[0], records[1]
		if first.Action != delivery.ActionNotificationDelivered || first.Outcome != audit.Succeeded || first.Actor != "system" ||
			first.Resource != "arn:cactusfs:admin:::target/hook" || first.Details["key"] != "2026/a.jpg" || first.Details["bucket"] != "photos" ||
			first.Details["endpoint"] != "https://hooks.example.com" || first.Details["endpoint_path_set"] != "true" ||
			first.Details["status"] != delivery.Status2xx || first.Details["node"] != "m1" || first.Details["event_id"] != items[0].Seq.String() {
			t.Errorf("the record of a notification delivered = %+v", first)
		}
		if second.Action != delivery.ActionNotificationRefused || second.Details["attempts"] != "3" || second.Details["class"] != string(delivery.ClassRejected) {
			t.Errorf("the record of a notification refused = %+v", second)
		}
		for _, r := range records {
			for _, value := range r.Details {
				if strings.Contains(value, "sealed") {
					t.Errorf("a record holds what is sealed: %+v", r)
				}
			}
		}
		// The same acknowledgement again, as a new leader makes it: nothing.
		if _, err := s.AckOutbox(ctx, "hook", items[1].Seq, 0, nil, report); err != nil {
			t.Fatal(err)
		}
		if got := notificationRecords(ctx, t, s, before); len(got) != 2 {
			t.Errorf("an acknowledgement made again wrote %d records, want none more", len(got)-2)
		}
		// In mode failures only what was not delivered is recorded.
		failures := *report
		failures.Mode = delivery.ReportFailures
		if _, err := s.AckOutbox(ctx, "hook", items[2].Seq, 0, nil, &failures); err != nil {
			t.Fatal(err)
		}
		if got := notificationRecords(ctx, t, s, before); len(got) != 2 {
			t.Errorf("in mode failures a delivered notification was recorded: %d records", len(got))
		}
		// A report that cannot be applied refuses the acknowledgement whole.
		bad := &delivery.AckReport{Node: "M1!", Mode: delivery.ReportEach}
		if _, err := s.AckOutbox(ctx, "bus", items[2].Seq, 0, nil, bad); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("a report of no node = %v, want %v", err, domain.ErrInvalidArgument)
		}
	})

	t.Run("the rows of others and of no notification are not recorded", func(t *testing.T) {
		t.Parallel()
		s := opened(t)
		if _, err := s.PutVersion(ctx, SampleVersion("photos", "2025/x.jpg", 1)); err != nil {
			t.Fatal(err)
		}
		items, _, err := s.ReadOutbox(ctx, "bus", delivery.Seq{}, delivery.MaxOutboxRead)
		if err != nil || len(items) != 1 {
			t.Fatalf("ReadOutbox(bus) = %v, %v", items, err)
		}
		before, err := s.LatestAuditSequence(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// The row is the bus's alone: reported for the hook, it is passed.
		report := &delivery.AckReport{Node: "m1", Mode: delivery.ReportEach, Items: []delivery.ReportItem{{Seq: items[0].Seq, Attempts: 1, Status: delivery.Status2xx}}}
		if _, err := s.AckOutbox(ctx, "hook", items[0].Seq, 0, nil, report); err != nil {
			t.Fatal(err)
		}
		if got := notificationRecords(ctx, t, s, before); len(got) != 0 {
			t.Errorf("a row of another target was recorded: %+v", got)
		}
		report.Items[0].Status = delivery.StatusAck
		if _, err := s.AckOutbox(ctx, "bus", items[0].Seq, 0, nil, report); err != nil {
			t.Fatal(err)
		}
		got := notificationRecords(ctx, t, s, before)
		if len(got) != 1 || got[0].Details["kind"] != string(delivery.KindNATS) || got[0].Details["status"] != delivery.StatusAck ||
			got[0].Details["endpoint"] != "tls://nats.example.com:4222" {
			t.Errorf("the record of the bus = %+v", got)
		}
		for _, value := range got[0].Details {
			if strings.Contains(value, "cactusfs.events") {
				t.Errorf("the record names the subject: %+v", got[0])
			}
		}
	})
}

// BelowLevel18Contract is what a store whose cluster is below metadata
// level 18 must do: refuse a target that lists a sub-bucket with a
// *ports.BelowLevelError, changing nothing, and make an acknowledgement
// without its report, recording nothing.
func BelowLevel18Contract(t *testing.T, open func(t *testing.T) Schema18) {
	t.Helper()
	ctx := context.Background()
	s := open(t)
	if level := levelOf(t, s); level >= ports.Level18 {
		t.Fatalf("the store is at metadata level %d: this contract is of a level below %d", level, ports.Level18)
	}
	if err := s.CreateBucket(ctx, bucket.Bucket{Name: "photos", CreatedAt: contractTime}); err != nil {
		t.Fatal(err)
	}
	scoped := SampleTarget("hook", delivery.KindWebhook)
	scoped.Buckets = []string{"photos/2026"}
	for what, err := range map[string]error{
		"PutTarget":   s.PutTarget(ctx, scoped, audit.Record{}),
		"PutTargetIf": s.PutTargetIf(ctx, scoped, ports.TargetRead{Absent: true}, audit.Record{}),
	} {
		var below *ports.BelowLevelError
		if !errors.Is(err, domain.ErrUnavailable) || !errors.As(err, &below) || below.Needs != ports.Level18 {
			t.Errorf("%s of a scoped target = %v, want a %v of level %d", what, err, domain.ErrUnavailable, ports.Level18)
		}
	}
	if _, err := s.GetTarget(ctx, "hook"); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("a refused target is there: %v", err)
	}
	whole := SampleTarget("hook", delivery.KindWebhook)
	whole.Buckets = []string{"photos"}
	if err := s.PutTarget(ctx, whole, audit.Record{}); err != nil {
		t.Fatalf("a target of whole buckets below level 18 = %v", err)
	}
	document, err := bucket.NotificationConfig{Rules: []bucket.NotificationRule{
		{ID: "hook", Target: "hook", As: bucket.NotifyAsQueue, On: []delivery.Event{delivery.EventPut}},
	}}.Document()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigNotification, document); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutVersion(ctx, SampleVersion("photos", "a.jpg", 1)); err != nil {
		t.Fatal(err)
	}
	items, _, err := s.ReadOutbox(ctx, "hook", delivery.Seq{}, delivery.MaxOutboxRead)
	if err != nil || len(items) != 1 {
		t.Fatalf("ReadOutbox = %v, %v", items, err)
	}
	before, err := s.LatestAuditSequence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	report := &delivery.AckReport{Node: "m1", Mode: delivery.ReportEach, Items: []delivery.ReportItem{{Seq: items[0].Seq, Attempts: 1, Status: delivery.Status2xx}}}
	acked, err := s.AckOutbox(ctx, "hook", items[0].Seq, 0, nil, report)
	if err != nil || acked.Recorded {
		t.Fatalf("an acknowledgement with a report below level 18 = %+v, %v; want it made, not recorded", acked, err)
	}
	if got := notificationRecords(ctx, t, s, before); len(got) != 0 {
		t.Errorf("below level 18 a notification was recorded: %+v", got)
	}
	cursors, err := s.OutboxCursors(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cursors.Cursors {
		if c.Target == "hook" && c.Acked != items[0].Seq {
			t.Errorf("the cursor is at %s, want %s", c.Acked, items[0].Seq)
		}
	}
}
