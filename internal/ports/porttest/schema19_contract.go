package porttest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// Schema19 is everything the contract of entry schema 19 exercises
// (ADR-0058): the metadata of schema 18 and the store of backups.
type Schema19 interface {
	Schema18
	ports.BackupStore
}

// SampleRepoID returns a repository ID of the form backup.ValidRepoID
// reads, made of one byte repeated.
func SampleRepoID(fill byte) string {
	return strings.Repeat(fmt.Sprintf("%02x", fill), backup.RepoIDBytes)
}

// SampleBackupID returns a run's or a restore's ID made of a number.
func SampleBackupID(n int) string {
	return fmt.Sprintf("%032x", n)
}

// SampleDestination returns a destination of a purpose that a store keeps:
// a filesystem destination naming the directory dir, connected to a
// repository.
func SampleDestination(name, dir string, purpose backup.Purpose, repo byte) backup.Destination {
	return backup.Destination{Name: name, Kind: backup.KindFilesystem, Purpose: purpose, Dir: dir, RepoID: SampleRepoID(repo)}
}

// SampleS3Destination returns an s3 destination whose secret is sealed
// bytes made for the test.
func SampleS3Destination(name, prefix string, purpose backup.Purpose) backup.Destination {
	return backup.Destination{
		Name: name, Kind: backup.KindS3, Purpose: purpose, Endpoint: "https://backups.example.com", Region: "us-east-1",
		Bucket: "cactusfs-backups", Prefix: prefix, AccessKeyID: "AKIAEXAMPLE",
		Secret: iam.SealedSecret{KMSKeyID: "local:test", WrappedKey: []byte("wrapped-" + name), Nonce: []byte("nonce-of-12b"), Ciphertext: []byte("sealed-" + name)},
	}
}

// SampleRun returns a manual run of a plan into the repositories the plan's
// sample destinations are connected to (SampleDestination repo bytes 1 and
// 2).
func SampleRun(n int, plan string) backup.Run {
	return backup.Run{
		ID: SampleBackupID(n), Plan: plan, DataDestination: "data", ConfigDestination: "config",
		DataRepo: SampleRepoID(1), ConfigRepo: SampleRepoID(2), Trigger: backup.TriggerManual, Initiator: "user/alice",
	}
}

// sampleHash is a manifest hash made of a number.
func sampleHash(n int) string {
	return fmt.Sprintf("%064x", n)
}

// backupScene stores the destinations "data" and "config" and the plan
// "nightly" that names both.
func backupScene(ctx context.Context, t *testing.T, s Schema19) {
	t.Helper()
	for _, d := range []backup.Destination{
		SampleDestination("data", "vault-a", backup.PurposeData, 1),
		SampleDestination("config", "vault-b", backup.PurposeConfig, 2),
	} {
		if _, err := s.PutBackupDestination(ctx, d, audit.Record{}); err != nil {
			t.Fatalf("PutBackupDestination %s: %v", d.Name, err)
		}
	}
	plan := backup.Plan{Name: "nightly", DataDestination: "data", ConfigDestination: "config", Schedule: "0 3 * * *", Enabled: true}
	if _, err := s.PutBackupPlan(ctx, plan, audit.Record{}); err != nil {
		t.Fatalf("PutBackupPlan: %v", err)
	}
}

// sealRun takes a run held by node at epoch to its seal and completes it.
func sealRun(ctx context.Context, t *testing.T, s Schema19, r backup.Run, node string, n int) backup.Run {
	t.Helper()
	if _, err := s.CheckpointBackup(ctx, r.ID, node, r.Epoch, backup.RunProgress{Phase: backup.PhaseSeal}); err != nil {
		t.Fatalf("CheckpointBackup to the seal: %v", err)
	}
	done, err := s.CompleteBackup(ctx, r.ID, node, r.Epoch, sampleHash(n), sampleHash(n+1), backup.RunStats{Versions: 3}, audit.Record{})
	if err != nil {
		t.Fatalf("CompleteBackup: %v", err)
	}
	return done
}

// Schema19Contract is the behaviour every store of entry schema 19 must
// have. open returns a new, empty store every member of whose cluster knows
// entry schema 19; node is the ID the store proposes as.
func Schema19Contract(t *testing.T, open func(t *testing.T) (Schema19, string)) {
	t.Helper()
	ctx := context.Background()
	opened := func(t *testing.T) (Schema19, string) {
		t.Helper()
		s, node := open(t)
		if level := levelOf(t, s); level < ports.Level19 {
			t.Fatalf("the store is at metadata level %d: this contract is of level %d", level, ports.Level19)
		}
		if stored, err := s.BackupsStored(ctx); err != nil || !stored {
			t.Fatalf("BackupsStored = %v, %v", stored, err)
		}
		return s, node
	}

	t.Run("destinations and plans are kept, and admitted by their rules", func(t *testing.T) {
		t.Parallel()
		s, _ := opened(t)
		backupScene(ctx, t, s)
		got, err := s.GetBackupDestination(ctx, "data")
		if err != nil || got.Dir != "vault-a" || got.RepoID != SampleRepoID(1) || got.CreatedAt.IsZero() {
			t.Errorf("GetBackupDestination = %+v, %v", got, err)
		}
		s3 := SampleS3Destination("offsite", "cactusfs", backup.PurposeData)
		if _, err := s.PutBackupDestination(ctx, s3, audit.Record{}); err != nil {
			t.Fatalf("an s3 destination: %v", err)
		}
		same := SampleS3Destination("offsite-2", "cactusfs/inner", backup.PurposeConfig)
		if _, err := s.PutBackupDestination(ctx, same, audit.Record{}); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("a destination within another's repository = %v, want %v", err, domain.ErrInvalidArgument)
		}
		all, err := s.ListBackupDestinations(ctx)
		if err != nil || len(all) != 3 || all[0].Name != "config" || all[2].Name != "offsite" {
			t.Errorf("ListBackupDestinations = %v, %v", all, err)
		}
		if all[2].Secret.Ciphertext == nil {
			t.Error("the sealed secret of an s3 destination was not kept")
		}
		plan, err := s.GetBackupPlan(ctx, "nightly")
		if err != nil || plan.Zone != backup.DefaultZone || plan.Concurrency != backup.DefaultConcurrency || !plan.Enabled {
			t.Errorf("GetBackupPlan = %+v, %v", plan, err)
		}
		bad := backup.Plan{Name: "lost", DataDestination: "nowhere"}
		if _, err := s.PutBackupPlan(ctx, bad, audit.Record{}); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("a plan naming no destination = %v, want %v", err, domain.ErrEntityNotFound)
		}
		wrong := backup.Plan{Name: "wrong", DataDestination: "config"}
		if _, err := s.PutBackupPlan(ctx, wrong, audit.Record{}); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("a plan whose data goes to a configuration destination = %v, want %v", err, domain.ErrInvalidArgument)
		}
		if err := s.DeleteBackupDestination(ctx, "data", audit.Record{}); !errors.Is(err, domain.ErrEntityInUse) {
			t.Errorf("deleting a destination a plan names = %v, want %v", err, domain.ErrEntityInUse)
		}
		if err := s.DeleteBackupPlan(ctx, "nightly", audit.Record{}); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteBackupDestination(ctx, "data", audit.Record{}); err != nil {
			t.Errorf("deleting a destination no plan names = %v", err)
		}
		if _, err := s.GetBackupDestination(ctx, "data"); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("a deleted destination is there: %v", err)
		}
		if err := s.DeleteBackupPlan(ctx, "nightly", audit.Record{}); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("deleting a plan twice = %v, want %v", err, domain.ErrEntityNotFound)
		}
	})

	t.Run("a change is audited in its own entry", func(t *testing.T) {
		t.Parallel()
		s, _ := opened(t)
		before, err := s.LatestAuditSequence(ctx)
		if err != nil {
			t.Fatal(err)
		}
		record := audit.Record{Time: contractTime, Actor: "user/alice", Action: "admin:PutBackupDestination", Resource: "arn:cactusfs:admin:::backup-destination/data", Outcome: audit.Succeeded}
		if _, err := s.PutBackupDestination(ctx, SampleDestination("data", "vault-a", backup.PurposeData, 1), record); err != nil {
			t.Fatal(err)
		}
		records, err := s.ListAudit(ctx, before, ports.MaxAuditPage)
		if err != nil || len(records) != 1 || records[0].Action != "admin:PutBackupDestination" {
			t.Errorf("the trail after a put = %+v, %v", records, err)
		}
		bad := SampleDestination("Bad Name", "vault-a", backup.PurposeData, 1)
		if _, err := s.PutBackupDestination(ctx, bad, record); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("a destination of a bad name = %v", err)
		}
		if after, err := s.LatestAuditSequence(ctx); err != nil || after != before+1 {
			t.Errorf("a refused change was audited: the trail went from %d to %d, %v", before, after, err)
		}
	})

	t.Run("one backup runs at a time; others queue and are promoted", func(t *testing.T) {
		t.Parallel()
		s, node := opened(t)
		backupScene(ctx, t, s)
		first, err := s.StartBackup(ctx, SampleRun(1, "nightly"), node, audit.Record{})
		if err != nil {
			t.Fatal(err)
		}
		if first.State != backup.RunRunning || first.Phase != backup.PhaseCatalogue || first.Holder != node || first.Epoch != 1 || first.Cut == 0 || first.CutTime.IsZero() {
			t.Fatalf("a first run = %+v: want it running, cut, and held by %s at epoch 1", first, node)
		}
		second, err := s.StartBackup(ctx, SampleRun(2, "nightly"), node, audit.Record{})
		if err != nil || second.State != backup.RunQueued || second.Cut != 0 {
			t.Fatalf("a second run = %+v, %v: want it queued", second, err)
		}
		if _, err := s.StartBackup(ctx, SampleRun(1, "nightly"), node, audit.Record{}); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("a run of an ID taken = %v", err)
		}
		done := sealRun(ctx, t, s, first, node, 10)
		if done.State != backup.RunSucceeded || done.Manifest != sampleHash(10) || done.ConfigManifest != sampleHash(11) {
			t.Errorf("a completed run = %+v", done)
		}
		promoted, err := s.GetBackup(ctx, second.ID)
		if err != nil {
			t.Fatal(err)
		}
		if promoted.State != backup.RunRunning || promoted.Holder != node || promoted.Cut <= first.Cut || promoted.Previous != sampleHash(10) {
			t.Errorf("the queued run after the first ended = %+v: want it running, held by %s, cut later, naming the first's manifest", promoted, node)
		}
		runs, err := s.ListBackups(ctx)
		if err != nil || len(runs) != 2 || runs[0].ID != first.ID {
			t.Errorf("ListBackups = %v, %v", runs, err)
		}
	})

	t.Run("a scheduled slot starts once", func(t *testing.T) {
		t.Parallel()
		s, node := opened(t)
		backupScene(ctx, t, s)
		slot := contractTime.Add(3 * time.Hour)
		r := SampleRun(1, "nightly")
		r.Trigger, r.Slot, r.Initiator = backup.TriggerSchedule, slot, "system"
		if _, err := s.StartBackup(ctx, r, node, audit.Record{}); err != nil {
			t.Fatal(err)
		}
		again := r
		again.ID = SampleBackupID(2)
		if _, err := s.StartBackup(ctx, again, node, audit.Record{}); !errors.Is(err, domain.ErrConflict) {
			t.Errorf("the same slot again = %v, want %v", err, domain.ErrConflict)
		}
	})

	t.Run("a change by a node that does not hold the run is refused", func(t *testing.T) {
		t.Parallel()
		s, node := opened(t)
		backupScene(ctx, t, s)
		r, err := s.StartBackup(ctx, SampleRun(1, "nightly"), node, audit.Record{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ClaimBackup(ctx, r.ID, "elsewhere", r.Epoch); !errors.Is(err, domain.ErrConflict) {
			t.Errorf("a claim of a live run by another node = %v, want %v", err, domain.ErrConflict)
		}
		if _, err := s.CheckpointBackup(ctx, r.ID, node, r.Epoch+1, backup.RunProgress{Phase: backup.PhaseData}); !errors.Is(err, domain.ErrConflict) {
			t.Errorf("a checkpoint of a stale epoch = %v, want %v", err, domain.ErrConflict)
		}
		back, err := s.ClaimBackup(ctx, r.ID, node, r.Epoch)
		if err != nil || back.Epoch != r.Epoch+1 || back.Cut != r.Cut {
			t.Errorf("a claim by the holder = %+v, %v: want the next epoch and the same cut", back, err)
		}
		if _, err := s.FailBackup(ctx, r.ID, node, back.Epoch, backup.ClassAuth, audit.Record{}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CheckpointBackup(ctx, r.ID, node, back.Epoch, backup.RunProgress{Phase: backup.PhaseData}); !errors.Is(err, domain.ErrConflict) {
			t.Errorf("a checkpoint of a failed run = %v, want %v", err, domain.ErrConflict)
		}
		if _, err := s.GetBackup(ctx, SampleBackupID(99)); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("GetBackup of no run = %v", err)
		}
	})

	t.Run("a cancel ends a queued run at once and a running one through its holder", func(t *testing.T) {
		t.Parallel()
		s, node := opened(t)
		backupScene(ctx, t, s)
		running, err := s.StartBackup(ctx, SampleRun(1, "nightly"), node, audit.Record{})
		if err != nil {
			t.Fatal(err)
		}
		queued, err := s.StartBackup(ctx, SampleRun(2, "nightly"), node, audit.Record{})
		if err != nil {
			t.Fatal(err)
		}
		if got, err := s.CancelBackup(ctx, queued.ID, "user/alice", audit.Record{}); err != nil || got.State != backup.RunCancelled {
			t.Errorf("a cancel of a queued run = %+v, %v", got, err)
		}
		asked, err := s.CancelBackup(ctx, running.ID, "user/alice", audit.Record{})
		if err != nil || asked.State != backup.RunRunning || !asked.CancelRequested {
			t.Errorf("a cancel of a live run = %+v, %v: want it asked to stop", asked, err)
		}
		ended, err := s.FailBackup(ctx, running.ID, node, running.Epoch, backup.ClassInternal, audit.Record{})
		if err != nil || ended.State != backup.RunCancelled || ended.Class != backup.ClassCancelled {
			t.Errorf("the holder ending a run asked to stop = %+v, %v", ended, err)
		}
	})

	t.Run("verifications are recorded and backups pruned by hand", func(t *testing.T) {
		t.Parallel()
		s, node := opened(t)
		backupScene(ctx, t, s)
		r, err := s.StartBackup(ctx, SampleRun(1, "nightly"), node, audit.Record{})
		if err != nil {
			t.Fatal(err)
		}
		done := sealRun(ctx, t, s, r, node, 10)
		verified, err := s.RecordBackupVerified(ctx, done.ID, backup.VerifyFull, "", audit.Record{})
		if err != nil || verified.VerifiedMode != backup.VerifyFull || verified.VerifiedAt.IsZero() || verified.VerifyClass != "" {
			t.Errorf("RecordBackupVerified = %+v, %v", verified, err)
		}
		if err := s.PruneBackups(ctx, "nightly", []string{done.ID}, false, audit.Record{}); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("pruning by a retention that keeps everything = %v, want %v", err, domain.ErrInvalidArgument)
		}
		if err := s.PruneBackups(ctx, "", []string{done.ID}, true, audit.Record{}); err != nil {
			t.Fatalf("deleting a backup by hand = %v", err)
		}
		if _, err := s.GetBackup(ctx, done.ID); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("a deleted backup is there: %v", err)
		}
	})

	t.Run("an open hold keeps the data the cut names", func(t *testing.T) {
		t.Parallel()
		s, node := opened(t)
		backupScene(ctx, t, s)
		if err := s.CreateBucket(ctx, bucket.Bucket{Name: "photos", CreatedAt: contractTime}); err != nil {
			t.Fatal(err)
		}
		gone := SampleVersion("photos", "a.jpg", 1)
		if _, err := s.PutVersion(ctx, gone); err != nil {
			t.Fatal(err)
		}
		r, err := s.StartBackup(ctx, SampleRun(1, "nightly"), node, audit.Record{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.DeleteObject(ctx, "photos", "a.jpg", ports.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.GetObject(ctx, "photos", "a.jpg"); !errors.Is(err, domain.ErrObjectNotFound) {
			t.Fatalf("the version deleted is there: %v", err)
		}
		if held, err := s.IsDataReferenced(ctx, gone.DataID); err != nil || !held {
			t.Errorf("while the hold is open, the data of a version removed after the cut is referenced: %v, %v", held, err)
		}
		sealRun(ctx, t, s, r, node, 10)
		if held, err := s.IsDataReferenced(ctx, gone.DataID); err != nil || held {
			t.Errorf("once the hold is closed, the data is referenced: %v, %v", held, err)
		}
	})

	t.Run("a faithful restore holds its bucket and writes versions as they were", func(t *testing.T) {
		t.Parallel()
		s, node := opened(t)
		backupScene(ctx, t, s)
		r, err := s.StartBackup(ctx, SampleRun(1, "nightly"), node, audit.Record{})
		if err != nil {
			t.Fatal(err)
		}
		done := sealRun(ctx, t, s, r, node, 10)
		for _, name := range []string{"restored", "full"} {
			if err := s.CreateBucket(ctx, bucket.Bucket{Name: name, CreatedAt: contractTime}); err != nil {
				t.Fatal(err)
			}
			if err := s.SetBucketVersioning(ctx, name, bucket.VersioningEnabled); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.PutVersion(ctx, SampleVersion("full", "a.jpg", 1)); err != nil {
			t.Fatal(err)
		}
		request := func(id int, target string) backup.Restore {
			return backup.Restore{ID: SampleBackupID(id), Backup: done.ID, Initiator: "user/alice", Request: backup.RestoreRequest{
				Kind: backup.RestoreData, Backup: done.ID, Mode: backup.ModeFaithful, ObjectLock: backup.LockKeep,
				Selections: []backup.Selection{{Bucket: "photos", Target: target}},
			}}
		}
		if _, err := s.StartRestore(ctx, request(5, "full"), audit.Record{}); !errors.Is(err, domain.ErrBucketNotEmpty) {
			t.Errorf("a faithful restore into a bucket that holds a version = %v, want %v", err, domain.ErrBucketNotEmpty)
		}
		started, err := s.StartRestore(ctx, request(6, "restored"), audit.Record{})
		if err != nil || started.State != backup.RestoreRunning {
			t.Fatalf("StartRestore = %+v, %v", started, err)
		}
		if id, held, err := s.BucketRestoring(ctx, "restored"); err != nil || !held || id != started.ID {
			t.Errorf("BucketRestoring = %q, %v, %v", id, held, err)
		}
		if _, err := s.PutVersion(ctx, SampleVersion("restored", "b.jpg", 2)); !errors.Is(err, domain.ErrInvalidBucketState) {
			t.Errorf("a put into a bucket being restored into = %v, want %v", err, domain.ErrInvalidBucketState)
		}
		if _, err := s.StartRestore(ctx, request(7, "restored"), audit.Record{}); !errors.Is(err, domain.ErrInvalidBucketState) {
			t.Errorf("a second restore into the bucket = %v, want %v", err, domain.ErrInvalidBucketState)
		}
		claimed, err := s.ClaimRestore(ctx, started.ID, node, started.Epoch)
		if err != nil {
			t.Fatal(err)
		}
		old := SampleVersion("restored", "a.jpg", 3)
		old.Versioned, old.Seq = true, 41
		newer := SampleVersion("restored", "a.jpg", 4)
		newer.Versioned, newer.Seq = true, 42
		for _, v := range []object.Version{newer, old} {
			if err := s.RestoreVersion(ctx, started.ID, node, claimed.Epoch, v); err != nil {
				t.Fatalf("RestoreVersion %d: %v", v.Seq, err)
			}
		}
		if err := s.RestoreVersion(ctx, started.ID, node, claimed.Epoch, newer); !errors.Is(err, domain.ErrConflict) {
			t.Errorf("a version restored twice = %v, want %v", err, domain.ErrConflict)
		}
		// No version is restored at a sequence the bucket's count could
		// not go on from (bucket.Usage.NextSeq), as no replica is.
		for _, seq := range []uint64{object.MaxReplicaSeq + 1, 1 << 63} {
			beyond := SampleVersion("restored", "z.jpg", 6)
			beyond.Versioned, beyond.Seq = true, seq
			if err := s.RestoreVersion(ctx, started.ID, node, claimed.Epoch, beyond); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("a version restored at the sequence %d = %v, want %v", seq, err, domain.ErrInvalidArgument)
			}
		}
		if err := s.RestoreVersion(ctx, started.ID, "elsewhere", claimed.Epoch, SampleVersion("restored", "c.jpg", 5)); !errors.Is(err, domain.ErrConflict) {
			t.Errorf("a version restored by a node that does not hold the restore = %v, want %v", err, domain.ErrConflict)
		}
		current, err := s.GetObject(ctx, "restored", "a.jpg")
		if err != nil || current.VersionID != newer.VersionID || !current.ModifiedAt.Equal(newer.ModifiedAt) || current.ETag != newer.ETag {
			t.Errorf("the current version after a restore in any order = %+v, %v: want the one of the greater sequence, as it was", current, err)
		}
		if got, err := s.GetVersion(ctx, "restored", "a.jpg", object.VersionRef{ID: old.VersionID}); err != nil || got.Seq != 41 {
			t.Errorf("the older version = %+v, %v", got, err)
		}
		ended, err := s.EndRestore(ctx, started.ID, node, claimed.Epoch, backup.RestoreDone, "", backup.RestoreStats{Versions: 2}, audit.Record{})
		if err != nil || ended.State != backup.RestoreDone {
			t.Fatalf("EndRestore = %+v, %v", ended, err)
		}
		if _, held, err := s.BucketRestoring(ctx, "restored"); err != nil || held {
			t.Errorf("after the restore ended the bucket is held: %v, %v", held, err)
		}
		if _, err := s.PutVersion(ctx, SampleVersion("restored", "b.jpg", 6)); err != nil {
			t.Errorf("a put after the restore ended = %v", err)
		}
		restores, err := s.ListRestores(ctx)
		if err != nil || len(restores) != 1 || restores[0].ID != started.ID {
			t.Errorf("ListRestores = %v, %v", restores, err)
		}
	})

	t.Run("a backup a restore reads is not deleted", func(t *testing.T) {
		t.Parallel()
		s, node := opened(t)
		backupScene(ctx, t, s)
		r, err := s.StartBackup(ctx, SampleRun(1, "nightly"), node, audit.Record{})
		if err != nil {
			t.Fatal(err)
		}
		done := sealRun(ctx, t, s, r, node, 10)
		if err := s.CreateBucket(ctx, bucket.Bucket{Name: "photos", CreatedAt: contractTime}); err != nil {
			t.Fatal(err)
		}
		restore := backup.Restore{ID: SampleBackupID(7), Backup: done.ID, Initiator: "user/alice", Request: backup.RestoreRequest{
			Kind: backup.RestoreData, Backup: done.ID, Mode: backup.ModeCurrent, Selections: []backup.Selection{{Bucket: "photos"}},
		}}
		if _, err := s.StartRestore(ctx, restore, audit.Record{}); err != nil {
			t.Fatal(err)
		}
		if err := s.PruneBackups(ctx, "", []string{done.ID}, true, audit.Record{}); !errors.Is(err, domain.ErrEntityInUse) {
			t.Errorf("deleting a backup a restore reads = %v, want %v", err, domain.ErrEntityInUse)
		}
		if got, err := s.CancelRestore(ctx, restore.ID, "user/alice", audit.Record{}); err != nil || got.State != backup.RestoreCancelled {
			t.Errorf("a cancel of a restore no one holds = %+v, %v", got, err)
		}
	})
}

// BelowLevel19Contract is the behaviour of a store whose cluster has a
// member that does not know entry schema 19: every change of a BackupStore
// is refused with a *ports.BelowLevelError of level 19, and nothing is
// changed; the reads answer as a deployment without backups.
func BelowLevel19Contract(t *testing.T, open func(t *testing.T) Schema19) {
	t.Helper()
	ctx := context.Background()
	s := open(t)
	if level := levelOf(t, s); level >= ports.Level19 {
		t.Fatalf("the store is at metadata level %d: this contract is of a level below %d", level, ports.Level19)
	}
	if stored, err := s.BackupsStored(ctx); err != nil || stored {
		t.Errorf("BackupsStored below level 19 = %v, %v", stored, err)
	}
	r := SampleRun(1, "nightly")
	changes := map[string]func() error{
		"PutBackupDestination": func() error {
			_, err := s.PutBackupDestination(ctx, SampleDestination("data", "vault-a", backup.PurposeData, 1), audit.Record{})
			return err
		},
		"DeleteBackupDestination": func() error { return s.DeleteBackupDestination(ctx, "data", audit.Record{}) },
		"PutBackupPlan": func() error {
			_, err := s.PutBackupPlan(ctx, backup.Plan{Name: "nightly", DataDestination: "data"}, audit.Record{})
			return err
		},
		"DeleteBackupPlan": func() error { return s.DeleteBackupPlan(ctx, "nightly", audit.Record{}) },
		"StartBackup": func() error {
			_, err := s.StartBackup(ctx, r, "n1", audit.Record{})
			return err
		},
		"ClaimBackup": func() error {
			_, err := s.ClaimBackup(ctx, r.ID, "n1", 0)
			return err
		},
		"CancelBackup": func() error {
			_, err := s.CancelBackup(ctx, r.ID, "user/alice", audit.Record{})
			return err
		},
		"PruneBackups": func() error { return s.PruneBackups(ctx, "", []string{r.ID}, true, audit.Record{}) },
		"StartRestore": func() error {
			_, err := s.StartRestore(ctx, backup.Restore{ID: SampleBackupID(2), Backup: r.ID, Initiator: "user/alice"}, audit.Record{})
			return err
		},
		"RestoreVersion": func() error {
			return s.RestoreVersion(ctx, SampleBackupID(2), "n1", 1, SampleVersion("photos", "a.jpg", 1))
		},
	}
	for what, change := range changes {
		var below *ports.BelowLevelError
		if err := change(); !errors.Is(err, domain.ErrUnavailable) || !errors.As(err, &below) || below.Needs != ports.Level19 {
			t.Errorf("%s below level 19 = %v, want a %v of level %d", what, err, domain.ErrUnavailable, ports.Level19)
		}
	}
	if all, err := s.ListBackupDestinations(ctx); err != nil || len(all) != 0 {
		t.Errorf("ListBackupDestinations below level 19 = %v, %v", all, err)
	}
	if all, err := s.ListBackupPlans(ctx); err != nil || len(all) != 0 {
		t.Errorf("ListBackupPlans below level 19 = %v, %v", all, err)
	}
	if all, err := s.ListBackups(ctx); err != nil || len(all) != 0 {
		t.Errorf("ListBackups below level 19 = %v, %v", all, err)
	}
	if all, err := s.ListRestores(ctx); err != nil || len(all) != 0 {
		t.Errorf("ListRestores below level 19 = %v, %v", all, err)
	}
	if _, err := s.GetBackupDestination(ctx, "data"); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("GetBackupDestination below level 19 = %v", err)
	}
}
