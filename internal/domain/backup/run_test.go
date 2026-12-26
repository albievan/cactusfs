package backup_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/quick"
	"time"

	"github.com/albievan/cactusfs/internal/domain/backup"
)

func hexID(n int) string { return fmt.Sprintf("%032x", n) }

func hash(n int) string { return fmt.Sprintf("%064x", n) }

func run(n int) backup.Run {
	return backup.Run{
		ID: hexID(n), Plan: "nightly", DataDestination: "data", ConfigDestination: "config",
		DataRepo: strings.Repeat("aa", 16), ConfigRepo: strings.Repeat("bb", 16),
		Trigger: backup.TriggerManual, Initiator: "user/alice",
	}
}

func scheduled(n int, slot time.Time) backup.Run {
	r := run(n)
	r.Trigger, r.Slot, r.Initiator = backup.TriggerSchedule, slot, "system"
	return r
}

func TestRunValidate(t *testing.T) {
	t.Parallel()
	with := func(change func(*backup.Run)) backup.Run {
		r := run(1)
		change(&r)
		return r
	}
	tests := []struct {
		name string
		r    backup.Run
		ok   bool
	}{
		{"manual", run(1), true},
		{"scheduled", scheduled(1, now), true},
		{"config only", with(func(r *backup.Run) { r.DataDestination, r.DataRepo = "", "" }), true},
		{"a previous manifest", with(func(r *backup.Run) { r.Previous = hash(1) }), true},
		{"a bad ID", with(func(r *backup.Run) { r.ID = "x" }), false},
		{"no plan", with(func(r *backup.Run) { r.Plan = "" }), false},
		{"no destination", with(func(r *backup.Run) { r.DataDestination, r.ConfigDestination = "", "" }), false},
		{"no data repository", with(func(r *backup.Run) { r.DataRepo = "" }), false},
		{"no config repository", with(func(r *backup.Run) { r.ConfigRepo = "nope" }), false},
		{"no trigger", with(func(r *backup.Run) { r.Trigger = "" }), false},
		{"scheduled without a slot", with(func(r *backup.Run) { r.Trigger = backup.TriggerSchedule }), false},
		{"manual with a slot", with(func(r *backup.Run) { r.Slot = now }), false},
		{"no initiator", with(func(r *backup.Run) { r.Initiator = "" }), false},
		{"a bad previous", with(func(r *backup.Run) { r.Previous = "abc" }), false},
		{"a long cursor", with(func(r *backup.Run) { r.Cursor.Key = strings.Repeat("k", 1025) }), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if err := tt.r.Validate(); (err == nil) != tt.ok {
				t.Errorf("Validate = %v", err)
			}
		})
	}
}

func TestStartRun(t *testing.T) {
	t.Parallel()
	started, err := backup.StartRun(nil, run(1), 100, now)
	if err != nil || started.State != backup.RunRunning || started.Phase != backup.PhaseCatalogue ||
		started.Cut != 100 || !started.CutTime.Equal(now) || started.Holder != "" || started.Epoch != 0 || !started.HoldsData() {
		t.Fatalf("StartRun = %+v, %v", started, err)
	}
	queued, err := backup.StartRun([]backup.Run{started}, run(2), 101, now.Add(time.Second))
	if err != nil || queued.State != backup.RunQueued || queued.Cut != 0 || queued.HoldsData() {
		t.Fatalf("a second StartRun = %+v, %v", queued, err)
	}
	slot := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	done := scheduled(3, slot)
	done.State = backup.RunSucceeded
	tests := []struct {
		name   string
		stored []backup.Run
		r      backup.Run
		want   error
	}{
		{"invalid", nil, backup.Run{}, backup.ErrInvalid},
		{"the ID taken", []backup.Run{started}, run(1), backup.ErrInvalid},
		{"a slot taken by a run that ended", []backup.Run{done}, scheduled(4, slot), backup.ErrSlotTaken},
		{"another slot", []backup.Run{done}, scheduled(4, slot.Add(24*time.Hour)), nil},
		{"another plan's slot", []backup.Run{done}, func() backup.Run { r := scheduled(4, slot); r.Plan = "other"; return r }(), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := backup.StartRun(tt.stored, tt.r, 5, now)
			if !errors.Is(err, tt.want) || (tt.want == nil) != (err == nil) {
				t.Errorf("StartRun = %v, want %v", err, tt.want)
			}
		})
	}
	if !errors.Is(backup.ErrSlotTaken, backup.ErrSlotTaken) || errors.Is(backup.ErrSlotTaken, backup.ErrInvalid) {
		t.Error("sentinels")
	}
}

func TestRunLifecycle(t *testing.T) {
	t.Parallel()
	r, err := backup.StartRun(nil, run(1), 100, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backup.CheckpointRun(r, "n1", 0, backup.RunProgress{Phase: backup.PhaseData}, now); !errors.Is(err, backup.ErrNotHolder) {
		t.Errorf("a checkpoint before a claim = %v", err)
	}
	r, err = backup.ClaimRun(r, "n1", 0, 101, now)
	if err != nil || r.Holder != "n1" || r.Epoch != 1 || r.Cut != 100 {
		t.Fatalf("ClaimRun = %+v, %v", r, err)
	}
	// Another node may not claim while the lease runs.
	if _, err := backup.ClaimRun(r, "n2", 1, 102, now.Add(30*time.Second)); !errors.Is(err, backup.ErrNotHolder) {
		t.Errorf("a claim within the lease = %v", err)
	}
	// A node taking its own run back keeps its cut.
	own, err := backup.ClaimRun(r, "n1", 1, 120, now.Add(time.Second))
	if err != nil || own.Cut != 100 || own.Epoch != 2 {
		t.Fatalf("a claim by the holder = %+v, %v", own, err)
	}
	// The holder died in the catalogue phase: another node takes a new cut.
	taken, err := backup.ClaimRun(r, "n2", 1, 150, now.Add(backup.Lease))
	if err != nil || taken.Holder != "n2" || taken.Epoch != 2 || taken.Cut != 150 || !taken.StartedAt.Equal(now) {
		t.Fatalf("a claim after the lease = %+v, %v", taken, err)
	}
	// The old holder is fenced off.
	if _, err := backup.CheckpointRun(taken, "n1", 1, backup.RunProgress{Phase: backup.PhaseData}, now); !errors.Is(err, backup.ErrNotHolder) {
		t.Errorf("a stale checkpoint = %v", err)
	}
	at := now.Add(2 * backup.Lease)
	r, err = backup.CheckpointRun(taken, "n2", 2, backup.RunProgress{
		Phase: backup.PhaseData, Cursor: backup.Cursor{Bucket: "b", Key: "k"}, Stats: backup.RunStats{Versions: 10},
	}, at)
	if err != nil || r.Phase != backup.PhaseData || r.Cursor.Key != "k" || r.Stats.Versions != 10 || !r.LeaseUntil.Equal(at.Add(backup.Lease)) {
		t.Fatalf("CheckpointRun = %+v, %v", r, err)
	}
	// Nothing goes back.
	r, err = backup.CheckpointRun(r, "n2", 2, backup.RunProgress{
		Phase: backup.PhaseCatalogue, Cursor: backup.Cursor{Bucket: "a"}, Stats: backup.RunStats{Versions: 3, BytesRead: 7},
	}, at)
	if err != nil || r.Phase != backup.PhaseData || r.Cursor.Bucket != "b" || r.Stats.Versions != 10 || r.Stats.BytesRead != 7 {
		t.Fatalf("a checkpoint going back = %+v, %v", r, err)
	}
	if _, err := backup.CheckpointRun(r, "n2", 2, backup.RunProgress{}, at); !errors.Is(err, backup.ErrInvalid) {
		t.Errorf("a checkpoint with no phase = %v", err)
	}
	if _, err := backup.CheckpointRun(r, "n2", 2, backup.RunProgress{Phase: backup.PhaseData, Cursor: backup.Cursor{Key: strings.Repeat("k", 2000)}}, at); !errors.Is(err, backup.ErrInvalid) {
		t.Errorf("a long cursor = %v", err)
	}
	// Another node's data-phase claim cuts again: the records the data
	// phase reads are in the copy of the old cut, on the node that lost
	// the run (PLAN BQ.15). The holder's own claim keeps its cut.
	own, err = backup.ClaimRun(r, "n2", 2, 300, at)
	if err != nil || own.Cut != 150 || own.Phase != backup.PhaseData || own.Cursor.Key != "k" {
		t.Fatalf("the holder's own data-phase claim = %+v, %v", own, err)
	}
	again, err := backup.ClaimRun(r, "n3", 2, 300, at.Add(backup.Lease))
	if err != nil || again.Cut != 300 || again.Phase != backup.PhaseCatalogue || again.Cursor != (backup.Cursor{}) ||
		!again.StartedAt.Equal(r.StartedAt) || !again.KeepsCut() {
		t.Fatalf("a data-phase claim = %+v, %v", again, err)
	}
	if _, err := backup.CompleteRun(again, "n3", 3, hash(1), hash(2), backup.RunStats{}, at); !errors.Is(err, backup.ErrInvalid) {
		t.Errorf("a completion before the seal = %v", err)
	}
	sealing, err := backup.CheckpointRun(again, "n3", 3, backup.RunProgress{Phase: backup.PhaseSeal}, at)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backup.CompleteRun(sealing, "n3", 3, hash(1), "", backup.RunStats{}, at); !errors.Is(err, backup.ErrInvalid) {
		t.Errorf("a completion without the config manifest = %v", err)
	}
	if _, err := backup.CompleteRun(sealing, "n3", 3, "", hash(2), backup.RunStats{}, at); !errors.Is(err, backup.ErrInvalid) {
		t.Errorf("a completion without the data manifest = %v", err)
	}
	cancelled := backup.CancelRun(sealing, "user/bob", at)
	if cancelled.State != backup.RunRunning || !cancelled.CancelRequested {
		t.Fatalf("a cancel of a held run = %+v", cancelled)
	}
	doneRun, err := backup.CompleteRun(cancelled, "n3", 3, hash(1), hash(2), backup.RunStats{ChunksUploaded: 4}, at)
	if err != nil || doneRun.State != backup.RunSucceeded || doneRun.Manifest != hash(1) || doneRun.Stats.ChunksUploaded != 4 || doneRun.HoldsData() {
		t.Fatalf("CompleteRun = %+v, %v", doneRun, err)
	}
	if _, err := backup.ClaimRun(doneRun, "n1", 3, 1, at); !errors.Is(err, backup.ErrEnded) {
		t.Errorf("a claim of a run that ended = %v", err)
	}
	if _, err := backup.FailRun(doneRun, "n3", 3, backup.ClassAuth, at); !errors.Is(err, backup.ErrEnded) {
		t.Errorf("a failure of a run that ended = %v", err)
	}
	if got := backup.CancelRun(doneRun, "x", at); got.State != backup.RunSucceeded {
		t.Errorf("a cancel of a run that ended = %+v", got)
	}
}

func TestRunEnds(t *testing.T) {
	t.Parallel()
	start := func() backup.Run {
		r, err := backup.StartRun(nil, run(1), 1, now)
		if err != nil {
			t.Fatal(err)
		}
		r, err = backup.ClaimRun(r, "n1", 0, 1, now)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	failed, err := backup.FailRun(start(), "n1", 1, backup.ClassDestinationUnreachable, now)
	if err != nil || failed.State != backup.RunFailed || failed.Class != backup.ClassDestinationUnreachable {
		t.Errorf("FailRun = %+v, %v", failed, err)
	}
	if _, err := backup.FailRun(start(), "n1", 1, "oops", now); !errors.Is(err, backup.ErrInvalid) {
		t.Errorf("a failure without a class = %v", err)
	}
	if _, err := backup.FailRun(start(), "n1", 1, backup.ClassSSEC, now); !errors.Is(err, backup.ErrInvalid) {
		t.Errorf("a failure for sse_c = %v", err)
	}
	asked := backup.CancelRun(start(), "user/bob", now)
	stopped, err := backup.FailRun(asked, "n1", 1, backup.ClassKMS, now)
	if err != nil || stopped.State != backup.RunCancelled || stopped.Class != backup.ClassCancelled {
		t.Errorf("a failure after a cancel = %+v, %v", stopped, err)
	}
	// A second cancel: nothing while the holder lives; the end once its
	// lease has lapsed (PLAN BQ review, MAJOR 1).
	for _, tc := range []struct {
		name  string
		at    time.Time
		state backup.RunState
	}{
		{"holder alive, cancel again waits", now.Add(backup.Lease / 2), backup.RunRunning},
		{"cancel asked, lease lapsed, cancel again ends it", now.Add(backup.Lease), backup.RunCancelled},
		{"long after, cancel again ends it", now.Add(10 * backup.Lease), backup.RunCancelled},
	} {
		got := backup.CancelRun(asked, "user/carol", tc.at)
		if got.State != tc.state || got.CancelledBy != "user/bob" || !got.CancelRequested {
			t.Errorf("%s: %+v", tc.name, got)
		}
		if tc.state == backup.RunCancelled && (got.Class != backup.ClassCancelled || !got.EndedAt.Equal(tc.at) || got.HoldsData()) {
			t.Errorf("%s: not ended: %+v", tc.name, got)
		}
	}
	// A run no live holder holds ends at once.
	unheld, _ := backup.StartRun(nil, run(1), 1, now)
	if got := backup.CancelRun(unheld, "user/bob", now); got.State != backup.RunCancelled {
		t.Errorf("a cancel of an unheld run = %+v", got)
	}
	if got := backup.CancelRun(start(), "user/bob", now.Add(backup.Lease)); got.State != backup.RunCancelled {
		t.Errorf("a cancel after the lease = %+v", got)
	}
	queued := run(2)
	queued.State = backup.RunQueued
	if got := backup.CancelRun(queued, "user/bob", now); got.State != backup.RunCancelled {
		t.Errorf("a cancel of a queued run = %+v", got)
	}
	if _, err := backup.ClaimRun(queued, "n1", 0, 1, now); !errors.Is(err, backup.ErrNotHolder) {
		t.Errorf("a claim of a queued run = %v", err)
	}
	if _, err := backup.ClaimRun(unheld, "", 0, 1, now); !errors.Is(err, backup.ErrInvalid) {
		t.Errorf("a claim by no node = %v", err)
	}
	if _, err := backup.CheckpointRun(queued, "n1", 0, backup.RunProgress{Phase: backup.PhaseData}, now); !errors.Is(err, backup.ErrNotHolder) {
		t.Errorf("a checkpoint of a queued run = %v", err)
	}
	// The hold expires, counted from the first cut even after a re-cut.
	r := start()
	recut, err := backup.ClaimRun(r, "n2", 1, 9, now.Add(23*time.Hour))
	if err != nil || recut.Cut != 9 {
		t.Fatalf("a re-cut = %+v, %v", recut, err)
	}
	if _, expired := backup.ExpireRun(recut, now.Add(backup.MaxHold+time.Second)); !expired {
		t.Error("a re-cut restarted the hold's 24 hours")
	}
	if _, expired := backup.ExpireRun(r, now.Add(backup.MaxHold)); expired {
		t.Error("expired at MaxHold")
	}
	if got, expired := backup.ExpireRun(r, now.Add(backup.MaxHold+time.Second)); !expired || got.State != backup.RunFailed || got.Class != backup.ClassHoldExpired {
		t.Errorf("ExpireRun = %+v, %v", got, expired)
	}
	if _, expired := backup.ExpireRun(failed, now.Add(48*time.Hour)); expired {
		t.Error("a run that ended expired")
	}
}

func TestQueue(t *testing.T) {
	t.Parallel()
	a, b, c := run(1), run(2), run(3)
	a.State, a.CreatedAt = backup.RunSucceeded, now
	b.State, b.CreatedAt = backup.RunQueued, now.Add(2*time.Second)
	c.State, c.CreatedAt = backup.RunQueued, now.Add(time.Second)
	if id, ok := backup.NextQueued([]backup.Run{a, b, c}); !ok || id != c.ID {
		t.Errorf("NextQueued = %q, %v", id, ok)
	}
	b.CreatedAt = c.CreatedAt
	if id, _ := backup.NextQueued([]backup.Run{a, c, b}); id != b.ID && b.ID < c.ID {
		t.Errorf("a tie = %q", id)
	}
	running := run(4)
	running.State = backup.RunRunning
	if _, ok := backup.NextQueued([]backup.Run{b, running}); ok {
		t.Error("promoted while one runs")
	}
	if _, ok := backup.NextQueued([]backup.Run{a}); ok {
		t.Error("promoted nothing")
	}
	p, err := backup.Promote(c, 77, now)
	if err != nil || p.State != backup.RunRunning || p.Cut != 77 || p.Phase != backup.PhaseCatalogue {
		t.Errorf("Promote = %+v, %v", p, err)
	}
	if _, err := backup.Promote(p, 78, now); !errors.Is(err, backup.ErrEnded) {
		t.Errorf("Promote of a running run = %v", err)
	}
}

func TestPruneRuns(t *testing.T) {
	t.Parallel()
	var stored []backup.Run
	for i := range backup.MaxUnsuccessful + 3 {
		r := run(i)
		r.State, r.EndedAt = backup.RunFailed, now.Add(-time.Duration(i)*time.Minute)
		stored = append(stored, r)
	}
	old, kept := run(9000), run(9001)
	old.State, old.EndedAt = backup.RunCancelled, now.Add(-backup.KeepUnsuccessful-time.Second)
	kept.State, kept.EndedAt = backup.RunSucceeded, now.Add(-365*24*time.Hour)
	stored = append(stored, old, kept)
	forget := backup.PruneRuns(stored, now)
	want := map[string]bool{old.ID: true, hexID(backup.MaxUnsuccessful): true, hexID(backup.MaxUnsuccessful + 1): true, hexID(backup.MaxUnsuccessful + 2): true}
	if len(forget) != len(want) {
		t.Fatalf("PruneRuns = %v", forget)
	}
	for _, id := range forget {
		if !want[id] {
			t.Errorf("forgot %s", id)
		}
	}
}

// TestStaleEpochRefused is the property of claims: of any sequence of
// claims and checkpoints, a change named by a holder or an epoch that is
// not the record's is refused, and the epoch only grows.
func TestStaleEpochRefused(t *testing.T) {
	t.Parallel()
	property := func(steps []uint8) bool {
		r, err := backup.StartRun(nil, run(1), 1, now)
		if err != nil {
			return false
		}
		at := now
		nodes := []string{"n1", "n2", "n3"}
		for _, s := range steps {
			node := nodes[int(s)%3]
			epoch := r.Epoch
			if s&8 != 0 && epoch > 0 {
				epoch-- // a stale epoch
			}
			at = at.Add(time.Duration(s>>4) * 10 * time.Second)
			before := r
			if s&4 != 0 {
				next, err := backup.ClaimRun(r, node, epoch, 2, at)
				stale := epoch != before.Epoch || (before.Holder != "" && before.Holder != node && at.Before(before.LeaseUntil))
				if stale != (err != nil) {
					return false
				}
				if err == nil {
					if next.Epoch != before.Epoch+1 || next.Holder != node {
						return false
					}
					r = next
				}
				continue
			}
			next, err := backup.CheckpointRun(r, node, epoch, backup.RunProgress{Phase: backup.PhaseData}, at)
			held := before.Holder == node && before.Epoch == epoch
			if held != (err == nil) {
				return false
			}
			if err == nil {
				if next.Epoch != before.Epoch {
					return false
				}
				r = next
			}
		}
		return true
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 3000}); err != nil {
		t.Error(err)
	}
}

func TestMayProceedAndClasses(t *testing.T) {
	t.Parallel()
	if !backup.MayProceed(now, now.Add(backup.FenceAfter-time.Nanosecond)) || backup.MayProceed(now, now.Add(backup.FenceAfter)) {
		t.Error("MayProceed")
	}
	if backup.FenceAfter+20*time.Second > backup.Lease {
		t.Error("a fenced holder's last write may outlive its lease")
	}
	for _, c := range []backup.Class{
		backup.ClassDestinationUnreachable, backup.ClassAuth, backup.ClassTLS, backup.ClassQuota, backup.ClassLocked,
		backup.ClassHoldExpired, backup.ClassKMS, backup.ClassCorrupt, backup.ClassSSEC, backup.ClassCancelled,
		backup.ClassRepository, backup.ClassForbidden, backup.ClassInternal,
	} {
		if !c.Valid() {
			t.Errorf("%s not valid", c)
		}
	}
	if backup.Class("error text").Valid() {
		t.Error("any text is a class")
	}
	if !backup.ValidHash(hash(1)) || backup.ValidHash(hexID(1)) || !backup.ValidID(hexID(1)) {
		t.Error("ValidHash, ValidID")
	}
}

// TestFreshnessOf: the plans whose schedule starts backups, and the
// moment the stalest of them is current to - its newest successful cut, or
// its creation when none succeeded - never hidden by another plan that
// succeeds, and never a cut of a backup that failed, was cancelled or runs.
func TestFreshnessOf(t *testing.T) {
	t.Parallel()
	at := func(h int) time.Time { return now.Add(time.Duration(h) * time.Hour) }
	daily, hourly := "0 2 * * *", "0 * * * *"
	plan := func(name, schedule string, enabled bool, created int) backup.Plan {
		return backup.Plan{Name: name, Schedule: schedule, Enabled: enabled, CreatedAt: at(created)}
	}
	run := func(plan string, state backup.RunState, cut int) backup.Run {
		return backup.Run{Plan: plan, State: state, CutTime: at(cut)}
	}
	for _, tc := range []struct {
		name  string
		plans []backup.Plan
		runs  []backup.Run
		want  backup.Freshness
	}{
		{"nothing", nil, nil, backup.Freshness{}},
		{
			"no plan with a schedule",
			[]backup.Plan{plan("off", daily, false, 0), plan("manual", "", true, 0)},
			[]backup.Run{run("manual", backup.RunSucceeded, 3)},
			backup.Freshness{},
		},
		{"never succeeded: since its creation", []backup.Plan{plan("nightly", daily, true, 1)}, []backup.Run{
			run("nightly", backup.RunFailed, 3),
			run("nightly", backup.RunRunning, 4),
			run("nightly", backup.RunCancelled, 5),
		}, backup.Freshness{ScheduledPlans: 1, Stalest: at(1)}},
		{"an imported backup of a plan of the same name counts for nothing", []backup.Plan{plan("nightly", daily, true, 1)}, []backup.Run{
			{Plan: "nightly", State: backup.RunSucceeded, CutTime: at(5), Trigger: backup.TriggerImport},
		}, backup.Freshness{ScheduledPlans: 1, Stalest: at(1)}},
		{"its newest success", []backup.Plan{plan("nightly", daily, true, 0)}, []backup.Run{
			run("nightly", backup.RunSucceeded, 1),
			run("nightly", backup.RunSucceeded, 2),
			run("nightly", backup.RunFailed, 6),
		}, backup.Freshness{ScheduledPlans: 1, Stalest: at(2)}},
		{"one plan succeeds, another fails: the failing one's age", []backup.Plan{
			plan("hourly", hourly, true, 0), plan("nightly", daily, true, 0),
		}, []backup.Run{
			run("hourly", backup.RunSucceeded, 47),
			run("hourly", backup.RunSucceeded, 48),
			run("nightly", backup.RunSucceeded, 2),
			run("nightly", backup.RunFailed, 26),
			run("nightly", backup.RunFailed, 50),
		}, backup.Freshness{ScheduledPlans: 2, Stalest: at(2)}},
		{
			"a plan made again counts from its creation",
			[]backup.Plan{plan("nightly", daily, true, 10)},
			[]backup.Run{run("nightly", backup.RunSucceeded, 2)},
			backup.Freshness{ScheduledPlans: 1, Stalest: at(10)},
		},
		{
			"a disabled plan's failures do not count",
			[]backup.Plan{plan("hourly", hourly, true, 0), plan("old", daily, false, 0)},
			[]backup.Run{run("hourly", backup.RunSucceeded, 30), run("old", backup.RunFailed, 31)},
			backup.Freshness{ScheduledPlans: 1, Stalest: at(30)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := backup.FreshnessOf(tc.plans, tc.runs); got != tc.want {
				t.Errorf("FreshnessOf = %+v, want %+v", got, tc.want)
			}
		})
	}
}
