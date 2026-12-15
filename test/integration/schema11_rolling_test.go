//go:build integration && rollingupgrade && !windows

package integration_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/albievan/cactusfs/internal/adapters/raftmeta"
	"github.com/albievan/cactusfs/test/clustertest"
)

// schema10Commit is the commit whose release the upgrade to schema 11 starts
// from: build 409, whose MetadataVersion is 10.
const schema10Commit = "bd199f4"

// TestRollingUpgradeFromSchema10ToSchema11 (PLAN AJ.12, ADR-0043 item 6): a
// cluster of the release of schema 10 is upgraded to this release one node
// at a time, with the binaries themselves. While any member is of schema 10
// the deployment is at level 10: a bucket still has at most 10 sub-buckets
// (an 11th is refused 409 TooManySubBuckets) and name transformations
// cannot be set (503). Once all are upgraded it is at the level of this
// tree: the 11th sub-bucket is made, the rules are set, an upload is
// copied by them, and the state says this tree's schema.
func TestRollingUpgradeFromSchema10ToSchema11(t *testing.T) {
	old := rollingFrom(t, schema10Commit)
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
	const mine, before = raftmeta.MetadataVersion, 10
	if mine < 11 {
		t.Fatalf("this tree is of metadata version %d: this test is of the upgrade to schema 11 or later", mine)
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
	// call sends a change through a node, waiting out a node that does not
	// answer yet, and returns the status and body of the first answer.
	call := func(id, method, path string, body any) (int, []byte) {
		t.Helper()
		var (
			status int
			answer []byte
		)
		c.Eventually(fmt.Sprintf("%s %s through %s to be answered", method, path, id), 2*time.Minute, func() bool {
			var err error
			status, _, answer, err = gridCall(ctx, c, id, root, method, path, body)
			return err == nil && status != 0
		})
		return status, answer
	}
	rules := map[string]any{"rules": []any{map[string]any{
		"label": "items", "enabled": true, "target_bucket": "catalogue",
		"pattern": map[string]any{"item_length": 6, "item_class": "digits", "sequence_length": 1, "extension": "required"},
	}}}
	// heldAt10 says through an upgraded node that the deployment keeps the
	// rules of schema 10.
	heldAt10 := func(when, id string) {
		t.Helper()
		if status, body := call(id, http.MethodPut, "/buckets/items/subbuckets/sub10", map[string]any{}); status != http.StatusConflict || !strings.Contains(string(body), "TooManySubBuckets") {
			t.Errorf("%s: an 11th sub-bucket through %s = %d %s, want 409 TooManySubBuckets", when, id, status, body)
		}
		if status, body := call(id, http.MethodPut, "/buckets/uploads/transformations", rules); status != http.StatusServiceUnavailable {
			t.Errorf("%s: setting transformations through %s = %d %s, want 503", when, id, status, body)
		}
		t.Logf("%s, through %s: an 11th sub-bucket refused, transformations refused", when, id)
	}

	// Made through a node of the release before: the buckets, and the ten
	// sub-buckets that release allows.
	answering("node1")
	for _, name := range []string{"items", "uploads", "catalogue"} {
		if status, body := call("node1", http.MethodPost, "/buckets", map[string]any{"name": name}); status != http.StatusCreated {
			t.Fatalf("create %s through node1 = %d %s", name, status, body)
		}
	}
	for i := range 10 {
		if status, body := call("node1", http.MethodPut, fmt.Sprintf("/buckets/items/subbuckets/sub%d", i), map[string]any{}); status != http.StatusOK {
			t.Fatalf("sub-bucket %d of items through node1 = %d %s", i, status, body)
		}
	}
	level("node4", before)
	heldAt10("at level 10", "node4")

	for i, id := range voters {
		answering(id)
		c.Stop(id)
		c.Upgrade(id, "")
		c.WaitReady(id)
		if i < len(voters)-1 {
			level(id, before)
			heldAt10(fmt.Sprintf("upgrade step %d", i), id)
		}
	}
	for _, id := range nodes {
		level(id, mine)
	}
	t.Logf("every node upgraded and at level %d", mine)

	// At level 11: the 11th sub-bucket, and more, and the rules.
	for i := 10; i < 12; i++ {
		if status, body := call("node2", http.MethodPut, fmt.Sprintf("/buckets/items/subbuckets/sub%d", i), map[string]any{}); status != http.StatusOK {
			t.Errorf("sub-bucket %d of items at level 11 = %d %s, want 200", i+1, status, body)
		}
	}
	if names, _, err := subBucketNames(ctx, c, "node3", root, "items", "", 1000); err != nil || len(names) != 12 {
		t.Errorf("the sub-buckets of items at level 11: %q (%v), want 12", names, err)
	}
	if status, body := call("node3", http.MethodPut, "/buckets/uploads/transformations", rules); status != http.StatusOK {
		t.Fatalf("setting transformations at level 11 = %d %s, want 200", status, body)
	}
	data := randomBytes(t, 4096)
	if err := c.Put(ctx, "node4", "uploads", "0231231.jpg", data); err != nil {
		t.Fatalf("PutObject uploads/0231231.jpg: %v", err)
	}
	var copied string
	c.Eventually("the upload to be copied into catalogue/023123/", 3*time.Minute, func() bool {
		listed, err := c.S3("node1").ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("catalogue"), Prefix: aws.String("023123/")})
		if err != nil || len(listed.Contents) == 0 {
			return false
		}
		copied = aws.ToString(listed.Contents[0].Key)
		return true
	})
	if !transformCopyKey.MatchString(copied) {
		t.Errorf("the copy's key %q is not <item>/<uuid>.jpg", copied)
	}
	if got, err := gridGet(ctx, c.S3("node2"), "catalogue", copied); err != nil || string(got) != string(data) {
		t.Errorf("the copy %s holds other bytes than its source (%v)", copied, err)
	}
	t.Logf("at level %d: 12 sub-buckets, the rules set, uploads/0231231.jpg copied to catalogue/%s", mine, copied)

	answering("node1")
	c.Stop("node1")
	state := schema5MemberOf(t, c.MetaFile("node1", "state.db"))
	if state.Schema != uint64(mine) {
		t.Errorf("at level 11 the state of node1 says schema %d; want %d", state.Schema, mine)
	}
	// The way back is closed: the release of schema 10 refuses a state of
	// schema 11 at its start, which the raftmeta tests hold; the harness
	// cannot start a node that is to fail.
	c.Restart("node1")
	c.WaitReady("node1")
}
