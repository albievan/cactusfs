//go:build integration && rollingupgrade && !windows

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/albievan/cactusfs/internal/adapters/raftmeta"
	"github.com/albievan/cactusfs/test/clustertest"
)

// schema14Commit is the commit whose release the upgrade to schema 15
// starts from: 0.12.0 (build 456, PLAN AP.12), whose MetadataVersion is 14
// (make test-rolling ROLLING_FROM_COMMIT=c8ff36f
// ROLLING_TEST=TestRollingUpgradeFromSchema14ToSchema15).
const schema14Commit = "c8ff36f"

// belowLevel15 is what a node of this release says of a rule set of version
// 4 while a member of the metadata group does not know entry schema 15: the
// detail of its 503 (ports.BelowLevelError), or a proposer's or a leader's
// refusal of an entry of a schema the cluster does not write yet, read from
// the node's log.
var belowLevel15 = regexp.MustCompile(`the cluster is at metadata level 14, name builders, target templates and numbered copies of transformations from 15|` +
	`this change needs metadata version 15, and a node that only understands version 14 is still a member|` +
	`metadata entry version 15, the cluster is at 14`)

// The buckets of the numbered rule (PLAN Goal AS): the source, whose
// folders below photos/ are the items, and the target its copies go to as
// <item>/<item>_<n:4>.<ext>.
const (
	numberedSource = "numbered-uploads"
	numberedTarget = "numbered-catalogue"
)

// numberedRuleBody is the body of PUT /buckets/numbered-uploads/transformation-rules:
// a rule of a name builder that takes the item from the folder, leaves
// nested sub-buckets out, and numbers its copies - a document of version 4,
// which needs metadata level 15.
func numberedRuleBody() map[string]any {
	return map[string]any{"rules": []any{map[string]any{
		"label": "numbered", "enabled": true,
		"scope": map[string]any{"prefix": "photos/", "exclude_nested": true},
		"name": map[string]any{
			"parts":     []any{map[string]any{"rest": true, "class": "any", "role": "ignore"}},
			"extension": "optional", "item_from": "folder",
		},
		"target": map[string]any{"bucket": numberedTarget, "template": "{item}/{item}_{n:4}.{ext}"},
	}}}
}

// legacyRuleBody is Albie's example through the form of the rules before
// version 4, into the same target: what 0.12.0 sets and reads.
func legacyRuleBody() map[string]any {
	return map[string]any{"rules": []any{map[string]any{
		"label": "items", "enabled": true, "target_bucket": numberedTarget,
		"pattern": map[string]any{"item_length": 6, "item_class": "digits", "sequence_length": 1, "extension": "required"},
	}}}
}

// TestRollingUpgradeFromSchema14ToSchema15 (PLAN AS.9, ADR-0049): a cluster
// of the release of schema 14 (0.12.0) is upgraded to this release one node
// at a time, with the binaries themselves. While any member is of schema 14
// the deployment is at level 14: through node4 and each voter already
// upgraded, a rule set of version 4 is answered 503 for the level and no
// node keeps it, while a rule of a pattern is set through the form of
// /transformations and read through every node, the old and the new
// resource. No stopped node's Raft log or state holds anything of schema
// 15. Once all are upgraded, the numbered rule is kept and read through
// every node, /transformations answers 409 for it, and uploads are copied
// with numbers in the order they were written.
func TestRollingUpgradeFromSchema14ToSchema15(t *testing.T) {
	old := rollingFrom(t, schema14Commit)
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
	const mine, before = raftmeta.MetadataVersion, 14
	if mine < 15 {
		t.Fatalf("this tree is of metadata version %d: this test is of the upgrade to schema 15 or later", mine)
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
	call := func(id string, headers map[string]string, method, path string, body any) (int, []byte) {
		t.Helper()
		var (
			status int
			answer []byte
		)
		c.Eventually(fmt.Sprintf("%s %s through %s to be answered", method, path, id), 2*time.Minute, func() bool {
			var err error
			status, _, answer, err = gridCall(ctx, c, id, headers, method, path, body)
			return err == nil && status != 0 && status < http.StatusInternalServerError
		})
		return status, answer
	}
	rulesPath, oldPath := "/buckets/"+numberedSource+"/transformation-rules", "/buckets/"+numberedSource+"/transformations"
	// heldAt14 says through a node of this release that a rule set of
	// version 4 is refused for the metadata level and that no node keeps
	// it; and that a rule of a pattern, set through the old form, is read
	// through the old form of every node - the 0.12.0 voters included -
	// and the new resource of every upgraded one.
	heldAt14 := func(when, id string, curator map[string]string, upgraded []string) {
		t.Helper()
		what := fmt.Sprintf("%s: a rule set of version 4 through %s to be refused for the metadata level", when, id)
		c.Eventually(what, 2*time.Minute, func() bool {
			status, _, body, err := gridCall(ctx, c, id, curator, http.MethodPut, rulesPath, numberedRuleBody())
			switch {
			case err != nil || status == 0:
				return false
			case status != http.StatusServiceUnavailable:
				t.Fatalf("%s: PUT a rule set of version 4 through %s = %d %s, want 503 for the metadata level", when, id, status, body)
			}
			if belowLevel15.MatchString(problemDetail(body)) {
				return true
			}
			logged, requestID := loggedError(ctx, t, c, id, body)
			if !belowLevel15.MatchString(logged) {
				t.Logf("%s: the rules through %s = 503 (request %q) for another reason, %q: asked again", when, id, requestID, logged)
				return false
			}
			return true
		})
		if status, body := call(id, curator, http.MethodPut, oldPath, legacyRuleBody()); status != http.StatusOK {
			t.Fatalf("%s: a rule of a pattern through the old form of %s = %d %s, want 200", when, id, status, body)
		}
		for _, other := range nodes {
			status, body := call(other, root, http.MethodGet, oldPath, nil)
			var kept aroundRules
			if err := json.Unmarshal(body, &kept); status != http.StatusOK || err != nil || len(kept.Rules) != 1 || kept.Rules[0].TargetBucket != numberedTarget {
				t.Fatalf("%s: the rules through the old form of %s = %d %s (%v), want the rule of a pattern", when, other, status, body, err)
			}
		}
		for _, other := range upgraded {
			status, body := call(other, root, http.MethodGet, rulesPath, nil)
			var read struct {
				Version int `json:"version"`
				Rules   []struct {
					Pattern map[string]any `json:"pattern"`
				} `json:"rules"`
			}
			if err := json.Unmarshal(body, &read); status != http.StatusOK || err != nil || read.Version != 1 || len(read.Rules) != 1 || read.Rules[0].Pattern == nil {
				t.Fatalf("%s: the rules through the new resource of %s = %d %s (%v), want the rule of a pattern, version 1", when, other, status, body, err)
			}
		}
		t.Logf("%s, through %s: a rule set of version 4 refused for the metadata level; one of a pattern set and read", when, id)
	}
	nothingOf15 := func(when, id string) {
		t.Helper()
		highest, commands := raftLogSchemas(t, c.MetaFile(id, "raft.db"))
		if highest > before || commands == 0 {
			t.Errorf("%s: the Raft log of %s holds %d commands, the highest of schema %d; want some, none above %d", when, id, commands, highest, before)
		}
		if state := schema5MemberOf(t, c.MetaFile(id, "state.db")); state.Schema > before {
			t.Errorf("%s: the state of %s says schema %d, want %d or less", when, id, state.Schema, before)
		}
	}

	// In the release before: the buckets, and the user who sets the rules
	// with an API key.
	answering("node1")
	for _, name := range []string{numberedSource, numberedTarget} {
		if status, body := call("node1", root, http.MethodPost, "/buckets", map[string]any{"name": name}); status != http.StatusCreated {
			t.Fatalf("create %s in the release before = %d %s", name, status, body)
		}
	}
	curatorKey, curatorSecret, err := gridUser(ctx, c, "node2", root, "curator", map[string]any{"roles": []string{"bucket-admin"}})
	if err != nil {
		t.Fatal(err)
	}
	curator := gridBearer(curatorKey, curatorSecret)
	level("node4", before)
	heldAt14("at level 14", "node4", curator, []string{"node4"})
	answering("node4")
	c.Stop("node4")
	nothingOf15("at level 14", "node4")
	c.Restart("node4")
	c.WaitReady("node4")

	upgraded := []string{"node4"}
	for i, id := range voters {
		answering(id)
		c.Stop(id)
		nothingOf15(fmt.Sprintf("upgrade step %d", i), id)
		c.Upgrade(id, "")
		c.WaitReady(id)
		upgraded = append(upgraded, id)
		if i < len(voters)-1 {
			level(id, before)
			heldAt14(fmt.Sprintf("upgrade step %d", i), id, curator, upgraded)
		}
	}
	for _, id := range nodes {
		level(id, mine)
	}
	t.Logf("every node upgraded and at level %d", mine)

	// At level 15 the numbered rule is kept and read through every node;
	// the old form answers 409 for it; uploads are numbered in the order
	// they were written.
	status, body := call("node2", curator, http.MethodPut, rulesPath, numberedRuleBody())
	var kept struct {
		Version int `json:"version"`
		Rules   []struct {
			ID       string `json:"id"`
			Numbered bool   `json:"numbered"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(body, &kept); status != http.StatusOK || err != nil || kept.Version != 4 || len(kept.Rules) != 1 || !kept.Rules[0].Numbered {
		t.Fatalf("the numbered rule at level 15 = %d %s (%v), want 200 and the rule, version 4", status, body, err)
	}
	ruleID := kept.Rules[0].ID
	for _, id := range nodes {
		if status, read := call(id, root, http.MethodGet, rulesPath, nil); status != http.StatusOK || !bytes.Contains(read, []byte(ruleID)) {
			t.Errorf("the rules through %s at level 15 = %d %s, want rule %s", id, status, read, ruleID)
		}
		if status, read := call(id, root, http.MethodGet, oldPath, nil); status != http.StatusConflict || problemCode(read) != "Conflict" {
			t.Errorf("the old form through %s at level 15 = %d %s, want 409 Conflict", id, status, read)
		}
	}
	names := []string{"z.jpg", "c.jpg", "m.jpg"}
	for i, name := range names {
		if _, err := c.S3(nodes[i%len(nodes)]).PutObject(ctx, &s3.PutObjectInput{
			Bucket: aws.String(numberedSource), Key: aws.String("photos/box-7/" + name), Body: bytes.NewReader(randomBytes(t, 4096)),
		}); err != nil {
			t.Fatalf("PutObject photos/box-7/%s at level 15: %v", name, err)
		}
	}
	var copies []transformCopy
	c.Eventually("the numbered copies", 2*time.Minute, func() bool {
		copies, err = transformCopies(ctx, c, "node4", numberedTarget)
		return err == nil && len(copies) >= len(names)
	})
	got := map[string]string{}
	for _, copied := range copies {
		if copied.Rule != ruleID {
			t.Errorf("a copy by another rule: %+v", copied)
		}
		got[copied.SourceName] = copied.Key
	}
	for i, name := range names {
		if want := fmt.Sprintf("box-7/box-7_%04d.jpg", i+1); got[name] != want {
			t.Errorf("%s was copied to %q, want %q", name, got[name], want)
		}
	}
	keys := make([]string, 0, len(copies))
	for _, copied := range copies {
		keys = append(keys, copied.Key)
	}
	if len(copies) != len(names) || len(slices.Compact(slices.Sorted(slices.Values(keys)))) != len(names) {
		t.Errorf("the target holds %v, want one copy of each upload", keys)
	}
	t.Logf("at level %d: the numbered rule kept and read through every node; its copies numbered in the order of the uploads", mine)

	answering("node1")
	c.Stop("node1")
	if state := schema5MemberOf(t, c.MetaFile("node1", "state.db")); state.Schema != uint64(mine) {
		t.Errorf("at level 15 the state of node1 says schema %d; want %d", state.Schema, mine)
	}
	if highest, _ := raftLogSchemas(t, c.MetaFile("node1", "raft.db")); highest != mine {
		t.Errorf("at level 15 the Raft log of node1 holds no command above schema %d; want %d", highest, mine)
	}
	c.Restart("node1")
	c.WaitReady("node1")
}
