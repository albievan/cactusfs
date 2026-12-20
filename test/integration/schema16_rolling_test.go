//go:build integration && rollingupgrade && !windows

package integration_test

import (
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

// schema15Commit is the commit whose binary the upgrade to schema 16 starts
// from: the last of Goal AS (PLAN AS.9), whose MetadataVersion is 15
// (make test-rolling ROLLING_FROM_COMMIT=eab4be3
// ROLLING_TEST=TestRollingUpgradeFromSchema15ToSchema16). No release was
// made of it: 0.13.0 ships schemas 15 and 16 together (PLAN Goal AT,
// Decisions D1), so the upgrade a deployment makes is from 0.12.0, of
// schema 14 - TestRollingUpgradeFromSchema14ToSchema16.
const schema15Commit = "eab4be3"

// belowLevel16 is what a node of this release says of the settings of
// sharing while a member of the metadata group knows entry schema before
// and not 16: the detail of its 503 (ports.BelowLevelError), or a
// proposer's or a leader's refusal of an entry of a schema the cluster does
// not write yet, read from the node's log.
func belowLevel16(before byte) *regexp.Regexp {
	return regexp.MustCompile(fmt.Sprintf(`the cluster is at metadata level %[1]d, files are sent by email from 16|`+
		`this change needs metadata version 16, and a node that only understands version %[1]d is still a member|`+
		`metadata entry version 16, the cluster is at %[1]d`, before))
}

// sharingBody is Settings › Sharing with a link of two hours.
func sharingBody() map[string]any {
	return map[string]any{
		"enabled": true, "link_ttl_minutes": 120, "max_object_bytes": 1 << 30, "max_shares_per_day": 20, "record_retention_days": 90,
	}
}

// TestRollingUpgradeFromSchema15ToSchema16 (PLAN AT.15, ADR-0051): a
// cluster of the binary of schema 15 is upgraded to this release one node
// at a time; see rollToSchema16.
func TestRollingUpgradeFromSchema15ToSchema16(t *testing.T) {
	rollToSchema16(t, schema15Commit, 15)
}

// TestRollingUpgradeFromSchema14ToSchema16 (PLAN AT.15, ADR-0049,
// ADR-0051): the upgrade 0.13.0 makes - a cluster of 0.12.0, of schema 14,
// upgraded to this release one node at a time, past schema 15 to 16. What
// schema 15 adds over the same upgrade is TestRollingUpgradeFromSchema14ToSchema15's,
// run from the same commit to this tree.
func TestRollingUpgradeFromSchema14ToSchema16(t *testing.T) {
	rollToSchema16(t, schema14Commit, 14)
}

// rollToSchema16 upgrades a cluster of the binary of commit, whose
// MetadataVersion is before, to this release one node at a time. While any
// member is of schema before the deployment is at that level: through
// node4 and each voter already upgraded, Settings › Sharing and the list
// of shares are answered 503 for the level, the availability of sharing
// says below-level, and no stopped node's Raft log or state holds anything
// above schema before. Once all are upgraded the settings are kept through
// one node and read through every other, the list answers, and the state
// of a node is of this tree's schema.
func rollToSchema16(t *testing.T, commit string, before byte) {
	t.Helper()
	old := rollingFrom(t, commit)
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
	const mine = raftmeta.MetadataVersion
	below := belowLevel16(before)
	if mine < 16 {
		t.Fatalf("this tree is of metadata version %d: this test is of the upgrade to schema 16 or later", mine)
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
	// heldBelow says through a node of this release that sharing waits for
	// the level.
	heldBelow := func(when, id string) {
		t.Helper()
		for _, call := range []struct {
			method, path string
			body         any
		}{
			{http.MethodPut, "/settings/sharing", sharingBody()},
			{http.MethodGet, "/settings/sharing", nil},
			{http.MethodGet, "/email-shares", nil},
		} {
			what := fmt.Sprintf("%s: %s %s through %s to be refused for the metadata level", when, call.method, call.path, id)
			c.Eventually(what, 2*time.Minute, func() bool {
				status, _, body, err := gridCall(ctx, c, id, root, call.method, call.path, call.body)
				switch {
				case err != nil || status == 0:
					return false
				case status != http.StatusServiceUnavailable:
					t.Fatalf("%s: %s %s through %s = %d %s, want 503 for the metadata level", when, call.method, call.path, id, status, body)
				}
				if below.MatchString(problemDetail(body)) {
					return true
				}
				logged, requestID := loggedError(ctx, t, c, id, body)
				if !below.MatchString(logged) {
					t.Logf("%s: %s %s through %s = 503 (request %q) for another reason, %q: asked again", when, call.method, call.path, id, requestID, logged)
					return false
				}
				return true
			})
		}
		status, _, body, err := gridCall(ctx, c, id, root, http.MethodGet, "/email-shares/availability", nil)
		var available struct {
			Enabled bool   `json:"enabled"`
			Reason  string `json:"reason"`
		}
		if err != nil || status != http.StatusOK || json.Unmarshal(body, &available) != nil || available.Enabled || available.Reason != "below-level" {
			t.Fatalf("%s: the availability through %s = %d %s (%v), want below-level", when, id, status, body, err)
		}
	}
	nothingOf16 := func(when, id string) {
		t.Helper()
		highest, commands := raftLogSchemas(t, c.MetaFile(id, "raft.db"))
		if highest > before || commands == 0 {
			t.Errorf("%s: the Raft log of %s holds %d commands, the highest of schema %d; want some, none above %d", when, id, commands, highest, before)
		}
		if state := schema5MemberOf(t, c.MetaFile(id, "state.db")); state.Schema > uint64(before) {
			t.Errorf("%s: the state of %s says schema %d, want %d or less", when, id, state.Schema, before)
		}
	}

	answering("node1")
	level("node4", int(before))
	heldBelow(fmt.Sprintf("at level %d", before), "node4")
	answering("node4")
	c.Stop("node4")
	nothingOf16(fmt.Sprintf("at level %d", before), "node4")
	c.Restart("node4")
	c.WaitReady("node4")

	for i, id := range voters {
		answering(id)
		c.Stop(id)
		nothingOf16(fmt.Sprintf("upgrade step %d", i), id)
		c.Upgrade(id, "")
		c.WaitReady(id)
		if i < len(voters)-1 {
			level(id, int(before))
			heldBelow(fmt.Sprintf("upgrade step %d", i), id)
		}
	}
	for _, id := range nodes {
		level(id, mine)
	}
	t.Logf("every node upgraded and at level %d", mine)

	if status, _, body, err := gridCall(ctx, c, "node2", root, http.MethodPut, "/settings/sharing", sharingBody()); err != nil || status != http.StatusOK {
		t.Fatalf("the settings of sharing at level 16 = %d %s (%v)", status, body, err)
	}
	for _, id := range nodes {
		c.Eventually("the settings through "+id, time.Minute, func() bool {
			status, _, body, err := gridCall(ctx, c, id, root, http.MethodGet, "/settings/sharing", nil)
			var read struct {
				LinkTTLMinutes int `json:"link_ttl_minutes"`
			}
			return err == nil && status == http.StatusOK && json.Unmarshal(body, &read) == nil && read.LinkTTLMinutes == 120
		})
		if status, _, body, err := gridCall(ctx, c, id, root, http.MethodGet, "/email-shares", nil); err != nil || status != http.StatusOK {
			t.Errorf("the list through %s at level 16 = %d %s (%v)", id, status, body, err)
		}
	}
	answering("node1")
	c.Stop("node1")
	if state := schema5MemberOf(t, c.MetaFile("node1", "state.db")); state.Schema != uint64(mine) {
		t.Errorf("at level 16 the state of node1 says schema %d; want %d", state.Schema, mine)
	}
	if highest, _ := raftLogSchemas(t, c.MetaFile("node1", "raft.db")); highest != mine {
		t.Errorf("at level 16 the Raft log of node1 holds no command above schema %d; want %d", highest, mine)
	}
	c.Restart("node1")
	c.WaitReady("node1")
}
