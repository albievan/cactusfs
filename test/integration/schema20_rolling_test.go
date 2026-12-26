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

// schema19Commit is the commit whose release the upgrade to schema 20
// starts from: 0.23.0, the last release whose MetadataVersion is 19, as
// cactusfs-only runs it (make test-rolling ROLLING_FROM_COMMIT=aa6fbfc2
// ROLLING_TEST=TestRollingUpgradeFromSchema19ToSchema20).
const schema19Commit = "aa6fbfc2"

// throttleDocument is a whole document of throttling settings, at
// revision, that limits the bucket photos far above what the test sends:
// nothing the test does is held back.
func throttleDocument(revision int) map[string]any {
	limit := map[string]any{"rate_milli": 0}
	return map[string]any{
		"revision": revision, "enabled": true, "mode": "divided",
		"defaults": map[string]any{"user": limit, "access_key": limit, "address": limit, "bucket": limit},
		"queue":    map[string]any{"enabled": false, "max_wait_ms": 5000, "depth": 64, "node_capacity": 1024},
		"entries":  []map[string]any{{"scope": "bucket", "key": "photos", "rate_milli": 10_000_000}},
	}
}

// TestRollingUpgradeFromSchema19ToSchema20 (PLAN BR.6; ADR-0059 item 36): a
// cluster of 0.23.0, of schema 19, is upgraded to this release one node at
// a time, with the binaries themselves. While any member is of schema 19
// the deployment is at level 19: objects are written through every node,
// old and new, and read back through every other; a node of this release
// refuses the throttling settings - 503 saying the levels - and enforces
// nothing; no stopped node's Raft log or state holds anything of schema 20.
// Once all are upgraded every node says level 20; the settings are put at
// revision 0 through one node and read back at revision 1 through another,
// every node applies them, an object put then makes node1's state and log
// say 20, and every object put at any step reads back the same through
// every node.
func TestRollingUpgradeFromSchema19ToSchema20(t *testing.T) {
	old := rollingFrom(t, schema19Commit)
	nodes, voters := clustertest.Nodes, clustertest.Nodes[:3]
	images := map[string]string{}
	for _, id := range voters {
		images[id] = old
	}
	c := clustertest.Start(t, clustertest.Options{Images: images})
	if c.ImageOf("node4") == old {
		t.Fatalf("the image under test is %s, the image of the release before: nothing would be upgraded", old)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()
	root := gridBearer(c.AccessKey, c.SecretKey)
	const mine, before = raftmeta.MetadataVersion, 19
	if mine < 20 {
		t.Fatalf("this tree is of metadata version %d: this test is of the upgrade to schema 20 or later", mine)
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
	// throttlingRefused: at level 19 a node of this release keeps no
	// throttling settings (503, saying the levels) and reads the built-in
	// document, which enforces nothing.
	throttlingRefused := func(when, id string) {
		t.Helper()
		status, _, body, err := gridCall(ctx, c, id, root, http.MethodPut, "/settings/throttling", throttleDocument(0))
		if err != nil || status != http.StatusServiceUnavailable || !bytes.Contains(body, []byte("metadata level 19")) {
			t.Fatalf("%s: PUT /settings/throttling through %s = %d, %v: want 503 saying level 20 is needed: %s", when, id, status, err, redacted(body))
		}
		status, _, body, err = gridCall(ctx, c, id, root, http.MethodGet, "/settings/throttling", nil)
		var got struct {
			Revision int64 `json:"revision"`
			Enabled  bool  `json:"enabled"`
		}
		if err != nil || status != http.StatusOK || json.Unmarshal(body, &got) != nil || got.Revision != 0 || got.Enabled {
			t.Fatalf("%s: GET /settings/throttling through %s = %d, %v: want the built-in document: %s", when, id, status, err, redacted(body))
		}
	}
	nothingOf20 := func(when, id string) {
		t.Helper()
		highest, commands := raftLogSchemas(t, c.MetaFile(id, "raft.db"))
		if highest > before || commands == 0 {
			t.Errorf("%s: the Raft log of %s holds %d commands, the highest of schema %d; want some, none above %d", when, id, commands, highest, before)
		}
		if state := schema5MemberOf(t, c.MetaFile(id, "state.db")); state.Schema > before {
			t.Errorf("%s: the state of %s says schema %d, want %d or less", when, id, state.Schema, before)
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
	put("at level 19", "node1", "step-a.txt")
	level("node4", before)
	throttlingRefused("at level 19", "node4")
	put("at level 19", "node4", "step-b.txt")
	answering("node4")
	c.Stop("node4")
	nothingOf20("at level 19", "node4")
	c.Restart("node4")
	c.WaitReady("node4")

	for i, id := range voters {
		answering(id)
		c.Stop(id)
		nothingOf20(fmt.Sprintf("upgrade step %d", i), id)
		c.Upgrade(id, "")
		c.WaitReady(id)
		if i < len(voters)-1 {
			step := fmt.Sprintf("upgrade step %d", i)
			level(id, before)
			throttlingRefused(step, id)
			put(step, id, fmt.Sprintf("step-%d.txt", i))
			readBack(step)
		}
	}
	for _, id := range nodes {
		level(id, mine)
	}
	t.Logf("every node upgraded and at level %d", mine)

	throttlingAt20(ctx, t, c)
	put("at level 20", "node2", "after.txt")
	readBack("at level 20")
	answering("node1")
	c.Stop("node1")
	if state := schema5MemberOf(t, c.MetaFile("node1", "state.db")); state.Schema != uint64(mine) {
		t.Errorf("at level 20 the state of node1 says schema %d; want %d", state.Schema, mine)
	}
	if highest, _ := raftLogSchemas(t, c.MetaFile("node1", "raft.db")); highest != mine {
		t.Errorf("at level 20 the Raft log of node1 holds no command above schema %d; want %d", highest, mine)
	}
	c.Restart("node1")
	c.WaitReady("node1")
}

// throttlingAt20: at level 20 the settings are put at revision 0 through
// node2, read back at revision 1 through node3, a put of the revision that
// moved is a conflict, and every node applies them within seconds, as the
// status of each says.
func throttlingAt20(ctx context.Context, t *testing.T, c *clustertest.Cluster) {
	t.Helper()
	call := func(id, method, path string, body any, want int, out any) {
		t.Helper()
		status, data, err := c.AdminJSON(ctx, id, method, path, body)
		if err != nil || status != want {
			t.Fatalf("at level 20: %s %s through %s = %d, %v; want %d: %s", method, path, id, status, err, want, redacted(data))
		}
		if out != nil {
			if err := json.Unmarshal(data, out); err != nil {
				t.Fatalf("at level 20: %s %s: %v", method, path, err)
			}
		}
	}
	var kept struct {
		Revision int64 `json:"revision"`
		Enabled  bool  `json:"enabled"`
		Entries  []struct {
			Key    string `json:"key"`
			Exists *bool  `json:"exists"`
		} `json:"entries"`
	}
	call("node2", http.MethodPut, "/settings/throttling", throttleDocument(0), http.StatusOK, &kept)
	if kept.Revision != 1 || !kept.Enabled {
		t.Fatalf("at level 20: the settings were kept at %+v", kept)
	}
	call("node3", http.MethodGet, "/settings/throttling", nil, http.StatusOK, &kept)
	if kept.Revision != 1 || len(kept.Entries) != 1 || kept.Entries[0].Key != "photos" || kept.Entries[0].Exists == nil || !*kept.Entries[0].Exists {
		t.Fatalf("at level 20: through node3 the settings are %+v", kept)
	}
	call("node4", http.MethodPut, "/settings/throttling", throttleDocument(0), http.StatusConflict, nil)
	c.Eventually("every node to apply revision 1", time.Minute, func() bool {
		var status struct {
			Nodes []struct {
				Node     string `json:"node"`
				Revision int64  `json:"revision"`
				Gateways int    `json:"gateways"`
			} `json:"nodes"`
			Unanswered []string `json:"unanswered"`
		}
		got, data, err := c.AdminJSON(ctx, "node1", http.MethodGet, "/throttling/status", nil)
		if err != nil || got != http.StatusOK || json.Unmarshal(data, &status) != nil || len(status.Unanswered) != 0 || len(status.Nodes) != len(clustertest.Nodes) {
			return false
		}
		for _, n := range status.Nodes {
			if n.Revision != 1 || n.Gateways != len(clustertest.Nodes) {
				return false
			}
		}
		return true
	})
}
