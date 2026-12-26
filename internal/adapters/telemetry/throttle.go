package telemetry

import (
	"context"
	"errors"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/albievan/cactusfs/internal/adapters/adminapi"
	"github.com/albievan/cactusfs/internal/adapters/s3api"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/throttle"
	"github.com/albievan/cactusfs/internal/ports"
)

// Request throttling (ADR-0059 item 32): every series carries the scope of
// a limit, the verdict and the reason, and nothing else - never a key, a
// user, a bucket or an address.

// The verdicts of an admission, as the label says them.
const (
	ThrottleAdmitted          = "admitted"
	ThrottleAdmittedAfterWait = "admitted_after_wait"
	ThrottleRefused           = "refused"
	ThrottleCancelled         = "cancelled"
)

// throttleNoScope is the scope label of a request no limit held back.
const throttleNoScope = "none"

// throttleStopping is the reason label of a request that waited while the
// node stopped.
const throttleStopping = "stopping"

// Throttler is what the S3 and admin APIs ask to admit requests, and what
// the status is read from. *app.Throttler implements it.
type Throttler interface {
	Admit(ctx context.Context, f throttle.Facts, onWait func(wait time.Duration)) (time.Duration, error)
	Peek(addr netip.Addr) error
	ChargeFailedAuth(addr netip.Addr)
	Status(ctx context.Context, p iam.Principal, top bool) (app.ThrottleStatus, error)
	LocalStatus(top bool) throttle.NodeStatus
}

// throttleMetrics are the series of the throttle: the decisions as they are
// made, and gauges read from the throttle when the node is scraped. The
// gauges are absent until a throttle is instrumented.
type throttleMetrics struct {
	decisions *prometheus.CounterVec
	waits     prometheus.Histogram

	source                               atomic.Pointer[Throttler]
	queued, capacity, limiters, enforced *prometheus.Desc
}

func newThrottleMetrics() *throttleMetrics {
	m := &throttleMetrics{
		decisions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cactusfs_throttle_requests_total",
			Help: "Requests the throttle decided on this node, by verdict (admitted, admitted_after_wait, refused, cancelled), " +
				"the scope of the limit that held them back (none when no limit did) and the reason of a refusal " +
				"(queue_off, wait, full, stopping; none otherwise).",
		}, []string{"verdict", "scope", "reason"}),
		waits: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "cactusfs_throttle_wait_seconds",
			Help:    "How long requests admitted after a wait waited in the throttle's queues on this node.",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
		}),
		queued: prometheus.NewDesc("cactusfs_throttle_queued",
			"Requests waiting in the throttle's queues on this node now, by the scope of the limit that holds them back longest.",
			[]string{"scope"}, nil),
		capacity: prometheus.NewDesc("cactusfs_throttle_queue_capacity",
			"Requests the throttle's queues of this node may hold at once (queue.node_capacity).", nil, nil),
		limiters: prometheus.NewDesc("cactusfs_throttle_limiters",
			"Limiters the throttle keeps on this node now.", nil, nil),
		enforced: prometheus.NewDesc("cactusfs_throttle_enforcing",
			"1 when this node enforces throttling, 0 when it was started with --throttle-enforce=false.", nil, nil),
	}
	// Every verdict a request can be given is a series from the start, so
	// that an increase from nothing is seen.
	m.decisions.WithLabelValues(ThrottleAdmitted, throttleNoScope, throttle.ReasonNone.String())
	return m
}

func (m *throttleMetrics) collectors() []prometheus.Collector {
	return []prometheus.Collector{m.decisions, m.waits, m}
}

// Describe implements prometheus.Collector.
func (m *throttleMetrics) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{m.queued, m.capacity, m.limiters, m.enforced} {
		ch <- d
	}
}

// Collect implements prometheus.Collector.
func (m *throttleMetrics) Collect(ch chan<- prometheus.Metric) {
	source := m.source.Load()
	if source == nil {
		return
	}
	status := (*source).LocalStatus(false)
	for scope := throttle.ScopeUser; scope <= throttle.ScopeSubBucket; scope++ {
		ch <- prometheus.MustNewConstMetric(m.queued, prometheus.GaugeValue, float64(status.QueuedByScope[scope]), scope.String())
	}
	enforcing := 0.0
	if status.Enforcing {
		enforcing = 1
	}
	ch <- prometheus.MustNewConstMetric(m.capacity, prometheus.GaugeValue, float64(status.Capacity))
	ch <- prometheus.MustNewConstMetric(m.limiters, prometheus.GaugeValue, float64(status.Limiters))
	ch <- prometheus.MustNewConstMetric(m.enforced, prometheus.GaugeValue, enforcing)
}

// InstrumentThrottle returns next wrapped so that every decision it makes
// is counted, every wait measured, and a span event "throttle" added to the
// request's span with the verdict, the scope, the reason and the wait. The
// gauges of the throttle are read from next from now on.
func (t *Telemetry) InstrumentThrottle(next Throttler) *InstrumentedThrottle {
	t.ObserveThrottle(next)
	return &InstrumentedThrottle{Throttler: next, m: t.throttle}
}

// ObserveThrottle attaches the throttle the gauges are read from; nil
// detaches it.
func (t *Telemetry) ObserveThrottle(source Throttler) {
	if source == nil {
		t.throttle.source.Store(nil)
		return
	}
	t.throttle.source.Store(&source)
}

// InstrumentedThrottle is a throttle whose decisions are counted. It
// implements the Throttle of the S3 and the admin APIs.
type InstrumentedThrottle struct {
	Throttler
	m *throttleMetrics
}

var (
	_ s3api.Throttle    = (*InstrumentedThrottle)(nil)
	_ adminapi.Throttle = (*InstrumentedThrottle)(nil)
)

// Admit implements s3api.Throttle and adminapi.Throttle.
func (i *InstrumentedThrottle) Admit(ctx context.Context, f throttle.Facts, onWait func(wait time.Duration)) (time.Duration, error) {
	waited, err := i.Throttler.Admit(ctx, f, onWait)
	verdict, scope, reason := ThrottleAdmitted, throttleNoScope, throttle.ReasonNone.String()
	var refused *throttle.RefusedError
	switch {
	case errors.As(err, &refused):
		verdict, scope, reason = ThrottleRefused, refused.Scope.String(), refused.Reason.String()
		if refused.Stopping {
			reason = throttleStopping
		}
	case err != nil:
		verdict = ThrottleCancelled
	case waited > 0:
		verdict = ThrottleAdmittedAfterWait
		i.m.waits.Observe(waited.Seconds())
	}
	i.m.decisions.WithLabelValues(verdict, scope, reason).Inc()
	if verdict != ThrottleAdmitted {
		trace.SpanFromContext(ctx).AddEvent("throttle", trace.WithAttributes(
			attribute.String("throttle.verdict", verdict), attribute.String("throttle.scope", scope),
			attribute.String("throttle.reason", reason), attribute.Int64("throttle.wait_ms", waited.Milliseconds()),
		))
	}
	return waited, err
}

// Peek implements s3api.Throttle: an address its own limit refuses before
// authentication is counted as a refusal.
func (i *InstrumentedThrottle) Peek(addr netip.Addr) error {
	err := i.Throttler.Peek(addr)
	var refused *throttle.RefusedError
	if errors.As(err, &refused) {
		i.m.decisions.WithLabelValues(ThrottleRefused, refused.Scope.String(), refused.Reason.String()).Inc()
	}
	return err
}

// InstrumentThrottlePeers returns next wrapped so that every question to
// another node about its throttle is traced and counted. The node asked is
// neither a label nor an attribute, and nothing of the answer is.
func (t *Telemetry) InstrumentThrottlePeers(next ports.ThrottlePeers) ports.ThrottlePeers {
	return &throttlePeers{t: t, next: next}
}

// portThrottlePeers is the port of the questions to other nodes about
// their throttles.
const portThrottlePeers = "throttle_peers"

type throttlePeers struct {
	t    *Telemetry
	next ports.ThrottlePeers
}

func (*throttlePeers) instrumented() {}

// NodeThrottleStatus implements ports.ThrottlePeers.
func (p *throttlePeers) NodeThrottleStatus(ctx context.Context, nodeID string, top bool) (throttle.NodeStatus, error) {
	ctx, done := p.t.call(ctx, portThrottlePeers, "NodeThrottleStatus")
	status, err := p.next.NodeThrottleStatus(ctx, nodeID, top)
	done(err)
	return status, err
}
