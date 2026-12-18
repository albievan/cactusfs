//go:build integration && rollingupgrade && !windows

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/albievan/cactusfs/internal/adapters/raftmeta"
	"github.com/albievan/cactusfs/test/clustertest"
)

// schema12Commits are the commits whose releases the upgrade to schema 13
// starts from, each with MetadataVersion 12: 0.10.0 (build 429) and 0.10.1
// (build 432), which is deployed. The test is run from each
// (make test-rolling ROLLING_FROM_COMMIT=<commit>).
var schema12Commits = []string{"ca18e29", "3ddece9"}

// schema12Commit is the commit of schema12Commits the image to upgrade from
// was built of, as the environment says; the first when it names none, so
// that rollingFrom says what is missing.
func schema12Commit() string {
	built := os.Getenv(rollingFromCommitEnv)
	for _, commit := range schema12Commits {
		if len(built) >= rollingCommitLength && (strings.HasPrefix(built, commit) || strings.HasPrefix(commit, built)) {
			return commit
		}
	}
	return schema12Commits[0]
}

// belowLevel13 is what a node of this release says of a change it refuses
// because a member of the metadata group does not know entry schema 13, in
// each of the words it has: raftmeta's belowLevel13 (the settings of
// uploads, a user with a limit), the proposer's refusal of an entry of a
// schema the cluster does not write yet, and a leader's refusal of one. A
// 503 is answered without a detail, so the words are read from the node's
// log, by the request ID of the answer.
var belowLevel13 = regexp.MustCompile(`the cluster is at metadata level 12, upload limits are kept from 13|` +
	`this change needs metadata version 13, and a node that only understands version 12 is still a member|` +
	`metadata entry version 13, the cluster is at 12`)

// TestRollingUpgradeFromSchema12ToSchema13 (PLAN AM.9, ADR-0046): a cluster
// of the release of schema 12 (0.10.0 or 0.10.1) is upgraded to this release
// one node at a time, with the binaries themselves. While any member is of
// schema 12 the deployment is at level 12: through node4 and each voter
// already upgraded, reading or setting the default upload limit, and making
// or changing a user with a limit, are each answered 503 and change
// nothing; a user without a limit is made; uploads behave as in the release
// before - a single PUT of 9 MiB is taken. No stopped node's Raft log or
// state holds anything of schema 13. Once all are upgraded, the default is
// set and read back, a user's limit is set, an upload of that user over it
// is refused through every node, and node1's state and log say schema 13.
func TestRollingUpgradeFromSchema12ToSchema13(t *testing.T) {
	old := rollingFrom(t, schema12Commit())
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
	const mine, before = raftmeta.MetadataVersion, 12
	if mine < 13 {
		t.Fatalf("this tree is of metadata version %d: this test is of the upgrade to schema 13 or later", mine)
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
	// heldAt12 says through a node of this release that the deployment
	// keeps to schema 12: each refused for the metadata level, nothing
	// changed; a user without a limit made, and a PUT of 9 MiB taken.
	heldAt12 := func(when, id string) {
		t.Helper()
		bob := userOf(id, "bob")
		for _, request := range []struct {
			method, path string
			body         any
		}{
			{http.MethodGet, "/settings/uploads", nil},
			{http.MethodPut, "/settings/uploads", map[string]any{"default_max_upload_bytes": 8 << 20}},
			{http.MethodPost, "/users", map[string]any{"name": "alice", "roles": []string{"read-write"}, "max_upload_bytes": 32 << 20}},
			{http.MethodPut, "/users/bob", map[string]any{"groups": []string{}, "roles": []string{"read-write"}, "disabled": false, "max_upload_bytes": 1 << 20}},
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
				logged, requestID := loggedError(ctx, t, c, id, body)
				if !belowLevel13.MatchString(logged) {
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
			t.Fatalf("%s: a user without a limit through %s = %d %s", when, id, status, body)
		}
		if err := c.Put(ctx, id, "media", fmt.Sprintf("nine-%d", made), randomBytes(t, 9<<20)); err != nil {
			t.Fatalf("%s: a PUT of 9 MiB through %s: %v, want it taken as in the release before", when, id, err)
		}
		t.Logf("%s, through %s: the upload settings and a user's limit refused for the metadata level; a user without one made, 9 MiB taken", when, id)
	}
	nothingOf13 := func(when, id string) {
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
	if status, body := call("node1", http.MethodPost, "/buckets", map[string]any{"name": "media"}); status != http.StatusCreated {
		t.Fatalf("create media through node1 = %d %s", status, body)
	}
	bobKey, bobSecret, err := gridUser(ctx, c, "node1", root, "bob", map[string]any{"roles": []string{"read-write"}})
	if err != nil {
		t.Fatal(err)
	}
	level("node4", before)
	heldAt12("at level 12", "node4")
	answering("node4")
	c.Stop("node4")
	nothingOf13("at level 12", "node4")
	c.Restart("node4")
	c.WaitReady("node4")

	for i, id := range voters {
		answering(id)
		c.Stop(id)
		nothingOf13(fmt.Sprintf("upgrade step %d", i), id)
		c.Upgrade(id, "")
		c.WaitReady(id)
		if i < len(voters)-1 {
			level(id, before)
			heldAt12(fmt.Sprintf("upgrade step %d", i), id)
		}
	}
	for _, id := range nodes {
		level(id, mine)
	}
	t.Logf("every node upgraded and at level %d", mine)

	// At level 13: the default set and read back, a limit given, and an
	// upload over it refused through every node.
	if status, body := call("node2", http.MethodPut, "/settings/uploads", map[string]any{"default_max_upload_bytes": 8 << 20}); status != http.StatusOK {
		t.Fatalf("the default at level 13 = %d %s, want 200", status, body)
	}
	for _, id := range nodes {
		status, body := call(id, http.MethodGet, "/settings/uploads", nil)
		var settings struct {
			DefaultMaxUploadBytes int64 `json:"default_max_upload_bytes"`
		}
		if err := json.Unmarshal(body, &settings); status != http.StatusOK || err != nil || settings.DefaultMaxUploadBytes != 8<<20 {
			t.Errorf("the default through %s at level 13 = %d %s (%v)", id, status, body, err)
		}
	}
	if status, body := call("node3", http.MethodPut, "/users/bob", map[string]any{
		"groups": []string{}, "roles": []string{"read-write"}, "disabled": false, "max_upload_bytes": 1 << 20,
	}); status != http.StatusOK {
		t.Fatalf("bob given a limit at level 13 = %d %s, want 200", status, body)
	}
	over := randomBytes(t, 2<<20)
	for _, id := range nodes {
		bob := gridS3(c, id, bobKey, bobSecret)
		c.Eventually("bob's 2 MiB to be refused through "+id, 2*time.Minute, func() bool {
			_, err := bob.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("media"), Key: aws.String("over-" + id), Body: bytes.NewReader(over)})
			if err == nil {
				t.Fatalf("bob's 2 MiB through %s was taken over his limit of 1 MiB", id)
			}
			return statusOf(err) == http.StatusBadRequest && apiCode(err) == "EntityTooLarge"
		})
	}
	t.Logf("at level %d: the default set to 8 MiB, bob held to 1 MiB through every node", mine)

	answering("node1")
	c.Stop("node1")
	if state := schema5MemberOf(t, c.MetaFile("node1", "state.db")); state.Schema != uint64(mine) {
		t.Errorf("at level 13 the state of node1 says schema %d; want %d", state.Schema, mine)
	}
	if highest, _ := raftLogSchemas(t, c.MetaFile("node1", "raft.db")); highest != mine {
		t.Errorf("at level 13 the Raft log of node1 holds no command above schema %d; want %d", highest, mine)
	}
	// The way back is closed: the release of schema 12 refuses a state of
	// schema 13 at its start, which the raftmeta tests hold.
	c.Restart("node1")
	c.WaitReady("node1")
}
