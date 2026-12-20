package telemetry_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/albievan/cactusfs/internal/adapters/telemetry"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/ports"
)

// fixedTransforms says how many rows wait for transformations, or that it
// cannot say.
type fixedTransforms struct {
	pending uint64
	known   bool
}

func (f fixedTransforms) TransformPending() (uint64, bool) { return f.pending, f.known }

// TestTransformsAreCounted (PLAN AJ.10): what the copies of name
// transformations came to is counted by outcome and, of a skipped one, by
// reason - every series there from the start, a word this release does not
// know as "other" - and no bucket, key or rule is a label.
func TestTransformsAreCounted(t *testing.T) {
	t.Parallel()
	tel := newTelemetry(t, nil)
	before := gauges(t, tel)
	for _, series := range []string{
		"cactusfs_transform_copies_total{outcome=copied,reason=none}", "cactusfs_transform_copies_total{outcome=already,reason=none}",
		"cactusfs_transform_copies_total{outcome=failed,reason=none}", "cactusfs_transform_copies_total{outcome=skipped,reason=gave_up}",
		"cactusfs_transform_copies_total{outcome=skipped,reason=access_denied}", "cactusfs_transform_copies_total{outcome=skipped,reason=no_match}",
	} {
		if value, ok := before[series]; !ok || value != 0 {
			t.Errorf("before anything happened %s = %v (exposed %v), want 0", series, value, ok)
		}
	}
	tel.ObserveTransform(app.TransformCopied, "")
	tel.ObserveTransform(app.TransformCopied, "")
	tel.ObserveTransform(app.TransformAlready, "")
	tel.ObserveTransform(app.TransformFailed, "")
	tel.ObserveTransform(app.TransformSkipped, app.ReasonQuota)
	tel.ObserveTransform(app.TransformSkipped, "bucket photos key 0231231.jpg")
	tel.ObserveTransformGaveUp()
	got := gauges(t, tel)
	for series, want := range map[string]float64{
		"cactusfs_transform_copies_total{outcome=copied,reason=none}":     2,
		"cactusfs_transform_copies_total{outcome=already,reason=none}":    1,
		"cactusfs_transform_copies_total{outcome=failed,reason=none}":     1,
		"cactusfs_transform_copies_total{outcome=skipped,reason=quota}":   1,
		"cactusfs_transform_copies_total{outcome=skipped,reason=other}":   1,
		"cactusfs_transform_copies_total{outcome=skipped,reason=gave_up}": 1,
	} {
		if got[series] != want {
			t.Errorf("%s = %v, want %v", series, got[series], want)
		}
	}
	if text := fmt.Sprint(got); strings.Contains(text, "0231231") || strings.Contains(text, "photos") {
		t.Errorf("a key or a bucket is a label: %s", text)
	}
}

// TestTheReasonsOfSubBucketsAreCounted (PLAN AK.5, ADR-0045): a target
// sub-bucket that is gone and an item's sub-bucket that would be too deep
// are series of their own from the start, and are counted as themselves,
// never as "other".
func TestTheReasonsOfSubBucketsAreCounted(t *testing.T) {
	t.Parallel()
	tel := newTelemetry(t, nil)
	reasons := []app.TransformReason{app.ReasonNoTargetSubBucket, app.ReasonSubBucketTooDeep}
	before := gauges(t, tel)
	for _, reason := range reasons {
		series := "cactusfs_transform_copies_total{outcome=skipped,reason=" + string(reason) + "}"
		if value, ok := before[series]; !ok || value != 0 {
			t.Errorf("before anything happened %s = %v (exposed %v), want 0", series, value, ok)
		}
	}
	for i, reason := range reasons {
		for range i + 1 {
			tel.ObserveTransform(app.TransformSkipped, reason)
		}
	}
	got := gauges(t, tel)
	for i, reason := range reasons {
		if series := "cactusfs_transform_copies_total{outcome=skipped,reason=" + string(reason) + "}"; got[series] != float64(i+1) {
			t.Errorf("%s = %v, want %d", series, got[series], i+1)
		}
	}
	if other := got["cactusfs_transform_copies_total{outcome=skipped,reason=other}"]; other != 0 {
		t.Errorf("a reason of sub-buckets was counted as other %v times", other)
	}
}

// TestTransformGauge: the leader's rows waiting for transformations are a
// series, every bucket together; on every other node, and with no source,
// the series is absent.
func TestTransformGauge(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		source telemetry.TransformSource
		want   float64
		shown  bool
	}{
		"no source":                 {},
		"a node that does not lead": {source: fixedTransforms{}},
		"a leader with nothing":     {source: fixedTransforms{known: true}, shown: true},
		"a leader behind":           {source: fixedTransforms{known: true, pending: 42}, want: 42, shown: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tel := newTelemetry(t, nil)
			if tt.source != nil {
				tel.ObserveTransforms(tt.source)
			}
			value, shown := gauges(t, tel)["cactusfs_transform_pending{}"]
			if shown != tt.shown || value != tt.want {
				t.Errorf("cactusfs_transform_pending = %v (exposed %v), want %v (%v)", value, shown, tt.want, tt.shown)
			}
			tel.ObserveTransforms(nil)
			if _, shown := gauges(t, tel)["cactusfs_transform_pending{}"]; shown {
				t.Error("once the source is detached the gauge is exposed")
			}
		})
	}
}

// statusOf is a ports.TransformStatusReader that answers as a test says.
type statusOf func(ctx context.Context, bucket string) (ports.TransformStatus, error)

func (f statusOf) TransformStatus(ctx context.Context, bucket string) (ports.TransformStatus, error) {
	return f(ctx, bucket)
}

// TestTransformStatusIsInstrumented: every question to the leader about the
// transformations of a bucket is a span and is counted by result, and the
// bucket is neither a label nor an attribute.
func TestTransformStatusIsInstrumented(t *testing.T) {
	t.Parallel()
	recorder := tracetest.NewSpanRecorder()
	tel := newTelemetry(t, recorder)
	reader := tel.InstrumentTransformStatus(statusOf(func(_ context.Context, bucket string) (ports.TransformStatus, error) {
		if bucket == "secret-bucket-a" {
			return ports.TransformStatus{Bucket: bucket, State: ports.DeliveryOK}, nil
		}
		return ports.TransformStatus{}, fmt.Errorf("%w: secret-bucket-b", domain.ErrEntityNotFound)
	}))
	if st, err := reader.TransformStatus(t.Context(), "secret-bucket-a"); err != nil || st.State != ports.DeliveryOK {
		t.Fatalf("TransformStatus = %+v, %v", st, err)
	}
	if _, err := reader.TransformStatus(t.Context(), "secret-bucket-b"); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Fatalf("TransformStatus of none = %v", err)
	}
	metrics := scrape(t, tel)
	wantEveryMethod(t, metrics, "transform_status", methodsOf[ports.TransformStatusReader]())
	for _, want := range []string{
		"cactusfs_port_calls_total method=TransformStatus port=transform_status result=ok",
		"cactusfs_port_calls_total method=TransformStatus port=transform_status result=error",
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("metrics lack %q", want)
		}
	}
	if !contains(spanNames(recorder), "transform_status.TransformStatus") {
		t.Errorf("no span transform_status.TransformStatus among %v", spanNames(recorder))
	}
	wantNothingOf(t, tel, recorder, "secret")
}

// numbersOf is a ports.TransformNumbers of functions.
type numbersOf struct {
	claim func(ctx context.Context, sourceBucket string, claims []bucket.TransformClaim) ([]uint64, error)
}

func (n numbersOf) ClaimTransformNumbers(ctx context.Context, sourceBucket string, claims []bucket.TransformClaim) ([]uint64, error) {
	return n.claim(ctx, sourceBucket, claims)
}

func (numbersOf) SweepTransformNumbers(context.Context, string, []string, int) (bool, error) {
	return false, nil
}

// TestTransformNumbersAreInstrumented (PLAN AS.7, ADR-0049): every claim
// and sweep of numbers is a span and is counted by result, every number
// claimed is counted, and neither a bucket, a key, an item nor a rule is a
// label or an attribute.
func TestTransformNumbersAreInstrumented(t *testing.T) {
	t.Parallel()
	recorder := tracetest.NewSpanRecorder()
	tel := newTelemetry(t, recorder)
	numbers := tel.InstrumentTransformNumbers(numbersOf{claim: func(_ context.Context, sourceBucket string, claims []bucket.TransformClaim) ([]uint64, error) {
		if sourceBucket == "secret-bucket-b" {
			return nil, fmt.Errorf("%w: secret-bucket-b", domain.ErrUnavailable)
		}
		out := make([]uint64, len(claims))
		for i := range out {
			out[i] = uint64(i + 1)
		}
		return out, nil
	}})
	if before := gauges(t, tel)["cactusfs_transform_numbers_claimed_total{}"]; before != 0 {
		t.Errorf("before anything was claimed: %v", before)
	}
	claims := []bucket.TransformClaim{
		{RuleID: "secret-rule", Item: "secret-item", Key: "secret-key/a", DataID: "x"},
		{RuleID: "secret-rule", Item: "secret-item", Key: "secret-key/b", DataID: "y"},
	}
	if got, err := numbers.ClaimTransformNumbers(t.Context(), "secret-bucket-a", claims); err != nil || len(got) != 2 {
		t.Fatalf("ClaimTransformNumbers = %v, %v", got, err)
	}
	if _, err := numbers.ClaimTransformNumbers(t.Context(), "secret-bucket-b", claims); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("a claim that fails = %v", err)
	}
	if _, err := numbers.SweepTransformNumbers(t.Context(), "secret-bucket-a", []string{"secret-rule"}, 10); err != nil {
		t.Fatal(err)
	}
	if got := gauges(t, tel)["cactusfs_transform_numbers_claimed_total{}"]; got != 2 {
		t.Errorf("cactusfs_transform_numbers_claimed_total = %v, want 2", got)
	}
	metrics := scrape(t, tel)
	wantEveryMethod(t, metrics, "transform_numbers", methodsOf[ports.TransformNumbers]())
	for _, want := range []string{
		"cactusfs_port_calls_total method=ClaimTransformNumbers port=transform_numbers result=ok",
		"cactusfs_port_calls_total method=ClaimTransformNumbers port=transform_numbers result=error",
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("metrics lack %q", want)
		}
	}
	wantNothingOf(t, tel, recorder, "secret")
}
