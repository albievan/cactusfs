//go:build integration && rollingupgrade && !windows

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/albievan/cactusfs/internal/adapters/raftmeta"
	"github.com/albievan/cactusfs/test/clustertest"
)

// schema18Commit is the commit whose release the upgrade to schema 19
// starts from: 0.22.0 (build 526), the last release whose MetadataVersion
// is 18, as cactusfs-only runs it (make test-rolling
// ROLLING_FROM_COMMIT=c4eaaf45 ROLLING_TEST=TestRollingUpgradeFromSchema18ToSchema19).
const schema18Commit = "c4eaaf45"

// TestRollingUpgradeFromSchema18ToSchema19 (PLAN BQ.5-BQ.8; ADR-0058): a
// cluster of 0.22.0, of schema 18, is upgraded to this release one node at
// a time, with the binaries themselves. While any member is of schema 18
// the deployment is at level 18: objects are written through every node,
// old and new, and read back through every other; no stopped node's Raft
// log or state holds anything of schema 19, and the API lists no backup
// destination. Once all are upgraded every node says level 19, an object
// put then is written in schema 19 - which makes node1's state and log say
// 19 - and every object put at any step reads back the same through every
// node.
//
// Backups through the admin API (PLAN BQ.28): while the deployment is at
// level 18, a node of this release refuses a destination, a plan and a
// restore - 503 with the levels, or a refusal of what is not there - and
// leaves nothing at the destination; once at level 19 a destination, a plan,
// a backup and a restore are made, each through another node, and the
// restored bucket reads back what was put.
func TestRollingUpgradeFromSchema18ToSchema19(t *testing.T) {
	old := rollingFrom(t, schema18Commit)
	nodes, voters := clustertest.Nodes, clustertest.Nodes[:3]
	images := map[string]string{}
	for _, id := range voters {
		images[id] = old
	}
	rig := clustertest.StartBackupDestRig(t, clustertest.Options{Images: images})
	c := rig.Cluster
	if c.ImageOf("node4") == old {
		t.Fatalf("the image under test is %s, the image of the release before: nothing would be upgraded", old)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()
	root := gridBearer(c.AccessKey, c.SecretKey)
	const mine, before = raftmeta.MetadataVersion, 18
	if mine < 19 {
		t.Fatalf("this tree is of metadata version %d: this test is of the upgrade to schema 19 or later", mine)
	}
	level := func(id string, want int) {
		t.Helper()
		c.Eventually(fmt.Sprintf("%s to say the deployment is at level %d", id, want), 2*time.Minute, func() bool {
			view, _, err := settingsRead(t, c, id, root)
			return err == nil && view.Cluster.MetadataLevel == want
		})
	}
	answering := func(id string) {
		t.Helper()
		c.Eventually(id+" to answer", 2*time.Minute, func() bool {
			status, _, _, err := gridCall(ctx, c, id, root, http.MethodGet, "/buckets", nil)
			return err == nil && status == http.StatusOK
		})
	}
	// noDestination says through a node that it lists no backup
	// destination: a node of 0.22.0 does not know the path (404), and one
	// of this release has nothing to list - an empty list once its handlers
	// are wired, 501 until then.
	noDestination := func(when, id string) {
		t.Helper()
		status, _, body, err := gridCall(ctx, c, id, root, http.MethodGet, "/backup/destinations", nil)
		switch {
		case err != nil:
			t.Fatalf("%s: GET /backup/destinations through %s: %v", when, id, err)
		case status == http.StatusOK && !bytes.Equal(bytes.TrimSpace(body), []byte("[]")):
			t.Fatalf("%s: through %s the destinations are %s, want none", when, id, redacted(body))
		case status != http.StatusOK && status != http.StatusNotFound && status != http.StatusNotImplemented:
			t.Fatalf("%s: GET /backup/destinations through %s = %d %s", when, id, status, redacted(body))
		}
	}
	nothingOf19 := func(when, id string) {
		t.Helper()
		highest, commands := raftLogSchemas(t, c.MetaFile(id, "raft.db"))
		if highest > before || commands == 0 {
			t.Errorf("%s: the Raft log of %s holds %d commands, the highest of schema %d; want some, none above %d", when, id, commands, highest, before)
		}
		if state := schema5MemberOf(t, c.MetaFile(id, "state.db")); state.Schema > before {
			t.Errorf("%s: the state of %s says schema %d, want %d or less", when, id, state.Schema, before)
		}
	}
	// backupsRefused: at level 18 a node of this release makes no
	// destination (503, saying the levels), no plan and no restore, and the
	// destination holds nothing of a repository.
	vault := rig.S3Destination("data", "rolling", 0)
	backupsRefused := func(when, id string) {
		t.Helper()
		status, _, body, err := gridCall(ctx, c, id, root, http.MethodPut, "/backup/destinations/vault", vault)
		if err != nil || status != http.StatusServiceUnavailable || !bytes.Contains(body, []byte("metadata level 18")) {
			t.Fatalf("%s: PUT a destination through %s = %d, %v: want 503 saying level 19 is needed: %s", when, id, status, err, redacted(body))
		}
		for _, call := range []struct {
			method, path string
			body         any
		}{
			{http.MethodPut, "/backup/plans/nightly", map[string]any{"data_destination": "vault", "buckets": []string{"photos"}}},
			{http.MethodPost, "/restores", map[string]any{"kind": "data", "at": time.Now().UTC().Format(time.RFC3339), "mode": "current", "selections": []map[string]any{{"bucket": "photos"}}}},
		} {
			status, _, body, err := gridCall(ctx, c, id, root, call.method, call.path, call.body)
			if err != nil || status < 400 || status == http.StatusInternalServerError {
				t.Fatalf("%s: %s %s through %s = %d, %v: want it refused: %s", when, call.method, call.path, id, status, err, redacted(body))
			}
		}
		listed, err := rig.Dest.S3().ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(clustertest.BackupDestBucket), Prefix: aws.String("rolling/")})
		if err != nil || len(listed.Contents) != 0 {
			t.Fatalf("%s: the destination holds %v, %v: want nothing", when, listed, err)
		}
	}
	// written holds the key of every object put, and its contents.
	written := map[string][]byte{}
	put := func(when, id, key string) {
		t.Helper()
		data := []byte(fmt.Sprintf("%s, through %s: the contents of %s", when, id, key))
		c.Eventually(fmt.Sprintf("%s: PUT %s through %s", when, key, id), 2*time.Minute, func() bool {
			return c.Put(ctx, id, "photos", key, data) == nil
		})
		written[key] = data
	}
	readBack := func(when string) {
		t.Helper()
		for _, id := range nodes {
			for key, want := range written {
				got, err := c.Get(ctx, id, "photos", key)
				if err != nil || !bytes.Equal(got, want) {
					t.Errorf("%s: GET %s through %s = %q, %v; want %q", when, key, id, got, err, want)
				}
			}
		}
	}

	answering("node1")
	if _, err := c.S3("node1").CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("photos")}); err != nil {
		t.Fatalf("CreateBucket photos: %v", err)
	}
	put("at level 18", "node1", "step-a.txt")
	level("node4", before)
	noDestination("at level 18", "node4")
	backupsRefused("at level 18", "node4")
	put("at level 18", "node4", "step-b.txt")
	answering("node4")
	c.Stop("node4")
	nothingOf19("at level 18", "node4")
	c.Restart("node4")
	c.WaitReady("node4")

	for i, id := range voters {
		answering(id)
		c.Stop(id)
		nothingOf19(fmt.Sprintf("upgrade step %d", i), id)
		c.Upgrade(id, "")
		c.WaitReady(id)
		if i < len(voters)-1 {
			step := fmt.Sprintf("upgrade step %d", i)
			level(id, before)
			noDestination(step, id)
			backupsRefused(step, id)
			put(step, id, fmt.Sprintf("step-%d.txt", i))
			readBack(step)
		}
	}
	for _, id := range nodes {
		level(id, mine)
		noDestination(fmt.Sprintf("at level %d", mine), id)
	}
	t.Logf("every node upgraded and at level %d", mine)

	put("at level 19", "node2", "after.txt")
	readBack("at level 19")
	backupsAt19(ctx, t, rig, written)
	answering("node1")
	c.Stop("node1")
	if state := schema5MemberOf(t, c.MetaFile("node1", "state.db")); state.Schema != uint64(mine) {
		t.Errorf("at level 19 the state of node1 says schema %d; want %d", state.Schema, mine)
	}
	if highest, _ := raftLogSchemas(t, c.MetaFile("node1", "raft.db")); highest != mine {
		t.Errorf("at level 19 the Raft log of node1 holds no command above schema %d; want %d", highest, mine)
	}
	c.Restart("node1")
	c.WaitReady("node1")
}

// backupsAt19: at level 19 a destination, a plan, a backup and a restore
// through the admin API, each through another node; the restore, of the
// current state into a new bucket, reads back every object written.
func backupsAt19(ctx context.Context, t *testing.T, rig *clustertest.BackupRig, written map[string][]byte) {
	t.Helper()
	c := rig.Cluster
	// As root, a change saying it is JSON even without a body.
	call := func(id, method, path string, body any, want int, out any) {
		t.Helper()
		status, data, err := c.AdminJSON(ctx, id, method, path, body)
		if err != nil || status != want {
			t.Fatalf("at level 19: %s %s through %s = %d, %v; want %d: %s", method, path, id, status, err, want, redacted(data))
		}
		if out != nil {
			if err := json.Unmarshal(data, out); err != nil {
				t.Fatalf("at level 19: %s %s: %v", method, path, err)
			}
		}
	}
	var made struct {
		RecoveryKey string `json:"recovery_key"`
	}
	call("node2", http.MethodPut, "/backup/destinations/vault", rig.S3Destination("data", "rolling", 0), http.StatusOK, &made)
	if made.RecoveryKey == "" {
		t.Fatal("at level 19: the destination made no repository")
	}
	call("node3", http.MethodPut, "/backup/plans/nightly", map[string]any{"data_destination": "vault", "buckets": []string{"photos"}}, http.StatusOK, nil)
	var run clustertest.BackupRun
	call("node4", http.MethodPost, "/backup/plans/nightly/run", nil, http.StatusAccepted, &run)
	if ended := c.WaitBackup(ctx, t, run.ID, 3*time.Minute); ended.State != "succeeded" || ended.Stats["versions"] != len(written) {
		t.Fatalf("at level 19: the backup ended %s (%s) with %d versions; want succeeded with %d", ended.State, ended.Class, ended.Stats["versions"], len(written))
	}
	var restore clustertest.Restore
	call("node1", http.MethodPost, "/restores", map[string]any{
		"kind": "data", "backup": run.ID, "mode": "current", "selections": []map[string]any{{"bucket": "photos", "target": "photos-restored"}},
	}, http.StatusAccepted, &restore)
	if ended := c.WaitRestore(ctx, t, restore.ID, 3*time.Minute); ended.State != "done" || ended.Stats["versions"] != len(written) {
		t.Fatalf("at level 19: the restore ended %s (%s), %v; want done with %d versions", ended.State, ended.Class, ended.Stats, len(written))
	}
	for key, want := range written {
		if got, err := c.Get(ctx, "node3", "photos-restored", key); err != nil || !bytes.Equal(got, want) {
			t.Errorf("at level 19: photos-restored/%s = %q, %v; want %q", key, got, err, want)
		}
	}
}
