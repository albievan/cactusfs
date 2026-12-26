package raftmeta

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// Entry schema 19 (PLAN BQ.5-BQ.8; ADR-0058): backup destinations and
// plans, backup runs with their data hold and their cut, restores, and the
// versions a faithful restore writes as they were.

const schema19File = "schema19.golden.txt"

// schema19At is when the scene of the golden file begins.
var schema19At = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

// backupEntry is an entry of schema 19 proposed by m1.
func backupEntry(kind string, cmd backupCmd) entry {
	if cmd.Node == "" {
		cmd.Node = "m1"
	}
	return entry{Type: kind, Backup: &cmd}
}

// destEntry is a backupdest.put of a sample destination.
func destEntry(name, dir string, purpose backup.Purpose, repo byte) entry {
	r := destToRecord(porttest.SampleDestination(name, dir, purpose, repo))
	return backupEntry(cmdPutBackupDest, backupCmd{Destination: &r})
}

// connectEntry is a backupdest.put of a sample destination with another
// deployment slot than its sample's, as a connect with the recovery key
// writes it: the put takes the destination's sweep fence (backup.TakeOver).
func connectEntry(name, dir string, purpose backup.Purpose, repo byte) entry {
	d := porttest.SampleDestination(name, dir, purpose, repo)
	d.Slot = strings.Repeat("ce", 32)
	r := destToRecord(d)
	return backupEntry(cmdPutBackupDest, backupCmd{Destination: &r})
}

// planEntry is a backupplan.put of the plan "nightly".
func planEntry() entry {
	r := planToRecord(backup.Plan{Name: "nightly", DataDestination: "data", ConfigDestination: "config", Schedule: "0 3 * * *", Enabled: true}.Normalized())
	return backupEntry(cmdPutBackupPlan, backupCmd{Plan: &r})
}

// unsortedPlanEntry is a backupplan.put of the plan "nightly" again, naming
// its buckets out of order as a proposer that does not normalise would: the
// apply sorts them (backup.Plan.Normalized), and the golden file freezes
// that it does.
func unsortedPlanEntry() entry {
	r := planToRecord(backup.Plan{Name: "nightly", DataDestination: "data", ConfigDestination: "config", Schedule: "0 3 * * *", Enabled: true}.Normalized())
	r.Buckets = []string{"photos", "archive"}
	return backupEntry(cmdPutBackupPlan, backupCmd{Plan: &r})
}

// caDestinationEntry is a backupdest.put of an s3 destination that names
// the certificates its endpoint is verified against (ca_pem).
func caDestinationEntry() entry {
	d := porttest.SampleS3Destination("offsite", "site-a", backup.PurposeData)
	d.CAPEM = []byte(porttest.SampleCAPEM)
	r := destToRecord(d)
	return backupEntry(cmdPutBackupDest, backupCmd{Destination: &r})
}

// importedEntry is a backup.imported of one part of backup n of another
// deployment: its data at "data", or its configuration at "config".
func importedEntry(n int, purpose backup.Purpose) entry {
	r := backup.Run{
		ID: porttest.SampleBackupID(n), Plan: "elsewhere", Trigger: backup.TriggerImport, Initiator: "user/alice", Cut: 4242,
		CutTime: schema19At.Add(-24 * time.Hour), EndedAt: schema19At.Add(-23 * time.Hour), Stats: backup.RunStats{Buckets: 1, Versions: 2, BytesReused: 2048},
	}
	if purpose == backup.PurposeData {
		r.DataDestination, r.DataRepo, r.Manifest, r.Previous = "data", porttest.SampleRepoID(1), strings.Repeat("d3", 32), strings.Repeat("d2", 32)
	} else {
		r.ConfigDestination, r.ConfigRepo, r.ConfigManifest = "config", porttest.SampleRepoID(2), strings.Repeat("c3", 32)
		r.Stats = backup.RunStats{ConfigDocuments: 5}
	}
	rec := runToRecord(r)
	return backupEntry(cmdImportedBackup, backupCmd{Run: &rec})
}

// startEntry is a backup.start of the sample run n.
func startEntry(n int) entry {
	r := runToRecord(porttest.SampleRun(n, "nightly"))
	return backupEntry(cmdStartBackup, backupCmd{Run: &r})
}

// faithfulEntry is a restore.start of a faithful restore of "photos" in the
// backup run 1 into target.
func faithfulEntry(n int, target string) entry {
	id := porttest.SampleBackupID(1)
	r := restoreToRecord(backup.Restore{ID: porttest.SampleBackupID(n), Backup: id, Initiator: "user/alice", Request: backup.RestoreRequest{
		Kind: backup.RestoreData, Backup: id, Mode: backup.ModeFaithful, ObjectLock: backup.LockKeep,
		Selections: []backup.Selection{{Bucket: "photos", Target: target}},
	}})
	return backupEntry(cmdStartRestore, backupCmd{Restore: &r})
}

// fencedPut is a put of a new version of "photos" under the claim of a
// restore, held by m1 at its first epoch.
func fencedPut(restore string) *versionRecord {
	v := porttest.SampleVersion("photos", "b.jpg", 9)
	v.Fence = &object.Fence{Restore: restore, Node: "m1", Epoch: 1}
	return versionToRecord(v)
}

// restoredVersion is the version of key in "restored" a faithful restore
// writes, at the sequence seq it had.
func restoredVersion(key string, fill byte, seq uint64) object.Version {
	v := porttest.SampleVersion("restored", key, fill)
	v.Versioned, v.Seq = true, seq
	return v
}

// schema19Scene is a state of schema 18 with the bucket "photos", which
// keeps versions and holds a version, and the empty bucket "restored",
// which keeps versions.
func schema19Scene(t *testing.T) *machine {
	t.Helper()
	m := newMachine11(t)
	m.at = schema19At
	for _, e := range []entry{
		{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "photos", CreatedAt: m.at, CreatedBy: "root"}},
		{Type: cmdSetVersioning, SetVersioning: &versioningCmd{Bucket: "photos", Status: string(bucket.VersioningEnabled)}},
		{Type: cmdPutObject, PutObject: versionToRecord(porttest.SampleVersion("photos", "a.jpg", 1))},
		{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "restored", CreatedAt: m.at, CreatedBy: "root"}},
		{Type: cmdSetVersioning, SetVersioning: &versioningCmd{Bucket: "restored", Status: string(bucket.VersioningEnabled)}},
	} {
		if r := m.atLevel(entrySchema18, e); r.err != nil {
			t.Fatalf("%s: %v", e.Type, r.err)
		}
	}
	return m
}

// schema19Step is an entry of the golden file.
type schema19Step struct {
	name string
	e    entry
}

// schema19Steps are the entries of the golden file in their order: every
// command of schema 19, in the life of two runs and two restores.
func schema19Steps() []schema19Step {
	run1, run2 := porttest.SampleBackupID(1), porttest.SampleBackupID(2)
	restore1, restore2 := porttest.SampleBackupID(11), porttest.SampleBackupID(12)
	cursor := backupCursorRecord{Bucket: "photos", Key: "a.jpg"}
	counts := runStatsRecord{Buckets: 1, Versions: 1, BytesRead: 1016, BytesUploaded: 1016, ChunksUploaded: 1, PagesUploaded: 1}
	restored := restoreStatsRecord{Versions: 1, Bytes: 1000}
	current := restoreToRecord(backup.Restore{ID: restore2, Backup: run1, Initiator: "user/alice", InitiatorKey: "AKIAALICE0000000001", Request: backup.RestoreRequest{
		Kind: backup.RestoreData, Backup: run1, Mode: backup.ModeCurrent, Selections: []backup.Selection{{Bucket: "photos"}},
	}})
	return []schema19Step{
		{"backupdest.put of a data destination", destEntry("data", "vault-a", backup.PurposeData, 1)},
		{"backupdest.put of a configuration destination", destEntry("config", "vault-b", backup.PurposeConfig, 2)},
		{"backupplan.put", planEntry()},
		{"backupplan.put with its buckets out of order", unsortedPlanEntry()},
		{"backupdest.put of an s3 destination with its certificates", caDestinationEntry()},
		{"backup.start of a run that runs", startEntry(1)},
		{"backup.claim by its holder", backupEntry(cmdClaimBackup, backupCmd{ID: run1, Epoch: 1})},
		{"backup.progress into the data phase", backupEntry(cmdProgressBackup, backupCmd{ID: run1, Epoch: 2, Progress: &runProgressRecord{Phase: string(backup.PhaseData), Cursor: cursor, Stats: counts}})},
		{"backup.progress to the seal", backupEntry(cmdProgressBackup, backupCmd{ID: run1, Epoch: 2, Progress: &runProgressRecord{Phase: string(backup.PhaseSeal), Cursor: cursor, Stats: counts}})},
		{"backup.complete", backupEntry(cmdCompleteBackup, backupCmd{ID: run1, Epoch: 2, Manifest: strings.Repeat("a1", 32), ConfigManifest: strings.Repeat("c1", 32), Stats: &counts})},
		{"backup.verified", backupEntry(cmdVerifiedBackup, backupCmd{ID: run1, Mode: string(backup.VerifyQuick)})},
		{"backup.start of a second run", startEntry(2)},
		{"backup.cancel of a live run", backupEntry(cmdCancelBackup, backupCmd{ID: run2, By: "user/alice"})},
		{"backup.fail of a run asked to stop", backupEntry(cmdFailBackup, backupCmd{ID: run2, Epoch: 1, Class: string(backup.ClassInternal)})},
		{"backupdest.sweep", backupEntry(cmdSweepBackupDest, backupCmd{Name: "data"})},
		{"backupdest.unsweep", backupEntry(cmdUnsweepBackupDest, backupCmd{Name: "data", Epoch: 1})},
		{"backupdest.put of a connect (another slot)", connectEntry("config", "vault-b", backup.PurposeConfig, 2)},
		{"backup.imported of a data part", importedEntry(3, backup.PurposeData)},
		{"backup.imported of its configuration part", importedEntry(3, backup.PurposeConfig)},
		{"restore.start of a faithful restore", faithfulEntry(11, "restored")},
		{"restore.claim", backupEntry(cmdClaimRestore, backupCmd{ID: restore1})},
		{"version.restore", backupEntry(cmdRestoreVersion, backupCmd{ID: restore1, Epoch: 1, Version: versionToRecord(restoredVersion("a.jpg", 1, 7))})},
		{"restore.progress", backupEntry(cmdProgressRestore, backupCmd{ID: restore1, Epoch: 1, Cursor: &cursor, RestoreStats: &restored})},
		{"restore.end", backupEntry(cmdEndRestore, backupCmd{ID: restore1, Epoch: 1, State: string(backup.RestoreDone), RestoreStats: &restored})},
		{"restore.start of a restore of the current versions", backupEntry(cmdStartRestore, backupCmd{Restore: &current})},
		{"restore.claim of the restore of the current versions", backupEntry(cmdClaimRestore, backupCmd{ID: restore2})},
		{"object.put under the claim of a restore", entry{Type: cmdPutObject, PutObject: fencedPut(restore2)}},
		{"restore.cancel", backupEntry(cmdCancelRestore, backupCmd{ID: restore2, By: "user/alice"})},
		{"restore.end of the restore asked to stop", backupEntry(cmdEndRestore, backupCmd{ID: restore2, Epoch: 1, State: string(backup.RestoreDone), RestoreStats: &restoreStatsRecord{Versions: 1, Denied: 1}})},
		{"backup.pruned by hand", backupEntry(cmdPrunedBackup, backupCmd{IDs: []string{run1}, Manual: true})},
		{"backup.tombstones_cleared at the data destination", backupEntry(cmdClearedTombstones, backupCmd{Name: "data", IDs: []string{run1}})},
		{"backupplan.delete", backupEntry(cmdDeleteBackupPlan, backupCmd{Name: "nightly"})},
		{"backupdest.delete", backupEntry(cmdDeleteBackupDest, backupCmd{Name: "data"})},
	}
}

// schema19Buckets are the buckets of the state schema 19 added.
func schema19Buckets() [][]byte {
	return [][]byte{
		backupDestBucket(), backupPlansBucket(), backupRunsBucket(), backupHoldsBucket(), backupHeldBucket(),
		restoresBucket(), restoringBucketsBucket(), backupTombstonesBucket(),
	}
}

// schema19Lines is what the golden file holds: each entry as it is written,
// what each answered, then the buckets of schema 19 and the versions of
// "restored" as they are stored.
func schema19Lines(t *testing.T) string {
	t.Helper()
	var entries, answers strings.Builder
	m := schema19Scene(t)
	for _, step := range schema19Steps() {
		m.at = m.at.Add(time.Second)
		step.e.At = m.at
		data, err := encodeEntry(step.e, entrySchema19)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&entries, "entry\t%s\t%s\n", step.name, data[1:])
		m.index++
		r := result(t, m.f.Apply(&raft.Log{Index: m.index, Type: raft.LogCommand, Data: data}))
		if r.fatal || r.err != nil {
			t.Fatalf("%s: %v", step.name, r.err)
		}
		answer, err := encodeResult(r)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&answers, "answer\t%s\t%s\n", step.name, answer)
	}
	var b strings.Builder
	b.WriteString(entries.String())
	b.WriteString(answers.String())
	state := rawState(t, m.f, append(schema19Buckets(), objectsBucket(), versionsBucket())...)
	for _, key := range slices.Sorted(maps.Keys(state)) {
		fmt.Fprintf(&b, "record\t%s\t%s\n", key, state[key])
	}
	return b.String()
}

// TestTheEntriesOfSchema19ArePinned: the bytes of every entry schema 19
// added, of what each answered and of the records stored are those of the
// golden file; each entry needs schema 19 and is written as 19 at every
// level; the release of schema 18 cannot read one, and a command of
// backups in an entry that claims an older schema stops this binary.
func TestTheEntriesOfSchema19ArePinned(t *testing.T) {
	t.Parallel()
	raw, err := fs.ReadFile(os.DirFS("testdata"), schema19File)
	if err != nil {
		t.Fatal(err)
	}
	if got := schema19Lines(t); got != string(raw) {
		t.Errorf("the entries of schema 19 are written as\n%s\nthe golden file says\n%s", got, raw)
	}
	for _, step := range schema19Steps() {
		e := step.e
		if got := versionOf(e); got != entrySchema19 {
			t.Errorf("versionOf(%s) = %d, want %d", step.name, got, entrySchema19)
		}
		for _, level := range []byte{entrySchema17, entrySchema18, entrySchema19} {
			if _, schema := written(e, level); schema != entrySchema19 {
				t.Errorf("%s is written as schema %d at level %d", step.name, schema, level)
			}
		}
		data, err := encodeEntry(e, entrySchema19)
		if err != nil {
			t.Fatal(err)
		}
		back, err := decodeEntry(data, entrySchema19)
		if err != nil || !reflect.DeepEqual(back, e) {
			t.Errorf("%s decodes as %+v, %v", step.name, back, err)
		}
		if _, err := decodeEntry(data, entrySchema18); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("the release of schema 18 reads %s: %v", step.name, err)
		}
		for _, claimed := range []byte{entrySchema5, entrySchema11, entrySchema18} {
			old, err := encodeEntry(e, claimed)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := decodeEntry(old, entrySchema19); !errors.Is(err, domain.ErrUnsupportedFormat) {
				t.Errorf("this binary reads %s in an entry that claims schema %d: %v", step.name, claimed, err)
			}
		}
	}
	// A command without what it needs stops this binary: no node, or no
	// payload.
	for name, e := range map[string]entry{
		"a start of no node":       {Type: cmdStartBackup, Backup: &backupCmd{Run: startEntry(1).Backup.Run}},
		"a start of no run":        backupEntry(cmdStartBackup, backupCmd{}),
		"a restore of no version":  backupEntry(cmdRestoreVersion, backupCmd{ID: porttest.SampleBackupID(1)}),
		"a prune of no backup":     backupEntry(cmdPrunedBackup, backupCmd{Manual: true}),
		"a command of no payload":  {Type: cmdPutBackupDest},
		"a put with a run payload": backupEntry(cmdPutObject, backupCmd{}),
	} {
		data, err := encodeEntry(e, entrySchema19)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := decodeEntry(data, entrySchema19); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("this binary reads %s: %v", name, err)
		}
	}
	// A put is written in the cluster's schema: the first of them at level
	// 19 makes the state schema 19.
	put := entry{Type: cmdPutObject, PutObject: versionToRecord(porttest.SampleVersion("photos", "a.jpg", 1))}
	for level, want := range map[byte]byte{entrySchema17: entrySchema17, entrySchema18: entrySchema18, entrySchema19: entrySchema19} {
		if _, schema := written(put, level); schema != want {
			t.Errorf("a put is written as schema %d at level %d, want %d", schema, level, want)
		}
	}
}

// TestTheGoldenFilesOfSchema18AndBeforeAreUnchanged: the entries of schemas
// 7 to 18 are written, answered and stored as they were.
func TestTheGoldenFilesOfSchema18AndBeforeAreUnchanged(t *testing.T) {
	t.Parallel()
	for file, lines := range map[string]func(*testing.T) string{
		schema7File: schema7Lines, schema8File: schema8Lines, schema10File: schema10Lines, schema11File: schema11Lines,
		schema12File: schema12Lines, schema13File: schema13Lines, schema14File: schema14Lines, schema15File: schema15Lines,
		schema16File: schema16Lines, schema17File: schema17Lines, schema18File: schema18Lines,
	} {
		raw, err := fs.ReadFile(os.DirFS("testdata"), file)
		if err != nil {
			t.Fatal(err)
		}
		if got := lines(t); got != string(raw) {
			t.Errorf("testdata/%s is written as\n%s", file, got)
		}
	}
}

// schema19Frozen is the SHA-256 of testdata/schema19.golden.txt as it stood
// when schema 19 was announced (PLAN BQ.5), re-pinned once before any
// release wrote schema 19 (2026-12-25, review of PLAN BQ.16-BQ.19; ADR-0058
// "Re-pin of the golden file"): the fence of a sweep, the fence of a put
// under a restore's claim, the API key of a restore's initiator, the keys a
// restore was denied and a plan's last slot. It was
// d1503883f72aa7ab910ae996d5df3c4a08fd478a4898f733a04478d452d327fe. It was
// re-pinned a second time, still before any release wrote schema 19
// (2026-12-25, review of PLAN BQ.21): the tombstones a backup.pruned
// leaves and the command backup.tombstones_cleared. It was
// 5a8bdf8829b246d79f8a5169d3caa5af2559e05f060a65f9b9f87057af3c27e2. It was
// re-pinned a third time, still before any release wrote schema 19
// (2026-12-25, second review of PLAN BQ.21): the slot a destination's
// deployment wrote into its repository (one writer per repository). It was
// edb637a6066aa01c9f4f7b45c09aac05ff1f5b14d52682a7cd7cd7a422e1a00a. It was
// re-pinned a fourth time, still before any release wrote schema 19
// (2026-12-25, PLAN BQ.21a): a backupdest.put of a connect (another slot)
// and the fence it takes. It was
// 33c8605a33f2d5a98327bacc44820e6df3707dd709d52007fe8784917beb69c1. It was
// re-pinned a fifth time, still before any release wrote schema 19
// (2026-12-26, PLAN BQ.28b): the command backup.imported (both parts of a
// backup another deployment made), a destination's ca_pem, and a
// backupplan.put whose buckets are out of order, which the apply sorts. It
// was e353cd5e2c297197e112cec75dace74387ede396576c848b270160939b91e4b8.
const schema19Frozen = "99089865d6cf32415542b38eb2cfd3219f21c5514bbf3b0d5984e122e46a520c"

// TestTheGoldenFileOfSchema19IsFrozen: the file that pins the entries, the
// answers and the stored records of schema 19 is the bytes it was when
// schema 19 was announced. A change is a change of what two releases write:
// it needs a schema 20, with its ADR, its migration and its upgrade test -
// not a new sum here.
func TestTheGoldenFileOfSchema19IsFrozen(t *testing.T) {
	t.Parallel()
	content, err := fs.ReadFile(os.DirFS("testdata"), schema19File)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(content); hex.EncodeToString(sum[:]) != schema19Frozen {
		t.Errorf("testdata/%s was changed (SHA-256 %x): the bytes of schema 19 are frozen since it was announced, and a change of them needs a schema 20", schema19File, sum)
	}
}

// TestAStateOfSchema19IsOpenedOnlyByABinaryOfSchema19: the release of
// schema 18 refuses to open a state an entry of 19 was applied to.
func TestAStateOfSchema19IsOpenedOnlyByABinaryOfSchema19(t *testing.T) {
	t.Parallel()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	f, err := openFSMOf(root, entrySchema19)
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{t: t, f: f, at: schema19At}
	if r := m.as(entrySchema19, destEntry("data", "vault-a", backup.PurposeData, 1)); r.err != nil {
		t.Fatal(r.err)
	}
	if schema := stateSchemaOf(t, f); schema != stateSchema19 {
		t.Fatalf("the state after an entry of 19 is of schema %d", schema)
	}
	if err := f.close(); err != nil {
		t.Fatal(err)
	}
	if f, err := openFSMOf(root, entrySchema18); !errors.Is(err, domain.ErrUnsupportedFormat) {
		if f != nil {
			_ = f.close()
		}
		t.Fatalf("the release of schema 18 opens a state of schema 19: %v", err)
	}
	if f, err = openFSM(root); err != nil {
		t.Fatalf("this binary does not open its own state: %v", err)
	}
	_ = f.close()
}

// TestAnEntryOfSchema19StopsTheReleaseOf18: the release of schema 18, given
// an entry of 19 in its log, stops its state machine and changes nothing.
func TestAnEntryOfSchema19StopsTheReleaseOf18(t *testing.T) {
	t.Parallel()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	f, err := openFSMOf(root, entrySchema18)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.close() }()
	m := &machine{t: t, f: f, at: schema19At}
	before := settled(t, f)
	if r := m.raw(entrySchema19, destEntry("data", "vault-a", backup.PurposeData, 1)); !r.fatal || !errors.Is(r.err, domain.ErrUnsupportedFormat) {
		t.Fatalf("the release of 18 applied an entry of 19: %+v", r)
	}
	if after := settled(t, f); !maps.Equal(before, after) {
		t.Error("an entry the release of 18 stopped at changed its state")
	}
}

// schema19Ran is a machine of schema19Scene with the destinations, the plan
// and the run 1 started, held by m1.
func schema19Ran(t *testing.T) *machine {
	t.Helper()
	m := schema19Scene(t)
	for _, e := range []entry{destEntry("data", "vault-a", backup.PurposeData, 1), destEntry("config", "vault-b", backup.PurposeConfig, 2), planEntry(), startEntry(1)} {
		if r := m.as(entrySchema19, e); r.err != nil {
			t.Fatalf("%s: %v", e.Type, r.err)
		}
	}
	return m
}

// TestARunsHoldKeepsWhatItsCutNames: while a run holds data, data whose
// last version went after the cut is kept - referenced for the collector -
// on every member alike; once the run ends, it is let go. Data that was
// never named by a version at the cut is not held either when a hold is
// closed.
func TestARunsHoldKeepsWhatItsCutNames(t *testing.T) {
	t.Parallel()
	m := schema19Ran(t)
	v := porttest.SampleVersion("photos", "a.jpg", 1)
	id := v.DataID
	held := func() bool {
		var out bool
		if err := m.f.view(func(tx *bbolt.Tx) error {
			out = heldForBackup(tx, id)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if held() {
		t.Fatal("data still referenced by a version is held")
	}
	ref := object.VersionRef{ID: v.VersionID}
	if r := m.as(entrySchema19, entry{Type: cmdDeleteVersion, DeleteVersion: &deleteVersionCmd{Bucket: "photos", Key: "a.jpg", VersionRef: ref.String(), At: schema19At}}); r.err != nil {
		t.Fatal(r.err)
	}
	if !held() {
		t.Fatal("data whose last version went while a hold is open is not held")
	}
	run := porttest.SampleBackupID(1)
	for _, e := range []entry{
		backupEntry(cmdProgressBackup, backupCmd{ID: run, Epoch: 1, Progress: &runProgressRecord{Phase: string(backup.PhaseSeal)}}),
		backupEntry(cmdCompleteBackup, backupCmd{ID: run, Epoch: 1, Manifest: strings.Repeat("a1", 32), ConfigManifest: strings.Repeat("c1", 32)}),
	} {
		if r := m.as(entrySchema19, e); r.err != nil {
			t.Fatalf("%s: %v", e.Type, r.err)
		}
	}
	if held() {
		t.Error("the hold of a run that ended still keeps data")
	}
}

// TestABucketBeingRestoredIntoRefusesEveryChange: while a faithful restore
// holds its target, every entry that changes the bucket or what it holds is
// refused, whatever node proposed it, and changes nothing; a read and an
// abort are not; once the restore ends, they are made again.
func TestABucketBeingRestoredIntoRefusesEveryChange(t *testing.T) {
	t.Parallel()
	m := schema19Ran(t)
	run := porttest.SampleBackupID(1)
	for _, e := range []entry{
		backupEntry(cmdProgressBackup, backupCmd{ID: run, Epoch: 1, Progress: &runProgressRecord{Phase: string(backup.PhaseSeal)}}),
		backupEntry(cmdCompleteBackup, backupCmd{ID: run, Epoch: 1, Manifest: strings.Repeat("a1", 32), ConfigManifest: strings.Repeat("c1", 32)}),
		faithfulEntry(11, "restored"),
	} {
		if r := m.as(entrySchema19, e); r.err != nil {
			t.Fatalf("%s: %v", e.Type, r.err)
		}
	}
	// Every kind of entry bucketOf names, each into the bucket restored
	// into (PLAN BQ review, MINOR 4).
	const into = "restored"
	changes := map[string]entry{
		"a put":                {Type: cmdPutObject, PutObject: versionToRecord(porttest.SampleVersion(into, "b.jpg", 2))},
		"an object delete":     {Type: cmdDeleteObject, DeleteObject: &deleteObjectCmd{Bucket: into}},
		"a delete":             {Type: cmdDeleteVersion, DeleteVersion: &deleteVersionCmd{Bucket: into, Key: "b.jpg", MarkerID: porttest.SampleBackupID(77), At: schema19At}},
		"a versioning":         {Type: cmdSetVersioning, SetVersioning: &versioningCmd{Bucket: into, Status: string(bucket.VersioningSuspended)}},
		"a bucket deleted":     {Type: cmdDeleteBucket, DeleteBucket: &deleteBucketCmd{Name: into}},
		"a bucket lock":        {Type: cmdSetBucketLock, SetBucketLock: &bucketLockCmd{Bucket: into}},
		"a retention":          {Type: cmdSetRetention, SetRetention: &retentionCmd{Bucket: into}},
		"a legal hold":         {Type: cmdSetLegalHold, SetLegalHold: &legalHoldCmd{Bucket: into}},
		"an upload begun":      {Type: cmdCreateUpload, CreateUpload: &uploadRecord{Bucket: into}},
		"a part":               {Type: cmdPutPart, PutPart: &putPartCmd{Bucket: into}},
		"an upload completed":  {Type: cmdCompleteUpload, CompleteUpload: &completeUploadCmd{Bucket: into}},
		"a configuration":      configEntry(into, bucket.ConfigCORS, []byte(`{"rules":[]}`)),
		"tags":                 {Type: cmdSetTags, SetTags: &tagsCmd{Bucket: into}},
		"a sub-bucket":         {Type: cmdPutSubBucket, PutSubBucket: &subBucketCmd{Bucket: into}},
		"a sub-bucket removed": {Type: cmdDeleteSubBucket, DeleteSubBucket: &subBucketRefCmd{Bucket: into}},
		"a quota":              {Type: cmdSetBucketQuota, SetBucketQuota: &bucketQuotaCmd{Bucket: into}},
		"a replica mode":       {Type: cmdSetBucketReplica, SetBucketReplica: &bucketReplicaCmd{Bucket: into}},
		"a resync":             {Type: cmdPutResync, PutResync: &resyncCmd{Bucket: into}},
	}
	for what, e := range changes {
		if name, ok := bucketOf(e); !ok || name != into {
			t.Fatalf("%s: bucketOf = %q, %v", what, name, ok)
		}
		for _, schema := range []byte{entrySchema18, entrySchema19} {
			m.refused(what+" while restoring", schema, e, domain.ErrInvalidBucketState)
		}
	}
	if r := m.as(entrySchema19, entry{Type: cmdPutObject, PutObject: versionToRecord(porttest.SampleVersion("photos", "c.jpg", 3))}); r.err != nil {
		t.Errorf("a put into another bucket while restoring = %v", r.err)
	}
	restore := porttest.SampleBackupID(11)
	for _, e := range []entry{
		backupEntry(cmdClaimRestore, backupCmd{ID: restore}),
		backupEntry(cmdEndRestore, backupCmd{ID: restore, Epoch: 1, State: string(backup.RestoreDone), RestoreStats: &restoreStatsRecord{}}),
	} {
		if r := m.as(entrySchema19, e); r.err != nil {
			t.Fatalf("%s: %v", e.Type, r.err)
		}
	}
	if r := m.as(entrySchema19, changes["a put"]); r.err != nil {
		t.Errorf("a put once the restore ended = %v", r.err)
	}
}

// TestAFaithfulRestoreInAnyOrderLeavesTheSameState: the versions of a key,
// restored in any order, leave the same state byte for byte - the current
// version the one of the greatest sequence - as in order.
func TestAFaithfulRestoreInAnyOrderLeavesTheSameState(t *testing.T) {
	t.Parallel()
	versions := []object.Version{restoredVersion("a.jpg", 3, 41), restoredVersion("a.jpg", 4, 42), restoredVersion("a.jpg", 5, 50), restoredVersion("b.jpg", 6, 43)}
	run := porttest.SampleBackupID(1)
	restore := porttest.SampleBackupID(11)
	state := func(order []int) map[string]string {
		m := schema19Ran(t)
		for _, e := range []entry{
			backupEntry(cmdProgressBackup, backupCmd{ID: run, Epoch: 1, Progress: &runProgressRecord{Phase: string(backup.PhaseSeal)}}),
			backupEntry(cmdCompleteBackup, backupCmd{ID: run, Epoch: 1, Manifest: strings.Repeat("a1", 32), ConfigManifest: strings.Repeat("c1", 32)}),
			faithfulEntry(11, "restored"),
			backupEntry(cmdClaimRestore, backupCmd{ID: restore}),
		} {
			if r := m.as(entrySchema19, e); r.err != nil {
				t.Fatalf("%s: %v", e.Type, r.err)
			}
		}
		for _, i := range order {
			if r := m.as(entrySchema19, backupEntry(cmdRestoreVersion, backupCmd{ID: restore, Epoch: 1, Version: versionToRecord(versions[i])})); r.err != nil {
				t.Fatalf("version %d: %v", versions[i].Seq, r.err)
			}
		}
		return rawState(t, m.f, objectsBucket(), versionsBucket(), dataBucket(), bucketUsageBucket())
	}
	want := state([]int{0, 1, 2, 3})
	for _, order := range [][]int{{3, 2, 1, 0}, {1, 3, 0, 2}, {2, 0, 3, 1}} {
		if got := state(order); !maps.Equal(got, want) {
			t.Errorf("the restore in the order %v leaves another state", order)
		}
	}
}

// TestTheCopyOfACutIsTheStateAtTheCut: the holder of a run keeps a copy of
// the state at the run's cut, which the entries applied after it do not
// change - the parts of a version removed since included; a node that does
// not hold the run keeps none; the copy stays through the data phase, and
// is gone once the run is sealing.
func TestTheCopyOfACutIsTheStateAtTheCut(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openStore(t, t.TempDir())
	if err := s.CreateBucket(ctx, bucket.Bucket{Name: "photos", CreatedAt: schema19At}); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if _, err := s.PutVersion(ctx, porttest.SampleVersion("photos", fmt.Sprintf("%d.jpg", i), byte(i+1))); err != nil {
			t.Fatal(err)
		}
	}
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
	u := porttest.SampleUpload("photos", "video.mp4", 7)
	if err := s.CreateUpload(ctx, u); err != nil {
		t.Fatal(err)
	}
	part := porttest.SamplePart(u, 1, 10, 1)
	if _, err := s.PutPart(ctx, u.Bucket, u.Key, u.ID, part); err != nil {
		t.Fatal(err)
	}
	completed, err := s.CompleteUpload(ctx, porttest.CompletionOf(u, 8, part))
	if err != nil {
		t.Fatal(err)
	}
	video := completed.Stored
	if err := s.PutUser(ctx, iam.User{Name: "alice", CreatedAt: schema19At}, true, audit.Record{Actor: "root", Action: "admin:CreateUser", Outcome: audit.Succeeded, Time: schema19At}); err != nil {
		t.Fatal(err)
	}
	r, err := s.StartBackup(ctx, porttest.SampleRun(1, "nightly"), "", audit.Record{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteUser(ctx, "alice", audit.Record{Actor: "root", Action: "admin:DeleteUser", Outcome: audit.Succeeded, Time: schema19At}); err != nil {
		t.Fatal(err)
	}
	// What comes after the cut is not in it.
	ref := video.Ref()
	if _, err := s.DeleteObject(ctx, "photos", "video.mp4", ports.DeleteOptions{Version: &ref, At: schema19At}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutVersion(ctx, porttest.SampleVersion("photos", "late.jpg", 9)); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateBucket(ctx, bucket.Bucket{Name: "later", CreatedAt: schema19At}); err != nil {
		t.Fatal(err)
	}
	cut, err := s.OpenBackupCut(ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cut.Close() }()
	if cut.Index() != r.Cut || !cut.Time().Equal(r.CutTime) {
		t.Errorf("the copy is of index %d at %v, the run's cut is %d at %v", cut.Index(), cut.Time(), r.Cut, r.CutTime)
	}
	buckets, err := cut.Buckets(ctx)
	if err != nil || len(buckets) != 1 || buckets[0].Name != "photos" {
		t.Errorf("the buckets at the cut = %v, %v", buckets, err)
	}
	var keys []string
	after := backup.Cursor{}
	for {
		page, more, err := cut.Versions(ctx, "photos", after, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range page {
			keys = append(keys, v.Key)
			after = backup.Cursor{Bucket: "photos", Key: v.Key, VersionID: v.VersionID.String()}
		}
		if !more {
			break
		}
	}
	conf, err := cut.Config(ctx)
	if err != nil || len(conf.Users) != 1 || conf.Users[0].Name != "alice" {
		t.Errorf("the users at the cut of one removed since = %+v, %v", conf.Users, err)
	}
	if latest, _ := s.LatestAuditSequence(ctx); conf.AuditSequence == 0 || conf.AuditSequence >= latest || conf.AuditHash == "" {
		t.Errorf("the audit head at the cut = %d %q, the store's is %d", conf.AuditSequence, conf.AuditHash, latest)
	}
	if parts, err := cut.Parts(ctx, "photos", video.DataID, 0, 10); err != nil || len(parts) != 1 || parts[0].DataID != part.DataID {
		t.Errorf("the parts at the cut of a version removed since = %+v, %v", parts, err)
	}
	if parts, err := s.ObjectParts(ctx, "photos", video.DataID, 0, 10); err != nil || len(parts) != 0 {
		t.Errorf("the parts of a removed version in the store = %+v, %v", parts, err)
	}
	if !slices.Equal(keys, []string{"0.jpg", "1.jpg", "2.jpg", "video.mp4"}) {
		t.Errorf("the versions at the cut, page by page = %v", keys)
	}
	if _, err := s.OpenBackupCut(ctx, porttest.SampleBackupID(9)); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("the copy of a run this node does not hold = %v", err)
	}
	if _, err := s.CheckpointBackup(ctx, r.ID, s.nodeID, r.Epoch, backup.RunProgress{Phase: backup.PhaseData}); err != nil {
		t.Fatal(err)
	}
	if err := cut.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := s.OpenBackupCut(ctx, r.ID)
	if err != nil {
		t.Fatalf("the copy in the data phase: %v", err)
	}
	if err := data.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CheckpointBackup(ctx, r.ID, s.nodeID, r.Epoch, backup.RunProgress{Phase: backup.PhaseSeal}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the copy to be gone once the run is sealing", func() bool {
		_, err := s.root.Stat(cutFile(r.ID))
		return errors.Is(err, fs.ErrNotExist)
	})
}

// schema19Store is a store as the contract of schema 19 asks it, with the
// reads made once it has caught up.
type schema19Store struct{ caughtUp }

func TestStoreSchema19Contract(t *testing.T) {
	t.Parallel()
	porttest.Schema19Contract(t, func(t *testing.T) (porttest.Schema19, string) {
		s := openStore(t, t.TempDir())
		return s, s.nodeID
	})
}

func TestStoreSchema19ClockedContract(t *testing.T) {
	t.Parallel()
	porttest.Schema19ClockedContract(t, func(t *testing.T) (porttest.Schema19, string, *porttest.Clock) {
		clock := porttest.NewClock(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC))
		s := openStoreAt(t, clock)
		return s, s.nodeID, clock
	})
}

// TestEveryNodeOfAClusterHonoursTheContractOfSchema19: what schema 19
// added, asked of a node that neither leads nor votes, in a cluster whose
// members have all said that they apply it: the release of schema 19.
func TestEveryNodeOfAClusterHonoursTheContractOfSchema19(t *testing.T) {
	t.Parallel()
	porttest.Schema19Contract(t, func(t *testing.T) (porttest.Schema19, string) {
		c := newTestCluster(t)
		for _, id := range []string{"m1", "m2", "m3", "s4"} {
			c.schema19[id] = true
		}
		c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
		c.register("m1", "m2", "m3", "s4")
		eventually(t, "the node to see every member's version", func() bool {
			level, err := c.store("s4").entryVersion()
			return err == nil && level == entrySchema19
		})
		return schema19Store{caughtUp{c.store("s4")}}, "s4"
	})
}

// TestEveryNodeBelowLevel19RefusesWhatOnlySchema19Says: through a node of
// this release, in a cluster one member of which runs the release of schema
// 18.
func TestEveryNodeBelowLevel19RefusesWhatOnlySchema19Says(t *testing.T) {
	t.Parallel()
	porttest.BelowLevel19Contract(t, func(t *testing.T) porttest.Schema19 {
		c := newTestCluster(t)
		c.schema18["s4"] = true
		c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
		c.register("m1", "m2", "m3", "s4")
		eventually(t, "the node to see every member's version", func() bool {
			level, err := c.store("m2").entryVersion()
			return err == nil && level == entrySchema18
		})
		return schema19Store{caughtUp{c.store("m2")}}
	})
}

// nothingOfSchema19 fails the test when a node's log holds an entry of
// schema 19 or its state is of schema 19.
func nothingOfSchema19(t *testing.T, step, id string, s *Store) {
	t.Helper()
	err := s.use(func() error {
		first, err := s.logs.FirstIndex()
		if err != nil {
			return err
		}
		last, err := s.logs.LastIndex()
		if err != nil {
			return err
		}
		for i := first; i <= last && i > 0; i++ {
			var log raft.Log
			if err := s.logs.GetLog(i, &log); err != nil {
				if errors.Is(err, raft.ErrLogNotFound) {
					continue
				}
				return err
			}
			if log.Type == raft.LogCommand && len(log.Data) > 0 && log.Data[0] >= entrySchema19 {
				return fmt.Errorf("entry %d is of schema %d", i, log.Data[0])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("%s: the log of %s: %v", step, id, err)
	}
	if schema := stateSchemaOf(t, s.fsm); schema >= stateSchema19 {
		t.Fatalf("%s: the state of %s is of schema %d", step, id, schema)
	}
}

// TestRollingUpgradeToSchema19: while any member is of the release of schema
// 18, every change of backups is unavailable - definitely, and nothing is
// changed - the reads answer as a deployment without backups, and nothing
// of schema 19 is in the log of any node. Once every member has registered
// schema 19, a destination, a plan and a run are accepted through a node
// that does not lead, every node holds the same records, and the state of
// every node is of schema 19.
func TestRollingUpgradeToSchema19(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	c.clock = porttest.NewClock(schema19At)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema18[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 18", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema18
		})
	}
	if err := c.store("s4").CreateBucket(ctx, bucket.Bucket{Name: "photos", CreatedAt: schema19At}); err != nil {
		t.Fatal(err)
	}
	refused := func(step, through string) {
		t.Helper()
		store := c.store(through)
		var below *ports.BelowLevelError
		_, err := store.PutBackupDestination(ctx, porttest.SampleDestination("data", "vault-a", backup.PurposeData, 1), audit.Record{})
		if !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown) || !errors.As(err, &below) || below.Needs != ports.Level19 {
			t.Fatalf("%s: a destination through %s = %v, want a definite %v", step, through, err, domain.ErrUnavailable)
		}
		if stored, err := store.BackupsStored(ctx); err != nil || stored {
			t.Fatalf("%s: BackupsStored through %s = %v, %v", step, through, stored, err)
		}
		if runs, err := store.ListBackups(ctx); err != nil || len(runs) != 0 {
			t.Fatalf("%s: ListBackups through %s = %v, %v", step, through, runs, err)
		}
		if _, err := store.PutVersion(ctx, porttest.SampleVersion("photos", step+".jpg", 1)); err != nil {
			t.Fatalf("%s: a put through %s = %v", step, through, err)
		}
		for _, id := range nodes {
			nothingOfSchema19(t, step, id, c.store(id))
		}
	}
	refused("every node of schema 18", "s4")
	for i, id := range nodes {
		c.stop(id)
		c.mu.Lock()
		c.schema18[id], c.schema19[id] = false, true
		c.mu.Unlock()
		c.start(id, i < 3)
		c.ready(id)
		c.register(id)
		if i < len(nodes)-1 {
			refused(fmt.Sprintf("%d of %d nodes upgraded", i+1, len(nodes)), id)
		}
	}
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 19", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema19
		})
	}
	s := c.store("s4")
	for _, d := range []backup.Destination{
		porttest.SampleDestination("data", "vault-a", backup.PurposeData, 1),
		porttest.SampleDestination("config", "vault-b", backup.PurposeConfig, 2),
	} {
		if _, err := s.PutBackupDestination(ctx, d, audit.Record{}); err != nil {
			t.Fatalf("a destination at level 19 = %v", err)
		}
	}
	if _, err := s.PutBackupPlan(ctx, backup.Plan{Name: "nightly", DataDestination: "data", ConfigDestination: "config"}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	r, err := s.StartBackup(ctx, porttest.SampleRun(1, "nightly"), "", audit.Record{})
	if err != nil || r.Holder != "s4" {
		t.Fatalf("a run at level 19 = %+v, %v", r, err)
	}
	var reference map[string]string
	for _, id := range nodes {
		store := c.store(id)
		eventually(t, "the state of "+id+" to be of schema 19 and hold the run", func() bool {
			if stateSchemaOf(t, store.fsm) != stateSchema19 {
				return false
			}
			return len(rawStateOf(rawState(t, store.fsm, backupRunsBucket()), backupRunsBucket())) == 1
		})
		if level, err := store.MetadataLevel(); err != nil || level != ports.Level19 {
			t.Errorf("node %s says level %d, %v", id, level, err)
		}
		state := rawState(t, store.fsm, schema19Buckets()...)
		if reference == nil {
			reference = state
		} else if !maps.Equal(reference, state) {
			t.Errorf("node %s holds other records of backups", id)
		}
	}
}

// TestAMemberThatHasNotRegisteredDoesNotTakeSchema19Back: once the state is
// of schema 19, a member that has not registered runs this release or a
// newer one (the release of schema 18 cannot open the state), and the
// cluster goes on writing schema 19.
func TestAMemberThatHasNotRegisteredDoesNotTakeSchema19Back(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema19[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	store := c.store("m1")
	eventually(t, "m1 to see every member on schema 19", func() bool {
		level, err := store.entryVersion()
		return err == nil && level == entrySchema19
	})
	if _, err := store.PutBackupDestination(ctx, porttest.SampleDestination("data", "vault-a", backup.PurposeData, 1), audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveNode(ctx, "s4"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"m1", "s4"} {
		s := c.store(id)
		eventually(t, id+" to see that s4 has no record", func() bool {
			var gone bool
			_ = s.peek(func(tx *bbolt.Tx) error {
				nodes, err := readNodes(tx)
				gone = err == nil && !slices.ContainsFunc(nodes, func(n cluster.Node) bool { return n.ID == "s4" })
				return nil
			})
			return gone
		})
		if level, err := s.entryVersion(); err != nil || level != entrySchema19 {
			t.Fatalf("with an unregistered member %s writes schema %d, %v", id, level, err)
		}
	}
}
