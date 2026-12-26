// Package telemetry is the observability adapter: Prometheus metrics named
// cactusfs_*, served on an authenticated /metrics endpoint, and OpenTelemetry
// traces.
//
// Nothing here is global. Metrics live in a registry owned by a Telemetry
// value, and traces go to a tracer provider owned by it; neither the default
// Prometheus registry nor the global OpenTelemetry provider is used. Without a
// configured OTLP endpoint no exporter exists and no connection is ever made,
// which keeps the node air-gap safe.
//
// The one thing of the process that is set is OpenTelemetry's own error
// handler, and only by a Telemetry that exports (see ExportErrors): the
// library has no other place to be told where its errors go, and where it
// sends them when it is told nothing is standard error, whole.
//
// Metrics carry no tenant data: no label holds a bucket name, an object key or
// an access key ID.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"runtime"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/ports"
)

const (
	tracerName      = "github.com/albievan/cactusfs"
	resultOK        = "ok"
	resultError     = "error"
	shutdownTimeout = 5 * time.Second
)

// Config configures Telemetry.
type Config struct {
	// Version is the release version, reported in cactusfs_build_info.
	Version string
	// OTLPEndpoint is the URL of an OTLP/HTTP trace collector, for example
	// "https://collector.internal:4318". Empty disables trace export. It
	// holds no credential: one with userinfo, a query or a fragment is
	// refused.
	OTLPEndpoint string
	// Logger is told, at WARN and at most once a minute, that spans could
	// not be exported (see ExportErrors). Nil, nothing is logged; the
	// errors still do not reach standard error.
	Logger *slog.Logger
	// SpanProcessor, when not nil, receives every span instead of an OTLP
	// exporter. Tests use it to record spans.
	SpanProcessor sdktrace.SpanProcessor
	// StateTimeout is how long a scrape waits for what the node says of
	// itself - its part of the metadata group, its drives, its certificate,
	// its readiness - all together. Zero means two seconds; tests shorten
	// it.
	StateTimeout time.Duration
}

// Telemetry owns the node's metrics and traces.
type Telemetry struct {
	registry *prometheus.Registry
	tracer   trace.Tracer
	shutdown func(context.Context) error
	// exporting reports whether spans leave the process; tracing, whether
	// spans are recorded at all.
	exporting bool
	tracing   bool
	// state is the gauges read at scrape time.
	state *state

	requests       *prometheus.CounterVec
	requestSeconds *prometheus.HistogramVec
	requestBytes   *prometheus.CounterVec
	adminRequests  *prometheus.CounterVec
	// uploadLimitRefusals counts the uploads refused for an upload limit
	// (ADR-0046), by API.
	uploadLimitRefusals *prometheus.CounterVec
	// conversions counts the conversions of images for a preview
	// (ADR-0055), by kind and result.
	conversions   *prometheus.CounterVec
	adminSeconds  *prometheus.HistogramVec
	portCalls     *prometheus.CounterVec
	portSeconds   *prometheus.HistogramVec
	healObjects   *prometheus.CounterVec
	healShards    prometheus.Counter
	scrubPasses   prometheus.Counter
	scrubObjects  prometheus.Counter
	scrubBytes    prometheus.Counter
	gcPasses      prometheus.Counter
	gcRemoved     prometheus.Counter
	lifecycle     *prometheus.CounterVec
	accessDropped prometheus.Counter
	events        *prometheus.CounterVec
	// Quotas (ADR-0024): writes refused, and recounts that found other
	// totals than were kept.
	quotaRefusals prometheus.Counter
	usageDrift    prometheus.Counter
	// Delivery to targets (ADR-0023): attempts by kind and result, the
	// requests the egress client got no answer to by class, and the gauges
	// of the node that leads.
	deliveryAttempts *prometheus.CounterVec
	targetTests      *prometheus.CounterVec
	egressRefusals   *prometheus.CounterVec
	delivery         *deliveryGauges
	background       *backgroundGauges
	throttle         *throttleMetrics
	// Replication between sites (ADR-0026): bytes and versions sent, the
	// events of resyncs, and the gauges of the node that leads.
	replication *replicationMetrics
	// Name transformations (ADR-0044): what the copies came to, and the
	// gauge of the node that leads.
	transform *transformMetrics
	// Files sent by email (ADR-0051): shares, downloads, attempts and the
	// bytes of packages.
	share *shareMetrics
	// Backups (ADR-0058): bytes and objects moved, chunk cache lookups.
	backup *backupMetrics
	// Node RPC, on the calling and on the answering side.
	rpcRequests       *prometheus.CounterVec
	rpcSeconds        *prometheus.HistogramVec
	handshakesRefused *prometheus.CounterVec
	// handshakes is that counter as the registry collects it.
	handshakes *handshakes
	// updates are the metrics of checking for releases and upgrading.
	updates *updateMetrics
}

// New returns the node's Telemetry. The caller must call Shutdown.
func New(ctx context.Context, cfg Config) (*Telemetry, error) {
	t := &Telemetry{
		registry: prometheus.NewRegistry(), shutdown: func(context.Context) error { return nil },
		state: newState(cfg.StateTimeout),
	}
	if err := t.initTracing(ctx, cfg); err != nil {
		return nil, fmt.Errorf("telemetry.New: %w", err)
	}

	buildInfo := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "cactusfs_build_info", Help: "Build information; the value is always 1.",
	}, []string{"version", "goversion"})
	buildInfo.WithLabelValues(cfg.Version, runtime.Version()).Set(1)

	t.requests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cactusfs_s3_requests_total", Help: "S3 API requests by operation and HTTP status code.",
	}, []string{"operation", "code"})
	t.requestSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "cactusfs_s3_request_duration_seconds", Help: "Duration of S3 API requests by operation.",
		Buckets: prometheus.ExponentialBuckets(0.001, 4, 9),
	}, []string{"operation"})
	t.requestBytes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cactusfs_s3_request_bytes_total", Help: "Bytes received from and sent to S3 clients by operation.",
	}, []string{"operation", "direction"})
	t.adminRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cactusfs_admin_requests_total", Help: "Management API requests by operation and HTTP status code.",
	}, []string{"operation", "code"})
	t.uploadLimitRefusals = newUploadLimitRefusals()
	t.conversions = newPreviewConversions()
	t.adminSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "cactusfs_admin_request_duration_seconds", Help: "Duration of management API requests by operation.",
		Buckets: prometheus.ExponentialBuckets(0.001, 4, 9),
	}, []string{"operation"})
	t.portCalls = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cactusfs_port_calls_total", Help: "Calls across an outbound adapter boundary by port, method and result.",
	}, []string{"port", "method", "result"})
	t.portSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "cactusfs_port_call_duration_seconds", Help: "Duration of calls across an outbound adapter boundary.",
		Buckets: prometheus.ExponentialBuckets(0.0001, 4, 9),
	}, []string{"port", "method"})

	t.healObjects = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cactusfs_heal_objects_total", Help: "Objects checked by healing, by result: healthy, healed or unrecoverable.",
	}, []string{"result"})
	t.healShards = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "cactusfs_heal_shards_rebuilt_total", Help: "Shards rebuilt from the remaining shards of their object.",
	})
	t.scrubPasses = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "cactusfs_scrub_passes_total", Help: "Completed passes of the scrubber over every object.",
	})
	t.scrubObjects = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "cactusfs_scrub_objects_total", Help: "Objects verified by the scrubber.",
	})
	t.scrubBytes = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "cactusfs_scrub_bytes_total", Help: "Stored bytes verified by the scrubber.",
	})
	t.gcPasses = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "cactusfs_gc_passes_total", Help: "Completed passes of the garbage collector over every drive.",
	})
	t.gcRemoved = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "cactusfs_gc_shards_removed_total", Help: "Unreferenced shards removed by the garbage collector.",
	})
	t.lifecycle = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cactusfs_lifecycle_actions_total", Help: "What lifecycle rules did, by kind: versions expired and removed, uploads aborted, removals a lock refused.",
	}, []string{"action"})
	t.accessDropped = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "cactusfs_object_access_dropped_total",
		Help: "Reads of objects that were not counted towards who read what: more waited to be recorded than this node holds, or the store refused them.",
	})

	t.events = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cactusfs_events_total", Help: "Events derived from applied metadata entries on this node, by type.",
	}, []string{"type"})
	t.quotaRefusals = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "cactusfs_quota_refusals_total",
		Help: "Writes this node refused because they would take a bucket past its quota, before any shard was written or when the commit was refused.",
	})
	t.usageDrift = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "cactusfs_bucket_usage_drift_total",
		Help: "Recounts of a bucket's usage, ended by an entry this node proposed, that found other totals than were kept.",
	})

	// The method is one of the node's own, the code one of gRPC's.
	t.rpcRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cactusfs_noderpc_requests_total",
		Help: "Calls between nodes by side (client: made by this node, server: answered by it), method and gRPC status code.",
	}, []string{"side", "method", "code"})
	t.rpcSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "cactusfs_noderpc_request_duration_seconds", Help: "Duration of calls between nodes by side and method; of a stream, until it ends.",
		Buckets: prometheus.ExponentialBuckets(0.0005, 4, 9),
	}, []string{"side", "method"})
	t.handshakesRefused = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cactusfs_node_handshakes_refused_total",
		Help: "Handshakes with other nodes this node refused, on node RPC and on Raft, by reason: certificate, not_admitted, timeout or other.",
	}, []string{"reason"})
	// The first refusal is the one that matters: every reason is a series
	// from the start, so that an increase from nothing is seen.
	for _, reason := range []string{HandshakeCertificate, HandshakeNotAdmitted, HandshakeTimeout, HandshakeOther} {
		t.handshakesRefused.WithLabelValues(reason)
	}
	// What nodetls counts for the Raft port is added when the node is scraped.
	t.handshakes = newHandshakes(t.handshakesRefused, cfg.StateTimeout)

	t.deliveryAttempts, t.egressRefusals, t.delivery = newDeliveryAttempts(), newEgressRefusals(), newDeliveryGauges(cfg.StateTimeout)
	t.targetTests = newTargetTests()

	t.replication = newReplicationMetrics(cfg.StateTimeout)
	t.transform = newTransformMetrics(cfg.StateTimeout)
	t.share = newShareMetrics()
	t.backup = newBackupMetrics()
	t.background = newBackgroundGauges()
	t.throttle = newThrottleMetrics()

	t.updates = newUpdateMetrics()
	collected := append(append(append(t.updates.collectors(), t.replication.collectors()...), t.transform.collectors()...), t.share.collectors()...)
	collected = append(append(collected, t.backup.collectors()...), t.throttle.collectors()...)
	for _, collector := range append([]prometheus.Collector{
		buildInfo, t.requests, t.requestSeconds, t.requestBytes, t.adminRequests, t.adminSeconds, t.uploadLimitRefusals, t.conversions, t.portCalls, t.portSeconds,
		t.healObjects, t.healShards, t.scrubPasses, t.scrubObjects, t.scrubBytes, t.gcPasses, t.gcRemoved, t.lifecycle, t.accessDropped, t.events,
		t.quotaRefusals, t.usageDrift, t.deliveryAttempts, t.targetTests, t.egressRefusals, t.delivery, t.rpcRequests, t.rpcSeconds, t.handshakes, t.state, t.background,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{Namespace: "cactusfs"}),
	}, collected...) {
		if err := t.registry.Register(collector); err != nil {
			return nil, fmt.Errorf("telemetry.New: %w", err)
		}
	}
	return t, nil
}

func (t *Telemetry) initTracing(ctx context.Context, cfg Config) error {
	var processor sdktrace.SpanProcessor
	switch {
	case cfg.SpanProcessor != nil:
		processor = cfg.SpanProcessor
	case cfg.OTLPEndpoint != "":
		if err := validateEndpoint(cfg.OTLPEndpoint); err != nil {
			return err
		}
		// The endpoint was parsed above, so the exporter does not fail on
		// it - which it would report through the library's own log, with
		// the URL. What else it fails on is named by its class: the text of
		// an error of the library may hold the URL.
		exporter, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(cfg.OTLPEndpoint))
		if err != nil {
			return fmt.Errorf("OTLP exporter for %q: %s", cluster.RedactURL(cfg.OTLPEndpoint), exportErrorClass(err))
		}
		// From here on the library reports what it cannot export, and it
		// has one place to report to for the whole process.
		logger := cfg.Logger
		if logger == nil {
			logger = slog.New(slog.DiscardHandler)
		}
		otel.SetErrorHandler(NewExportErrors(logger, time.Now))
		processor = sdktrace.NewBatchSpanProcessor(exporter)
		t.exporting = true
	default:
		// No endpoint: spans are created against a provider that drops
		// them, and nothing leaves the process.
		t.tracer = noop.NewTracerProvider().Tracer(tracerName)
		return nil
	}

	provider := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(processor),
		sdktrace.WithResource(resource.NewSchemaless(
			attribute.String("service.name", "cactusfs"),
			attribute.String("service.version", cfg.Version),
		)),
	)
	t.tracer = provider.Tracer(tracerName)
	t.tracing = true
	t.shutdown = provider.Shutdown
	return nil
}

// validateEndpoint requires TLS to the collector, except on loopback: span
// names and timings describe what a deployment is doing. And it requires an
// endpoint that holds no credential, by the characters cluster.RedactURL
// takes for one - "@", "?" and "#": the endpoint is shown with the node's
// settings and named in its errors, so what is used is what may be shown.
//
// Every error names the endpoint as cluster.RedactURL leaves it, and none
// carries the words of the parser, which quote what they were given.
func validateEndpoint(endpoint string) error {
	shown := cluster.RedactURL(endpoint)
	if strings.ContainsAny(endpoint, "@?#") {
		return fmt.Errorf("%w: OTLP endpoint %q (shown without them) must not carry userinfo, a query or a fragment: "+
			"credentials do not belong in the endpoint URL, and a credential for the collector is not a setting of CactusFS",
			domain.ErrInvalidArgument, shown)
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%w: OTLP endpoint %q is not a URL", domain.ErrInvalidArgument, shown)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if ip := net.ParseIP(u.Hostname()); ip != nil && ip.IsLoopback() {
			return nil
		}
		return fmt.Errorf("%w: OTLP endpoint %q must use https unless it is a loopback IP address",
			domain.ErrInvalidArgument, shown)
	default:
		return fmt.Errorf("%w: OTLP endpoint %q must be an https URL", domain.ErrInvalidArgument, shown)
	}
}

// Exporting reports whether traces are exported.
func (t *Telemetry) Exporting() bool {
	return t.exporting
}

// Shutdown flushes pending spans and stops the exporter.
func (t *Telemetry) Shutdown(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := t.shutdown(ctx); err != nil {
		return fmt.Errorf("telemetry.Shutdown: %w", err)
	}
	return nil
}

// Gatherer returns the metrics registry, for the /metrics handler.
func (t *Telemetry) Gatherer() prometheus.Gatherer {
	return t.registry
}

// call measures one call across an outbound port: it starts a span and
// returns the function that ends it and records the metrics.
func (t *Telemetry) call(ctx context.Context, port, method string) (context.Context, func(error)) {
	started := time.Now()
	ctx, span := t.tracer.Start(ctx, port+"."+method, trace.WithSpanKind(trace.SpanKindInternal))
	return ctx, func(err error) {
		result := resultOK
		if err != nil {
			result = resultError
			span.SetStatus(codes.Error, errorClass(err))
		}
		span.End()
		t.portCalls.WithLabelValues(port, method, result).Inc()
		t.portSeconds.WithLabelValues(port, method).Observe(time.Since(started).Seconds())
	}
}

// count measures one call across an outbound port that takes no context:
// it is counted and timed as call does, without a span.
func (t *Telemetry) count(port, method string) func(error) {
	started := time.Now()
	return func(err error) {
		result := resultOK
		if err != nil {
			result = resultError
		}
		t.portCalls.WithLabelValues(port, method, result).Inc()
		t.portSeconds.WithLabelValues(port, method).Observe(time.Since(started).Seconds())
	}
}

// errorClass names an error for a span without copying its text, which may
// name buckets or keys.
func errorClass(err error) string {
	for _, known := range []error{
		domain.ErrBucketNotFound, domain.ErrObjectNotFound, domain.ErrBucketAlreadyExists, domain.ErrBucketNotEmpty,
		domain.ErrIntegrity, domain.ErrShardNotFound, domain.ErrKeyUnavailable, domain.ErrUnsupportedFormat,
		domain.ErrNotLeader, domain.ErrShuttingDown, domain.ErrInvalidArgument, domain.ErrAccessDenied,
		domain.ErrNotBootstrapped, domain.ErrAlreadyBootstrapped, context.Canceled, context.DeadlineExceeded,
	} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return "error"
}

// ObserveHeal records the outcome of healing one object.
func (t *Telemetry) ObserveHeal(r app.HealResult) {
	result := "healthy"
	switch {
	case r.Unrecoverable:
		result = "unrecoverable"
	case r.Damaged > 0:
		result = "healed"
	}
	t.healObjects.WithLabelValues(result).Inc()
	t.healShards.Add(float64(r.Rebuilt))
}

// ObserveScrub records a completed pass of the scrubber.
func (t *Telemetry) ObserveScrub(s app.ScrubStats) {
	t.scrubPasses.Inc()
	t.scrubObjects.Add(float64(s.Objects))
	t.scrubBytes.Add(float64(s.Bytes))
}

// ObserveLifecycle records a completed pass of the lifecycle worker.
func (t *Telemetry) ObserveLifecycle(s app.LifecycleStats) {
	for action, n := range map[string]int{
		"expired": s.Expired, "noncurrent_removed": s.Noncurrent, "marker_removed": s.Markers,
		"upload_aborted": s.Aborted, "kept_by_lock": s.Kept, "changed_meanwhile": s.Skipped, "failed": s.Failed,
	} {
		t.lifecycle.WithLabelValues(action).Add(float64(n))
	}
}

// ObserveAccessDropped counts reads that were not counted towards the record
// of who read an object.
func (t *Telemetry) ObserveAccessDropped(reads int64) {
	t.accessDropped.Add(float64(reads))
}

// ObserveQuotaRefusal counts a write refused for a bucket's quota
// (app.QuotaServiceConfig.OnRefusal). Which bucket is not said.
func (t *Telemetry) ObserveQuotaRefusal() {
	t.quotaRefusals.Inc()
}

// ObserveUsageDrift counts a recount of a bucket's usage that found other
// totals than were kept (app.UsageCounterConfig.OnDrift). Which bucket is
// not said.
func (t *Telemetry) ObserveUsageDrift() {
	t.usageDrift.Inc()
}

// ObserveGC records a completed pass of the garbage collector.
func (t *Telemetry) ObserveGC(s app.GCStats) {
	t.gcPasses.Inc()
	t.gcRemoved.Add(float64(s.Removed))
}

// ObserveEvent counts an event. It is a consumer of the event bus.
func (t *Telemetry) ObserveEvent(_ context.Context, e ports.Event) {
	t.events.WithLabelValues(e.Type).Inc()
}
