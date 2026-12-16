//go:build integration && rollingupgrade && !windows

package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"

	"github.com/albievan/cactusfs/internal/adapters/raftmeta"
	"github.com/albievan/cactusfs/test/clustertest"
)

// schema11Commit is the commit whose release the upgrade to schema 12 starts
// from: 0.9.0, build 414, whose MetadataVersion is 11.
const schema11Commit = "9db867e"

// schema12CopyKey is the shape of a copy's key under the target sub-bucket
// a/b at level 12 (ADR-0045).
var schema12CopyKey = regexp.MustCompile(`^a/b/023123/[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\.jpg$`)

// belowLevel12 is what a node of this release says of a change it refuses
// because a member of the metadata group does not know entry schema 12,
// in each of the three words it has: raftmeta's belowLevel12 (the settings
// of sub-buckets, a rule into a sub-bucket), the proposer's refusal of an
// entry of a schema the cluster does not write yet (a nested sub-bucket),
// and a leader's refusal of one (aboveLevel). A 503 is answered without a
// detail (adminapi tells the caller nothing of an outage), so the words are
// read from the node's log, by the request ID of the answer.
var belowLevel12 = regexp.MustCompile(`the cluster is at metadata level 11, sub-buckets nest from 12|` +
	`this change needs metadata version 12, and a node that only understands version 11 is still a member|` +
	`metadata entry version 12, the cluster is at 11`)

// loggedError returns the error a node logged for the request whose
// problem+json answer is body, waiting for its log to hold it, and the
// request ID; "" when the answer names no request.
func loggedError(ctx context.Context, t *testing.T, c *clustertest.Cluster, id string, body []byte) (logged, requestID string) {
	t.Helper()
	var answer struct {
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(body, &answer); err != nil || answer.RequestID == "" {
		return "", ""
	}
	c.Eventually(fmt.Sprintf("%s to log request %s", id, answer.RequestID), time.Minute, func() bool {
		for line := range strings.SplitSeq(c.LogsContext(ctx, id), "\n") {
			at := strings.IndexByte(line, '{')
			if at < 0 || !strings.Contains(line, answer.RequestID) {
				continue
			}
			var record struct {
				RequestID string `json:"request_id"`
				Error     string `json:"error"`
			}
			if json.Unmarshal([]byte(line[at:]), &record) == nil && record.RequestID == answer.RequestID && record.Error != "" {
				logged = record.Error
				return true
			}
		}
		return false
	})
	return logged, answer.RequestID
}

// raftLogSchemas reads the Raft log a stopped node left in its volume and
// returns the highest entry schema of its commands and how many commands it
// holds. The first byte of a command is its entry schema (raftmeta's
// encodeEntry). The file is read from a copy, so the volume is not changed.
func raftLogSchemas(t *testing.T, log []byte) (highest byte, commands int) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "raft.db")
	if err := os.WriteFile(path, log, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := raftboltdb.New(raftboltdb.Options{Path: path})
	if err != nil {
		t.Fatalf("open the Raft log: %v", err)
	}
	defer func() { _ = store.Close() }()
	first, err := store.FirstIndex()
	if err != nil {
		t.Fatalf("the first index of the Raft log: %v", err)
	}
	last, err := store.LastIndex()
	if err != nil {
		t.Fatalf("the last index of the Raft log: %v", err)
	}
	for i := first; i <= last && i > 0; i++ {
		var entry raft.Log
		if err := store.GetLog(i, &entry); err != nil {
			if errors.Is(err, raft.ErrLogNotFound) {
				continue
			}
			t.Fatalf("entry %d of the Raft log: %v", i, err)
		}
		if entry.Type != raft.LogCommand || len(entry.Data) == 0 {
			continue
		}
		commands++
		highest = max(highest, entry.Data[0])
	}
	return highest, commands
}

// TestRollingUpgradeFromSchema11ToSchema12 (PLAN AK.8, ADR-0039, ADR-0045):
// a cluster of the release of schema 11 (0.9.0) is upgraded to this release
// one node at a time, with the binaries themselves. While any member is of
// schema 11 the deployment is at level 11: through a node of this release a
// nested sub-bucket, the settings of sub-buckets and a rule into a
// sub-bucket are each answered 503, and no node's Raft log or state holds
// anything of schema 12. Once all are upgraded it is at the level of this
// tree: all three are made, an upload is copied under the target
// sub-bucket, and the state and the log say schema 12.
func TestRollingUpgradeFromSchema11ToSchema12(t *testing.T) {
	old := rollingFrom(t, schema11Commit)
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
	const mine, before = raftmeta.MetadataVersion, 11
	if mine < 12 {
		t.Fatalf("this tree is of metadata version %d: this test is of the upgrade to schema 12 or later", mine)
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
	// call sends a request through a node, waiting out a node that does not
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
		"label": "items", "enabled": true, "target_bucket": "catalogue", "target_sub_bucket": "a/b",
		"pattern": map[string]any{"item_length": 6, "item_class": "digits", "sequence_length": 1, "extension": "required"},
	}}}
	// heldAt11 says through a node of this release that the deployment keeps
	// to schema 11: each of the four is answered 503 for the metadata level.
	// A 503 for anything else - an election, a node still catching up - is
	// asked again; any other answer fails.
	heldAt11 := func(when, id string) {
		t.Helper()
		for _, request := range []struct {
			method, path string
			body         any
		}{
			{http.MethodPut, nestedPath("catalogue", "a/b"), map[string]any{}},
			{http.MethodGet, "/settings/sub-buckets", nil},
			{http.MethodPut, "/settings/sub-buckets", map[string]any{"max_depth": 4}},
			{http.MethodPut, "/buckets/uploads/transformations", rules},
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
				if !belowLevel12.MatchString(logged) {
					t.Logf("%s: %s %s through %s = 503 (request %q) for another reason, %q: asked again", when, request.method, request.path, id, requestID, logged)
					return false
				}
				return true
			})
		}
		t.Logf("%s, through %s: a nested sub-bucket, the settings of sub-buckets and a rule into a sub-bucket refused for the metadata level", when, id)
	}
	// keptBy reads the rules of uploads through a node.
	keptBy := func(id string) []map[string]any {
		t.Helper()
		status, body := call(id, http.MethodGet, "/buckets/uploads/transformations", nil)
		var kept struct {
			Rules []map[string]any `json:"rules"`
		}
		if err := json.Unmarshal(body, &kept); status != http.StatusOK || err != nil {
			t.Fatalf("the rules of uploads through %s = %d %s (%v)", id, status, body, err)
		}
		return kept.Rules
	}
	// nothingOf12 reads the log and the state a stopped node left: neither
	// holds anything of schema 12.
	nothingOf12 := func(when, id string) {
		t.Helper()
		highest, commands := raftLogSchemas(t, c.MetaFile(id, "raft.db"))
		if highest > before || commands == 0 {
			t.Errorf("%s: the Raft log of %s holds %d commands, the highest of schema %d; want some, none above %d", when, id, commands, highest, before)
		}
		if state := schema5MemberOf(t, c.MetaFile(id, "state.db")); state.Schema > before {
			t.Errorf("%s: the state of %s says schema %d, want %d or less", when, id, state.Schema, before)
		}
	}

	// Made through a node of the release before: the buckets, and the
	// sub-bucket a of the first level, which schema 11 has.
	answering("node1")
	for _, name := range []string{"uploads", "catalogue"} {
		if status, body := call("node1", http.MethodPost, "/buckets", map[string]any{"name": name}); status != http.StatusCreated {
			t.Fatalf("create %s through node1 = %d %s", name, status, body)
		}
	}
	if status, body := call("node1", http.MethodPut, "/buckets/catalogue/subbuckets/a", map[string]any{}); status != http.StatusOK {
		t.Fatalf("the sub-bucket a of catalogue through node1 = %d %s", status, body)
	}
	level("node4", before)
	heldAt11("at level 11", "node4")
	// A node of the release before knows no target sub-bucket: it keeps the
	// rule as one into the bucket itself and answers 200 (README, the upgrade
	// to schema 12; ADR-0045). So such a rule is set only once
	// /settings/sub-buckets answers 200; the console checks what was kept.
	if status, body := call("node1", http.MethodPut, "/buckets/uploads/transformations", rules); status != http.StatusOK {
		t.Fatalf("a rule into catalogue/a/b through node1 of the release before = %d %s, want 200", status, body)
	}
	for _, id := range []string{"node1", "node4"} {
		kept := keptBy(id)
		if len(kept) != 1 || kept[0]["target_bucket"] != "catalogue" {
			t.Fatalf("at level 11 the rules of uploads through %s: %v, want the one into catalogue", id, kept)
		}
		if target, ok := kept[0]["target_sub_bucket"]; ok {
			t.Errorf("at level 11 the rule through %s keeps the target sub-bucket %v: the release before was to ignore it", id, target)
		}
	}
	t.Logf("at level 11 a rule into catalogue/a/b through node1 of the release before was kept into catalogue itself")
	answering("node4")
	c.Stop("node4")
	nothingOf12("at level 11", "node4")
	c.Restart("node4")
	c.WaitReady("node4")

	for i, id := range voters {
		answering(id)
		c.Stop(id)
		nothingOf12(fmt.Sprintf("upgrade step %d", i), id)
		c.Upgrade(id, "")
		c.WaitReady(id)
		if i < len(voters)-1 {
			level(id, before)
			heldAt11(fmt.Sprintf("upgrade step %d", i), id)
		}
	}
	for _, id := range nodes {
		level(id, mine)
	}
	t.Logf("every node upgraded and at level %d", mine)

	// At level 12: the three are made, and the rule copies.
	if status, body := call("node2", http.MethodPut, nestedPath("catalogue", "a/b"), map[string]any{}); status != http.StatusOK {
		t.Errorf("the nested sub-bucket a/b at level 12 = %d %s, want 200", status, body)
	}
	if names, _, err := subBucketChildren(ctx, c, "node3", root, "catalogue", "a", "", 1000); err != nil || len(names) != 1 || names[0] != "b" {
		t.Errorf("the sub-buckets inside catalogue/a at level 12: %q (%v), want b", names, err)
	}
	if status, body := call("node3", http.MethodPut, "/settings/sub-buckets", map[string]any{"max_depth": 4}); status != http.StatusOK {
		t.Errorf("the settings of sub-buckets at level 12 = %d %s, want 200", status, body)
	}
	if depth, err := subBucketDepth(ctx, c, "node1", root); err != nil || depth != 4 {
		t.Errorf("the depth through node1 at level 12 = %d (%v), want 4", depth, err)
	}
	status, body := call("node4", http.MethodPut, "/buckets/uploads/transformations", rules)
	if status != http.StatusOK {
		t.Fatalf("a rule into catalogue/a/b at level 12 = %d %s, want 200", status, body)
	}
	var kept struct {
		Rules []struct {
			TargetSubBucket string `json:"target_sub_bucket"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(body, &kept); err != nil || len(kept.Rules) != 1 || kept.Rules[0].TargetSubBucket != "a/b" {
		t.Errorf("the rule as it is kept: %s (%v)", body, err)
	}
	data := randomBytes(t, 4096)
	if err := c.Put(ctx, "node1", "uploads", "0231231.jpg", data); err != nil {
		t.Fatalf("PutObject uploads/0231231.jpg: %v", err)
	}
	var copied string
	c.Eventually("the upload to be copied into catalogue/a/b/023123/", 3*time.Minute, func() bool {
		listed, err := c.S3("node2").ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("catalogue"), Prefix: aws.String("a/b/023123/")})
		if err != nil || len(listed.Contents) == 0 {
			return false
		}
		copied = aws.ToString(listed.Contents[0].Key)
		return true
	})
	if !schema12CopyKey.MatchString(copied) {
		t.Errorf("the copy's key %q is not a/b/<item>/<uuid>.jpg", copied)
	}
	if got, err := gridGet(ctx, c.S3("node3"), "catalogue", copied); err != nil || string(got) != string(data) {
		t.Errorf("the copy %s holds other bytes than its source (%v)", copied, err)
	}
	t.Logf("at level %d: catalogue/a/b made, the depth set to 4, uploads/0231231.jpg copied to catalogue/%s", mine, copied)

	answering("node1")
	c.Stop("node1")
	if state := schema5MemberOf(t, c.MetaFile("node1", "state.db")); state.Schema != uint64(mine) {
		t.Errorf("at level 12 the state of node1 says schema %d; want %d", state.Schema, mine)
	}
	if highest, _ := raftLogSchemas(t, c.MetaFile("node1", "raft.db")); highest != mine {
		t.Errorf("at level 12 the Raft log of node1 holds no command above schema %d; want %d", highest, mine)
	}
	// The way back is closed: the release of schema 11 refuses a state of
	// schema 12 at its start, which the raftmeta tests hold; the harness
	// cannot start a node that is to fail.
	c.Restart("node1")
	c.WaitReady("node1")
}
