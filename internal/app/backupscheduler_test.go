package app_test

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// scheduler returns the scheduler of node-a over an engine fixture; leader
// says whether node-a leads.
func (e *engineFixture) scheduler(leader bool, withEngine bool) *app.BackupScheduler {
	_, executor := e.restorer()
	cfg := app.BackupSchedulerConfig{
		Store: e.b.store, Dirs: e.b.repos, Restorer: executor, Authz: e.b.authz, Auditor: e.b.auditor,
		Clock: e.clock, Entropy: rand.Reader, Logger: slog.New(slog.NewTextHandler(e.logs, nil)), Node: "node-a",
		Leader: func() bool { return leader },
	}
	if withEngine {
		cfg.Engine, cfg.Verifier, cfg.Pruner = e.engine, e.verifier(), e.pruner()
	}
	return app.NewBackupScheduler(cfg)
}

// scheduled returns the runs of the schedule, oldest first.
func (e *engineFixture) scheduled(t *testing.T) []backup.Run {
	t.Helper()
	runs, err := e.b.store.ListBackups(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []backup.Run
	for _, r := range runs {
		if r.Trigger == backup.TriggerSchedule {
			out = append(out, r)
		}
	}
	return out
}

// TestBackupSchedulerSlots: the leader starts a plan's latest slot due
// once, never one from before the plan was made, and coalesces the slots
// it missed into one; another node starts none, nor does a disabled plan.
func TestBackupSchedulerSlots(t *testing.T) {
	t.Parallel()
	hourly := func(enabled bool) backup.Plan {
		return backup.Plan{Name: "nightly", DataDestination: "vault", ConfigDestination: "conf", Schedule: "0 * * * *", Enabled: enabled}
	}
	for _, tc := range []struct {
		name    string
		leader  bool
		enabled bool
		passes  []time.Duration
		want    int
	}{
		{"not yet due", true, true, []time.Duration{10 * time.Minute}, 0},
		{"due once", true, true, []time.Duration{90 * time.Minute, time.Minute, time.Minute}, 1},
		{"missed slots coalesce", true, true, []time.Duration{5 * time.Hour}, 1},
		{"each slot in its hour", true, true, []time.Duration{time.Hour, time.Hour, time.Hour}, 3},
		{"not the leader", false, true, []time.Duration{90 * time.Minute}, 0},
		{"disabled", true, false, []time.Duration{90 * time.Minute}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEngineFixture(t, nil)
			ctx := context.Background()
			// The hour starts after the plan is made: its first slot is
			// the next hour.
			e.clock.Advance(e.clock.Now().Truncate(time.Hour).Add(time.Hour + time.Minute).Sub(e.clock.Now()))
			if _, err := e.b.plans.Put(ctx, porttest.Root(), hourly(tc.enabled)); err != nil {
				t.Fatal(err)
			}
			s := e.scheduler(tc.leader, false)
			for _, d := range tc.passes {
				e.clock.Advance(d)
				if err := s.Pass(ctx); err != nil {
					t.Fatal(err)
				}
				// A run of the schedule ends before the next pass, as it
				// would on its own.
				for _, r := range e.scheduled(t) {
					if r.State == backup.RunRunning {
						if _, err := e.b.store.FailBackup(ctx, r.ID, r.Holder, r.Epoch, backup.ClassInternal, audit.Record{}); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			s.Wait()
			runs := e.scheduled(t)
			if len(runs) != tc.want {
				t.Fatalf("%d runs of the schedule, want %d: %+v", len(runs), tc.want, runs)
			}
			for i, r := range runs {
				if !r.Slot.Equal(r.Slot.Truncate(time.Hour)) || r.Initiator != "system:scheduler" {
					t.Errorf("run %d is of slot %v by %q", i, r.Slot, r.Initiator)
				}
				if i > 0 && !r.Slot.After(runs[i-1].Slot) {
					t.Errorf("run %d is of slot %v, not after %v", i, r.Slot, runs[i-1].Slot)
				}
			}
		})
	}
}

// TestBackupSchedulerRunsAndTakesOver: a pass runs what node-a holds and
// takes over a run whose holder's lease lapsed; one held by another node
// in its lease is left alone.
func TestBackupSchedulerRunsAndTakesOver(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newEngineFixture(t, nil)
	e.put(t, "photos", "a", []byte("alpha"))
	if _, err := e.b.plans.Put(ctx, porttest.Root(), backup.Plan{
		Name: "nightly", DataDestination: "vault", ConfigDestination: "conf", Verify: backup.VerifyFull, Retention: backup.Retention{KeepLast: 1},
	}); err != nil {
		t.Fatal(err)
	}
	old := e.backup(t)
	claimed := e.startOn(t, "node-b")
	r := claimed
	s := e.scheduler(false, true)
	if err := s.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	s.Wait()
	if got, _ := e.b.store.GetBackup(ctx, r.ID); got.State != backup.RunRunning || got.Holder != "node-b" {
		t.Fatalf("a run in another node's lease = %s held by %s", got.State, got.Holder)
	}
	e.clock.Advance(claimed.LeaseUntil.Sub(e.clock.Now()) + time.Second)
	if err := s.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	s.Wait()
	got, _ := e.b.store.GetBackup(ctx, r.ID)
	if got.State != backup.RunSucceeded || got.Holder != "node-a" {
		t.Errorf("the run taken over = %s %s held by %s\n%s", got.State, got.Class, got.Holder, e.logs)
	}
	if got.VerifiedMode != backup.VerifyFull || got.VerifyClass != "" {
		t.Errorf("the run sealed was verified %q %q, the plan asks full", got.VerifiedMode, got.VerifyClass)
	}
	// The leader applies the plan's retention: the older backup goes.
	leader := e.scheduler(true, true)
	if err := leader.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	leader.Wait()
	if _, err := e.b.store.GetBackup(ctx, old.ID); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("the backup the retention lets go is kept: %v", err)
	}
}

// TestBackupSchedulerHoldTick: in a cluster where nothing else is
// proposed, the leader's hourly tick ends a run held past backup.MaxHold,
// and is no entry of its own: the run is not otherwise changed.
func TestBackupSchedulerHoldTick(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newEngineFixture(t, nil)
	r := e.startOn(t, "node-b")
	s := e.scheduler(true, false)
	e.clock.Advance(backup.MaxHold - 30*time.Minute)
	if err := s.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(31 * time.Minute)
	// Within the hour of the last tick nothing is proposed.
	if err := s.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := e.b.store.GetBackup(ctx, r.ID)
	if got.State != backup.RunRunning {
		t.Fatalf("the run ended within the hour of the tick: %s %s", got.State, got.Class)
	}
	e.clock.Advance(app.BackupHoldTickEvery)
	if err := s.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = e.b.store.GetBackup(ctx, r.ID)
	if got.State != backup.RunFailed || got.Class != backup.ClassHoldExpired || got.Holder != "node-b" {
		t.Errorf("after the tick the run = %s %s held by %s", got.State, got.Class, got.Holder)
	}
}

// TestBackupSchedulerAPI: starting a backup now, cancelling, listing and
// reading runs are authorized and audited.
func TestBackupSchedulerAPI(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newEngineFixture(t, nil)
	s := e.scheduler(true, false)
	readOnly := userWith("read-only")
	for _, tc := range []struct {
		name string
		call func() error
		want error
	}{
		{"start, not allowed", func() error { _, err := s.StartNow(ctx, readOnly, "nightly"); return err }, domain.ErrAccessDenied},
		{"start, no such plan", func() error { _, err := s.StartNow(ctx, porttest.Root(), "weekly"); return err }, domain.ErrEntityNotFound},
		{"cancel, not allowed", func() error { _, err := s.Cancel(ctx, readOnly, "00000000000000000000000000000001"); return err }, domain.ErrAccessDenied},
		{"list, anonymous", func() error { _, err := s.List(ctx, iam.Principal{}); return err }, domain.ErrAccessDenied},
		{"get, anonymous", func() error { _, err := s.Get(ctx, iam.Principal{}, "00000000000000000000000000000001"); return err }, domain.ErrAccessDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(); !errors.Is(err, tc.want) {
				t.Errorf("= %v, want %v", err, tc.want)
			}
		})
	}
	r, err := s.StartNow(ctx, porttest.Root(), "nightly")
	if err != nil {
		t.Fatal(err)
	}
	if r.Trigger != backup.TriggerManual || r.Initiator != "root" || r.State != backup.RunRunning || len(r.ID) != 32 {
		t.Errorf("StartNow = %+v", r)
	}
	if _, err := s.StartNow(ctx, porttest.Root(), "nightly"); err != nil {
		t.Errorf("a second StartNow while one runs: %v", err)
	}
	cancelled, err := s.Cancel(ctx, porttest.Root(), r.ID)
	if err != nil || !cancelled.CancelRequested {
		t.Errorf("Cancel = %+v, %v", cancelled, err)
	}
	if runs, err := s.List(ctx, porttest.Root()); err != nil || len(runs) != 2 {
		t.Errorf("List = %d runs, %v", len(runs), err)
	}
	if got, err := s.Get(ctx, porttest.Root(), r.ID); err != nil || got.ID != r.ID {
		t.Errorf("Get = %+v, %v", got, err)
	}
	e.b.store.Below = true
	if _, err := s.StartNow(ctx, porttest.Root(), "nightly"); err == nil {
		t.Error("StartNow below the level of backups")
	}
	if err := s.Pass(ctx); err != nil {
		t.Errorf("a pass below the level of backups: %v", err)
	}
}
