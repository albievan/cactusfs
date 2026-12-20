package telemetry_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/albievan/cactusfs/internal/adapters/telemetry"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/ports"
)

// nullExportSource and nullExportSink answer every call, the first with an
// error.
type nullExportSource struct{}

func (nullExportSource) List(context.Context, string, string, string) ([]ports.ExportObject, string, error) {
	return nil, "", domain.ErrAccessDenied
}

func (nullExportSource) Get(context.Context, string, string) (io.ReadCloser, ports.ExportObject, error) {
	return io.NopCloser(strings.NewReader("x")), ports.ExportObject{Size: 1}, nil
}

type nullExportSink struct{}

func (nullExportSink) Stat(context.Context, string) (int64, bool, error) { return 0, false, nil }

func (nullExportSink) Write(context.Context, string, io.Reader, int64) error { return nil }

// scrapeExport returns what the exporter's /metrics answers.
func scrapeExport(t *testing.T, e *telemetry.Export) string {
	t.Helper()
	rec := httptest.NewRecorder()
	e.MetricsHandler(slog.New(slog.DiscardHandler)).ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics = %d", rec.Code)
	}
	return rec.Body.String()
}

// TestExportTelemetry (PLAN AS.11): the exporter's files by outcome - every
// series there from the start - its passes, its calls across its ports and
// its requests are counted and traced, and no label names a bucket, a key
// or a path.
func TestExportTelemetry(t *testing.T) {
	t.Parallel()
	recorder := tracetest.NewSpanRecorder()
	e, err := telemetry.NewExport(t.Context(), telemetry.ExportConfig{Version: "1.2.3", SpanProcessor: recorder})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Shutdown(context.Background()) }()
	if e.Exporting() {
		t.Error("a span processor of a test exports")
	}
	before := scrapeExport(t, e)
	for _, outcome := range app.ExportOutcomes() {
		if !strings.Contains(before, `cactusfs_export_files_total{outcome="`+string(outcome)+`"} 0`) {
			t.Errorf("no series of %s from the start", outcome)
		}
	}

	e.ObserveOutcome(app.ExportWritten)
	e.ObserveOutcome(app.ExportWritten)
	e.ObserveOutcome(app.ExportRefused)
	e.ObserveOutcome("unheard-of")
	e.ObservePass(app.ExportPass{Written: 2}, nil)
	e.ObservePass(app.ExportPass{}, errors.New("listing refused"))

	ctx := t.Context()
	source := e.InstrumentExportSource(nullExportSource{})
	if _, _, err := source.List(ctx, "stage-bucket-x", "", ""); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("List = %v", err)
	}
	body, _, err := source.Get(ctx, "stage-bucket-x", "secret-plans.pdf")
	if err != nil {
		t.Fatal(err)
	}
	_ = body.Close()
	sink := e.InstrumentExportSink(nullExportSink{})
	if _, _, err := sink.Stat(ctx, "secret-plans.pdf"); err != nil {
		t.Fatal(err)
	}
	if err := sink.Write(ctx, "secret-plans.pdf", strings.NewReader("x"), 1); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer server.Close()
	client := &http.Client{Transport: e.Transport(http.DefaultTransport)}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/staging/secret-plans.pdf", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	got := scrapeExport(t, e)
	for _, want := range []string{
		`cactusfs_export_files_total{outcome="written"} 2`,
		`cactusfs_export_files_total{outcome="refused"} 1`,
		`cactusfs_export_files_total{outcome="other"} 1`,
		`cactusfs_export_passes_total{result="ok"} 1`,
		`cactusfs_export_passes_total{result="failed"} 1`,
		`cactusfs_port_calls_total{method="List",port="export_source",result="error"} 1`,
		`cactusfs_port_calls_total{method="Get",port="export_source",result="ok"} 1`,
		`cactusfs_port_calls_total{method="Write",port="export_sink",result="ok"} 1`,
		`cactusfs_export_requests_total{code="403",method="GET"} 1`,
		`cactusfs_build_info{goversion=`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the metrics do not have %s", want)
		}
	}
	if strings.Contains(got, `cactusfs_export_last_success_timestamp_seconds 0`) {
		t.Error("a pass that did not fail left no time")
	}
	if strings.Contains(got, "secret-plans") || strings.Contains(got, "stage-bucket-x") {
		t.Error("a label names a key or a bucket")
	}

	var names []string
	for _, span := range recorder.Ended() {
		names = append(names, span.Name())
		for _, attr := range span.Attributes() {
			if strings.Contains(attr.Value.String(), "secret-plans") {
				t.Errorf("span %s names the key", span.Name())
			}
		}
	}
	for _, want := range []string{"export_source.List", "export_source.Get", "export_sink.Stat", "export_sink.Write", "s3client GET"} {
		if !slices.Contains(names, want) {
			t.Errorf("no span %s among %v", want, names)
		}
	}
	for _, port := range []any{source, sink} {
		if _, ok := port.(telemetry.Instrumented); !ok {
			t.Errorf("%T is not instrumented", port)
		}
	}
}

// TestExportTelemetryRefusesAPlainCollector: the collector is held to the
// node's rules.
func TestExportTelemetryRefusesAPlainCollector(t *testing.T) {
	t.Parallel()
	if _, err := telemetry.NewExport(t.Context(), telemetry.ExportConfig{OTLPEndpoint: "http://collector.example:4318"}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("NewExport with a plain collector = %v", err)
	}
}
