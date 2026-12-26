//go:build integration && !windows

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/albievan/cactusfs/test/clustertest"
)

// backupWithin bounds the wait for one backup or restore of this test's
// small buckets: a scheduler pass every 15 s takes it, and it is done in
// seconds.
const backupWithin = 3 * time.Minute

// versionsOf lists every version and delete marker of a bucket through a
// node, as "<key> <version ID> version|marker", sorted.
func versionsOf(ctx context.Context, t *testing.T, c *clustertest.Cluster, id, bucket string) []string {
	t.Helper()
	out, err := c.S3(id).ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String(bucket)})
	if err != nil {
		t.Fatalf("ListObjectVersions %s: %v", bucket, err)
	}
	var listed []string
	for _, v := range out.Versions {
		listed = append(listed, fmt.Sprintf("%s %s version", aws.ToString(v.Key), aws.ToString(v.VersionId)))
	}
	for _, m := range out.DeleteMarkers {
		listed = append(listed, fmt.Sprintf("%s %s marker", aws.ToString(m.Key), aws.ToString(m.VersionId)))
	}
	slices.Sort(listed)
	return listed
}

// withoutKey is a listing of versionsOf without the lines of a key.
func withoutKey(listed []string, key string) []string {
	return slices.DeleteFunc(slices.Clone(listed), func(v string) bool { return strings.HasPrefix(v, key+" ") })
}

// latestOf reads the newest version of an object through a node.
func latestOf(ctx context.Context, c *clustertest.Cluster, id, bucket, key string) ([]byte, error) {
	out, err := c.S3(id).GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return nil, err
	}
	defer func() { _ = out.Body.Close() }()
	return io.ReadAll(out.Body)
}

// withDryRun is a restore request with dry_run.
func withDryRun(request map[string]any) map[string]any {
	out := map[string]any{"dry_run": true}
	for k, v := range request {
		out[k] = v
	}
	return out
}

// TestBackupAndRestoreAcrossTheCluster (PLAN BQ.28, ADR-0058): a cluster of
// four nodes backs up to a second deployment - a bucket with versioning and
// Object Lock - and to a directory the nodes share. A full backup, then an
// incremental one that sends only what changed and is verified in full; a
// restore to a point in time into a new bucket, faithful to every version;
// a restore of the current state into the buckets in use, which skips the
// keys there - locked or not - and brings back what was deleted; a
// configuration backup and its restore; and disaster recovery: the
// directory's repository read and verified offline with its recovery key
// alone, and a fresh deployment that finds it and connects to it with that
// key, and only with that key.
func TestBackupAndRestoreAcrossTheCluster(t *testing.T) {
	rig := clustertest.StartBackupRig(t, clustertest.Options{})
	c := rig.Cluster
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()
	client := c.S3("node1")

	// The buckets: photos with versioning, locked with Object Lock.
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("photos")}); err != nil {
		t.Fatalf("CreateBucket photos: %v", err)
	}
	if _, err := client.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{
		Bucket: aws.String("photos"), VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled},
	}); err != nil {
		t.Fatalf("PutBucketVersioning photos: %v", err)
	}
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("locked"), ObjectLockEnabledForBucket: aws.Bool(true)}); err != nil {
		t.Fatalf("CreateBucket locked: %v", err)
	}
	put := func(bucket, key, text string) {
		t.Helper()
		if _, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: strings.NewReader(text)}); err != nil {
			t.Fatalf("PUT %s/%s: %v", bucket, key, err)
		}
	}
	put("photos", "a.txt", "a, first")
	put("photos", "b.txt", "b, first")
	put("photos", "b.txt", "b, second")
	// A large object, which the incremental backup finds sent already.
	large := bytes.Repeat([]byte("cactus "), 1<<18)
	if _, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("photos"), Key: aws.String("large.bin"), Body: bytes.NewReader(large)}); err != nil {
		t.Fatalf("PUT large.bin: %v", err)
	}
	keep, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("locked"), Key: aws.String("keep.txt"), Body: strings.NewReader("kept, locked"),
		ObjectLockMode: types.ObjectLockModeGovernance, ObjectLockRetainUntilDate: aws.Time(time.Now().Add(24 * time.Hour).UTC()),
	})
	if err != nil {
		t.Fatalf("PUT locked/keep.txt: %v", err)
	}
	put("locked", "gone.txt", "gone, not locked")
	// A group, for the configuration backup.
	c.MustAdmin(ctx, t, http.MethodPost, "/groups", map[string]any{"name": "backup-auditors", "roles": []string{"read-only"}}, http.StatusCreated, nil)

	// The destinations: the second deployment for objects (with Object Lock
	// on what is written there) and for configuration; the shared directory.
	recovery := map[string]string{}
	define := func(name string, body map[string]any) {
		t.Helper()
		var made struct {
			RecoveryKey string `json:"recovery_key"`
			Destination struct {
				Connected bool `json:"connected"`
			} `json:"destination"`
		}
		c.MustAdmin(ctx, t, http.MethodPut, "/backup/destinations/"+name, body, http.StatusOK, &made)
		if made.RecoveryKey == "" || !made.Destination.Connected {
			t.Fatalf("destination %s: a recovery key %v, connected %v; want both", name, made.RecoveryKey != "", made.Destination.Connected)
		}
		recovery[name] = made.RecoveryKey
	}
	define("vault", rig.S3Destination("data", "data", 1))
	define("conf", rig.S3Destination("config", "config", 0))
	define("disk", map[string]any{"kind": "filesystem", "purpose": "data", "dir": "shared"})
	var probe struct {
		OK           bool `json:"ok"`
		Capabilities struct {
			ObjectLock bool `json:"object_lock"`
		} `json:"capabilities"`
	}
	c.MustAdmin(ctx, t, http.MethodPost, "/backup/destinations/vault/test", nil, http.StatusOK, &probe)
	if !probe.OK || !probe.Capabilities.ObjectLock {
		t.Fatalf("the test of vault: ok %v, Object Lock %v; want both", probe.OK, probe.Capabilities.ObjectLock)
	}
	c.MustAdmin(ctx, t, http.MethodPut, "/backup/plans/offsite", map[string]any{
		"data_destination": "vault", "config_destination": "conf", "buckets": []string{"photos", "locked"}, "verify": "full", "concurrency": 4,
	}, http.StatusOK, nil)

	// A full backup: four versions of photos, two of locked, and the
	// configuration.
	first := c.WaitBackup(ctx, t, c.RunNow(ctx, t, "offsite").ID, backupWithin)
	if first.State != "succeeded" || first.CutTime.IsZero() {
		t.Fatalf("the full backup ended %s (%s)", first.State, first.Class)
	}
	if first.Stats["versions"] != 6 || first.Stats["config_documents"] == 0 {
		t.Errorf("the full backup holds %d versions and %d configuration documents; want 6 and some", first.Stats["versions"], first.Stats["config_documents"])
	}
	photosAtFirst := versionsOf(ctx, t, c, "node1", "photos")

	// Changes, then an incremental backup, which sends what changed only.
	put("photos", "a.txt", "a, second")
	put("photos", "c.txt", "c, after the first backup")
	for bucket, key := range map[string]string{"photos": "b.txt", "locked": "gone.txt"} {
		if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}); err != nil {
			t.Fatalf("DELETE %s/%s: %v", bucket, key, err)
		}
	}
	c.MustAdmin(ctx, t, http.MethodDelete, "/groups/backup-auditors", nil, http.StatusNoContent, nil)
	second := c.WaitBackup(ctx, t, c.RunNow(ctx, t, "offsite").ID, backupWithin)
	if second.State != "succeeded" || !second.CutTime.After(first.CutTime) {
		t.Fatalf("the incremental backup ended %s (%s), cut %s; the full one's %s", second.State, second.Class, second.CutTime, first.CutTime)
	}
	if second.Stats["bytes_reused"] < len(large) || second.Stats["bytes_uploaded"] >= first.Stats["bytes_uploaded"] {
		t.Errorf("the incremental backup reused %d bytes and sent %d (the full one sent %d): want the large object reused, and less sent",
			second.Stats["bytes_reused"], second.Stats["bytes_uploaded"], first.Stats["bytes_uploaded"])
	}
	// The plan asks for a full verification of each backup once it is sealed.
	c.Eventually("the incremental backup to be verified", backupWithin, func() bool {
		status, body, err := c.AdminJSON(ctx, "node2", http.MethodGet, "/backups/"+second.ID, nil)
		var now clustertest.BackupRun
		if err != nil || status != http.StatusOK || json.Unmarshal(body, &now) != nil || now.VerifiedMode == "" {
			return false
		}
		if now.VerifiedMode != "full" || now.VerifyClass != "" {
			t.Fatalf("the incremental backup was verified %q, class %q; want full and passed", now.VerifiedMode, now.VerifyClass)
		}
		return true
	})
	var contents struct {
		Versions []struct {
			Key          string `json:"key"`
			DeleteMarker bool   `json:"delete_marker"`
		} `json:"versions"`
	}
	c.MustAdmin(ctx, t, http.MethodGet, "/backups/"+second.ID+"/contents?bucket=photos&limit=100", nil, http.StatusOK, &contents)
	markers := 0
	for _, v := range contents.Versions {
		if v.DeleteMarker {
			markers++
			if v.Key != "b.txt" {
				t.Errorf("the incremental backup holds a delete marker of %s", v.Key)
			}
		}
	}
	// a.txt twice, b.txt twice and its marker, c.txt, large.bin.
	if len(contents.Versions) != 7 || markers != 1 {
		t.Errorf("the incremental backup holds %d versions of photos, %d of them markers; want 7 and 1", len(contents.Versions), markers)
	}

	// A restore to a point in time between the two backups - the midpoint
	// of their cuts, so the newest backup at or before it is the first -
	// into a new bucket, faithful: every version of then, with its ID, and
	// nothing of after.
	if !second.CutTime.After(first.CutTime) {
		t.Fatalf("the second backup's cut %v is not after the first's %v", second.CutTime, first.CutTime)
	}
	between := first.CutTime.Add(second.CutTime.Sub(first.CutTime) / 2)
	pitr := map[string]any{
		"kind": "data", "at": between.Format(time.RFC3339Nano), "mode": "faithful",
		"selections": []map[string]any{{"bucket": "photos", "target": "photos-pitr"}},
	}
	var dry struct {
		Backup     string `json:"backup"`
		Selections []struct {
			CreatesTarget bool `json:"creates_target"`
			Versions      int  `json:"versions"`
		} `json:"selections"`
	}
	c.MustAdmin(ctx, t, http.MethodPost, "/restores", withDryRun(pitr), http.StatusOK, &dry)
	if dry.Backup != first.ID || len(dry.Selections) != 1 || !dry.Selections[0].CreatesTarget || dry.Selections[0].Versions != 4 {
		t.Fatalf("the dry run of the restore to the first backup's time: backup %s (want %s), %+v", dry.Backup, first.ID, dry.Selections)
	}
	var started clustertest.Restore
	c.MustAdmin(ctx, t, http.MethodPost, "/restores", pitr, http.StatusAccepted, &started)
	if done := c.WaitRestore(ctx, t, started.ID, backupWithin); done.State != "done" || done.Stats["versions"] != 4 {
		t.Fatalf("the restore to the first backup's time ended %s (%s), %v; want done, 4 versions", done.State, done.Class, done.Stats)
	}
	if restored := versionsOf(ctx, t, c, "node2", "photos-pitr"); !slices.Equal(restored, photosAtFirst) {
		t.Errorf("photos-pitr holds %v; want the versions of the first backup, with their IDs: %v", restored, photosAtFirst)
	}
	for key, want := range map[string]string{"a.txt": "a, first", "b.txt": "b, second"} {
		if got, err := latestOf(ctx, c, "node3", "photos-pitr", key); err != nil || string(got) != want {
			t.Errorf("photos-pitr/%s = %q, %v; want %q", key, got, err, want)
		}
	}
	if got, err := latestOf(ctx, c, "node3", "photos-pitr", "large.bin"); err != nil || !bytes.Equal(got, large) {
		t.Errorf("photos-pitr/large.bin: %d bytes, %v; want the %d backed up", len(got), err, len(large))
	}

	// The current state of the first backup, into the buckets in use: the
	// keys there are skipped - a.txt and large.bin, and keep.txt, locked -
	// and b.txt and gone.txt, deleted since, come back as new versions.
	lockedBefore := versionsOf(ctx, t, c, "node1", "locked")
	current := map[string]any{
		"kind": "data", "backup": first.ID, "mode": "current", "conflict": "skip",
		"selections": []map[string]any{{"bucket": "photos"}, {"bucket": "locked"}},
	}
	c.MustAdmin(ctx, t, http.MethodPost, "/restores", current, http.StatusAccepted, &started)
	done := c.WaitRestore(ctx, t, started.ID, backupWithin)
	if done.State != "done" || done.Stats["versions"] != 2 || done.Stats["conflicts"] != 3 {
		t.Errorf("the restore of the current state ended %s (%s), %v; want done, 2 versions written, 3 conflicts", done.State, done.Class, done.Stats)
	}
	for bucket, keys := range map[string]map[string]string{
		"photos": {"a.txt": "a, second", "b.txt": "b, second", "c.txt": "c, after the first backup"},
		"locked": {"keep.txt": "kept, locked", "gone.txt": "gone, not locked"},
	} {
		for key, want := range keys {
			if got, err := latestOf(ctx, c, "node4", bucket, key); err != nil || string(got) != want {
				t.Errorf("after the restore of the current state %s/%s = %q, %v; want %q", bucket, key, got, err, want)
			}
		}
	}
	if after := versionsOf(ctx, t, c, "node1", "locked"); !slices.Equal(withoutKey(after, "gone.txt"), withoutKey(lockedBefore, "gone.txt")) {
		t.Errorf("the versions of keep.txt changed: %v, were %v", after, lockedBefore)
	}
	retention, err := client.GetObjectRetention(ctx, &s3.GetObjectRetentionInput{Bucket: aws.String("locked"), Key: aws.String("keep.txt"), VersionId: keep.VersionId})
	if err != nil || retention.Retention == nil || retention.Retention.Mode != types.ObjectLockRetentionModeGovernance {
		t.Errorf("the retention of keep.txt after the restore: %+v, %v", retention, err)
	}

	// The configuration of the first backup: the group deleted since is
	// made again, and what is there is left.
	var plan struct {
		Changes []struct {
			Entity string `json:"entity"`
			Action string `json:"action"`
		} `json:"changes"`
	}
	configRestore := map[string]any{"kind": "config", "backup": first.ID, "sections": []string{"iam"}}
	c.MustAdmin(ctx, t, http.MethodPost, "/restores", withDryRun(configRestore), http.StatusOK, &plan)
	creates := false
	for _, ch := range plan.Changes {
		switch {
		case ch.Entity == "group/backup-auditors":
			creates = ch.Action == "create"
		case strings.HasPrefix(ch.Entity, "user/") && ch.Action == "create":
			t.Errorf("the configuration restore would make %s, which is there", ch.Entity)
		}
	}
	if !creates {
		t.Fatalf("the configuration dry run does not make group/backup-auditors: %+v", plan.Changes)
	}
	c.MustAdmin(ctx, t, http.MethodPost, "/restores", configRestore, http.StatusAccepted, &started)
	if done := c.WaitRestore(ctx, t, started.ID, backupWithin); done.State != "done" {
		t.Fatalf("the configuration restore ended %s (%s), %v", done.State, done.Class, done.Stats)
	}
	c.MustAdmin(ctx, t, http.MethodGet, "/groups/backup-auditors", nil, http.StatusOK, nil)

	// A backup to the directory, then disaster recovery from it.
	c.MustAdmin(ctx, t, http.MethodPut, "/backup/plans/local", map[string]any{
		"data_destination": "disk", "config_destination": "conf", "buckets": []string{"photos"}, "concurrency": 4,
	}, http.StatusOK, nil)
	local := c.WaitBackup(ctx, t, c.RunNow(ctx, t, "local").ID, backupWithin)
	if local.State != "succeeded" {
		t.Fatalf("the backup to the directory ended %s (%s)", local.State, local.Class)
	}
	disasterRecovery(t, rig, recovery["disk"], local.ID)
}

// disasterRecovery: the directory's repository is read with its recovery key
// alone - inspected, and verified in full, by the binary offline, with no
// deployment - and a fresh deployment, given the directory, finds a
// repository it did not make and connects to it with the key, and only with
// the right one; then imports the backups there (PLAN BQ.28b), restores the
// directory's backup into a new bucket through its own API, and the
// objects read back as the cluster holds them.
func disasterRecovery(t *testing.T, rig *clustertest.BackupRig, recoveryKey, backupID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	const wrongKey = "CFSRK1-AAAA-AAAA-AAAA"
	keyFile := clustertest.OfflineKeyFile
	code, out := rig.OfflineCLI(t, recoveryKey, "inspect", "--dir", clustertest.BackupDirPath, "--recovery-key-file", keyFile)
	if code != 0 || !strings.Contains(out, backupID) {
		t.Fatalf("inspect offline = %d, want 0 and backup %s: %s", code, backupID, out)
	}
	code, out = rig.OfflineCLI(t, recoveryKey, "verify", "--offline", "--dir", clustertest.BackupDirPath, "--recovery-key-file", keyFile, "--mode", "full")
	if code != 0 || !strings.Contains(out, backupID) || strings.Contains(out, "failed") {
		t.Fatalf("verify --offline in full = %d, want 0 and %s ok: %s", code, backupID, out)
	}
	if code, out := rig.OfflineCLI(t, wrongKey, "inspect", "--dir", clustertest.BackupDirPath, "--recovery-key-file", keyFile); code != 3 {
		t.Errorf("inspect offline with a wrong key = %d, want 3: %s", code, out)
	}

	fresh := clustertest.StartStandaloneWith(t, rig.Network(), "fresh", clustertest.StandaloneOptions{
		Env:    map[string]string{"CACTUSFS_BACKUP_DIR": "shared=" + clustertest.BackupDirPath},
		Mounts: map[string]string{clustertest.BackupDirPath: rig.BackupVolume()},
	})
	// The directory holds a repository: the destination is defined, and
	// the answer says it is there - no new repository, no recovery key.
	status, body, err := standaloneCall(ctx, fresh, http.MethodPut, "/backup/destinations/disk", map[string]any{"kind": "filesystem", "purpose": "data", "dir": "shared"})
	if err != nil || status != http.StatusConflict || bytes.Contains(body, []byte("recovery_key")) {
		t.Fatalf("the fresh deployment's destination on the directory = %d, %v: want 409, a repository there: %s", status, err, clustertest.Shown(body))
	}
	status, body, err = standaloneCall(ctx, fresh, http.MethodGet, "/backup/destinations/disk", nil)
	if err != nil || status != http.StatusOK || !bytes.Contains(body, []byte(`"connected":false`)) {
		t.Fatalf("the fresh deployment's destination = %d, %v: want defined and not connected: %s", status, err, clustertest.Shown(body))
	}
	if status, _, err := standaloneCall(ctx, fresh, http.MethodPost, "/backup/destinations/disk/connect", map[string]any{"recovery_key": wrongKey}); err != nil || status != http.StatusBadRequest {
		t.Errorf("connect with a wrong key = %d, %v; want 400", status, err)
	}
	status, body, err = standaloneCall(ctx, fresh, http.MethodPost, "/backup/destinations/disk/connect", map[string]any{"recovery_key": recoveryKey})
	if err != nil || status != http.StatusOK || !bytes.Contains(body, []byte(`"connected":true`)) {
		t.Fatalf("connect with the recovery key = %d, %v: %s", status, err, clustertest.Shown(body))
	}

	// Import: the backup is registered, of trigger import, and a second
	// import registers nothing.
	var imported struct {
		Imported, Known, Tombstoned, Corrupt []string
	}
	status, body, err = standalonePost(ctx, fresh, "/backup/destinations/disk/import")
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &imported) != nil || !slices.Contains(imported.Imported, backupID) || len(imported.Corrupt) != 0 {
		t.Fatalf("import = %d, %v: want %s imported: %s", status, err, backupID, clustertest.Shown(body))
	}
	status, body, err = standalonePost(ctx, fresh, "/backup/destinations/disk/import")
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &imported) != nil || len(imported.Imported) != 0 || !slices.Contains(imported.Known, backupID) {
		t.Errorf("a second import = %d, %v: want nothing imported, %s known: %s", status, err, backupID, clustertest.Shown(body))
	}
	var run clustertest.BackupRun
	status, body, err = standaloneCall(ctx, fresh, http.MethodGet, "/backups/"+backupID, nil)
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &run) != nil || run.State != "succeeded" || !bytes.Contains(body, []byte(`"trigger":"import"`)) {
		t.Fatalf("the imported backup = %d, %v: %s", status, err, clustertest.Shown(body))
	}

	// Restore it, faithful, into a new bucket of the fresh deployment.
	var started clustertest.Restore
	status, body, err = standaloneCall(ctx, fresh, http.MethodPost, "/restores", map[string]any{
		"kind": "data", "backup": backupID, "mode": "faithful",
		"selections": []map[string]any{{"bucket": "photos", "target": "photos-dr"}},
	})
	if err != nil || status != http.StatusAccepted || json.Unmarshal(body, &started) != nil {
		t.Fatalf("the restore of the imported backup = %d, %v: %s", status, err, clustertest.Shown(body))
	}
	var done clustertest.Restore
	rig.Eventually("the restore of the imported backup to end", backupWithin, func() bool {
		status, body, err := standaloneCall(ctx, fresh, http.MethodGet, "/restores/"+started.ID, nil)
		return err == nil && status == http.StatusOK && json.Unmarshal(body, &done) == nil && done.State != "running"
	})
	if done.State != "done" {
		t.Fatalf("the restore of the imported backup ended %s (%s), %v", done.State, done.Class, done.Stats)
	}
	for _, key := range []string{"a.txt", "large.bin"} {
		want, err := latestOf(ctx, rig.Cluster, "node1", "photos", key)
		if err != nil {
			t.Fatal(err)
		}
		out, err := fresh.S3().GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("photos-dr"), Key: aws.String(key)})
		if err != nil {
			t.Fatalf("photos-dr/%s at the fresh deployment: %v", key, err)
		}
		got, err := io.ReadAll(out.Body)
		_ = out.Body.Close()
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("photos-dr/%s at the fresh deployment: %d bytes, %v; want the %d the cluster holds", key, len(got), err, len(want))
		}
	}
	if strings.Contains(fresh.Logs(), recoveryKey) {
		t.Error("the fresh deployment logged the recovery key")
	}
}

// standalonePost is a POST without a body to a standalone deployment's
// management API, as JSON.
func standalonePost(ctx context.Context, s *clustertest.Standalone, path string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+s.Name+":9001/api/v1"+path, http.NoBody)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.AccessKey+":"+s.SecretKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.Admin().Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("POST %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, data, err
}
