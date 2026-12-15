//go:build integration && rollingupgrade && !windows

package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/albievan/cactusfs/internal/adapters/raftmeta"
	"github.com/albievan/cactusfs/test/clustertest"
)

// schema8Commit is the commit whose release the upgrade to schema 10 starts
// from: build 403, whose MetadataVersion is 8.
const schema8Commit = "9546745"

// TestRollingUpgradeFromSchema8ToSchema10 (PLAN AG.11, ADR-0041): a cluster
// of the release of schema 8 is upgraded to this release one node at a time,
// with the binaries themselves. While any member is of schema 8 the
// deployment is at level 8: a deletion runs in memory, as before, and no
// member's state holds a stored one. Once all are upgraded it is at the
// level of this tree, a deletion is stored, and the state says this tree's
// schema (the puts of the deletion's objects are of it, ADR-0043).
func TestRollingUpgradeFromSchema8ToSchema10(t *testing.T) {
	old := rollingFrom(t, schema8Commit)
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
	const mine, before = raftmeta.MetadataVersion, 8
	if mine < 10 {
		t.Fatalf("this tree is of metadata version %d: this test is of the upgrade to schema 10 or later", mine)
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
	// deletes empties a bucket through a node of this release and says
	// whether the deletion was stored.
	deletes := func(id, name string) bool {
		t.Helper()
		client := c.S3(id)
		if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(name)}); err != nil {
			t.Fatalf("CreateBucket %s through %s: %v", name, id, err)
		}
		for i := range 20 {
			if err := c.Put(ctx, id, name, fmt.Sprintf("k%02d", i), []byte("x")); err != nil {
				t.Fatalf("Put through %s: %v", id, err)
			}
		}
		status, _, body, err := gridCall(ctx, c, id, root, http.MethodPost, "/buckets/"+name+"/deletions", map[string]any{"all": true})
		if err != nil || status != http.StatusAccepted {
			t.Fatalf("POST /buckets/%s/deletions through %s = %d %s (%v)", name, id, status, body, err)
		}
		var started struct {
			ID      string `json:"id"`
			Durable bool   `json:"durable"`
		}
		if err := json.Unmarshal(body, &started); err != nil {
			t.Fatal(err)
		}
		c.Eventually("the deletion of "+name+" to end", 2*time.Minute, func() bool {
			status, _, body, err := gridCall(ctx, c, id, root, http.MethodGet, "/activities/"+started.ID, nil)
			return err == nil && status == http.StatusOK && strings.Contains(string(body), `"state":"done"`)
		})
		return started.Durable
	}
	notStored := func(when, id string) {
		t.Helper()
		state := schema5MemberOf(t, c.MetaFile(id, "state.db"))
		if state.Schema > before || slices.Contains(state.Buckets, "activities") {
			t.Errorf("%s: the state of %s says schema %d and holds %v; want %d or less, and no activities", when, id, state.Schema, state.Buckets, before)
		}
	}

	level("node4", before)
	if deletes("node4", "level-eight") {
		t.Error("a deletion at level 8 was stored")
	}
	answering("node4")
	c.Stop("node4")
	notStored("at level 8", "node4")
	c.Restart("node4")
	c.WaitReady("node4")

	for i, id := range voters {
		answering(id)
		c.Stop(id)
		notStored(fmt.Sprintf("upgrade step %d", i), id)
		c.Upgrade(id, "")
		c.WaitReady(id)
		if i < len(voters)-1 {
			level(id, before)
			if deletes(id, fmt.Sprintf("still-eight-%d", i)) {
				t.Errorf("a deletion through %s was stored while a member of schema 8 remains", id)
			}
		}
	}
	for _, id := range nodes {
		level(id, mine)
	}
	if !deletes("node2", "level-ten") {
		t.Error("a deletion at level 10 was not stored")
	}
	answering("node1")
	c.Stop("node1")
	state := schema5MemberOf(t, c.MetaFile("node1", "state.db"))
	if state.Schema != uint64(mine) || !slices.Contains(state.Buckets, "activities") {
		t.Errorf("at level 10 the state of node1 says schema %d and holds %v; want %d, with activities", state.Schema, state.Buckets, mine)
	}
	// The way back is closed: the release of schema 8 refuses a state of
	// schema 10 at its start ("unsupported format version: metadata state
	// schema"), which TestAStateOfSchema10IsOpenedOnlyByABinaryOfSchema10
	// holds; the harness cannot start a node that is to fail.
	c.Restart("node1")
	c.WaitReady("node1")
}
