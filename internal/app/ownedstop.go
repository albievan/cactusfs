package app

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// The pauses between the attempts of OwnedStopper to stop what a user owns
// once a first attempt failed: from OwnedStopRetryFirst, doubled after each
// failure, to at most OwnedStopRetryMost.
const (
	OwnedStopRetryFirst = 5 * time.Second
	OwnedStopRetryMost  = 5 * time.Minute
)

// OwnedStopperConfig is what an OwnedStopper needs.
type OwnedStopperConfig struct {
	// Stop stops what a user owns that outlives the mark which ended their
	// sessions: TransformService.StopOwner.
	Stop SessionsEnded
	// Auditor records that it was given up; each stop that succeeds is
	// recorded by Stop itself.
	Auditor *Auditor
	Clock   ports.Clock
	Logger  *slog.Logger
	// Wait pauses for d, and reports false when ctx ended first; nil waits
	// in real time. A test gives one that moves a clock of its own.
	Wait func(ctx context.Context, d time.Duration) bool
}

// OwnedStopper is the SessionsEnded of the IAM use cases and of the resets
// of passwords (ADR-0044): it stops what a user owns once their sessions
// are ended, and when that fails it says so and goes on trying in the
// background - with a growing pause, until it succeeds or the mark that
// keeps the user's rules from acting is gone (SessionsEndHorizon), when it
// gives up and records that it did. After a reset of a password nobody can
// ask again: the link is used. The trying stops with Close.
type OwnedStopper struct {
	cfg OwnedStopperConfig

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu sync.Mutex
	// pending is, by user, the latest mark a retry is to stop the rules
	// before; a user is in it while their retry runs.
	pending map[string]time.Time
}

// NewOwnedStopper returns an OwnedStopper. Close ends its retries.
func NewOwnedStopper(cfg OwnedStopperConfig) *OwnedStopper {
	if cfg.Wait == nil {
		cfg.Wait = pause
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &OwnedStopper{cfg: cfg, ctx: ctx, cancel: cancel, pending: map[string]time.Time{}}
}

// StopOwner implements SessionsEnded: it stops what the user owns, and when
// that fails returns the error - which the caller reports - and goes on
// trying in the background.
func (o *OwnedStopper) StopOwner(ctx context.Context, user string, at time.Time) error {
	err := o.cfg.Stop(ctx, user, at)
	if err != nil {
		o.retry(ctx, user, at)
	}
	return err
}

// retry has the stop of a user's rules tried again in the background, at
// the latest mark asked for: a later mark stops every rule an earlier one
// does. The retry outlives the request that asked for it - it keeps only
// ctx's values - and ends with Close.
func (o *OwnedStopper) retry(ctx context.Context, user string, at time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.ctx.Err() != nil {
		return
	}
	if latest, running := o.pending[user]; running {
		if at.After(latest) {
			o.pending[user] = at
		}
		return
	}
	o.pending[user] = at
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	closed := o.ctx.Done()
	o.wg.Go(func() {
		select {
		case <-closed:
			cancel()
		case <-runCtx.Done():
		}
	})
	o.wg.Go(func() {
		defer cancel()
		o.retrying(runCtx, user)
	})
}

// retrying tries again to stop a user's rules until it succeeds, the mark
// it is asked for is gone, or ctx ends: with Close.
func (o *OwnedStopper) retrying(ctx context.Context, user string) {
	wait := OwnedStopRetryFirst
	for attempt := 1; ; attempt++ {
		if !o.cfg.Wait(ctx, wait) {
			o.forget(user)
			return
		}
		o.mu.Lock()
		at := o.pending[user]
		o.mu.Unlock()
		if !o.cfg.Clock.Now().Before(at.Add(SessionsEndHorizon)) {
			o.forget(user)
			o.gaveUp(user, attempt-1)
			return
		}
		// Each attempt has a deadline of its own: one that hangs does not
		// hold the retries of this user until Close.
		stopCtx, cancel := context.WithTimeout(ctx, OwnedStopRetryMost)
		err := o.cfg.Stop(stopCtx, user, at)
		cancel()
		if err == nil {
			o.mu.Lock()
			// A later mark asked for meanwhile is stopped by the next try.
			done := !o.pending[user].After(at)
			if done {
				delete(o.pending, user)
			}
			o.mu.Unlock()
			if done {
				o.log(slog.LevelInfo, "the transformations of a user whose sessions were ended are stopped, on a later try",
					slog.String("user", user), slog.Int("attempt", attempt))
				return
			}
			continue
		}
		if ctx.Err() != nil {
			o.forget(user)
			return
		}
		o.log(slog.LevelWarn, "the transformations of a user whose sessions were ended are still not stopped; tried again later",
			slog.String("user", user), slog.Int("attempt", attempt), slog.String("reason", errorKind(err)), slog.Duration("pause", wait))
		wait = min(2*wait, OwnedStopRetryMost)
	}
}

// forget ends the retry of a user.
func (o *OwnedStopper) forget(user string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.pending, user)
}

// gaveUp records that the rules of a user were not stopped by the time the
// mark that keeps them from acting is gone.
func (o *OwnedStopper) gaveUp(user string, attempts int) {
	o.log(slog.LevelError, "the transformations of a user whose sessions were ended could not be stopped and are no longer tried; "+
		"disable the user or remove the rules", slog.String("user", user), slog.Int("attempts", attempts))
	if o.cfg.Auditor == nil {
		return
	}
	record := o.cfg.Auditor.System(string(ActionEndSessions), iam.Resource{Admin: "user/" + user}.String(), map[string]string{
		"reason": "the transformations the user set could not be stopped before their sessions' mark ran out; " +
			"disable the user or remove the rules",
		"attempts": strconv.Itoa(attempts),
	})
	record.Outcome = audit.Failed
	o.cfg.Auditor.Succeeded(o.ctx, record)
}

func (o *OwnedStopper) log(level slog.Level, msg string, attrs ...slog.Attr) {
	if o.cfg.Logger != nil {
		o.cfg.Logger.LogAttrs(o.ctx, level, msg, attrs...)
	}
}

// Close ends the retries and waits for them.
func (o *OwnedStopper) Close() {
	o.mu.Lock()
	o.cancel()
	o.mu.Unlock()
	o.wg.Wait()
}
