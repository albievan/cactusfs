package telemetry_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/albievan/cactusfs/internal/adapters/telemetry"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/throttle"
)

// scriptedThrottle answers each admission with the next of its script.
type scriptedThrottle struct {
	answers []throttleAnswer
	peek    error
	status  throttle.NodeStatus
}

var _ telemetry.Throttler = (*scriptedThrottle)(nil)

type throttleAnswer struct {
	waited time.Duration
	err    error
}

func (s *scriptedThrottle) Admit(context.Context, throttle.Facts, func(time.Duration)) (time.Duration, error) {
	a := s.answers[0]
	s.answers = s.answers[1:]
	return a.waited, a.err
}
func (s *scriptedThrottle) Peek(netip.Addr) error                { return s.peek }
func (s *scriptedThrottle) ChargeFailedAuth(netip.Addr)          {}
func (s *scriptedThrottle) LocalStatus(bool) throttle.NodeStatus { return s.status }
func (s *scriptedThrottle) Status(context.Context, iam.Principal, bool) (app.ThrottleStatus, error) {
	return app.ThrottleStatus{}, nil
}

// throttleSeries is every series of the throttle as one line each, as the
// text format writes them: name{labels} value - and _count for a histogram.
func throttleSeries(t *testing.T, tel *telemetry.Telemetry) string {
	t.Helper()
	families, err := tel.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, family := range families {
		if !strings.HasPrefix(family.GetName(), "cactusfs_throttle_") {
			continue
		}
		for _, m := range family.GetMetric() {
			var labels []string
			for _, l := range m.GetLabel() {
				labels = append(labels, l.GetName()+"="+strconv.Quote(l.GetValue()))
			}
			name := family.GetName()
			if len(labels) > 0 {
				name += "{" + strings.Join(labels, ",") + "}"
			}
			switch {
			case m.GetCounter() != nil:
				fmt.Fprintf(&b, "%s %v\n", name, m.GetCounter().GetValue())
			case m.GetGauge() != nil:
				fmt.Fprintf(&b, "%s %v\n", name, m.GetGauge().GetValue())
			case m.GetHistogram() != nil:
				fmt.Fprintf(&b, "%s_count %d\n", name, m.GetHistogram().GetSampleCount())
			}
		}
	}
	return b.String()
}

// TestThrottleMetrics (PLAN BR.12; ADR-0059 item 32): every decision is
// counted by verdict, scope and reason, a wait is measured, the gauges are
// read from the throttle, a request held back has a span event - and no
// series or event names a user, a key, a bucket or an address.
func TestThrottleMetrics(t *testing.T) {
	t.Parallel()
	recorder := tracetest.NewSpanRecorder()
	tel := newTelemetry(t, recorder)
	if out := throttleSeries(t, tel); strings.Contains(out, "cactusfs_throttle_queued") {
		t.Fatalf("the gauges are there before a throttle is: %s", out)
	}
	source := &scriptedThrottle{
		answers: []throttleAnswer{
			{},
			{waited: 300 * time.Millisecond},
			{err: &throttle.RefusedError{Scope: throttle.ScopeAccessKey, Reason: throttle.ReasonQueueOff, RetryAfter: time.Second}},
			{err: &throttle.RefusedError{Scope: throttle.ScopeNode, Reason: throttle.ReasonFull}},
			{err: &throttle.RefusedError{Scope: throttle.ScopeNode, Stopping: true}},
			{err: context.Canceled},
		},
		peek: &throttle.RefusedError{Scope: throttle.ScopeAddress, Reason: throttle.ReasonWait},
		status: throttle.NodeStatus{
			Enforcing: true, Capacity: 1024, Limiters: 3, QueuedByScope: map[throttle.Scope]int{throttle.ScopeBucket: 2},
			Top: []throttle.TopKey{{Scope: throttle.ScopeUser, Key: "alice-the-user", Requests: 9}},
		},
	}
	th := tel.InstrumentThrottle(source)
	facts := throttle.Facts{User: "alice-the-user", AccessKey: "AKIASECRETIVE000", Address: netip.MustParseAddr("10.9.8.7"), Bucket: "private-photos"}
	handler := tel.TraceAdmin(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		for range 6 {
			_, _ = th.Admit(r.Context(), facts, nil)
		}
	}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/buckets", nil))
	if err := th.Peek(facts.Address); err == nil {
		t.Error("Peek lost its refusal")
	}

	out := throttleSeries(t, tel)
	for _, want := range []string{
		`cactusfs_throttle_requests_total{reason="none",scope="none",verdict="admitted"} 1`,
		`cactusfs_throttle_requests_total{reason="none",scope="none",verdict="admitted_after_wait"} 1`,
		`cactusfs_throttle_requests_total{reason="queue_off",scope="access_key",verdict="refused"} 1`,
		`cactusfs_throttle_requests_total{reason="full",scope="node",verdict="refused"} 1`,
		`cactusfs_throttle_requests_total{reason="stopping",scope="node",verdict="refused"} 1`,
		`cactusfs_throttle_requests_total{reason="none",scope="none",verdict="cancelled"} 1`,
		`cactusfs_throttle_requests_total{reason="wait",scope="address",verdict="refused"} 1`,
		`cactusfs_throttle_wait_seconds_count 1`,
		`cactusfs_throttle_queued{scope="bucket"} 2`,
		`cactusfs_throttle_queued{scope="user"} 0`,
		`cactusfs_throttle_queue_capacity 1024`,
		`cactusfs_throttle_limiters 3`,
		`cactusfs_throttle_enforcing 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %s", want)
		}
	}
	// The cardinality of the series: only scope, verdict and reason.
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "cactusfs_throttle_") {
			continue
		}
		for _, private := range []string{"alice", "AKIA", "10.9.8.7", "private-photos"} {
			if strings.Contains(line, private) {
				t.Errorf("a series names %q: %s", private, line)
			}
		}
		if _, rest, found := strings.Cut(line, "{"); found {
			labels, _, _ := strings.Cut(rest, "}")
			for _, pair := range strings.Split(labels, ",") {
				name, _, _ := strings.Cut(pair, "=")
				if name != "scope" && name != "verdict" && name != "reason" && name != "le" {
					t.Errorf("a series has the label %q: %s", name, line)
				}
			}
		}
	}

	spans := recorder.Ended()
	if len(spans) != 1 {
		t.Fatalf("%d spans", len(spans))
	}
	events := 0
	for _, e := range spans[0].Events() {
		if e.Name != "throttle" {
			continue
		}
		events++
		for _, a := range e.Attributes {
			if v := a.Value.String(); strings.Contains(v, "alice") || strings.Contains(v, "AKIA") || strings.Contains(v, "10.9.8.7") {
				t.Errorf("a span event tells %s=%s", a.Key, v)
			}
		}
	}
	if events != 5 {
		t.Errorf("%d span events, want one for each request held back or waiting: 5", events)
	}
}
