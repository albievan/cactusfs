package app_test

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// reportWorld is a worker over a fake outbox and deliverer with an audit
// trail and a node ID, in a synctest bubble: what it reports and what it
// records of failures are what the tests look at.
type reportWorld struct {
	outbox    *fakeOutbox
	deliverer *fakeDeliverer
	worker    *app.DeliveryWorker
	auditor   *app.Auditor
	trail     *porttest.MemIAM
	active    *atomic.Bool
}

func newReportWorld(outbox *fakeOutbox, deliverer *fakeDeliverer, mode string, exporter *app.AuditExporter) *reportWorld {
	w := &reportWorld{outbox: outbox, deliverer: deliverer, trail: porttest.NewMemIAM(), active: &atomic.Bool{}}
	w.active.Store(true)
	logger := slog.New(slog.DiscardHandler)
	w.auditor = app.NewAuditor(w.trail, bubbleClock{}, logger)
	cfg := app.DeliveryWorkerConfig{
		Targets: outbox, Outbox: outbox, Active: w.active.Load, Clock: bubbleClock{}, Logger: logger,
		Deliverers: map[delivery.ConsumerKind]app.Deliverer{
			delivery.ConsumerNotification: deliverer, delivery.ConsumerReplication: deliverer,
		},
		Auditor: w.auditor, NodeID: "m1", NotificationAudit: mode,
	}
	if exporter != nil {
		cfg.AuditExport = exporter
	}
	w.worker = app.NewDeliveryWorker(cfg)
	return w
}

func (w *reportWorld) run(t *testing.T) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	auditCtx, stopAuditing := context.WithCancel(t.Context())
	var working, auditing sync.WaitGroup
	working.Go(func() { w.worker.Run(ctx) })
	auditing.Go(func() { w.auditor.Run(auditCtx) })
	return func() {
		cancel()
		working.Wait()
		stopAuditing()
		auditing.Wait()
	}
}

// failures returns the actions of the records of failures of the trail, in
// order, with their counts of what was held back.
func (w *reportWorld) failures(t *testing.T) []string {
	t.Helper()
	w.auditor.Flush(t.Context())
	records, err := w.trail.ListAudit(t.Context(), 0, ports.MaxAuditPage)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range records {
		if r.Action == delivery.ActionNotificationFailed || r.Action == delivery.ActionNotificationStalled {
			if r.Outcome != audit.Failed || r.Actor != "system" || r.Details["node"] != "m1" || r.Details["endpoint"] == "" {
				t.Errorf("a record of a failure is %+v", r)
			}
			// The origin of the endpoint is told, and nothing else of it.
			for key, value := range r.Details {
				if key != "endpoint" && strings.Contains(value, deliveryMark) {
					t.Errorf("a record of a failure holds the mark in %s: %v", key, r.Details)
				}
			}
			out = append(out, r.Action+"/"+r.Details["class"]+"/"+r.Details["suppressed"]+r.Details["stream"])
		}
	}
	return out
}

// reports returns the items the acknowledgements of a target reported, in
// order, as "index:attempts:class:status".
func reports(acks []ackCall, target string) (items []string, modes []string) {
	for _, a := range acks {
		if a.target != target || a.report == nil {
			continue
		}
		modes = append(modes, a.report.Mode)
		for _, item := range a.report.Items {
			items = append(items, fmt.Sprintf("%d:%d:%s:%s", item.Seq.Index, item.Attempts, item.Class, item.Status))
		}
	}
	return items, modes
}

// TestDeliveryReportsWhatItDelivered: the acknowledgement of a target's
// notifications reports each item once, with its attempts, its class and
// the class of the status - 2xx for a webhook, ack for NATS - from this
// node; in mode failures only the items not delivered; replication is never
// reported; an item a failed acknowledgement reported is reported again
// with the next.
func TestDeliveryReportsWhatItDelivered(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		kind     delivery.Kind
		consumer delivery.ConsumerKind
		mode     string
		answer   func(item delivery.Item, attempt int) (object.ReplicationStatus, error)
		// ackFails fails the first acknowledgement.
		ackFails bool
		want     []string
	}{
		"each, a webhook": {
			kind: delivery.KindWebhook, consumer: delivery.ConsumerNotification,
			answer: func(item delivery.Item, attempt int) (object.ReplicationStatus, error) {
				switch {
				case item.Seq.Index == 2 && attempt < 3:
					return "", &delivery.Error{Class: delivery.ClassServer, Cause: fmt.Errorf("503 %s", deliveryMark), Status: 5}
				case item.Seq.Index == 3:
					return "", &delivery.Error{Class: delivery.ClassRejected, Cause: fmt.Errorf("400 %s", deliveryMark), Status: 4}
				case item.Seq.Index == 4:
					return "", failing(delivery.ClassSSEC)
				}
				return "", nil
			},
			want: []string{"1:1::2xx", "2:3::2xx", "3:1:rejected:4xx", "4:0:sse_c:", "5:1::2xx"},
		},
		"each, NATS": {
			kind: delivery.KindNATS, consumer: delivery.ConsumerNotification,
			want: []string{"1:1::ack", "2:1::ack", "3:1::ack", "4:1::ack", "5:1::ack"},
		},
		"failures": {
			kind: delivery.KindWebhook, consumer: delivery.ConsumerNotification, mode: delivery.ReportFailures,
			answer: func(item delivery.Item, _ int) (object.ReplicationStatus, error) {
				if item.Seq.Index == 3 {
					return "", &delivery.Error{Class: delivery.ClassRejected, Cause: fmt.Errorf("410 %s", deliveryMark), Status: 4}
				}
				return "", nil
			},
			want: []string{"3:1:rejected:4xx"},
		},
		"replication is not reported": {
			kind: delivery.KindS3, consumer: delivery.ConsumerReplication,
		},
		"kept through a failed acknowledgement": {
			kind: delivery.KindWebhook, consumer: delivery.ConsumerNotification, ackFails: true,
			want: []string{"1:1::2xx", "2:1::2xx", "3:1::2xx", "4:1::2xx", "5:1::2xx"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				outbox := newFakeOutbox()
				outbox.define("hook", tt.kind)
				outbox.append(5, delivery.Consumer{Kind: tt.consumer, Target: "hook"})
				if tt.ackFails {
					outbox.ackFails = fmt.Errorf("raft: %w", context.DeadlineExceeded)
				}
				w := newReportWorld(outbox, &fakeDeliverer{answer: tt.answer}, tt.mode, nil)
				stop := w.run(t)
				if tt.ackFails {
					time.Sleep(3 * time.Second)
					synctest.Wait()
					outbox.mu.Lock()
					outbox.ackFails = nil
					outbox.mu.Unlock()
				}
				time.Sleep(time.Minute)
				synctest.Wait()
				stop()
				acks := outbox.acked()
				items, modes := reports(acks, "hook")
				if tt.ackFails {
					// What the failed acknowledgement reported is in the
					// one that went through; the failed one is not kept
					// by the fake.
					items = dedupe(items)
				}
				if !slices.Equal(items, tt.want) {
					t.Errorf("reported %v, want %v", items, tt.want)
				}
				wantMode := delivery.ReportEach
				if tt.mode != "" {
					wantMode = tt.mode
				}
				for _, mode := range modes {
					if mode != wantMode {
						t.Errorf("a report of mode %q, want %q", mode, wantMode)
					}
				}
				for _, a := range acks {
					if a.report != nil && a.report.Node != "m1" {
						t.Errorf("a report of node %q", a.report.Node)
					}
				}
				if c := outbox.cursor("hook"); c.Acked.Index != 5 {
					t.Errorf("cursor at %v", c.Acked)
				}
			})
		})
	}
}

// TestARefusedReportDoesNotHoldDelivery: a report the store refuses as
// invalid does not hold the target (ADR-0057: delivery does not wait for the
// trail) - each acknowledgement is made once more without it, and every item
// is acknowledged and none sent again.
func TestARefusedReportDoesNotHoldDelivery(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		outbox := newFakeOutbox()
		outbox.define("hook", delivery.KindWebhook)
		outbox.append(5, delivery.Consumer{Kind: delivery.ConsumerNotification, Target: "hook"})
		outbox.refuseReports = true
		deliverer := &fakeDeliverer{}
		w := newReportWorld(outbox, deliverer, delivery.ReportEach, nil)
		stop := w.run(t)
		time.Sleep(time.Minute)
		synctest.Wait()
		stop()
		if c := outbox.cursor("hook"); c.Acked.Index != 5 {
			t.Errorf("cursor at %v, want every item acknowledged", c.Acked)
		}
		acks := outbox.acked()
		if len(acks) == 0 {
			t.Fatal("nothing was acknowledged")
		}
		for _, a := range acks {
			if a.report != nil {
				t.Errorf("an acknowledgement the store took carries a report: %+v", a.report)
			}
		}
		if sent := deliverer.calls(); len(sent) != 5 {
			t.Errorf("sent %d times, want each of the 5 items once", len(sent))
		}
	})
}

// dedupe returns s without repeats, in order.
func dedupe(s []string) []string {
	var out []string
	for _, v := range s {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// TestDeliveryWithoutANodeIDReportsNothing: a worker that was given no node
// ID sends no report, and one whose store does not record reports - below
// metadata level 18 - goes on delivering.
func TestDeliveryWithoutANodeIDReportsNothing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		outbox := newFakeOutbox()
		outbox.define("hook", delivery.KindWebhook)
		outbox.append(3, hookConsumer)
		w := newDeliveryWorld(outbox, &fakeDeliverer{}, delivery.ConsumerNotification)
		stop := w.run(t)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		stop()
		for _, a := range outbox.acked() {
			if a.report != nil {
				t.Errorf("an acknowledgement carries a report: %+v", a.report)
			}
		}
	})
	synctest.Test(t, func(t *testing.T) {
		outbox := newFakeOutbox()
		outbox.unrecorded = true
		outbox.define("hook", delivery.KindWebhook)
		outbox.append(3, hookConsumer)
		w := newReportWorld(outbox, &fakeDeliverer{}, "", nil)
		stop := w.run(t)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		stop()
		if c := outbox.cursor("hook"); c.Acked.Index != 3 {
			t.Errorf("cursor at %v below level 18", c.Acked)
		}
	})
}

// TestDeliveryRecordsFailedThenStalled: a run of failures is recorded once
// as Failed, a target then shown stalled once as Stalled - at most one
// record a minute a target, the next saying how many were held back - and a
// target that recovers and fails again begins a new run.
func TestDeliveryRecordsFailedThenStalled(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		outbox := newFakeOutbox()
		outbox.define("hook", delivery.KindWebhook)
		outbox.append(2, hookConsumer)
		var refusing atomic.Bool
		refusing.Store(true)
		w := newReportWorld(outbox, &fakeDeliverer{answer: func(delivery.Item, int) (object.ReplicationStatus, error) {
			if refusing.Load() {
				return "", failing(delivery.ClassAuth)
			}
			return "", nil
		}}, "", nil)
		stop := w.run(t)
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		got := w.failures(t)
		if len(got) != 2 || got[0] != "notification:Failed/auth/" || !strings.HasPrefix(got[1], "notification:Stalled/auth/") {
			t.Fatalf("records of a refusing target: %v", got)
		}
		refusing.Store(false)
		time.Sleep(30 * time.Minute)
		synctest.Wait()
		if c := outbox.cursor("hook"); c.Acked.Index != 2 {
			t.Fatalf("cursor at %v once the target took them", c.Acked)
		}
		if got := w.failures(t); len(got) != 2 {
			t.Errorf("a recovery was recorded: %v", got)
		}
		// A new run of failures, after the minute: Failed again.
		refusing.Store(true)
		outbox.append(1, hookConsumer)
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		stop()
		if got := w.failures(t); len(got) < 3 || got[2] != "notification:Failed/auth/" {
			t.Errorf("a new run of failures: %v", got)
		}
	})
}

// TestDeliveryToAnAuditTargetDoesNotLoop: a target that is sent the audit
// trail and fails every other attempt for an hour, while the trail grows,
// writes at most six records of failures - each of which the export would
// send it - and none once it recovers.
func TestDeliveryToAnAuditTargetDoesNotLoop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		outbox := newFakeOutbox()
		outbox.audited("trail", delivery.KindWebhook, true)
		trail := porttest.NewMemIAM()
		var attempts atomic.Int64
		var healthy atomic.Bool
		publishers := app.PublisherSourceFunc(func(context.Context, delivery.Target) (ports.EventPublisher, error) {
			return publisherFunc(func(context.Context, ports.Event) error {
				if !healthy.Load() && attempts.Add(1)%2 == 1 {
					return failing(delivery.ClassServer)
				}
				return nil
			}), nil
		})
		w := newReportWorld(outbox, &fakeDeliverer{}, "", app.NewAuditExporter(app.AuditExporterConfig{Trail: trail, Publishers: publishers}))
		// The records of failures go to the trail the export reads: the
		// loop ADR-0057 bounds.
		w.trail = trail
		w.auditor = app.NewAuditor(trail, bubbleClock{}, slog.New(slog.DiscardHandler))
		w.worker = app.NewDeliveryWorker(app.DeliveryWorkerConfig{
			Targets: outbox, Outbox: outbox, Active: w.active.Load, Clock: bubbleClock{}, Logger: slog.New(slog.DiscardHandler),
			Auditor: w.auditor, NodeID: "m1", AuditExport: app.NewAuditExporter(app.AuditExporterConfig{Trail: trail, Publishers: publishers}),
		})
		// What administrators do meanwhile: a record every half minute.
		ctx, stopAdmins := context.WithCancel(t.Context())
		var admins sync.WaitGroup
		admins.Go(func() {
			for {
				record := audit.Record{Time: time.Now(), Actor: "root", Action: "admin:PutTarget", Resource: "arn:cactusfs:admin:::target/x", Outcome: audit.Succeeded}
				if err := trail.AppendAudit(ctx, record); err != nil {
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(30 * time.Second):
				}
			}
		})
		stop := w.run(t)
		time.Sleep(59 * time.Minute)
		synctest.Wait()
		got := w.failures(t)
		if attempts.Load() < 100 || len(got) == 0 || len(got) > 6 {
			t.Errorf("%d attempts in an hour of an audit target failing every other one wrote %d records: %v", attempts.Load(), len(got), got)
		}
		for _, record := range got {
			if !strings.HasSuffix(record, "audit") {
				t.Errorf("a record of the export does not say its stream: %s", record)
			}
		}
		healthy.Store(true)
		time.Sleep(time.Minute)
		synctest.Wait()
		before := len(w.failures(t))
		time.Sleep(time.Hour)
		synctest.Wait()
		stopAdmins()
		admins.Wait()
		stop()
		if after := len(w.failures(t)); after != before {
			t.Errorf("a recovered target wrote %d records more", after-before)
		}
	})
}
