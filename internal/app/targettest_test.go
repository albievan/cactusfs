package app_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// testMarkedURL is an endpoint whose words no answer of a test may hold.
const testMarkedURL = "https://hooks.example.com/MARKED-test-path"

// testPublishers is the TestPublisherSource of the tests: each test gets the
// one publisher, or the failure given; what was made and let go is counted.
type testPublishers struct {
	mu        sync.Mutex
	publisher ports.EventPublisher
	err       error
	made      int
	released  int
	// block, when not nil, holds every publish until it is closed.
	block chan struct{}
}

func (s *testPublishers) TestPublisher(context.Context, delivery.Target) (ports.EventPublisher, func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return nil, nil, s.err
	}
	s.made++
	publisher := s.publisher
	if s.block != nil {
		inner, block := publisher, s.block
		publisher = publisherFunc(func(ctx context.Context, e ports.Event) error {
			select {
			case <-block:
			case <-ctx.Done():
				return ctx.Err()
			}
			return inner.Publish(ctx, e)
		})
	}
	return publisher, func() {
		s.mu.Lock()
		s.released++
		s.mu.Unlock()
	}, nil
}

// publisherFunc is a function that is a ports.EventPublisher.
type publisherFunc func(ctx context.Context, e ports.Event) error

func (f publisherFunc) Publish(ctx context.Context, e ports.Event) error { return f(ctx, e) }

// testRunner is a runner over a store that holds a webhook "hook", a NATS
// target "bus" and another deployment "site-b".
type testRunner struct {
	runner     *app.TargetTestRunner
	clock      *porttest.Clock
	publisher  *fakePublisher
	publishers *testPublishers
	logs       *syncBuffer
	active     *bool
	tests      []string
}

func newTestRunner(ctx context.Context, t *testing.T) *testRunner {
	t.Helper()
	meta := porttest.NewMemMetadata()
	for _, target := range []delivery.Target{
		porttest.SampleTarget("hook", delivery.KindWebhook),
		porttest.SampleTarget("bus", delivery.KindNATS),
		porttest.SampleTarget("site-b", delivery.KindS3),
	} {
		if err := meta.PutTarget(ctx, target, audit.Record{}); err != nil {
			t.Fatal(err)
		}
	}
	r := &testRunner{clock: porttest.NewClock(testNow), publisher: &fakePublisher{}, logs: &syncBuffer{}, active: new(bool)}
	*r.active = true
	r.publishers = &testPublishers{publisher: r.publisher}
	var mu sync.Mutex
	r.runner = app.NewTargetTestRunner(app.TargetTestRunnerConfig{
		Targets: meta, Publishers: r.publishers, Active: func() bool { return *r.active }, Clock: r.clock, Entropy: rand.Reader,
		Logger: slog.New(slog.NewJSONHandler(r.logs, nil)),
		OnTest: func(kind delivery.Kind, result delivery.TestResult, class delivery.Class) {
			mu.Lock()
			r.tests = append(r.tests, fmt.Sprintf("%s %s %s", kind, result, class))
			mu.Unlock()
		},
	})
	return r
}

// TestTheRunnerSendsTheTestMessage: a test of a webhook or a NATS target is
// one message of the type of a test, with the ID of the test and its body,
// through a publisher made for it and let go after.
func TestTheRunnerSendsTheTestMessage(t *testing.T) {
	t.Parallel()
	r := newTestRunner(context.Background(), t)
	for i, name := range []string{"hook", "bus"} {
		got, err := r.runner.TestTarget(context.Background(), name, "user/alice")
		if err != nil || got.Result != delivery.TestOK || got.Class != delivery.ClassNone || !delivery.ValidTestID(got.TestID) {
			t.Fatalf("a test of %s = %+v, %v", name, got, err)
		}
		e := r.publisher.published()[i]
		want, err := delivery.TestMessage(name, got.TestID, testNow)
		if err != nil {
			t.Fatal(err)
		}
		body, ok := e.Data.(json.RawMessage)
		if e.ID != "test-"+got.TestID || e.Type != ports.MessageTargetTest || !e.Time.Equal(testNow) || !ok || !bytes.Equal(body, want) {
			t.Errorf("the test of %s is sent as %+v", name, e)
		}
	}
	if r.publishers.made != 2 || r.publishers.released != 2 {
		t.Errorf("%d publishers made, %d let go; want 2 and 2", r.publishers.made, r.publishers.released)
	}
	if strings.Join(r.tests, "; ") != "webhook ok ; nats ok " {
		t.Errorf("told %q", r.tests)
	}
}

// TestTheRunnerAnswersTheClassAndLogsTheWords: a test that fails answers
// its class - never the words of the failure, which are in the log.
func TestTheRunnerAnswersTheClassAndLogsTheWords(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		publish, source error
		want            delivery.Class
	}{
		"refused for want of a credential": {publish: delivery.Failed(delivery.ClassAuth, errors.New("401 from "+testMarkedURL)), want: delivery.ClassAuth},
		"nothing listens":                  {publish: delivery.Failed(delivery.ClassConnect, errors.New("dial "+testMarkedURL)), want: delivery.ClassConnect},
		"out of time":                      {publish: fmt.Errorf("post %s: %w", testMarkedURL, context.DeadlineExceeded), want: delivery.ClassTimeout},
		"no stream":                        {publish: delivery.Failed(delivery.ClassNoStream, errors.New("no stream at "+testMarkedURL)), want: delivery.ClassNoStream},
		"a class that is no word":          {publish: delivery.Failed(delivery.Class(testMarkedURL), errors.New("x")), want: delivery.ClassInternal},
		"no publisher made":                {source: delivery.Failed(delivery.ClassInternal, errors.New("unwrap "+testMarkedURL)), want: delivery.ClassInternal},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRunner(context.Background(), t)
			r.publisher.err = tt.publish
			r.publishers.err = tt.source
			got, err := r.runner.TestTarget(context.Background(), "hook", "user/alice")
			if err != nil || got.Result != delivery.TestFailed || got.Class != tt.want || !delivery.ValidTestID(got.TestID) {
				t.Fatalf("TestTarget = %+v, %v; want failed %s", got, err, tt.want)
			}
			if fmt.Sprint(got) == "" || strings.Contains(fmt.Sprintf("%+v", got), testMarkedURL) {
				t.Errorf("the answer holds the mark: %+v", got)
			}
			if !strings.Contains(r.logs.String(), `"test of a target failed"`) || !strings.Contains(r.logs.String(), got.TestID) {
				t.Errorf("the failure is not in the log: %s", r.logs.String())
			}
		})
	}
}

// TestTheRunnerRefuses: a node that does not lead tests nothing; a target
// that is not there, of kind s3, or of a name that is none, is not tested.
func TestTheRunnerRefuses(t *testing.T) {
	t.Parallel()
	r := newTestRunner(context.Background(), t)
	for name, tt := range map[string]struct {
		target string
		want   error
	}{
		"not there":          {"gone", domain.ErrEntityNotFound},
		"another deployment": {"site-b", domain.ErrInvalidArgument},
		"no name":            {"Bad Name", domain.ErrInvalidArgument},
	} {
		if _, err := r.runner.TestTarget(context.Background(), tt.target, "user/alice"); !errors.Is(err, tt.want) {
			t.Errorf("%s: %v, want %v", name, err, tt.want)
		}
	}
	*r.active = false
	if _, err := r.runner.TestTarget(context.Background(), "hook", "user/alice"); !errors.Is(err, domain.ErrNotLeader) {
		t.Errorf("a node that does not lead: %v", err)
	}
	if len(r.publisher.published()) != 0 || len(r.tests) != 0 {
		t.Errorf("a refused test sent %d messages, told %v", len(r.publisher.published()), r.tests)
	}
}

// TestTheRunnerIsBounded: one test of a target at a time; 6 a minute of a
// target, 10 of a caller and 30 in all, each refused with how long to wait;
// a refusal counts nothing, and a minute later there is room again.
func TestTheRunnerIsBounded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	throttled := func(t *testing.T, err error, wait time.Duration) {
		t.Helper()
		var limited *ports.ThrottledError
		if !errors.As(err, &limited) || !errors.Is(err, domain.ErrTooManyRequests) || limited.RetryAfter != wait {
			t.Fatalf("err = %v, want a throttle of %s", err, wait)
		}
	}
	t.Run("a target", func(t *testing.T) {
		t.Parallel()
		r := newTestRunner(ctx, t)
		for i := range app.TargetTestsPerTarget {
			if _, err := r.runner.TestTarget(ctx, "hook", fmt.Sprintf("user/%d", i)); err != nil {
				t.Fatal(err)
			}
			r.clock.Advance(time.Second)
		}
		_, err := r.runner.TestTarget(ctx, "hook", "user/new")
		throttled(t, err, 54*time.Second)
		// Another target is not held by it.
		if _, err := r.runner.TestTarget(ctx, "bus", "user/new"); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(54 * time.Second)
		if _, err := r.runner.TestTarget(ctx, "hook", "user/new"); err != nil {
			t.Fatalf("a minute after the first: %v", err)
		}
	})
	t.Run("a caller", func(t *testing.T) {
		t.Parallel()
		r := newTestRunner(ctx, t)
		for i := range app.TargetTestsPerCaller {
			if _, err := r.runner.TestTarget(ctx, []string{"hook", "bus"}[i%2], "user/alice"); err != nil {
				t.Fatalf("test %d: %v", i, err)
			}
		}
		_, err := r.runner.TestTarget(ctx, "hook", "user/alice")
		throttled(t, err, time.Minute)
		if _, err := r.runner.TestTarget(ctx, "hook", "user/bob"); err != nil {
			t.Fatalf("another caller: %v", err)
		}
	})
	t.Run("the deployment", func(t *testing.T) {
		t.Parallel()
		r := newTestRunner(ctx, t)
		meta := porttest.NewMemMetadata()
		for i := range app.TargetTestsPerDeployment / app.TargetTestsPerTarget {
			if err := meta.PutTarget(ctx, porttest.SampleTarget(fmt.Sprintf("hook-%d", i), delivery.KindWebhook), audit.Record{}); err != nil {
				t.Fatal(err)
			}
		}
		runner := app.NewTargetTestRunner(app.TargetTestRunnerConfig{
			Targets: meta, Publishers: r.publishers, Active: func() bool { return true }, Clock: r.clock, Entropy: rand.Reader,
		})
		for i := range app.TargetTestsPerDeployment {
			if _, err := runner.TestTarget(ctx, fmt.Sprintf("hook-%d", i%5), fmt.Sprintf("user/%d", i)); err != nil {
				t.Fatalf("test %d: %v", i, err)
			}
		}
		_, err := runner.TestTarget(ctx, "hook-0", "user/new")
		throttled(t, err, time.Minute)
	})
	t.Run("one at a time", func(t *testing.T) {
		t.Parallel()
		r := newTestRunner(ctx, t)
		r.publishers.block = make(chan struct{})
		done := make(chan error, 1)
		go func() {
			_, err := r.runner.TestTarget(ctx, "hook", "user/alice")
			done <- err
		}()
		deadline := time.Now().Add(10 * time.Second)
		for {
			r.publishers.mu.Lock()
			made := r.publishers.made
			r.publishers.mu.Unlock()
			if made == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the first test did not begin")
			}
			time.Sleep(time.Millisecond)
		}
		_, err := r.runner.TestTarget(ctx, "hook", "user/bob")
		throttled(t, err, time.Second)
		close(r.publishers.block)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if _, err := r.runner.TestTarget(ctx, "hook", "user/bob"); err != nil {
			t.Fatalf("after the first ended: %v", err)
		}
	})
}

// fakeTester is the ports.TargetTester of the use case's tests.
type fakeTester struct {
	mu     sync.Mutex
	answer ports.TargetTest
	err    error
	asked  []string
}

func (f *fakeTester) TestTarget(_ context.Context, target, caller string) (ports.TargetTest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, target+" by "+caller)
	return f.answer, f.err
}

// TestTargetTest: the use case authorizes, looks for the target, refuses
// another deployment, asks the leader, shows only words, and audits every
// test that ran with the endpoint's origin and never its path.
func TestTargetTest(t *testing.T) {
	t.Parallel()
	id := "0123456789abcdef0123456789abcdef"
	for name, tt := range map[string]struct {
		target string
		answer ports.TargetTest
		err    error
		want   ports.TargetTest
		is     error
	}{
		"taken": {
			target: "hook", answer: ports.TargetTest{Result: delivery.TestOK, TestID: id, Took: 40 * time.Millisecond},
			want: ports.TargetTest{Result: delivery.TestOK, TestID: id, Took: 40 * time.Millisecond},
		},
		"refused": {
			target: "hook", answer: ports.TargetTest{Result: delivery.TestFailed, Class: delivery.ClassAuth, TestID: id},
			want: ports.TargetTest{Result: delivery.TestFailed, Class: delivery.ClassAuth, TestID: id},
		},
		"words where words belong are not shown": {
			target: "hook", answer: ports.TargetTest{Result: "maybe", Class: delivery.Class(testMarkedURL), TestID: testMarkedURL, Took: -time.Second},
			want: ports.TargetTest{Result: delivery.TestFailed, Class: delivery.ClassInternal},
		},
		"failed without a class": {
			target: "hook", answer: ports.TargetTest{Result: delivery.TestFailed, TestID: id},
			want: ports.TargetTest{Result: delivery.TestFailed, Class: delivery.ClassInternal, TestID: id},
		},
		"not there":                 {target: "gone", is: domain.ErrEntityNotFound},
		"another deployment":        {target: "site-b", is: domain.ErrInvalidArgument},
		"throttled":                 {target: "hook", err: &ports.ThrottledError{What: "tests", RetryAfter: time.Second}, is: domain.ErrTooManyRequests},
		"a leader of an older one":  {target: "hook", err: fmt.Errorf("rpc: %w", domain.ErrNotSupported), is: domain.ErrUnavailable},
		"a leader that is too slow": {target: "hook", err: fmt.Errorf("rpc: %w", context.DeadlineExceeded), is: domain.ErrUnavailable},
		"no leader":                 {target: "hook", err: fmt.Errorf("rpc: %w", domain.ErrUnavailable), is: domain.ErrUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTargetFixture(t)
			ctx := context.Background()
			tester := &fakeTester{answer: tt.answer, err: tt.err}
			targets := f.withTester(tester)
			if _, err := targets.Put(ctx, f.root, webhook("hook")); err != nil {
				t.Fatal(err)
			}
			site := app.TargetInput{
				Name: "site-b", Kind: delivery.KindS3, Endpoint: "https://site-b.example.com", Region: "us-east-1", Buckets: []string{"photos"},
				Auth: delivery.Auth{Mode: delivery.AuthSigV4, ID: "AKIDSITEB"}, Secret: "secret-of-site-b",
			}
			if _, err := targets.Put(ctx, f.root, site); err != nil {
				t.Fatal(err)
			}
			before := len(trailAt(ctx, t, f.iamFixture))
			got, err := targets.Test(ctx, f.root, tt.target)
			if tt.is != nil {
				if !errors.Is(err, tt.is) {
					t.Fatalf("Test = %+v, %v; want %v", got, err, tt.is)
				}
				if trail := trailAt(ctx, t, f.iamFixture); len(trail) != before {
					t.Errorf("a test that did not run was audited: %+v", trail[before:])
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("Test = %+v, %v; want %+v", got, err, tt.want)
			}
			if len(tester.asked) != 1 || tester.asked[0] != "hook by root" {
				t.Errorf("the leader was asked %v", tester.asked)
			}
			trail := trailAt(ctx, t, f.iamFixture)
			if len(trail) != before+1 {
				t.Fatalf("%d records, want 1", len(trail)-before)
			}
			r := trail[len(trail)-1]
			want := map[string]string{
				"change": "test", "result": string(tt.want.Result), "kind": "webhook",
				"endpoint": "https://hooks.example.com:8443", "endpoint_path_set": "true",
			}
			if tt.want.Class != delivery.ClassNone {
				want["class"] = string(tt.want.Class)
			}
			if tt.want.TestID != "" {
				want["test_id"] = tt.want.TestID
			}
			if r.Action != string(iam.ActionTestTarget) || r.Resource != "arn:cactusfs:admin:::target/hook" || r.Outcome != audit.Succeeded || len(r.Details) != len(want) {
				t.Errorf("the record is %+v", r)
			}
			for key, value := range want {
				if r.Details[key] != value {
					t.Errorf("the record says %s=%q, want %q", key, r.Details[key], value)
				}
			}
			raw, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "MARKED") || strings.Contains(string(raw), testMarkedURL) {
				t.Errorf("the record holds a marked value: %s", raw)
			}
		})
	}
}

// trailAt returns the audit trail of a fixture, once what its auditor holds
// is written.
func trailAt(ctx context.Context, t *testing.T, f *iamFixture) []audit.Record {
	t.Helper()
	f.auditor.Flush(ctx)
	records, err := f.store.ListAudit(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return records
}

// TestTargetTestIsAuthorizedFirst: who may not test is refused before the
// target is looked for - a target that is not there is refused alike - and
// the refusal is audited; a node without a tester answers unavailable.
func TestTargetTestIsAuthorizedFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newTargetFixture(t)
	tester := &fakeTester{answer: ports.TargetTest{Result: delivery.TestOK}}
	targets := f.withTester(tester)
	if _, err := targets.Put(ctx, f.root, webhook("hook")); err != nil {
		t.Fatal(err)
	}
	auditor := f.as(t, f.user(t, "auditor-user", iam.RoleAuditor))
	for _, name := range []string{"hook", "gone"} {
		if _, err := targets.Test(ctx, auditor, name); !errors.Is(err, domain.ErrAccessDenied) {
			t.Errorf("a test of %s by the auditor = %v", name, err)
		}
	}
	if len(tester.asked) != 0 {
		t.Errorf("the leader was asked %v", tester.asked)
	}
	if _, err := f.withTester(nil).Test(ctx, f.root, "hook"); !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("a node without a tester: %v", err)
	}
}

// TestATargetNewlyScopedToASubBucketNeedsIt: an entry of a target's buckets
// that names a sub-bucket must name one that is there when it is new -
// refused by its place in the list otherwise - and is not judged again once
// the target has it; a node that cannot tell refuses it as unavailable.
func TestATargetNewlyScopedToASubBucketNeedsIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newTargetFixture(t)
	if err := f.meta.CreateBucket(ctx, bucket.Bucket{Name: "photos", CreatedAt: testNow}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"2026", "2026/june"} {
		if err := f.meta.CreateSubBucket(ctx, "photos", bucket.SubBucket{Name: path, CreatedAt: testNow}, audit.Record{}); err != nil {
			t.Fatal(err)
		}
	}
	targets := f.withTester(nil)
	scoped := func(buckets ...string) app.TargetInput {
		in := webhook("hook")
		in.Buckets = buckets
		return in
	}
	for name, tt := range map[string]struct {
		in   app.TargetInput
		want error
		says string
	}{
		"a sub-bucket that is there":         {in: scoped("logs", "photos/2026")},
		"a nested one":                       {in: scoped("photos/2026/june")},
		"one that is not there":              {in: scoped("logs", "photos/2025"), want: domain.ErrInvalidArgument, says: "bucket 1 of the list"},
		"one of a bucket that is not there":  {in: scoped("albums/2026"), want: domain.ErrInvalidArgument, says: "bucket 0 of the list"},
		"one deeper than any that is there":  {in: scoped("photos/2026/june/1"), want: domain.ErrInvalidArgument, says: "bucket 0 of the list"},
		"a name that is a pattern":           {in: scoped("photos-*")},
		"an entry that names no sub-bucket":  {in: scoped("photos/2026/"), want: domain.ErrInvalidArgument},
		"another deployment of a sub-bucket": {in: app.TargetInput{Name: "site-b", Kind: delivery.KindS3, Endpoint: "https://b.example.com", Region: "us-east-1", Buckets: []string{"photos/2026"}, Auth: delivery.Auth{Mode: delivery.AuthSigV4, ID: "AKID"}, Secret: "s"}, want: domain.ErrInvalidArgument},
	} {
		_, err := targets.Put(ctx, f.root, tt.in)
		if !errors.Is(err, tt.want) || (tt.want == nil) != (err == nil) {
			t.Errorf("%s: %v, want %v", name, err, tt.want)
		}
		if tt.says != "" && (err == nil || !strings.Contains(err.Error(), tt.says)) {
			t.Errorf("%s: %v does not name %q", name, err, tt.says)
		}
	}
	// An entry the target has is a prefix from then on: its sub-bucket
	// removed, the target is changed all the same.
	if _, err := targets.Put(ctx, f.root, scoped("photos/2026/june")); err != nil {
		t.Fatal(err)
	}
	if err := f.meta.DeleteSubBucket(ctx, "photos", "2026/june", audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if _, err := targets.Put(ctx, f.root, scoped("photos/2026/june", "logs")); err != nil {
		t.Errorf("a change that keeps an entry whose sub-bucket is gone: %v", err)
	}
	// A node that cannot tell refuses a new entry, and takes the rest.
	blind := app.NewTargetService(app.TargetServiceConfig{Store: f.meta, Authz: f.authz, Auditor: f.auditor, KMS: f.kms, Clock: f.clock, Entropy: rand.Reader})
	if _, err := blind.Put(ctx, f.root, scoped("photos/2026")); !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("a new sub-bucket entry on a node that cannot tell: %v", err)
	}
	if _, err := blind.Put(ctx, f.root, scoped("photos/2026/june", "photos")); err != nil {
		t.Errorf("entries the target has, on a node that cannot tell: %v", err)
	}
}
