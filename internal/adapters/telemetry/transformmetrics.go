package telemetry

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/ports"
)

// The telemetry of name transformations (ADR-0044, PLAN AJ.10). As for
// replication, no metric names a bucket, a key or a rule: what is known of
// one bucket is read from GET /buckets/{bucket}/transformations/status. The
// words of a label are a set this file fixes.

// reasonNone is the reason label of an outcome that has no reason: a copy
// made, found made, or an attempt that failed and is tried again.
const reasonNone = "none"

// transformOutcomes are the values of the outcome label of
// cactusfs_transform_copies_total, besides skipped.
func transformOutcomes() []string {
	return []string{string(app.TransformCopied), string(app.TransformAlready), string(app.TransformFailed)}
}

// transformReasons are the values of the reason label of a skipped copy.
func transformReasons() []string {
	return []string{
		string(app.ReasonNoMatch), string(app.ReasonOwnerGone), string(app.ReasonAccessDenied), string(app.ReasonNoTargetBucket),
		string(app.ReasonNoTargetSubBucket), string(app.ReasonSubBucketTooDeep), string(app.ReasonQuota), string(app.ReasonTooLarge),
		string(app.ReasonSSEC), string(app.ReasonTransformOutput), string(app.ReasonReplica),
		string(app.ReasonSourceGone), string(app.ReasonRejected), string(app.ReasonGaveUp), string(app.ReasonTargetTaken),
	}
}

// transformMetrics are the counter of the copies, every series there from
// the start, and the gauge of the node that leads.
type transformMetrics struct {
	copies  *prometheus.CounterVec
	claimed prometheus.Counter
	gauges  *transformGauges
}

func newTransformMetrics(timeout time.Duration) *transformMetrics {
	m := &transformMetrics{
		copies: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cactusfs_transform_copies_total",
			Help: "What the name transformations this node applied came to, from the outbox while it led the metadata group and from the runs it ran, by outcome (copied, already, skipped, failed) and, of skipped, the reason; no bucket, key or rule is named.",
		}, []string{"outcome", "reason"}),
		claimed: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "cactusfs_transform_numbers_claimed_total",
			Help: "Numbers this node claimed for the copies of numbered transformation rules (ADR-0049), each answer of a claim counted once, a number claimed again for the same write included; no bucket, key or rule is named.",
		}),
		gauges: newTransformGauges(timeout),
	}
	for _, outcome := range transformOutcomes() {
		m.copies.WithLabelValues(outcome, reasonNone)
	}
	for _, reason := range transformReasons() {
		m.copies.WithLabelValues(string(app.TransformSkipped), reason)
	}
	return m
}

// collectors returns what is registered.
func (m *transformMetrics) collectors() []prometheus.Collector {
	return []prometheus.Collector{m.copies, m.claimed, m.gauges}
}

// ObserveTransform counts what an attempt at a rule came to
// (app.TransformExecutorConfig.OnOutcome): an outcome, and the reason of a
// skipped one. A word this release does not know is counted as "other".
func (t *Telemetry) ObserveTransform(outcome app.TransformOutcome, reason app.TransformReason) {
	if outcome != app.TransformSkipped {
		t.transform.copies.WithLabelValues(word(string(outcome), transformOutcomes()), reasonNone).Inc()
		return
	}
	t.transform.copies.WithLabelValues(string(app.TransformSkipped), word(string(reason), transformReasons())).Inc()
}

// ObserveTransformGaveUp counts a rule given up for a row of the outbox
// (app.TransformDeliveryConfig.OnGaveUp): skipped, for the reason gave_up.
func (t *Telemetry) ObserveTransformGaveUp() {
	t.ObserveTransform(app.TransformSkipped, app.ReasonGaveUp)
}

// TransformSource says how many rows of the outbox wait for the name
// transformations of every bucket together. It reports false when it cannot
// say: on every node but the one that leads the metadata group, which alone
// applies them.
type TransformSource interface {
	TransformPending() (uint64, bool)
}

// transformAnswer is what a transform source said, and whether it could.
type transformAnswer struct {
	pending uint64
	known   bool
}

// transformGauges is the collector of the gauge of name transformations,
// read at scrape time through a probe as the gauges of replication are.
type transformGauges struct {
	timeout time.Duration
	source  atomic.Pointer[TransformSource]
	probe   probe[transformAnswer]

	pending *prometheus.Desc
}

func newTransformGauges(timeout time.Duration) *transformGauges {
	if timeout <= 0 {
		timeout = stateTimeout
	}
	return &transformGauges{
		timeout: timeout,
		pending: prometheus.NewDesc("cactusfs_transform_pending",
			"Rows of the outbox that wait for the name transformations of their bucket, every bucket together, as the node that leads the metadata group has them; absent on every other node.",
			nil, nil),
	}
}

// Describe implements prometheus.Collector.
func (g *transformGauges) Describe(ch chan<- *prometheus.Desc) {
	ch <- g.pending
}

// Collect implements prometheus.Collector.
func (g *transformGauges) Collect(ch chan<- prometheus.Metric) {
	source := g.source.Load()
	if source == nil {
		return
	}
	asked := g.probe.ask(source, func() transformAnswer {
		pending, known := (*source).TransformPending()
		return transformAnswer{pending: pending, known: known}
	})
	expired, cancel := context.WithTimeout(context.Background(), g.timeout)
	defer cancel()
	answer, ok := asked.wait(expired, source)
	if !ok || !answer.known {
		return
	}
	ch <- prometheus.MustNewConstMetric(g.pending, prometheus.GaugeValue, float64(answer.pending))
}

// ObserveTransforms attaches the source of the gauge of name
// transformations; nil detaches it.
func (t *Telemetry) ObserveTransforms(source TransformSource) {
	if source == nil {
		t.transform.gauges.source.Store(nil)
		return
	}
	t.transform.gauges.source.Store(&source)
}

// InstrumentTransformStatus returns next wrapped so that every question to
// the node that leads about the transformations of a bucket is traced and
// counted. Neither the bucket nor anything of the answer is a label or an
// attribute.
func (t *Telemetry) InstrumentTransformStatus(next ports.TransformStatusReader) ports.TransformStatusReader {
	return &transformStatus{t: t, next: next}
}

type transformStatus struct {
	t    *Telemetry
	next ports.TransformStatusReader
}

const portTransformStatus = "transform_status"

func (*transformStatus) instrumented() {}

// TransformStatus implements ports.TransformStatusReader.
func (s *transformStatus) TransformStatus(ctx context.Context, bucketName string) (ports.TransformStatus, error) {
	ctx, done := s.t.call(ctx, portTransformStatus, "TransformStatus")
	status, err := s.next.TransformStatus(ctx, bucketName)
	done(err)
	return status, err
}

// InstrumentTransformNumbers returns next wrapped so that every claim and
// sweep of the numbers of numbered copies is traced and counted, and every
// number claimed is counted in cactusfs_transform_numbers_claimed_total.
// Neither the bucket nor a key, an item or a rule is a label or an
// attribute.
func (t *Telemetry) InstrumentTransformNumbers(next ports.TransformNumbers) ports.TransformNumbers {
	return &transformNumbers{t: t, next: next}
}

type transformNumbers struct {
	t    *Telemetry
	next ports.TransformNumbers
}

const portTransformNumbers = "transform_numbers"

func (*transformNumbers) instrumented() {}

// ClaimTransformNumbers implements ports.TransformNumbers.
func (n *transformNumbers) ClaimTransformNumbers(ctx context.Context, sourceBucket string, claims []bucket.TransformClaim) ([]uint64, error) {
	ctx, done := n.t.call(ctx, portTransformNumbers, "ClaimTransformNumbers")
	numbers, err := n.next.ClaimTransformNumbers(ctx, sourceBucket, claims)
	done(err)
	if err == nil {
		n.t.transform.claimed.Add(float64(len(numbers)))
	}
	return numbers, err
}

// SweepTransformNumbers implements ports.TransformNumbers.
func (n *transformNumbers) SweepTransformNumbers(ctx context.Context, sourceBucket string, keepRuleIDs []string, limit int) (bool, error) {
	ctx, done := n.t.call(ctx, portTransformNumbers, "SweepTransformNumbers")
	more, err := n.next.SweepTransformNumbers(ctx, sourceBucket, keepRuleIDs, limit)
	done(err)
	return more, err
}
