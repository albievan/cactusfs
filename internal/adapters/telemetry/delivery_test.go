package telemetry_test

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/albievan/cactusfs/internal/adapters/telemetry"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// fixedDelivery says how delivery stands, or that it cannot say.
type fixedDelivery struct {
	state telemetry.DeliveryState
	known bool
}

func (d fixedDelivery) DeliveryState() (telemetry.DeliveryState, bool) { return d.state, d.known }

// The gauges of delivery, by name.
var deliveryGauges = []string{
	"cactusfs_delivery_targets", "cactusfs_delivery_oldest_pending_seconds", "cactusfs_outbox_rows", "cactusfs_outbox_dropped_total",
}

// TestDeliveryGauges: on the node that leads every kind and state is a
// series, 0 where nothing is counted, and a word this release does not know
// is "other"; on every other node, and with no source, the series are
// absent.
func TestDeliveryGauges(t *testing.T) {
	t.Parallel()
	tel := newTelemetry(t, nil)
	absent := func(when string) {
		t.Helper()
		for name := range gauges(t, tel) {
			for _, gauge := range deliveryGauges {
				if strings.HasPrefix(name, gauge+"{") {
					t.Errorf("%s: %s is exposed", when, name)
				}
			}
		}
	}
	absent("without a source")
	tel.ObserveDelivery(fixedDelivery{known: false})
	absent("on a node that does not lead")

	tel.ObserveDelivery(fixedDelivery{known: true, state: telemetry.DeliveryState{
		Targets: map[string]map[string]int{
			"webhook": {"ok": 2, "stalled": 1}, "s3": {"retrying": 1}, "carrier-pigeon": {"flying": 3},
		},
		OldestPending: map[string]time.Duration{"webhook": 90 * time.Second, "carrier-pigeon": time.Hour},
		Rows:          1234, Dropped: 5,
	}})
	got := gauges(t, tel)
	for name, want := range map[string]float64{
		"cactusfs_delivery_targets{kind=webhook,state=ok}":       2,
		"cactusfs_delivery_targets{kind=webhook,state=stalled}":  1,
		"cactusfs_delivery_targets{kind=webhook,state=retrying}": 0,
		"cactusfs_delivery_targets{kind=s3,state=retrying}":      1,
		"cactusfs_delivery_targets{kind=nats,state=ok}":          0,
		"cactusfs_delivery_targets{kind=other,state=other}":      3,
		"cactusfs_delivery_oldest_pending_seconds{kind=webhook}": 90,
		"cactusfs_delivery_oldest_pending_seconds{kind=nats}":    0,
		"cactusfs_delivery_oldest_pending_seconds{kind=s3}":      0,
		"cactusfs_delivery_oldest_pending_seconds{kind=other}":   3600,
		"cactusfs_outbox_rows{}":                                 1234,
		"cactusfs_outbox_dropped_total{}":                        5,
	} {
		if value, ok := got[name]; !ok || value != want {
			t.Errorf("%s = %v (exposed %v), want %v", name, value, ok, want)
		}
	}
	if _, ok := got["cactusfs_delivery_targets{kind=other,state=ok}"]; ok {
		t.Error("a series of a word nobody counted is exposed")
	}

	tel.ObserveDelivery(nil)
	absent("once the source is detached")
}

// TestDeliveryAttemptsAreCounted: an attempt is counted by the kind of its
// target and its result, ok or the class of its failure; a word this release
// does not know is "other", so that the labels stay a set.
func TestDeliveryAttemptsAreCounted(t *testing.T) {
	t.Parallel()
	tel := newTelemetry(t, nil)
	tel.ObserveDeliveryAttempt(delivery.KindWebhook, delivery.ClassNone)
	tel.ObserveDeliveryAttempt(delivery.KindWebhook, delivery.ClassNone)
	tel.ObserveDeliveryAttempt(delivery.KindNATS, delivery.ClassNoStream)
	tel.ObserveDeliveryAttempt(delivery.KindS3, delivery.Class("a-class-of-later"))
	tel.ObserveDeliveryAttempt(delivery.Kind("pigeon"), delivery.ClassTimeout)
	got := gauges(t, tel)
	for name, want := range map[string]float64{
		"cactusfs_delivery_attempts_total{kind=webhook,result=ok}":     2,
		"cactusfs_delivery_attempts_total{kind=nats,result=no_stream}": 1,
		"cactusfs_delivery_attempts_total{kind=s3,result=other}":       1,
		"cactusfs_delivery_attempts_total{kind=other,result=timeout}":  1,
	} {
		if got[name] != want {
			t.Errorf("%s = %v, want %v", name, got[name], want)
		}
	}
}

// TestTargetTestsAreCounted: a test of a target is counted by the kind of
// the target, its result and the class of its failure - none for one that
// passed - and a word this release does not know is "other". The tester of
// a node keeps its answer through its decorator and is counted as a port.
func TestTargetTestsAreCounted(t *testing.T) {
	t.Parallel()
	tel := newTelemetry(t, nil)
	tel.ObserveTargetTest(delivery.KindWebhook, delivery.TestOK, delivery.ClassNone)
	tel.ObserveTargetTest(delivery.KindWebhook, delivery.TestOK, delivery.ClassAuth)
	tel.ObserveTargetTest(delivery.KindNATS, delivery.TestFailed, delivery.ClassNoStream)
	tel.ObserveTargetTest(delivery.Kind("pigeon"), delivery.TestResult("maybe"), delivery.Class("hooks.example.com"))
	answer := ports.TargetTest{Result: delivery.TestOK, TestID: "0123456789abcdef0123456789abcdef"}
	tester := tel.InstrumentTargetTester(testerFunc(func(context.Context, string, string) (ports.TargetTest, error) { return answer, nil }))
	if got, err := tester.TestTarget(context.Background(), "hook", "user/alice"); err != nil || got != answer {
		t.Errorf("TestTarget through the decorator = %+v, %v", got, err)
	}
	got := gauges(t, tel)
	for name, want := range map[string]float64{
		"cactusfs_target_tests_total{class=none,kind=webhook,result=ok}":            2,
		"cactusfs_target_tests_total{class=no_stream,kind=nats,result=failed}":      1,
		"cactusfs_target_tests_total{class=other,kind=other,result=failed}":         1,
		"cactusfs_port_calls_total{method=TestTarget,port=target_tester,result=ok}": 1,
	} {
		if got[name] != want {
			t.Errorf("%s = %v, want %v", name, got[name], want)
		}
	}
}

// testerFunc is a function that is a ports.TargetTester.
type testerFunc func(ctx context.Context, target, caller string) (ports.TargetTest, error)

func (f testerFunc) TestTarget(ctx context.Context, target, caller string) (ports.TargetTest, error) {
	return f(ctx, target, caller)
}

// TestOutboxAndDeliveryStatusAreCountedAndTraced: the outbox and the reader
// of the status of delivery keep their contracts through their decorators,
// every method is counted under its own name - and nothing of a target, an
// item or a status is in a metric or a span.
func TestOutboxAndDeliveryStatusAreCountedAndTraced(t *testing.T) {
	t.Parallel()
	recorder := tracetest.NewSpanRecorder()
	tel := newTelemetry(t, recorder)
	ctx := context.Background()

	t.Run("contract", func(t *testing.T) {
		porttest.DeliveryStatusContract(t, func(_ *testing.T, script porttest.DeliveryStatusScript) ports.DeliveryStatusReader {
			return tel.InstrumentDeliveryStatus(porttest.ScriptedDeliveryStatusReader(script))
		})
	})

	mem := porttest.NewMemMetadata()
	mem.Audit = porttest.NewMemIAM()
	if err := mem.CreateBucket(ctx, bucket.Bucket{Name: "tenant-secret-bucket"}); err != nil {
		t.Fatal(err)
	}
	if err := mem.PutTarget(ctx, porttest.SampleTarget("hook-secret-name", delivery.KindWebhook), audit.Record{}); err != nil {
		t.Fatal(err)
	}
	outbox := tel.InstrumentOutbox(mem)
	if _, _, err := outbox.ReadOutbox(ctx, "hook-secret-name", delivery.Seq{}, 10); err != nil {
		t.Fatalf("ReadOutbox: %v", err)
	}
	if _, _, err := outbox.ReadOutbox(ctx, "missing-secret-name", delivery.Seq{}, 10); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Fatalf("ReadOutbox of no target: %v", err)
	}
	if _, err := outbox.AckOutbox(ctx, "hook-secret-name", delivery.Seq{}, 0, nil, nil); err != nil {
		t.Fatalf("AckOutbox: %v", err)
	}
	if _, err := outbox.OutboxCursors(ctx); err != nil {
		t.Fatalf("OutboxCursors: %v", err)
	}

	metrics := scrape(t, tel)
	wantEveryMethod(t, metrics, "outbox", methodsOf[ports.Outbox]())
	wantEveryMethod(t, metrics, "delivery_status", methodsOf[ports.DeliveryStatusReader]())
	for _, want := range []string{
		"cactusfs_port_calls_total method=ReadOutbox port=outbox result=error",
		"cactusfs_port_calls_total method=DeliveryStatus port=delivery_status result=ok",
		"cactusfs_port_calls_total method=DeliveryStatus port=delivery_status result=error",
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("metrics lack %q", want)
		}
	}
	for _, span := range []string{"outbox.ReadOutbox", "outbox.AckOutbox", "delivery_status.DeliveryStatus"} {
		if !contains(spanNames(recorder), span) {
			t.Errorf("no span named %s among %v", span, spanNames(recorder))
		}
	}
	wantNothingOf(t, tel, recorder, "secret", "site-b", "MARK-7c1e", "hooks.example")
}

// TestEgressRefusalsAreCountedByClass: a request to a place outside the
// deployment that gets no answer is counted by the class of the failure, one
// that is answered is not, every class is a series from the start - and
// nothing of the request, its host, its path or the words of the error, is
// in a metric or a span.
func TestEgressRefusalsAreCountedByClass(t *testing.T) {
	t.Parallel()
	recorder := tracetest.NewSpanRecorder()
	tel := newTelemetry(t, recorder)
	before := gauges(t, tel)
	for _, class := range []string{"egress_refused", "redirect", "tls", "timeout", "connect", "internal"} {
		if value, ok := before["cactusfs_egress_refusals_total{class="+class+"}"]; !ok || value != 0 {
			t.Errorf("class %s before any request: %v, %v", class, value, ok)
		}
	}
	for _, failure := range []error{
		&url.Error{Op: "Post", URL: "https://MARK-egress.example", Err: delivery.Failed(delivery.ClassEgressRefused, errors.New("MARK-egress refused"))},
		delivery.Failed(delivery.ClassEgressRefused, errors.New("again")),
		delivery.Failed(delivery.ClassTLS, errors.New("x509: MARK-egress")),
		errors.New("no class at all: MARK-egress"),
		nil,
	} {
		ctx, done := tel.ObserveEgress(context.Background())
		if !trace.SpanFromContext(ctx).SpanContext().IsValid() {
			t.Error("the request is not sent in the span of the egress boundary")
		}
		// The span covers the exchange: it ends when the outcome is told
		// - for an answer, when its body is closed - and not before.
		ended := len(recorder.Ended())
		if len(recorder.Started()) != ended+1 {
			t.Error("the span of a request ended before its outcome was told")
		}
		done(failure)
		if len(recorder.Ended()) != ended+1 {
			t.Errorf("%d spans ended when the outcome was told, want 1", len(recorder.Ended())-ended)
		}
	}
	got := gauges(t, tel)
	for class, want := range map[string]float64{"egress_refused": 2, "tls": 1, "internal": 1, "timeout": 0} {
		if value := got["cactusfs_egress_refusals_total{class="+class+"}"]; value != want {
			t.Errorf("refusals of class %s = %v, want %v", class, value, want)
		}
	}
	if !contains(spanNames(recorder), "egress.Do") {
		t.Errorf("no span named egress.Do among %v", spanNames(recorder))
	}
	wantNothingOf(t, tel, recorder, "MARK", "hooks", "token")
}
