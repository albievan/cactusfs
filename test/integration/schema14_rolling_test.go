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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/albievan/cactusfs/internal/adapters/raftmeta"
	"github.com/albievan/cactusfs/test/clustertest"
)

// schema13Commits are the commits whose releases the upgrade to schema 14
// starts from, each with MetadataVersion 13: 0.11.0 (build 451), which is
// deployed. The test is run from each (make test-rolling
// ROLLING_FROM_COMMIT=<commit>).
var schema13Commits = []string{"a9f2c31"}

// schema13Commit is the commit of schema13Commits the image to upgrade from
// was built of, as the environment says; the first when it names none, so
// that rollingFrom says what is missing.
func schema13Commit() string {
	built := os.Getenv(rollingFromCommitEnv)
	for _, commit := range schema13Commits {
		if len(built) >= rollingCommitLength && (strings.HasPrefix(built, commit) || strings.HasPrefix(commit, built)) {
			return commit
		}
	}
	return schema13Commits[0]
}

// belowLevel14 is what a node of this release says of a change it refuses
// because a member of the metadata group does not know entry schema 14, in
// each of the words it has: raftmeta's belowLevel14 (the settings of
// sub-buckets without a depth limit), the proposer's refusal of an entry of
// a schema the cluster does not write yet, and a leader's refusal of one. A
// 503 is answered without a detail, so the words are read from the node's
// log, by the request ID of the answer.
var belowLevel14 = regexp.MustCompile(`the cluster is at metadata level 13, sub-buckets without a depth limit from 14|` +
	`the cluster is at metadata level 13, sub-buckets around a transformation's item from 14|` +
	`this change needs metadata version 14, and a node that only understands version 13 is still a member|` +
	`metadata entry version 14, the cluster is at 13`)

// aroundBelowLevel14 is what a node of this release says, in the detail of
// its 503 as well (ports.BelowLevelError), of a rule with sub-buckets around
// its item while the cluster is at level 13.
const aroundBelowLevel14 = "the cluster is at metadata level 13, sub-buckets around a transformation's item from 14"

// The buckets of the rule with sub-buckets around its item (PLAN Goal AQ):
// the source, and the target its copies go to under north/<item>/photos.
const (
	aroundSource = "around-uploads"
	aroundTarget = "around-catalogue"
)

// aroundCopyKey is the key of a copy of Albie's example name under the rule
// of aroundRule: north, the item, photos, then the UUID and the extension.
var aroundCopyKey = regexp.MustCompile(`^north/023123/photos/[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\.jpg$`)

// aroundRule is the body of PUT /buckets/around-uploads/transformations:
// Albie's rule into around-catalogue with north before the item and photos
// after it - a document of version 3, which needs metadata level 14.
func aroundRule() map[string]any {
	return map[string]any{"rules": []any{map[string]any{
		"label": "around", "enabled": true, "target_bucket": aroundTarget,
		"target_prefix": "north", "target_suffix": "photos",
		"pattern": map[string]any{"item_length": 6, "item_class": "digits", "sequence_length": 1, "extension": "required"},
	}}}
}

// aroundRules is the transformations of a bucket as the admin API answers
// them, with the fields of Goal AQ.
type aroundRules struct {
	Rules []struct {
		ID           string `json:"id"`
		TargetBucket string `json:"target_bucket"`
		TargetPrefix string `json:"target_prefix"`
		TargetSuffix string `json:"target_suffix"`
	} `json:"rules"`
}

// problemDetail is the detail of a problem+json body, or "".
func problemDetail(body []byte) string {
	var problem struct {
		Detail string `json:"detail"`
	}
	if json.Unmarshal(body, &problem) != nil {
		return ""
	}
	return problem.Detail
}

// TestRollingUpgradeFromSchema13ToSchema14 (PLAN AP.10, ADR-0047): a cluster
// of the release of schema 13 (0.11.0) is upgraded to this release one node
// at a time, with the binaries themselves. While any member is of schema 13
// the deployment is at level 13: through node4 and each voter already
// upgraded, setting sub-buckets without a depth limit is answered 503 and
// changes nothing; a sub-bucket at level 16 is refused 400 SubBucketTooDeep;
// a sign-in works and records no time; GET /keys lists every key. No stopped
// node's Raft log or state holds anything of schema 14. Once all are
// upgraded, no limit is set and read back through every node, a sub-bucket at
// level 20 is made, a sign-in is recorded and read through every node, and
// node1's state and log say schema 14. A rule with sub-buckets around its
// item (PLAN Goal AQ, transformations document version 3) is refused 503
// for the level through every upgraded node while a member of schema 13
// remains, and no node keeps it; at level 14 it is kept and read back
// through every node, and an upload is copied under the levels it makes.
func TestRollingUpgradeFromSchema13ToSchema14(t *testing.T) {
	old := rollingFrom(t, schema13Commit())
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
	const mine, before = raftmeta.MetadataVersion, 13
	if mine < 14 {
		t.Fatalf("this tree is of metadata version %d: this test is of the upgrade to schema 14 or later", mine)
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
			return err == nil && status != 0 && status < http.StatusInternalServerError
		})
		return status, answer
	}
	settings := func(id string) (int, bool) {
		t.Helper()
		var (
			depth     int
			unlimited bool
		)
		c.Eventually("the settings of sub-buckets through "+id, 2*time.Minute, func() bool {
			var err error
			depth, unlimited, err = deepSettings(ctx, c, id, root)
			return err == nil
		})
		return depth, unlimited
	}
	signedIn := func(when, id string) *time.Time {
		t.Helper()
		var user signInUser
		c.Eventually(fmt.Sprintf("%s: sigrid read through %s", when, id), 2*time.Minute, func() bool {
			var err error
			user, err = signInRead(ctx, c, id, root, "sigrid")
			return err == nil
		})
		return user.LastSignInAt
	}
	mustSignIn := func(when, id string) {
		t.Helper()
		c.Eventually(fmt.Sprintf("%s: sigrid to sign in through %s", when, id), 2*time.Minute, func() bool {
			status, err := signIn(ctx, c, id, "sigrid", signInPassword())
			if err == nil && status != http.StatusOK && status < http.StatusInternalServerError {
				t.Fatalf("%s: sigrid's sign-in through %s = %d, want 200", when, id, status)
			}
			return err == nil && status == http.StatusOK
		})
	}
	// aroundHeldAt13 says through a node of this release that a rule with
	// sub-buckets around its item is refused for the metadata level -
	// 503, the level's words in its detail and in the node's log - and
	// that no node keeps it.
	aroundHeldAt13 := func(when, id string, curator map[string]string) {
		t.Helper()
		what := fmt.Sprintf("%s: a rule with sub-buckets around its item through %s to be refused for the metadata level", when, id)
		c.Eventually(what, 2*time.Minute, func() bool {
			status, _, body, err := gridCall(ctx, c, id, curator, http.MethodPut, "/buckets/"+aroundSource+"/transformations", aroundRule())
			switch {
			case err != nil || status == 0:
				return false
			case status != http.StatusServiceUnavailable:
				t.Fatalf("%s: PUT a rule with sub-buckets around its item through %s = %d %s, want 503 for the metadata level", when, id, status, body)
			}
			logged, requestID := loggedError(ctx, t, c, id, body)
			if !belowLevel14.MatchString(logged) {
				t.Logf("%s: the rule through %s = 503 (request %q) for another reason, %q: asked again", when, id, requestID, logged)
				return false
			}
			if strings.Contains(logged, aroundBelowLevel14) && problemDetail(body) != aroundBelowLevel14 {
				t.Fatalf("%s: the 503 of the rule through %s says %q, want the level's words %q", when, id, problemDetail(body), aroundBelowLevel14)
			}
			return true
		})
		for _, other := range nodes {
			status, body := call(other, http.MethodGet, "/buckets/"+aroundSource+"/transformations", nil)
			var kept aroundRules
			if err := json.Unmarshal(body, &kept); status != http.StatusOK || err != nil || len(kept.Rules) != 0 {
				t.Fatalf("%s: the rules of %s through %s after the refusal = %d %s (%v), want none", when, aroundSource, other, status, body, err)
			}
		}
	}
	// heldAt13 says through a node of this release that the deployment
	// keeps to schema 13: no limit refused for the metadata level and the
	// settings unchanged; level 16 refused as too deep and not made; a
	// sign-in taken and not recorded; and every key listed.
	heldAt13 := func(when, id string, keyID string, curator map[string]string) {
		t.Helper()
		what := fmt.Sprintf("%s: PUT /settings/sub-buckets of 0 through %s to be refused for the metadata level", when, id)
		c.Eventually(what, 2*time.Minute, func() bool {
			status, _, body, err := gridCall(ctx, c, id, root, http.MethodPut, "/settings/sub-buckets", map[string]any{"max_depth": 0})
			switch {
			case err != nil || status == 0:
				return false
			case status != http.StatusServiceUnavailable:
				t.Fatalf("%s: PUT /settings/sub-buckets of 0 through %s = %d %s, want 503 for the metadata level", when, id, status, body)
			}
			logged, requestID := loggedError(ctx, t, c, id, body)
			if !belowLevel14.MatchString(logged) {
				t.Logf("%s: PUT /settings/sub-buckets of 0 through %s = 503 (request %q) for another reason, %q: asked again", when, id, requestID, logged)
				return false
			}
			return true
		})
		if depth, unlimited := settings(id); depth != 15 || unlimited {
			t.Fatalf("%s: the settings through %s after the refusal = max_depth %d, unlimited %t; want 15, false", when, id, depth, unlimited)
		}
		sixteen := deepChain(16)
		if status, body := call(id, http.MethodPut, nestedPath(deepBucket, sixteen), map[string]any{}); status != http.StatusBadRequest || problemCode(body) != "SubBucketTooDeep" {
			t.Fatalf("%s: a sub-bucket at level 16 through %s = %d %s, want 400 SubBucketTooDeep", when, id, status, body)
		}
		if status, body := call(id, http.MethodGet, nestedPath(deepBucket, sixteen), nil); status != http.StatusNotFound {
			t.Fatalf("%s: the sub-bucket at level 16, refused through %s, is there: %d %s", when, id, status, body)
		}
		mustSignIn(when, id)
		if at := signedIn(when, id); at != nil {
			t.Fatalf("%s: through %s sigrid signed in at %s at level 13, want nothing recorded", when, id, shownSignIn(at))
		}
		status, body := call(id, http.MethodGet, "/keys", nil)
		var keys []allKeysKey
		if err := json.Unmarshal(body, &keys); status != http.StatusOK || err != nil ||
			!slices.ContainsFunc(keys, func(k allKeysKey) bool { return k.AccessKeyID == keyID && k.Owner == "bob" }) {
			t.Fatalf("%s: GET /keys through %s = %d %s (%v), want bob's key listed", when, id, status, body, err)
		}
		aroundHeldAt13(when, id, curator)
		t.Logf("%s, through %s: no limit and sub-buckets around an item refused for the metadata level, level 16 too deep, "+
			"a sign-in taken and not recorded, every key listed", when, id)
	}
	nothingOf14 := func(when, id string) {
		t.Helper()
		highest, commands := raftLogSchemas(t, c.MetaFile(id, "raft.db"))
		if highest > before || commands == 0 {
			t.Errorf("%s: the Raft log of %s holds %d commands, the highest of schema %d; want some, none above %d", when, id, commands, highest, before)
		}
		if state := schema5MemberOf(t, c.MetaFile(id, "state.db")); state.Schema > before {
			t.Errorf("%s: the state of %s says schema %d, want %d or less", when, id, state.Schema, before)
		}
	}

	// In the release before: a chain of 15 levels, the deepest it allows,
	// a user who can sign in, and a key.
	answering("node1")
	if status, body := call("node1", http.MethodPost, "/buckets", map[string]any{"name": deepBucket}); status != http.StatusCreated {
		t.Fatalf("create %s through node1 = %d %s", deepBucket, status, body)
	}
	for depth := 1; depth <= 15; depth++ {
		if status, body := call(voters[depth%len(voters)], http.MethodPut, nestedPath(deepBucket, deepChain(depth)), map[string]any{}); status != http.StatusOK {
			t.Fatalf("the sub-bucket at level %d in the release before = %d %s", depth, status, body)
		}
	}
	if status, body := call("node2", http.MethodPost, "/users", map[string]any{
		"name": "sigrid", "roles": []string{"read-only"}, "password": signInPassword(),
	}); status != http.StatusCreated {
		t.Fatalf("create sigrid = %d %s", status, body)
	}
	bobKey, _, err := gridUser(ctx, c, "node3", root, "bob", map[string]any{"roles": []string{"read-write"}})
	if err != nil {
		t.Fatal(err)
	}
	// The buckets of the rule with sub-buckets around its item, and the
	// user who sets it with an API key, as TestTransformationsAcrossTheCluster.
	for _, name := range []string{aroundSource, aroundTarget} {
		if status, body := call("node1", http.MethodPost, "/buckets", map[string]any{"name": name}); status != http.StatusCreated {
			t.Fatalf("create %s in the release before = %d %s", name, status, body)
		}
	}
	curatorKey, curatorSecret, err := gridUser(ctx, c, "node2", root, "curator", map[string]any{"roles": []string{"bucket-admin"}})
	if err != nil {
		t.Fatal(err)
	}
	curator := gridBearer(curatorKey, curatorSecret)
	level("node4", before)
	heldAt13("at level 13", "node4", bobKey, curator)
	answering("node4")
	c.Stop("node4")
	nothingOf14("at level 13", "node4")
	c.Restart("node4")
	c.WaitReady("node4")

	for i, id := range voters {
		answering(id)
		c.Stop(id)
		nothingOf14(fmt.Sprintf("upgrade step %d", i), id)
		c.Upgrade(id, "")
		c.WaitReady(id)
		if i < len(voters)-1 {
			level(id, before)
			heldAt13(fmt.Sprintf("upgrade step %d", i), id, bobKey, curator)
		}
	}
	for _, id := range nodes {
		level(id, mine)
	}
	t.Logf("every node upgraded and at level %d", mine)

	// At level 14: no limit set and read back, a sub-bucket at level 20,
	// and a sign-in recorded, through every node.
	if status, body := call("node2", http.MethodPut, "/settings/sub-buckets", map[string]any{"max_depth": 0}); status != http.StatusOK {
		t.Fatalf("no limit at level 14 = %d %s, want 200", status, body)
	}
	for _, id := range nodes {
		if depth, unlimited := settings(id); depth != 15 || !unlimited {
			t.Errorf("the settings through %s at level 14 = max_depth %d, unlimited %t; want 15, true", id, depth, unlimited)
		}
	}
	for depth := 16; depth <= 20; depth++ {
		if status, body := call(nodes[depth%len(nodes)], http.MethodPut, nestedPath(deepBucket, deepChain(depth)), map[string]any{}); status != http.StatusOK {
			t.Fatalf("the sub-bucket at level %d at level 14 = %d %s, want 200", depth, status, body)
		}
	}
	for _, id := range nodes {
		status, body := call(id, http.MethodGet, nestedPath(deepBucket, deepChain(20)), nil)
		var made struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(body, &made); status != http.StatusOK || err != nil || made.Path != deepChain(20) {
			t.Errorf("the sub-bucket at level 20 through %s = %d %s (%v)", id, status, body, err)
		}
	}
	from := time.Now()
	mustSignIn("at level 14", "node3")
	to := time.Now()
	for _, id := range nodes {
		at := signedIn("at level 14", id)
		if at == nil || at.Before(from.Add(-signInSlack)) || at.After(to.Add(signInSlack)) {
			t.Errorf("through %s at level 14 sigrid signed in at %s, want between %s and %s", id, shownSignIn(at),
				from.UTC().Format(time.RFC3339Nano), to.UTC().Format(time.RFC3339Nano))
		}
	}
	t.Logf("at level %d: no limit set, a sub-bucket at level 20 made, a sign-in recorded, through every node", mine)

	// At level 14 the rule with sub-buckets around its item is kept and
	// read back through every node; Albie's example name is copied to
	// north/<item>/photos/<uuid>.jpg, each level made.
	status, body := call("node2", http.MethodPut, "/buckets/"+aroundSource+"/transformations", aroundRule())
	var kept aroundRules
	if err := json.Unmarshal(body, &kept); status != http.StatusOK || err != nil || len(kept.Rules) != 1 || kept.Rules[0].ID == "" {
		t.Fatalf("the rule with sub-buckets around its item at level 14 = %d %s (%v), want 200 and the rule", status, body, err)
	}
	ruleID := kept.Rules[0].ID
	for _, id := range nodes {
		status, body := call(id, http.MethodGet, "/buckets/"+aroundSource+"/transformations", nil)
		var read aroundRules
		if err := json.Unmarshal(body, &read); status != http.StatusOK || err != nil || len(read.Rules) != 1 ||
			read.Rules[0].ID != ruleID || read.Rules[0].TargetBucket != aroundTarget ||
			read.Rules[0].TargetPrefix != "north" || read.Rules[0].TargetSuffix != "photos" {
			t.Errorf("the rules of %s through %s at level 14 = %d %s (%v), want rule %s into %s/north/<item>/photos", aroundSource, id, status, body, err, ruleID, aroundTarget)
		}
	}
	example := randomBytes(t, 8192)
	if _, err := c.S3("node3").PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(aroundSource), Key: aws.String("0231231.jpg"), Body: bytes.NewReader(example),
	}); err != nil {
		t.Fatalf("PutObject %s/0231231.jpg at level 14: %v", aroundSource, err)
	}
	var copies []transformCopy
	c.Eventually("the copy under the sub-buckets around the item", 2*time.Minute, func() bool {
		copies, err = transformCopies(ctx, c, "node4", aroundTarget)
		return err == nil && len(copies) >= 1
	})
	if len(copies) != 1 {
		t.Fatalf("%s holds %d objects, want the one copy: %+v", aroundTarget, len(copies), copies)
	}
	copied := copies[0]
	if !aroundCopyKey.MatchString(copied.Key) || copied.Rule != ruleID || copied.SourceName != "0231231.jpg" || copied.Sequence != "1" {
		t.Errorf("the copy = %+v, want north/023123/photos/<uuid>.jpg of 0231231.jpg by rule %s", copied, ruleID)
	}
	if got, err := gridGet(ctx, c.S3("node1"), aroundTarget, copied.Key); err != nil || !bytes.Equal(got, example) {
		t.Errorf("the bytes of %s are not those of the source (%v)", copied.Key, err)
	}
	for _, id := range nodes {
		for _, path := range []string{"north", "north/023123", "north/023123/photos"} {
			if status, body := call(id, http.MethodGet, nestedPath(aroundTarget, path), nil); status != http.StatusOK {
				t.Errorf("the sub-bucket %s of %s through %s = %d %s, want it made", path, aroundTarget, id, status, body)
			}
		}
	}
	t.Logf("at level %d: a rule with sub-buckets around its item kept and read through every node; its copy made under north/023123/photos", mine)

	answering("node1")
	c.Stop("node1")
	if state := schema5MemberOf(t, c.MetaFile("node1", "state.db")); state.Schema != uint64(mine) {
		t.Errorf("at level 14 the state of node1 says schema %d; want %d", state.Schema, mine)
	}
	if highest, _ := raftLogSchemas(t, c.MetaFile("node1", "raft.db")); highest != mine {
		t.Errorf("at level 14 the Raft log of node1 holds no command above schema %d; want %d", highest, mine)
	}
	// The way back is closed: the release of schema 13 refuses a state of
	// schema 14 at its start, which the raftmeta tests hold.
	c.Restart("node1")
	c.WaitReady("node1")
}
