package telemetry

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/ports"
)

// The telemetry of the exporter (ADR-0050): "cactusfs export" is a process
// of its own, with a registry of its own - what it did to files, its passes,
// its calls across its two ports - served unauthenticated on its own
// listener, and traces as the node's are. No label names a bucket, a key or
// a path.

// The ports of the exporter, as cactusfs_port_calls_total names them.
const (
	portExportSource = "export_source"
	portExportSink   = "export_sink"
)

// ExportConfig configures Export.
type ExportConfig struct {
	// Version is the release, in cactusfs_build_info.
	Version string
	// OTLPEndpoint is the trace collector, as Config.OTLPEndpoint; empty,
	// no span leaves the process.
	OTLPEndpoint string
	// Logger is told that spans could not be exported, as Config.Logger.
	Logger *slog.Logger
	// SpanProcessor, when not nil, receives every span; tests use it.
	SpanProcessor sdktrace.SpanProcessor
}

// Export owns the exporter's metrics and traces.
type Export struct {
	// t holds the tracer and the counters of port calls, which the
	// decorators share with the node's.
	t           *Telemetry
	files       *prometheus.CounterVec
	passes      *prometheus.CounterVec
	lastSuccess prometheus.Gauge
	requests    *prometheus.CounterVec
}

// NewExport returns the exporter's telemetry. The caller calls Shutdown.
func NewExport(ctx context.Context, cfg ExportConfig) (*Export, error) {
	t := &Telemetry{registry: prometheus.NewRegistry(), shutdown: func(context.Context) error { return nil }}
	if err := t.initTracing(ctx, Config{Version: cfg.Version, OTLPEndpoint: cfg.OTLPEndpoint, Logger: cfg.Logger, SpanProcessor: cfg.SpanProcessor}); err != nil {
		return nil, fmt.Errorf("telemetry.NewExport: %w", err)
	}
	t.portCalls = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cactusfs_port_calls_total", Help: "Calls across an outbound adapter boundary by port, method and result.",
	}, []string{"port", "method", "result"})
	t.portSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "cactusfs_port_call_duration_seconds", Help: "Duration of calls across an outbound adapter boundary.",
		Buckets: prometheus.ExponentialBuckets(0.0001, 4, 9),
	}, []string{"port", "method"})
	e := &Export{
		t: t,
		files: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cactusfs_export_files_total",
			Help: "Objects of the staging bucket the exporter judged, by outcome: written, present (there already with its size), refused (no portable path) or failed; no bucket, key or path is named.",
		}, []string{"outcome"}),
		passes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cactusfs_export_passes_total", Help: "Passes of the exporter over its staging bucket, by result: ok or failed (the listing or the destination could not be read).",
		}, []string{"result"}),
		lastSuccess: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "cactusfs_export_last_success_timestamp_seconds", Help: "When the exporter last finished a pass that did not fail, as Unix seconds; 0 before the first.",
		}),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cactusfs_export_requests_total", Help: "Requests of the exporter to the S3 API, by method and HTTP status code (0: no answer).",
		}, []string{"method", "code"}),
	}
	for _, outcome := range app.ExportOutcomes() {
		e.files.WithLabelValues(string(outcome))
	}
	for _, result := range []string{resultOK, "failed"} {
		e.passes.WithLabelValues(result)
	}
	buildInfo := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "cactusfs_build_info", Help: "Build information; the value is always 1.",
	}, []string{"version", "goversion"})
	buildInfo.WithLabelValues(cfg.Version, runtime.Version()).Set(1)
	for _, collector := range []prometheus.Collector{
		buildInfo, e.files, e.passes, e.lastSuccess, e.requests, t.portCalls, t.portSeconds,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{Namespace: "cactusfs"}),
	} {
		if err := t.registry.Register(collector); err != nil {
			return nil, fmt.Errorf("telemetry.NewExport: %w", err)
		}
	}
	return e, nil
}

// Exporting reports whether traces are exported.
func (e *Export) Exporting() bool { return e.t.Exporting() }

// Shutdown flushes pending spans and stops the trace exporter.
func (e *Export) Shutdown(ctx context.Context) error { return e.t.Shutdown(ctx) }

// ObserveOutcome counts one object of a pass (app.ExporterConfig.OnOutcome).
func (e *Export) ObserveOutcome(o app.ExportOutcome) {
	known := make([]string, 0, 4)
	for _, outcome := range app.ExportOutcomes() {
		known = append(known, string(outcome))
	}
	e.files.WithLabelValues(word(string(o), known)).Inc()
}

// ObservePass counts a pass (app.ExporterConfig.OnPass) and, of one that did
// not fail, when it ended.
func (e *Export) ObservePass(_ app.ExportPass, err error) {
	if err != nil {
		e.passes.WithLabelValues("failed").Inc()
		return
	}
	e.passes.WithLabelValues(resultOK).Inc()
	e.lastSuccess.Set(float64(time.Now().Unix()))
}

// MetricsHandler serves the exporter's metrics in the Prometheus text
// format. It asks for no credential: the exporter holds no identity to judge
// one by, and its metrics name nothing of the data - the listener is the
// operator's to keep inside the pod, the container or the machine.
func (e *Export) MetricsHandler(logger *slog.Logger) http.Handler {
	metrics := promhttp.HandlerFor(e.t.registry, promhttp.HandlerOpts{ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelWarn)})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		metrics.ServeHTTP(w, r)
	})
}

// Transport wraps the transport of the S3 reader so that every request is a
// client span and counted by method and status. Neither names the URL,
// whose path is a bucket and a key.
func (e *Export) Transport(next http.RoundTripper) http.RoundTripper {
	return roundTripper{e: e, next: next}
}

type roundTripper struct {
	e    *Export
	next http.RoundTripper
}

// RoundTrip implements http.RoundTripper.
func (rt roundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	ctx, span := rt.e.t.tracer.Start(r.Context(), "s3client "+r.Method, trace.WithSpanKind(trace.SpanKindClient))
	defer span.End()
	span.SetAttributes(attribute.String("http.request.method", r.Method))
	resp, err := rt.next.RoundTrip(r.WithContext(ctx))
	if err != nil {
		span.SetStatus(codes.Error, errorClass(err))
		rt.e.requests.WithLabelValues(r.Method, "0").Inc()
		return nil, err
	}
	code := strconv.Itoa(resp.StatusCode)
	span.SetAttributes(attribute.Int("http.response.status_code", resp.StatusCode))
	if resp.StatusCode >= http.StatusInternalServerError {
		span.SetStatus(codes.Error, code)
	}
	rt.e.requests.WithLabelValues(r.Method, code).Inc()
	return resp, nil
}

// InstrumentExportSource returns next wrapped so that every call is traced
// and counted.
func (e *Export) InstrumentExportSource(next ports.ExportSource) ports.ExportSource {
	return &exportSource{t: e.t, next: next}
}

type exportSource struct {
	t    *Telemetry
	next ports.ExportSource
}

func (*exportSource) instrumented() {}

// List implements ports.ExportSource.
func (s *exportSource) List(ctx context.Context, bucketName, prefix, after string) ([]ports.ExportObject, string, error) {
	ctx, done := s.t.call(ctx, portExportSource, "List")
	page, next, err := s.next.List(ctx, bucketName, prefix, after)
	done(err)
	return page, next, err
}

// Get implements ports.ExportSource. The call ends when the answer's
// headers have arrived; the body is read by the sink.
func (s *exportSource) Get(ctx context.Context, bucketName, key string) (io.ReadCloser, ports.ExportObject, error) {
	ctx, done := s.t.call(ctx, portExportSource, "Get")
	body, o, err := s.next.Get(ctx, bucketName, key)
	done(err)
	return body, o, err
}

// InstrumentExportSink returns next wrapped so that every call is traced and
// counted.
func (e *Export) InstrumentExportSink(next ports.ExportSink) ports.ExportSink {
	return &exportSink{t: e.t, next: next}
}

type exportSink struct {
	t    *Telemetry
	next ports.ExportSink
}

func (*exportSink) instrumented() {}

// Stat implements ports.ExportSink.
func (s *exportSink) Stat(ctx context.Context, path string) (int64, bool, error) {
	ctx, done := s.t.call(ctx, portExportSink, "Stat")
	size, found, err := s.next.Stat(ctx, path)
	done(err)
	return size, found, err
}

// Write implements ports.ExportSink.
func (s *exportSink) Write(ctx context.Context, path string, body io.Reader, size int64) error {
	ctx, done := s.t.call(ctx, portExportSink, "Write")
	err := s.next.Write(ctx, path, body, size)
	done(err)
	return err
}
