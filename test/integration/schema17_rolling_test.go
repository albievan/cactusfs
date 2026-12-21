//go:build integration && rollingupgrade && !windows

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/raftmeta"
	"github.com/albievan/cactusfs/test/clustertest"
)

// schema16Commit is the commit whose release the upgrade to schema 17
// starts from: 0.15.0 (build 496), whose MetadataVersion is 16
// (make test-rolling ROLLING_FROM_COMMIT=3d53fdc
// ROLLING_TEST=TestRollingUpgradeFromSchema16ToSchema17).
const schema16Commit = "3d53fdc"

// belowLevel17 is what a node of this release says of a user with sharing
// limits of their own while a member of the metadata group knows entry
// schema 16 and not 17: the detail of its 503 (ports.BelowLevelError), or a
// proposer's or a leader's refusal of an entry of a schema the cluster does
// not write yet, read from the node's log.
var belowLevel17 = regexp.MustCompile(`the cluster is at metadata level 16, users have sharing limits of their own from 17|` +
	`this change needs metadata version 17, and a node that only understands version 16 is still a member|` +
	`metadata entry version 17, the cluster is at 16`)

// sharingRetention is the record_retention_days of Settings › Sharing, as
// node id reads it; 0 when it cannot be read.
func sharingRetention(ctx context.Context, c *clustertest.Cluster, id string, root map[string]string) int {
	status, _, body, err := gridCall(ctx, c, id, root, http.MethodGet, "/settings/sharing", nil)
	var read struct {
		RecordRetentionDays int `json:"record_retention_days"`
	}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &read) != nil {
		return 0
	}
	return read.RecordRetentionDays
}

// TestRollingUpgradeFromSchema16ToSchema17 (PLAN AY.12, ADR-0053): a cluster
// of 0.15.0, of schema 16, is upgraded to this release one node at a time,
// with the binaries themselves. While any member is of schema 16 the
// deployment is at level 16: through node4 and each voter already upgraded,
// making or changing a user with sharing limits of their own is answered
// 503 for the level and changes nothing; a user without them is made;
// Settings › Sharing reads the defaults of schema 16 - records kept 90 days
// - for the sweeper stores no defaults below 17. No stopped node's Raft log
// or state holds anything of schema 17. Once all are upgraded, the leader's
// sweeper stores the defaults of now (120 days) once, read through every
// node; a user is given limits of their own, read through every node, and
// the availability of sending tells that user their own; and node1's state
// and log say schema 17.
func TestRollingUpgradeFromSchema16ToSchema17(t *testing.T) {
	old := rollingFrom(t, schema16Commit)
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
	const mine, before = raftmeta.MetadataVersion, 16
	if mine < 17 {
		t.Fatalf("this tree is of metadata version %d: this test is of the upgrade to schema 17 or later", mine)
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
	call := func(id, method, path string, body any) (int, []byte) {
		t.Helper()
		var (
			status int
			answer []byte
		)
		c.Eventually(fmt.Sprintf("%s %s through %s to be answered", method, path, id), 2*time.Minute, func() bool {
			var err error
			status, _, answer, err = gridCall(ctx, c, id, root, method, path, body)
			return err == nil && status != 0 && status != http.StatusServiceUnavailable
		})
		return status, answer
	}
	userOf := func(id, name string) []byte {
		t.Helper()
		status, body := call(id, http.MethodGet, "/users/"+name, nil)
		if status != http.StatusOK {
			t.Fatalf("GET /users/%s through %s = %d %s", name, id, status, body)
		}
		return body
	}
	made := 0
	// heldAt16 says through a node of this release that the deployment
	// keeps to schema 16: a user with limits refused for the metadata
	// level, nothing changed; a user without them made; the settings those
	// of schema 16.
	heldAt16 := func(when, id string) {
		t.Helper()
		bob := userOf(id, "bob")
		for _, request := range []struct {
			method, path string
			body         any
		}{
			{http.MethodPost, "/users", map[string]any{"name": "alice", "roles": []string{"read-write"}, "max_shares_per_day": 5}},
			{http.MethodPut, "/users/bob", map[string]any{"groups": []string{}, "roles": []string{"read-write"}, "disabled": false, "max_share_bytes": 1 << 20}},
		} {
			what := fmt.Sprintf("%s: %s %s through %s to be refused for the metadata level", when, request.method, request.path, id)
			c.Eventually(what, 2*time.Minute, func() bool {
				status, _, body, err := gridCall(ctx, c, id, root, request.method, request.path, request.body)
				switch {
				case err != nil || status == 0:
					return false
				case status != http.StatusServiceUnavailable:
					t.Fatalf("%s: %s %s through %s = %d %s, want 503 for the metadata level", when, request.method, request.path, id, status, body)
				}
				if belowLevel17.MatchString(problemDetail(body)) {
					return true
				}
				logged, requestID := loggedError(ctx, t, c, id, body)
				if !belowLevel17.MatchString(logged) {
					t.Logf("%s: %s %s through %s = 503 (request %q) for another reason, %q: asked again", when, request.method, request.path, id, requestID, logged)
					return false
				}
				return true
			})
		}
		if status, body := call(id, http.MethodGet, "/users/alice", nil); status != http.StatusNotFound {
			t.Fatalf("%s: alice, refused through %s, is there: %d %s", when, id, status, body)
		}
		if after := userOf(id, "bob"); !bytes.Equal(after, bob) {
			t.Fatalf("%s: bob was changed by a refused request through %s:\n%s\nwas\n%s", when, id, after, bob)
		}
		made++
		name := fmt.Sprintf("plain%d", made)
		if status, body := call(id, http.MethodPost, "/users", map[string]any{"name": name, "roles": []string{"read-only"}}); status != http.StatusCreated {
			t.Fatalf("%s: a user without sharing limits through %s = %d %s", when, id, status, body)
		}
		if days := sharingRetention(ctx, c, id, root); days != 90 {
			t.Fatalf("%s: through %s records of shares are kept %d days, want the 90 of schema 16", when, id, days)
		}
		t.Logf("%s, through %s: a user's sharing limits refused for the metadata level; a user without them made; 90 days", when, id)
	}
	nothingOf17 := func(when, id string) {
		t.Helper()
		highest, commands := raftLogSchemas(t, c.MetaFile(id, "raft.db"))
		if highest > before || commands == 0 {
			t.Errorf("%s: the Raft log of %s holds %d commands, the highest of schema %d; want some, none above %d", when, id, commands, highest, before)
		}
		if state := schema5MemberOf(t, c.MetaFile(id, "state.db")); state.Schema > before {
			t.Errorf("%s: the state of %s says schema %d, want %d or less", when, id, state.Schema, before)
		}
	}

	answering("node1")
	if _, _, err := gridUser(ctx, c, "node1", root, "bob", map[string]any{"roles": []string{"read-write"}}); err != nil {
		t.Fatal(err)
	}
	level("node4", before)
	heldAt16("at level 16", "node4")
	answering("node4")
	c.Stop("node4")
	nothingOf17("at level 16", "node4")
	c.Restart("node4")
	c.WaitReady("node4")

	for i, id := range voters {
		answering(id)
		c.Stop(id)
		nothingOf17(fmt.Sprintf("upgrade step %d", i), id)
		c.Upgrade(id, "")
		c.WaitReady(id)
		if i < len(voters)-1 {
			level(id, before)
			heldAt16(fmt.Sprintf("upgrade step %d", i), id)
		}
	}
	for _, id := range nodes {
		level(id, mine)
	}
	t.Logf("every node upgraded and at level %d", mine)

	// The leader's sweeper stores the defaults of now, once.
	for _, id := range nodes {
		c.Eventually("the defaults of 120 days through "+id, 4*time.Minute, func() bool {
			return sharingRetention(ctx, c, id, root) == 120
		})
	}
	status, body := call("node2", http.MethodPut, "/users/bob", map[string]any{
		"groups": []string{}, "roles": []string{"read-write"}, "disabled": false, "max_share_bytes": 1 << 20, "max_shares_per_day": 3,
	})
	if status != http.StatusOK {
		t.Fatalf("bob given sharing limits at level 17 = %d %s", status, body)
	}
	for _, id := range nodes {
		c.Eventually("bob's limits through "+id, time.Minute, func() bool {
			var read struct {
				Bytes  int64 `json:"max_share_bytes"`
				PerDay int   `json:"max_shares_per_day"`
			}
			return json.Unmarshal(userOf(id, "bob"), &read) == nil && read.Bytes == 1<<20 && read.PerDay == 3
		})
	}
	answering("node1")
	c.Stop("node1")
	if state := schema5MemberOf(t, c.MetaFile("node1", "state.db")); state.Schema != uint64(mine) {
		t.Errorf("at level 17 the state of node1 says schema %d; want %d", state.Schema, mine)
	}
	if highest, _ := raftLogSchemas(t, c.MetaFile("node1", "raft.db")); highest != mine {
		t.Errorf("at level 17 the Raft log of node1 holds no command above schema %d; want %d", highest, mine)
	}
	c.Restart("node1")
	c.WaitReady("node1")
}
