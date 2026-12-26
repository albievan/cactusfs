//go:build chaos && !windows

package chaos_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/albievan/cactusfs/test/clustertest"
)

const (
	// backupFaultsWithin is the test's own limit.
	backupFaultsWithin = 30 * time.Minute
	// backupEnds bounds the wait for a backup or a restore to end after a
	// fault: a takeover waits out the holder's lease of 60 s, then a
	// scheduler pass of 15 s.
	backupEnds = 5 * time.Minute
	// catalogueMarkers is how many delete markers the bucket of the first
	// phase holds: its catalogue is long enough to kill the leader in.
	catalogueMarkers = 30000
	catalogueBatch   = 1000
	// slowObject is the size of the object a plan of 1 MiB/s copies in the
	// data phase: some 64 seconds, in which the leader is killed and comes
	// back, and then the holder is killed.
	slowObject = 64 << 20
	// restoredObjects is how many objects the restore a node is killed in
	// writes.
	restoredObjects = 1200
)

// TestBackupsUnderFaults (PLAN BQ.29, ADR-0058 items 3, 11 and 12): a cluster
// backs up to a second deployment and to a directory the nodes share, and:
//
//   - the leader of the metadata group is killed while a backup is in its
//     catalogue phase, and again while one is in its data phase (with the
//     holder of the run when that is node4, which no quorum needs); each
//     backup is taken over and succeeds, and verifies in full;
//   - the destination is down: the backup fails as destination_unreachable,
//     and the next succeeds once it is back;
//   - a chunk in the directory is corrupted: a full verification finds it,
//     and a restore brings back every object but the corrupt one, counts it,
//     and never writes bytes that did not verify;
//   - the node holding a restore is killed in the middle of it: another
//     takes it over, and the bucket restored holds every version once, as
//     backed up.
func TestBackupsUnderFaults(t *testing.T) {
	t.Parallel()
	rig := clustertest.StartBackupRig(t, clustertest.Options{})
	c := rig.Cluster
	ctx, cancel := context.WithTimeout(context.Background(), backupFaultsWithin)
	t.Cleanup(cancel)

	recovery := map[string]string{}
	define := func(name string, body map[string]any) {
		t.Helper()
		var made struct {
			RecoveryKey string `json:"recovery_key"`
		}
		c.MustAdmin(ctx, t, http.MethodPut, "/backup/destinations/"+name, body, http.StatusOK, &made)
		recovery[name] = made.RecoveryKey
	}
	define("vault", rig.S3Destination("data", "data", 0))
	define("disk", map[string]any{"kind": "filesystem", "purpose": "data", "dir": "shared"})
	plan := func(name, dest, bucket string, rateMiB int) {
		t.Helper()
		c.MustAdmin(ctx, t, http.MethodPut, "/backup/plans/"+name, map[string]any{
			"data_destination": dest, "buckets": []string{bucket}, "rate_mib": rateMiB, "concurrency": 4,
		}, http.StatusOK, nil)
	}
	bucket := func(name string, versioned bool) {
		t.Helper()
		if _, err := c.S3("node1").CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(name)}); err != nil {
			t.Fatalf("CreateBucket %s: %v", name, err)
		}
		if versioned {
			if _, err := c.S3("node1").PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{
				Bucket: aws.String(name), VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled},
			}); err != nil {
				t.Fatalf("PutBucketVersioning %s: %v", name, err)
			}
		}
	}

	// The leader killed in the catalogue phase.
	{
		bucket("markers", true)
		makeMarkers(ctx, t, c, "markers")
		plan("catalogue", "vault", "markers", 0)
		run := killLeaderInPhase(t, c, "catalogue", "catalogue", false)
		if run.Stats["delete_markers"] != catalogueMarkers {
			t.Errorf("the backup taken over holds %d delete markers, want %d", run.Stats["delete_markers"], catalogueMarkers)
		}
		verifyInFull(ctx, t, c, run.ID)
	}

	// The leader killed in the data phase.
	{
		bucket("slow", false)
		if err := c.Put(ctx, "node1", "slow", "large.bin", payload(t, slowObject)); err != nil {
			t.Fatalf("PUT slow/large.bin: %v", err)
		}
		plan("data", "vault", "slow", 1)
		run := killLeaderInPhase(t, c, "data", "data", true)
		if run.Stats["versions"] != 1 || run.Stats["bytes_read"] < slowObject {
			t.Errorf("the backup taken over read %d versions, %d bytes; want 1 and %d", run.Stats["versions"], run.Stats["bytes_read"], slowObject)
		}
		verifyInFull(ctx, t, c, run.ID)
	}

	bucket("few", false)
	few := map[string][]byte{}
	for i := range 3 {
		key := fmt.Sprintf("few-%d.bin", i)
		few[key] = payload(t, 64<<10)
		if err := c.Put(ctx, "node2", "few", key, few[key]); err != nil {
			t.Fatalf("PUT few/%s: %v", key, err)
		}
	}

	// The destination down.
	{
		plan("offsite", "vault", "few", 0)
		rig.Dest.Pause()
		failed := c.WaitBackup(ctx, t, c.RunNow(ctx, t, "offsite").ID, backupEnds)
		rig.Dest.Unpause()
		if failed.State != "failed" || failed.Class != "destination_unreachable" {
			t.Errorf("the backup to a destination that is down ended %s (%s); want failed, destination_unreachable", failed.State, failed.Class)
		}
		next := c.WaitBackup(ctx, t, c.RunNow(ctx, t, "offsite").ID, backupEnds)
		if next.State != "succeeded" || next.Stats["versions"] != len(few) {
			t.Fatalf("the backup once the destination is back ended %s (%s), %v", next.State, next.Class, next.Stats)
		}
	}

	// A corrupt chunk.
	{
		plan("local", "disk", "few", 0)
		run := c.WaitBackup(ctx, t, c.RunNow(ctx, t, "local").ID, backupEnds)
		if run.State != "succeeded" {
			t.Fatalf("the backup to the directory ended %s (%s)", run.State, run.Class)
		}
		// One chunk of the repository, its bytes past the header changed.
		damaged := strings.TrimSpace(c.ShellVolume(rig.BackupVolume(), `set -e
f=$(find /v/cactusfs-backup-v1/chunks -type f | sort | head -n 1)
test -n "$f"
chmod u+w "$f"
printf 'cactusfs chaos' | dd of="$f" bs=1 seek=48 conv=notrunc 2>/dev/null
echo "$f"`))
		t.Logf("damaged %s", damaged)
		var verifying clustertest.BackupRun
		c.MustAdmin(ctx, t, http.MethodPost, "/backups/"+run.ID+"/verify", map[string]any{"mode": "full"}, http.StatusAccepted, &verifying)
		c.Eventually("the full verification to find the corrupt chunk", backupEnds, func() bool {
			status, body, err := c.AdminJSON(ctx, "node1", http.MethodGet, "/backups/"+run.ID, nil)
			return err == nil && status == http.StatusOK && bytes.Contains(body, []byte(`"verify_class":"corrupt"`))
		})
		var started clustertest.Restore
		c.MustAdmin(ctx, t, http.MethodPost, "/restores", map[string]any{
			"kind": "data", "backup": run.ID, "mode": "current", "selections": []map[string]any{{"bucket": "few", "target": "few-restored"}},
		}, http.StatusAccepted, &started)
		done := c.WaitRestore(ctx, t, started.ID, backupEnds)
		if done.State != "partial" || done.Stats["corrupt"] != 1 || done.Stats["versions"] != len(few)-1 {
			t.Errorf("the restore of a backup with a corrupt chunk ended %s (%s), %v; want partial, 1 corrupt, %d versions", done.State, done.Class, done.Stats, len(few)-1)
		}
		restored := 0
		for key, want := range few {
			got, err := c.Get(ctx, "node3", "few-restored", key)
			switch {
			case err == nil && bytes.Equal(got, want):
				restored++
			case err == nil:
				t.Errorf("few-restored/%s holds %d bytes that are not what was backed up", key, len(got))
			case httpStatus(err) != http.StatusNotFound:
				t.Errorf("GET few-restored/%s: %v", key, err)
			}
		}
		if restored != len(few)-1 {
			t.Errorf("%d objects restored as backed up, want %d", restored, len(few)-1)
		}
	}

	// A node killed mid-restore.
	{
		bucket("many", true)
		var wg sync.WaitGroup
		errs := make(chan error, restoredObjects)
		for i := range restoredObjects {
			wg.Go(func() {
				through := clustertest.Nodes[i%len(clustertest.Nodes)]
				if err := c.Put(ctx, through, "many", fmt.Sprintf("m/%05d", i), manyBody(i)); err != nil {
					errs <- err
				}
			})
			if i%16 == 15 {
				wg.Wait()
			}
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("PUT many: %v", err)
		}
		source := versionList(ctx, t, c, "node1", "many")
		plan("many", "vault", "many", 0)
		run := c.WaitBackup(ctx, t, c.RunNow(ctx, t, "many").ID, backupEnds)
		if run.State != "succeeded" {
			t.Fatalf("the backup of many ended %s (%s)", run.State, run.Class)
		}
		var started clustertest.Restore
		c.MustAdmin(ctx, t, http.MethodPost, "/restores", map[string]any{
			"kind": "data", "backup": run.ID, "mode": "faithful", "selections": []map[string]any{{"bucket": "many", "target": "many-restored"}},
		}, http.StatusAccepted, &started)
		// The holder, once it has written some and not all, asked for
		// every 50 ms.
		var holder string
		for deadline := time.Now().Add(2 * time.Minute); holder == ""; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the restore was not under way within two minutes")
			}
			status, body, err := c.AdminJSON(ctx, "node4", http.MethodGet, "/restores/"+started.ID, nil)
			var now clustertest.Restore
			if err != nil || status != http.StatusOK || json.Unmarshal(body, &now) != nil {
				continue
			}
			if now.State != "running" {
				t.Fatalf("the restore ended %s (%v) before its holder could be killed: the bucket must hold more", now.State, now.Stats)
			}
			if now.Holder != "" && now.Stats["versions"] > 0 {
				holder = now.Holder
				t.Logf("the restore holds %d of %d versions", now.Stats["versions"], restoredObjects)
			}
		}
		c.Kill(holder)
		t.Logf("killed %s, which held the restore", holder)
		alive := slices.DeleteFunc(slices.Clone(clustertest.Nodes), func(id string) bool { return id == holder })
		done := c.WaitRestore(ctx, t, started.ID, backupEnds)
		if done.State != "done" || done.Holder == holder || done.Stats["corrupt"] != 0 || done.Stats["failed"] != 0 {
			t.Errorf("the restore taken over ended %s (%s) held by %s, %v; want done by another node", done.State, done.Class, done.Holder, done.Stats)
		}
		if restored := versionList(ctx, t, c, alive[0], "many-restored"); !slices.Equal(restored, source) {
			t.Errorf("many-restored holds %d versions; want the %d backed up, each once with its ID", len(restored), len(source))
		}
		for i := 0; i < restoredObjects; i += 37 {
			key := fmt.Sprintf("m/%05d", i)
			if got, err := c.Get(ctx, alive[1], "many-restored", key); err != nil || !bytes.Equal(got, manyBody(i)) {
				t.Errorf("many-restored/%s: %d bytes, %v", key, len(got), err)
			}
		}
		c.Restart(holder)
		c.WaitReady(holder)
	}
}

// makeMarkers makes catalogueMarkers delete markers in a versioned bucket,
// catalogueBatch a request, through every node in turn.
func makeMarkers(ctx context.Context, t *testing.T, c *clustertest.Cluster, bucket string) {
	t.Helper()
	for b := range catalogueMarkers / catalogueBatch {
		names := make([]types.ObjectIdentifier, catalogueBatch)
		for i := range names {
			names[i].Key = aws.String(fmt.Sprintf("m/%07d", b*catalogueBatch+i))
		}
		through := clustertest.Nodes[b%len(clustertest.Nodes)]
		out, err := c.S3(through).DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(bucket), Delete: &types.Delete{Objects: names, Quiet: aws.Bool(true)},
		})
		if err != nil || len(out.Errors) > 0 {
			t.Fatalf("DeleteObjects of batch %d through %s: %v, %d refused", b, through, err, len(out.Errors))
		}
	}
}

// killLeaderInPhase starts a backup of a plan and kills the leader of the
// metadata group while the backup is in phase - and the holder too, when it
// is node4 - then waits for the backup to end and returns it as it ended,
// once it succeeded, under another holder when its holder was killed. With
// thenHolder, once the leader is back, the holder is killed too if it was
// not and the backup is still in phase: another node takes the run over. A
// backup that left the phase before a kill - the leader's, or with
// thenHolder its holder's - is started again, at most three times; then
// the test fails.
func killLeaderInPhase(t *testing.T, c *clustertest.Cluster, plan, phase string, thenHolder bool) clustertest.BackupRun {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*(2*time.Minute+backupEnds))
	defer cancel()
	for attempt := 1; ; attempt++ {
		run := c.RunNow(ctx, t, plan)
		var now clustertest.BackupRun
		c.Eventually(fmt.Sprintf("backup %s to be held", run.ID), 2*time.Minute, func() bool {
			status, body, err := c.AdminJSON(ctx, "node4", http.MethodGet, "/backups/"+run.ID, nil)
			return err == nil && status == http.StatusOK && json.Unmarshal(body, &now) == nil && (now.Holder != "" || now.State != "running")
		})
		for now.State == "running" && now.Phase != phase && phaseBefore(now.Phase, phase) {
			time.Sleep(50 * time.Millisecond)
			status, body, err := c.AdminJSON(ctx, "node4", http.MethodGet, "/backups/"+run.ID, nil)
			if err != nil || status != http.StatusOK || json.Unmarshal(body, &now) != nil {
				t.Fatalf("GET backup %s = %d, %v", run.ID, status, err)
			}
		}
		if now.State != "running" || now.Phase != phase {
			// Not killed, it still ends as a backup does.
			if ended := c.WaitBackup(ctx, t, run.ID, backupEnds); ended.State != "succeeded" {
				t.Fatalf("the backup of plan %s, left alone, ended %s (%s)", plan, ended.State, ended.Class)
			}
			if attempt == 3 {
				t.Fatalf("three times the backup of plan %s left its %s phase before the leader could be killed", plan, phase)
			}
			continue
		}
		leader, err := leaderOf(ctx, c, "node4")
		if err != nil {
			t.Fatal(err)
		}
		killed := []string{leader}
		if now.Holder == "node4" && leader != "node4" {
			killed = append(killed, "node4")
		}
		for _, id := range killed {
			c.Kill(id)
		}
		t.Logf("attempt %d: killed %v in the %s phase of backup %s, held by %s", attempt, killed, phase, run.ID, now.Holder)
		holders := []string{}
		if slices.Contains(killed, now.Holder) {
			holders = append(holders, now.Holder)
		}
		if thenHolder && len(holders) == 0 {
			for _, id := range killed {
				c.Restart(id)
				c.WaitReady(id)
			}
			status, body, err := c.AdminJSON(ctx, "node4", http.MethodGet, "/backups/"+run.ID, nil)
			if err != nil || status != http.StatusOK || json.Unmarshal(body, &now) != nil {
				t.Fatalf("GET backup %s = %d, %v", run.ID, status, err)
			}
			if now.State == "running" && now.Phase == phase && now.Holder != "" {
				c.Kill(now.Holder)
				killed, holders = []string{now.Holder}, []string{now.Holder}
				t.Logf("then killed %s, which held backup %s in its %s phase", now.Holder, run.ID, phase)
			} else {
				// The holder was not killed: no takeover was seen. The
				// backup is let end, and started again - never a quiet pass.
				t.Logf("backup %s was %s in its %s phase once the leader was back: its holder was not killed", run.ID, now.State, now.Phase)
				if ended := c.WaitBackup(ctx, t, run.ID, backupEnds); ended.State != "succeeded" {
					t.Fatalf("the backup whose leader was killed in its %s phase ended %s (%s)", phase, ended.State, ended.Class)
				}
				if attempt == 3 {
					t.Fatalf("three times the backup of plan %s left its %s phase before its holder could be killed", plan, phase)
				}
				continue
			}
		}
		ended := c.WaitBackup(ctx, t, run.ID, backupEnds)
		for _, id := range killed {
			c.Restart(id)
			c.WaitReady(id)
		}
		if ended.State != "succeeded" {
			t.Fatalf("the backup whose leader was killed in its %s phase ended %s (%s)", phase, ended.State, ended.Class)
		}
		if len(holders) > 0 && ended.Holder == holders[0] {
			t.Errorf("backup %s ended held by %s, which was killed", run.ID, ended.Holder)
		}
		return ended
	}
}

// phaseBefore reports whether a backup in phase now has yet to reach want.
func phaseBefore(now, want string) bool {
	order := []string{"", "catalogue", "data", "seal"}
	return slices.Index(order, now) < slices.Index(order, want)
}

// verifyInFull verifies a backup in full and waits for it to pass.
func verifyInFull(ctx context.Context, t *testing.T, c *clustertest.Cluster, id string) {
	t.Helper()
	var run clustertest.BackupRun
	c.MustAdmin(ctx, t, http.MethodPost, "/backups/"+id+"/verify", map[string]any{"mode": "full"}, http.StatusAccepted, &run)
	c.Eventually("backup "+id+" to be verified in full", backupEnds, func() bool {
		status, body, err := c.AdminJSON(ctx, "node1", http.MethodGet, "/backups/"+id, nil)
		var now clustertest.BackupRun
		if err != nil || status != http.StatusOK || json.Unmarshal(body, &now) != nil || now.VerifiedMode != "full" {
			return false
		}
		if now.VerifyClass != "" {
			t.Fatalf("backup %s failed its full verification: %s", id, now.VerifyClass)
		}
		return true
	})
}

// versionList lists every version of a bucket through a node, as
// "<key> <version ID>", in order.
func versionList(ctx context.Context, t *testing.T, c *clustertest.Cluster, id, bucket string) []string {
	t.Helper()
	var listed []string
	p := s3.NewListObjectVersionsPaginator(c.S3(id), &s3.ListObjectVersionsInput{Bucket: aws.String(bucket)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			t.Fatalf("ListObjectVersions %s through %s: %v", bucket, id, err)
		}
		for _, v := range page.Versions {
			listed = append(listed, aws.ToString(v.Key)+" "+aws.ToString(v.VersionId))
		}
		for _, m := range page.DeleteMarkers {
			listed = append(listed, aws.ToString(m.Key)+" "+aws.ToString(m.VersionId)+" marker")
		}
	}
	slices.Sort(listed)
	return listed
}

// manyBody is what the object i of the bucket many holds.
func manyBody(i int) []byte {
	return bytes.Repeat([]byte{"0123456789abcdef"[i%16]}, 96<<10)
}
