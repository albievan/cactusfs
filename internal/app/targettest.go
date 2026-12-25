package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/ports"
)

// The bounds of the tests of targets on the node that leads (ADR-0056, item
// 6). They are the leader's, in memory: a change of leader starts them
// again.
const (
	// TargetTestTimeout bounds one test, from the reading of the target to
	// the target's answer.
	TargetTestTimeout = 15 * time.Second
	// TargetTestsPerTarget is how many tests of one target are run a
	// minute; one at a time.
	TargetTestsPerTarget = 6
	// TargetTestsPerDeployment is how many tests are run a minute in all.
	TargetTestsPerDeployment = 30
	// TargetTestsPerCaller is how many tests of one caller are run a
	// minute.
	TargetTestsPerCaller = 10
	// targetTestWindow is the minute the counts are of.
	targetTestWindow = time.Minute
)

// TestPublisherSource makes a publisher for one test of a target: a new
// one, from the same factory delivery's publishers come from - the same
// egress guard, the same verification of certificates, the same credential
// and signature - that shares nothing with the publisher the delivery worker
// sends through, so that a test neither waits for nor reorders a delivery.
// The function it returns lets go of what the publisher holds, and is
// called once the test is over.
type TestPublisherSource interface {
	TestPublisher(ctx context.Context, target delivery.Target) (ports.EventPublisher, func(), error)
}

// TargetTestRunnerConfig lists what a TargetTestRunner depends on.
type TargetTestRunnerConfig struct {
	// Targets is read for the target tested, consistently.
	Targets ports.TargetStore
	// Publishers makes the publisher of each test.
	Publishers TestPublisherSource
	// Active reports whether the node leads the metadata group; one that
	// does not tests nothing.
	Active func() bool
	Clock  ports.Clock
	// Entropy must be a cryptographically secure random source: the IDs of
	// tests are made of it.
	Entropy io.Reader
	// Logger is told the words of a failure, which no answer holds.
	Logger *slog.Logger
	// Timeout bounds a test; zero is TargetTestTimeout.
	Timeout time.Duration
	// OnTest is told of every test that ran, for the metrics: the kind of
	// the target, the result and the class. Nil tells nobody.
	OnTest func(kind delivery.Kind, result delivery.TestResult, class delivery.Class)
}

// TargetTestRunner runs the tests of targets on the node that leads
// (ADR-0056): it is the ports.TargetTester of that node. It reads the
// target, bounds the tests - one at a time of a target, TargetTestsPerTarget
// a minute of it, TargetTestsPerCaller of a caller and
// TargetTestsPerDeployment in all - and sends one message of the type
// ports.MessageTargetTest through a publisher made for the test. It answers
// with the result and the class, never the words of the failure, which go
// to the log.
type TargetTestRunner struct {
	cfg TargetTestRunnerConfig

	mu sync.Mutex
	// running holds the targets that are being tested.
	running map[string]bool
	// started holds when the tests of the last minute began: of each
	// target, each caller, and of all ("").
	byTarget, byCaller map[string][]time.Time
	all                []time.Time

	entropyMu sync.Mutex
}

var _ ports.TargetTester = (*TargetTestRunner)(nil)

// NewTargetTestRunner returns a TargetTestRunner.
func NewTargetTestRunner(cfg TargetTestRunnerConfig) *TargetTestRunner {
	if cfg.Timeout <= 0 {
		cfg.Timeout = TargetTestTimeout
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &TargetTestRunner{cfg: cfg, running: map[string]bool{}, byTarget: map[string][]time.Time{}, byCaller: map[string][]time.Time{}}
}

// TestTarget implements ports.TargetTester on the node that leads. Elsewhere
// the error wraps domain.ErrNotLeader.
func (r *TargetTestRunner) TestTarget(ctx context.Context, name, caller string) (ports.TargetTest, error) {
	if r.cfg.Active == nil || !r.cfg.Active() {
		return ports.TargetTest{}, fmt.Errorf("targets.Test: %w: this node does not deliver", domain.ErrNotLeader)
	}
	if err := delivery.ValidateTargetName(name); err != nil {
		return ports.TargetTest{}, fmt.Errorf("targets.Test: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, r.cfg.Timeout)
	defer cancel()
	target, err := r.cfg.Targets.GetTarget(ctx, name)
	if err != nil {
		return ports.TargetTest{}, fmt.Errorf("targets.Test: %w", err)
	}
	if !target.Kind.Serves(delivery.ConsumerNotification) {
		return ports.TargetTest{}, fmt.Errorf("targets.Test: %w: only a webhook or a NATS target is tested", domain.ErrInvalidArgument)
	}
	done, err := r.admit(name, caller)
	if err != nil {
		return ports.TargetTest{}, fmt.Errorf("targets.Test: %w", err)
	}
	defer done()

	random := make([]byte, delivery.TestIDBytes)
	r.entropyMu.Lock()
	_, err = io.ReadFull(r.cfg.Entropy, random)
	r.entropyMu.Unlock()
	if err != nil {
		return ports.TargetTest{}, fmt.Errorf("targets.Test: %w", err)
	}
	testID, err := delivery.NewTestID(random)
	if err != nil {
		return ports.TargetTest{}, fmt.Errorf("targets.Test: %w", err)
	}
	began := r.cfg.Clock.Now()
	err = r.send(ctx, target, testID, began)
	out := ports.TargetTest{Result: delivery.TestOK, TestID: testID, Took: max(r.cfg.Clock.Now().Sub(began), 0)}
	if err != nil {
		class := delivery.ClassOf(err)
		if class == delivery.ClassInternal && errors.Is(err, context.DeadlineExceeded) {
			class = delivery.ClassTimeout
		}
		out.Result, out.Class = delivery.TestFailed, delivery.ShownClass(string(class))
		// The words go to the log of the node that leads, and nowhere else
		// (ADR-0025): they may name the endpoint.
		r.cfg.Logger.WarnContext(ctx, "test of a target failed", slog.String("target", name), slog.String("test_id", testID),
			slog.String("class", string(out.Class)), slog.Any("error", err))
	}
	if r.cfg.OnTest != nil {
		r.cfg.OnTest(target.Kind, out.Result, out.Class)
	}
	return out, nil
}

// send publishes the message of the test through a publisher made for it.
func (r *TargetTestRunner) send(ctx context.Context, target delivery.Target, testID string, at time.Time) error {
	if r.cfg.Publishers == nil {
		return delivery.Failed(delivery.ClassInternal, errors.New("no publishers to test through"))
	}
	body, err := delivery.TestMessage(target.Name, testID, at)
	if err != nil {
		return delivery.Failed(delivery.ClassInternal, err)
	}
	publisher, release, err := r.cfg.Publishers.TestPublisher(ctx, target)
	if err != nil {
		return err
	}
	if release != nil {
		defer release()
	}
	if publisher == nil {
		return delivery.Failed(delivery.ClassInternal, errors.New("no publisher made"))
	}
	return publisher.Publish(ctx, ports.Event{
		ID: delivery.TestEventID(testID), Type: ports.MessageTargetTest, Time: at.UTC(), Data: json.RawMessage(body),
	})
}

// admit counts a test of the target for the caller when the bounds let it
// run, and returns what to call once it is over; past a bound the error is
// a *ports.ThrottledError, and nothing is counted. The deployment's bound is
// judged first, so that the counts kept are bounded by it: at most
// TargetTestsPerDeployment times are kept in all.
func (r *TargetTestRunner) admit(name, caller string) (func(), error) {
	now := r.cfg.Clock.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.all = recent(r.all, now, targetTestWindow)
	for key, times := range r.byTarget {
		if r.byTarget[key] = recent(times, now, targetTestWindow); len(r.byTarget[key]) == 0 {
			delete(r.byTarget, key)
		}
	}
	for key, times := range r.byCaller {
		if r.byCaller[key] = recent(times, now, targetTestWindow); len(r.byCaller[key]) == 0 {
			delete(r.byCaller, key)
		}
	}
	switch {
	case len(r.all) >= TargetTestsPerDeployment:
		return nil, &ports.ThrottledError{What: "tests of targets in the deployment", RetryAfter: testRetryAfter(r.all, now)}
	case r.running[name]:
		return nil, &ports.ThrottledError{What: "a test of the target is running", RetryAfter: time.Second}
	case len(r.byTarget[name]) >= TargetTestsPerTarget:
		return nil, &ports.ThrottledError{What: "tests of the target", RetryAfter: testRetryAfter(r.byTarget[name], now)}
	case len(r.byCaller[caller]) >= TargetTestsPerCaller:
		return nil, &ports.ThrottledError{What: "tests of the caller", RetryAfter: testRetryAfter(r.byCaller[caller], now)}
	}
	r.all = append(r.all, now)
	r.byTarget[name] = append(r.byTarget[name], now)
	r.byCaller[caller] = append(r.byCaller[caller], now)
	r.running[name] = true
	return func() {
		r.mu.Lock()
		delete(r.running, name)
		r.mu.Unlock()
	}, nil
}

// testRetryAfter returns how long until the oldest of times leaves the
// minute, rounded up to a whole second and at least one.
func testRetryAfter(times []time.Time, now time.Time) time.Duration {
	wait := times[0].Add(targetTestWindow).Sub(now)
	return max((wait + time.Second - 1).Truncate(time.Second), time.Second)
}
