package raftmeta

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// The rules of schema 19 the review of BQ.1-BQ.9 asked for (2026-12-25).

// completedRun is schema19Ran with run 1 completed, so that it is restored
// from.
func completedRun(t *testing.T) *machine {
	t.Helper()
	m := schema19Ran(t)
	run := porttest.SampleBackupID(1)
	for _, e := range []entry{
		backupEntry(cmdProgressBackup, backupCmd{ID: run, Epoch: 1, Progress: &runProgressRecord{Phase: string(backup.PhaseSeal)}}),
		backupEntry(cmdCompleteBackup, backupCmd{ID: run, Epoch: 1, Manifest: strings.Repeat("a1", 32), ConfigManifest: strings.Repeat("c1", 32)}),
	} {
		if r := m.as(entrySchema19, e); r.err != nil {
			t.Fatalf("%s: %v", e.Type, r.err)
		}
	}
	return m
}

// restoreOf is a restore.start of restore n of "photos" from run 1 into
// target, as change makes it.
func restoreOf(n int, target string, change func(q *backup.RestoreRequest)) entry {
	id := porttest.SampleBackupID(1)
	q := backup.RestoreRequest{
		Kind: backup.RestoreData, Backup: id, Mode: backup.ModeFaithful, ObjectLock: backup.LockKeep,
		Selections: []backup.Selection{{Bucket: "photos", Target: target}},
	}
	if change != nil {
		change(&q)
	}
	r := restoreToRecord(backup.Restore{ID: porttest.SampleBackupID(n), Backup: id, Initiator: "user/alice", Request: q})
	return backupEntry(cmdStartRestore, backupCmd{Restore: &r})
}

// restoringHeld reports whether a bucket is held restoring.
func restoringHeld(t *testing.T, m *machine, name string) bool {
	t.Helper()
	held := false
	if err := m.f.view(func(tx *bbolt.Tx) error {
		held = restoringOf(tx, name) != ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return held
}

// TestEveryEndOfARestoreReleasesItsBuckets (MAJOR 1): a restore cancelled
// unheld, one cancelled again once its holder's lease lapsed, and one that
// failed let go of the bucket they held restoring.
func TestEveryEndOfARestoreReleasesItsBuckets(t *testing.T) {
	t.Parallel()
	restore := porttest.SampleBackupID(11)
	for _, tc := range []struct {
		name  string
		steps func(m *machine) []entry
	}{
		{"cancelled unheld", func(*machine) []entry {
			return []entry{backupEntry(cmdCancelRestore, backupCmd{ID: restore, By: "user/alice"})}
		}},
		{"cancelled, lease lapsed, cancelled again", func(m *machine) []entry {
			if r := m.as(entrySchema19, backupEntry(cmdClaimRestore, backupCmd{ID: restore})); r.err != nil {
				t.Fatal(r.err)
			}
			if r := m.as(entrySchema19, backupEntry(cmdCancelRestore, backupCmd{ID: restore, By: "user/alice"})); r.err != nil {
				t.Fatal(r.err)
			}
			if !restoringHeld(t, m, "restored") {
				t.Fatal("a cancel of a restore its holder holds released its bucket at once")
			}
			m.at = m.at.Add(backup.Lease)
			return []entry{backupEntry(cmdCancelRestore, backupCmd{ID: restore, By: "user/bob"})}
		}},
		{"failed", func(m *machine) []entry {
			if r := m.as(entrySchema19, backupEntry(cmdClaimRestore, backupCmd{ID: restore})); r.err != nil {
				t.Fatal(r.err)
			}
			return []entry{backupEntry(cmdEndRestore, backupCmd{
				ID: restore, Epoch: 1, State: string(backup.RestoreFailed),
				Class: string(backup.ClassInternal), RestoreStats: &restoreStatsRecord{},
			})}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := completedRun(t)
			if r := m.as(entrySchema19, faithfulEntry(11, "restored")); r.err != nil {
				t.Fatal(r.err)
			}
			for _, e := range tc.steps(m) {
				if r := m.as(entrySchema19, e); r.err != nil {
					t.Fatalf("%s: %v", e.Type, r.err)
				}
			}
			if restoringHeld(t, m, "restored") {
				t.Error("the restore ended and its bucket is still held restoring")
			}
		})
	}
}

// TestARunCancelledAgainAfterItsLeaseEnds (MAJOR 1): a run asked to stop
// whose holder's lease lapsed ends at the second cancel, and its data hold
// with it.
func TestARunCancelledAgainAfterItsLeaseEnds(t *testing.T) {
	t.Parallel()
	m := schema19Ran(t)
	run := porttest.SampleBackupID(1)
	if r := m.as(entrySchema19, backupEntry(cmdCancelBackup, backupCmd{ID: run, By: "user/alice"})); r.err != nil {
		t.Fatal(r.err)
	}
	stored := storedRun(t, m, run)
	if stored.State != backup.RunRunning {
		t.Fatalf("after a cancel of a held run = %+v", stored)
	}
	m.at = m.at.Add(backup.Lease)
	if r := m.as(entrySchema19, backupEntry(cmdCancelBackup, backupCmd{ID: run, By: "user/bob"})); r.err != nil {
		t.Fatal(r.err)
	}
	stored = storedRun(t, m, run)
	if stored.State != backup.RunCancelled || stored.HoldsData() {
		t.Fatalf("after a second cancel past the lease = %+v", stored)
	}
}

// storedRun reads a run as the state keeps it.
func storedRun(t *testing.T, m *machine, id string) backup.Run {
	t.Helper()
	var out *backup.Run
	if err := m.f.view(func(tx *bbolt.Tx) error {
		var err error
		out, err = readRun(tx, id)
		return err
	}); err != nil || out == nil {
		t.Fatalf("run %s: %v", id, err)
	}
	return *out
}

// TestCancellingWhatEndedIsRefused (MINOR 3): a cancel of a run or a
// restore that ended is refused as ended, and appends no audit record.
func TestCancellingWhatEndedIsRefused(t *testing.T) {
	t.Parallel()
	m := completedRun(t)
	audit := &auditRecord{Actor: "user/alice", Action: "admin:CancelBackup", Outcome: "success"}
	m.refused("a cancel of a run that ended", entrySchema19,
		backupEntry(cmdCancelBackup, backupCmd{ID: porttest.SampleBackupID(1), By: "user/alice", Audit: audit}), backup.ErrEnded)
	if r := m.as(entrySchema19, faithfulEntry(11, "restored")); r.err != nil {
		t.Fatal(r.err)
	}
	restore := porttest.SampleBackupID(11)
	if r := m.as(entrySchema19, backupEntry(cmdCancelRestore, backupCmd{ID: restore, By: "user/alice"})); r.err != nil {
		t.Fatal(r.err)
	}
	m.refused("a cancel of a restore that ended", entrySchema19,
		backupEntry(cmdCancelRestore, backupCmd{ID: restore, By: "user/alice", Audit: audit}), backup.ErrEnded)
}

// TestWhatARunUsesIsNotRemoved (MINOR 2): neither a plan nor a destination
// is removed while a run of theirs has not ended.
func TestWhatARunUsesIsNotRemoved(t *testing.T) {
	t.Parallel()
	m := schema19Ran(t)
	m.refused("a plan with a running backup removed", entrySchema19, backupEntry(cmdDeleteBackupPlan, backupCmd{Name: "nightly"}), backup.ErrInUse)
	// The plan names the destination too; with the plan's run ended and the
	// plan gone, a restore reading its backup keeps it.
	m2 := completedRun(t)
	if r := m2.as(entrySchema19, backupEntry(cmdDeleteBackupPlan, backupCmd{Name: "nightly"})); r.err != nil {
		t.Fatalf("a plan whose runs ended removed: %v", r.err)
	}
	if r := m2.as(entrySchema19, faithfulEntry(11, "restored")); r.err != nil {
		t.Fatal(r.err)
	}
	m2.refused("a destination a restore reads removed", entrySchema19, backupEntry(cmdDeleteBackupDest, backupCmd{Name: "data"}), backup.ErrInUse)
	if r := m2.as(entrySchema19, backupEntry(cmdDeleteBackupDest, backupCmd{Name: "config"})); r.err != nil {
		t.Errorf("a destination nothing uses removed: %v", r.err)
	}
}

// TestAFaithfulRestoreGoesIntoABucketThatKeepsVersions (MAJOR 4, MINOR 8):
// a faithful restore is refused into a bucket that does not keep versions,
// or is a replica of another deployment.
func TestAFaithfulRestoreGoesIntoABucketThatKeepsVersions(t *testing.T) {
	t.Parallel()
	m := completedRun(t)
	for _, e := range []entry{
		{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "plain", CreatedAt: m.at, CreatedBy: "root"}},
		{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "suspended", CreatedAt: m.at, CreatedBy: "root"}},
		{Type: cmdSetVersioning, SetVersioning: &versioningCmd{Bucket: "suspended", Status: string(bucket.VersioningEnabled)}},
		{Type: cmdSetVersioning, SetVersioning: &versioningCmd{Bucket: "suspended", Status: string(bucket.VersioningSuspended)}},
	} {
		if r := m.as(entrySchema19, e); r.err != nil {
			t.Fatalf("%s: %v", e.Type, r.err)
		}
	}
	for _, target := range []string{"plain", "suspended"} {
		m.refused("a faithful restore into "+target, entrySchema19, restoreOf(11, target, nil), domain.ErrInvalidBucketState)
	}
}

// TestWhatAVersionRestoreIsHeldTo (MAJOR 2, MAJOR 3, MINOR 8): apply refuses
// a version that carries Object Lock to a restore that drops it, a sequence
// beyond the last a bucket's count goes on from, and a key the restore does
// not select; it holds the bucket's quota.
func TestWhatAVersionRestoreIsHeldTo(t *testing.T) {
	t.Parallel()
	restore := porttest.SampleBackupID(11)
	locked := restoredVersion("a.jpg", 1, 7)
	locked.Lock = object.Lock{LegalHold: true}
	for _, tc := range []struct {
		name    string
		request func(q *backup.RestoreRequest)
		quota   int64
		v       object.Version
		want    error
	}{
		{"a lock to a restore that drops it", func(q *backup.RestoreRequest) { q.ObjectLock = backup.LockDrop }, 0, locked, domain.ErrInvalidArgument},
		{"a lock into a bucket without Object Lock", nil, 0, locked, domain.ErrLockNotConfigured},
		{"a sequence beyond the last", nil, 0, restoredVersion("a.jpg", 1, object.MaxReplicaSeq+1), domain.ErrInvalidArgument},
		{"a key the restore does not select", func(q *backup.RestoreRequest) { q.Selections[0].Prefixes = []string{"2026/"} }, 0, restoredVersion("a.jpg", 1, 7), domain.ErrInvalidArgument},
		{"past the quota", nil, 10, restoredVersion("a.jpg", 1, 7), domain.ErrQuotaExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := completedRun(t)
			if tc.quota > 0 {
				if r := m.as(entrySchema19, entry{Type: cmdSetBucketQuota, SetBucketQuota: &bucketQuotaCmd{Bucket: "restored", Bytes: tc.quota}}); r.err != nil {
					t.Fatalf("quota: %v", r.err)
				}
			}
			for _, e := range []entry{restoreOf(11, "restored", tc.request), backupEntry(cmdClaimRestore, backupCmd{ID: restore})} {
				if r := m.as(entrySchema19, e); r.err != nil {
					t.Fatalf("%s: %v", e.Type, r.err)
				}
			}
			m.refused(tc.name, entrySchema19, backupEntry(cmdRestoreVersion, backupCmd{ID: restore, Epoch: 1, Version: versionToRecord(tc.v)}), tc.want)
			if tc.quota > 0 {
				return
			}
			// A version within the rules is taken.
			ok := restoredVersion("2026/a.jpg", 1, 7)
			if r := m.as(entrySchema19, backupEntry(cmdRestoreVersion, backupCmd{ID: restore, Epoch: 1, Version: versionToRecord(ok)})); r.err != nil {
				t.Errorf("a version within the rules = %v", r.err)
			}
		})
	}
}

// TestACancelDuringASlowCopyDoesNotWait (MAJOR 5): while the copy of a
// run's cut is being written, the entry that ends the run (its failure) - and every entry
// after it - is applied without waiting for the copy, which removes itself
// once it ends; nothing of it is left.
func TestACancelDuringASlowCopyDoesNotWait(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	s := openStore(t, dir)
	release := make(chan struct{})
	s.fsm.mu.Lock()
	s.fsm.copies.writing = func() { <-release }
	s.fsm.mu.Unlock()
	for _, d := range []backup.Destination{
		porttest.SampleDestination("data", "vault-a", backup.PurposeData, 1),
		porttest.SampleDestination("config", "vault-b", backup.PurposeConfig, 2),
	} {
		if _, err := s.PutBackupDestination(ctx, d, audit.Record{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.PutBackupPlan(ctx, backup.Plan{Name: "nightly", DataDestination: "data", ConfigDestination: "config"}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	r, err := s.StartBackup(ctx, porttest.SampleRun(1, "nightly"), "", audit.Record{})
	if err != nil {
		t.Fatal(err)
	}
	applied := make(chan error, 1)
	go func() {
		_, err := s.FailBackup(ctx, r.ID, r.Holder, r.Epoch, backup.ClassInternal, audit.Record{})
		if err == nil {
			err = s.CreateBucket(ctx, bucket.Bucket{Name: "after", CreatedAt: schema19At})
		}
		applied <- err
	}()
	select {
	case err := <-applied:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("the entries after a cut waited for its copy")
	}
	close(release)
	if err := s.fsm.copies.wait(ctx, r.ID); err != nil {
		t.Fatalf("wait = %v", err)
	}
	// The dropped copy ends on its own; its files go with it.
	deadline := time.Now().Add(10 * time.Second)
	for {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		left := []string{}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), cutPrefix) {
				left = append(left, e.Name())
			}
		}
		if len(left) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("left behind: %v", left)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := s.OpenBackupCut(ctx, r.ID); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("OpenBackupCut of a dropped copy = %v", err)
	}
}

// TestARestoredSnapshotDropsTheCopiesOfCuts (re-review minor 1): the copies
// of cuts are of the state a snapshot replaces; none outlives its install.
func TestARestoredSnapshotDropsTheCopiesOfCuts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	s := openStore(t, dir)
	snap, err := s.fsm.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	sink := &memorySink{}
	if err := snap.Persist(sink); err != nil {
		t.Fatal(err)
	}
	snap.Release()
	for _, d := range []backup.Destination{
		porttest.SampleDestination("data", "vault-a", backup.PurposeData, 1),
		porttest.SampleDestination("config", "vault-b", backup.PurposeConfig, 2),
	} {
		if _, err := s.PutBackupDestination(ctx, d, audit.Record{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.PutBackupPlan(ctx, backup.Plan{Name: "nightly", DataDestination: "data", ConfigDestination: "config"}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	r, err := s.StartBackup(ctx, porttest.SampleRun(1, "nightly"), "", audit.Record{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.fsm.copies.wait(ctx, r.ID); err != nil {
		t.Fatalf("wait = %v", err)
	}
	cut, err := s.OpenBackupCut(ctx, r.ID)
	if err != nil {
		t.Fatalf("OpenBackupCut before the restore = %v", err)
	}
	if err := cut.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.fsm.Restore(io.NopCloser(bytes.NewReader(sink.Bytes()))); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), cutPrefix) {
			t.Errorf("left behind: %s", e.Name())
		}
	}
	if _, err := s.OpenBackupCut(ctx, r.ID); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("OpenBackupCut after the restore = %v, want ErrEntityNotFound", err)
	}
}
