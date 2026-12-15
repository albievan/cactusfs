package app_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// scriptedStop is a stop of what a user owns that fails as many times as a
// test says, and records what it was asked.
type scriptedStop struct {
	mu    sync.Mutex
	fails int
	asked []time.Time
	done  chan struct{}
}

func (s *scriptedStop) stop(_ context.Context, user string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, at)
	if s.fails < 0 || len(s.asked) <= s.fails {
		return fmt.Errorf("%w: the metadata of %s cannot be changed now", domain.ErrUnavailable, user)
	}
	close(s.done)
	return nil
}

func (s *scriptedStop) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.asked)
}

// stopperFor returns an OwnedStopper whose pauses pass at once on the
// test's clock, and the pauses it took.
func stopperFor(t *testing.T, stop *scriptedStop, clock *porttest.Clock, auditor *app.Auditor) (*app.OwnedStopper, *[]time.Duration) {
	t.Helper()
	var mu sync.Mutex
	var pauses []time.Duration
	stopper := app.NewOwnedStopper(app.OwnedStopperConfig{
		Stop: stop.stop, Auditor: auditor, Clock: clock, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Wait: func(ctx context.Context, d time.Duration) bool {
			mu.Lock()
			pauses = append(pauses, d)
			mu.Unlock()
			clock.Advance(d)
			return ctx.Err() == nil
		},
	})
	t.Cleanup(stopper.Close)
	return stopper, &pauses
}

// TestOwnedStopperTriesAgain (ADR-0044): a stop that fails is said to the
// caller and tried again in the background, with a growing pause, until it
// succeeds - at the mark it was asked for.
func TestOwnedStopperTriesAgain(t *testing.T) {
	t.Parallel()
	clock := porttest.NewClock(time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC))
	stop := &scriptedStop{fails: 3, done: make(chan struct{})}
	stopper, pauses := stopperFor(t, stop, clock, nil)
	at := clock.Now()
	if err := stopper.StopOwner(t.Context(), "carol", at); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("the first stop = %v, want its failure said", err)
	}
	select {
	case <-stop.done:
	case <-time.After(10 * time.Second):
		t.Fatalf("the stop was not tried again until it succeeded: %d tries", stop.calls())
	}
	stopper.Close()
	if n := stop.calls(); n != 4 {
		t.Errorf("tried %d times, want 4", n)
	}
	for _, asked := range stop.asked {
		if !asked.Equal(at) {
			t.Errorf("tried at mark %v, want %v", asked, at)
		}
	}
	if want := []time.Duration{app.OwnedStopRetryFirst, 2 * app.OwnedStopRetryFirst, 4 * app.OwnedStopRetryFirst}; fmt.Sprint(*pauses) != fmt.Sprint(want) {
		t.Errorf("paused %v, want %v", *pauses, want)
	}
	// A stop that succeeds at once is not tried again.
	again := &scriptedStop{done: make(chan struct{})}
	quick, quickPauses := stopperFor(t, again, clock, nil)
	if err := quick.StopOwner(t.Context(), "dora", clock.Now()); err != nil {
		t.Fatal(err)
	}
	quick.Close()
	if again.calls() != 1 || len(*quickPauses) != 0 {
		t.Errorf("a stop that succeeded was tried %d times, paused %v", again.calls(), *quickPauses)
	}
}

// TestOwnedStopperGivesUpAtTheHorizon: a stop that keeps failing is tried
// no longer than the mark of the ended sessions lasts, with pauses of at
// most OwnedStopRetryMost, and giving up is audited.
func TestOwnedStopperGivesUpAtTheHorizon(t *testing.T) {
	t.Parallel()
	clock := porttest.NewClock(time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC))
	store := porttest.NewMemIAM()
	auditor := app.NewAuditor(store, clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	stop := &scriptedStop{fails: -1, done: make(chan struct{})}
	stopper, pauses := stopperFor(t, stop, clock, auditor)
	at := clock.Now()
	if err := stopper.StopOwner(t.Context(), "carol", at); err == nil {
		t.Fatal("a failing stop was said to succeed")
	}
	deadline := time.Now().Add(20 * time.Second)
	var gaveUp []audit.Record
	for len(gaveUp) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("not given up after %d tries", stop.calls())
		}
		time.Sleep(10 * time.Millisecond)
		auditor.Flush(t.Context())
		records, err := store.ListAudit(t.Context(), 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range records {
			if r.Actor == "system" && r.Action == string(app.ActionEndSessions) && r.Outcome == audit.Failed && r.Resource == "arn:cactusfs:admin:::user/carol" {
				gaveUp = append(gaveUp, r)
			}
		}
	}
	stopper.Close()
	if waited := clock.Now().Sub(at); waited < app.SessionsEndHorizon || waited > app.SessionsEndHorizon+app.OwnedStopRetryMost {
		t.Errorf("gave up %s after the mark, its horizon %s", waited, app.SessionsEndHorizon)
	}
	for _, p := range *pauses {
		if p > app.OwnedStopRetryMost {
			t.Errorf("paused %s, more than %s", p, app.OwnedStopRetryMost)
		}
	}
	if len(gaveUp) != 1 || gaveUp[0].Details["reason"] == "" {
		t.Errorf("giving up was recorded as %+v", gaveUp)
	}
	if calls := stop.calls(); calls < 500 {
		t.Errorf("tried %d times in 48 hours", calls)
	}
}

// TestRevokingAUserWithoutSessionsStopsTheirRules: where there are no
// console sessions to end, a revocation still stops what the user owns,
// and a failure of that is said as ErrOwnedNotStopped beside its cause.
func TestRevokingAUserWithoutSessionsStopsTheirRules(t *testing.T) {
	t.Parallel()
	f := newIAMFixture(t)
	var told []string
	fail := false
	service := app.NewIAMService(app.IAMServiceConfig{
		Store: f.store, Trail: f.store, Authz: f.authz, Auditor: f.auditor, KMS: f.kms, Hasher: f.hasher, Clock: f.clock, Entropy: rand.Reader,
	}).WithSessionsEnded(func(_ context.Context, user string, _ time.Time) error {
		told = append(told, user)
		if fail {
			return fmt.Errorf("%w: not now", domain.ErrUnavailable)
		}
		return nil
	})
	if _, err := service.CreateUser(t.Context(), f.root, app.UserInput{Name: "erin", Roles: []string{"read-only"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.RevokeUser(t.Context(), f.root, "erin"); err != nil || len(told) != 1 || told[0] != "erin" {
		t.Fatalf("RevokeUser = %v; told %v", err, told)
	}
	fail = true
	if _, err := service.RevokeUser(t.Context(), f.root, "erin"); !errors.Is(err, domain.ErrOwnedNotStopped) || !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("RevokeUser whose stop failed = %v", err)
	}
}

// steppedStop is a stop of what a user owns that answers from a script - a
// failure where it says true - and records each mark it was asked and
// whether it was asked with a deadline.
type steppedStop struct {
	mu       sync.Mutex
	fail     []bool
	asked    []time.Time
	deadline []bool
	done     chan struct{}
}

func (s *steppedStop) stop(ctx context.Context, user string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.asked)
	s.asked = append(s.asked, at)
	_, has := ctx.Deadline()
	s.deadline = append(s.deadline, has)
	if n >= len(s.fail) || s.fail[n] {
		return fmt.Errorf("%w: the metadata of %s cannot be changed now", domain.ErrUnavailable, user)
	}
	close(s.done)
	return nil
}

// TestOwnedStopperRetriesTheLatestMark (ADR-0044): while a user's retry
// runs, a later mark asked for is what it stops, an earlier one does not
// lower it, no second retry is started for the user, each try has a
// deadline of its own, and Close during a pause ends the retry.
func TestOwnedStopperRetriesTheLatestMark(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	markA, markB := start, start.Add(time.Minute)
	type step struct {
		// call asks StopOwner at the mark, when it is not zero; await
		// waits for the retry to pause; release ends its pause; closing
		// calls Close.
		call    time.Time
		await   bool
		release bool
		closing bool
	}
	type asked struct {
		at    time.Time
		retry bool
	}
	first := app.OwnedStopRetryFirst
	tests := []struct {
		name       string
		fail       []bool
		steps      []step
		succeeds   bool
		wantAsked  []asked
		wantPauses []time.Duration
	}{
		{
			name: "a later mark asked while it pauses is stopped",
			fail: []bool{true, true, false},
			steps: []step{
				{call: markA}, {await: true}, {call: markB}, {release: true},
			},
			succeeds:   true,
			wantAsked:  []asked{{markA, false}, {markB, false}, {markB, true}},
			wantPauses: []time.Duration{first},
		},
		{
			name: "a later mark asked after a failed retry is stopped",
			fail: []bool{true, true, true, false},
			steps: []step{
				{call: markA}, {await: true}, {release: true}, {await: true}, {call: markB}, {release: true},
			},
			succeeds:   true,
			wantAsked:  []asked{{markA, false}, {markA, true}, {markB, false}, {markB, true}},
			wantPauses: []time.Duration{first, 2 * first},
		},
		{
			name: "an earlier mark does not lower the one it stops",
			fail: []bool{true, true, false},
			steps: []step{
				{call: markB}, {await: true}, {call: markA}, {release: true},
			},
			succeeds:   true,
			wantAsked:  []asked{{markB, false}, {markA, false}, {markB, true}},
			wantPauses: []time.Duration{first},
		},
		{
			name: "Close during a pause ends the retry, and none starts after it",
			fail: []bool{true, true},
			steps: []step{
				{call: markA}, {await: true}, {closing: true}, {call: markB},
			},
			wantAsked:  []asked{{markA, false}, {markB, false}},
			wantPauses: []time.Duration{first},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			clock := porttest.NewClock(start)
			stop := &steppedStop{fail: tt.fail, done: make(chan struct{})}
			var mu sync.Mutex
			var pauses []time.Duration
			paused := make(chan struct{}, 16)
			release := make(chan struct{})
			stopper := app.NewOwnedStopper(app.OwnedStopperConfig{
				Stop: stop.stop, Clock: clock, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
				Wait: func(ctx context.Context, d time.Duration) bool {
					mu.Lock()
					pauses = append(pauses, d)
					mu.Unlock()
					paused <- struct{}{}
					select {
					case <-release:
						clock.Advance(d)
						return true
					case <-ctx.Done():
						return false
					}
				},
			})
			t.Cleanup(stopper.Close)
			for i, s := range tt.steps {
				switch {
				case !s.call.IsZero():
					if err := stopper.StopOwner(t.Context(), "carol", s.call); !errors.Is(err, domain.ErrUnavailable) {
						t.Fatalf("step %d: StopOwner = %v, want its failure said", i, err)
					}
				case s.await:
					select {
					case <-paused:
					case <-time.After(10 * time.Second):
						t.Fatalf("step %d: the retry did not pause", i)
					}
				case s.release:
					select {
					case release <- struct{}{}:
					case <-time.After(10 * time.Second):
						t.Fatalf("step %d: no retry pauses to be released", i)
					}
				case s.closing:
					closed := make(chan struct{})
					go func() {
						stopper.Close()
						close(closed)
					}()
					select {
					case <-closed:
					case <-time.After(10 * time.Second):
						t.Fatalf("step %d: Close did not end the retry", i)
					}
				}
			}
			if tt.succeeds {
				select {
				case <-stop.done:
				case <-time.After(10 * time.Second):
					t.Fatal("the retry did not succeed")
				}
			}
			stopper.Close()
			stop.mu.Lock()
			got := make([]asked, len(stop.asked))
			for i := range stop.asked {
				got[i] = asked{stop.asked[i], stop.deadline[i]}
			}
			stop.mu.Unlock()
			if fmt.Sprint(got) != fmt.Sprint(tt.wantAsked) {
				t.Errorf("asked (mark, with a deadline) %v, want %v", got, tt.wantAsked)
			}
			// One retry for the user: one run of pauses, no second first
			// pause beside it.
			mu.Lock()
			defer mu.Unlock()
			if fmt.Sprint(pauses) != fmt.Sprint(tt.wantPauses) {
				t.Errorf("paused %v, want %v", pauses, tt.wantPauses)
			}
		})
	}
}
