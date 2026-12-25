//go:build integration && rollingupgrade && !windows

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/albievan/cactusfs/internal/adapters/events/webhook"
	"github.com/albievan/cactusfs/internal/adapters/raftmeta"
	"github.com/albievan/cactusfs/test/clustertest"
)

// schema17Commit is the commit whose release the upgrade to schema 18
// starts from: 0.21.4 (build 519), the last release whose MetadataVersion
// is 17, as cactusfs-only runs it (make test-rolling
// ROLLING_FROM_COMMIT=97dbea8 ROLLING_TEST=TestRollingUpgradeFromSchema17ToSchema18).
const schema17Commit = "97dbea8"

// belowLevel18 is what a node of this release says of a target that lists a
// sub-bucket while a member of the metadata group knows entry schema 17 and
// not 18: the detail of its 503 (ports.BelowLevelError), or a proposer's or
// a leader's refusal of an entry of a schema the cluster does not write yet,
// read from the node's log.
var belowLevel18 = regexp.MustCompile(`the cluster is at metadata level 17, targets list sub-buckets from 18|` +
	`this change needs metadata version 18, and a node that only understands version 17 is still a member|` +
	`metadata entry version 18, the cluster is at 17`)

// TestRollingUpgradeFromSchema17ToSchema18 (PLAN BN.7, BO.7; ADR-0056,
// ADR-0057): a cluster of 0.21.4, of schema 17, is upgraded to this release
// one node at a time, with the binaries themselves. While any member is of
// schema 17 the deployment is at level 17: through node4 and each voter
// already upgraded, a target that lists a sub-bucket is refused 503 for the
// level and changes nothing, while one that lists the bucket is defined; a
// webhook named by a rule of photos (defined through an old node) is told of
// a put made at each step, and the trail holds no record of a notification;
// no stopped node's Raft log or state holds anything of schema 18 - no
// acknowledgement with a report among them. Once all are upgraded each put
// is recorded once as notification:Delivered, the same records through
// every node; the target is scoped to the sub-bucket, read through every
// node; a test of it is answered by the leader through every node; and
// node1's state and log say schema 18.
func TestRollingUpgradeFromSchema17ToSchema18(t *testing.T) {
	old := rollingFrom(t, schema17Commit)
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
	const mine, before = raftmeta.MetadataVersion, 17
	if mine < 18 {
		t.Fatalf("this tree is of metadata version %d: this test is of the upgrade to schema 18 or later", mine)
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
		headers := root
		if method == http.MethodPost && body == nil {
			headers = map[string]string{"Authorization": root["Authorization"], "Content-Type": "application/json"}
		}
		var (
			status int
			answer []byte
		)
		c.Eventually(fmt.Sprintf("%s %s through %s to be answered", method, path, id), 2*time.Minute, func() bool {
			var err error
			status, _, answer, err = gridCall(ctx, c, id, headers, method, path, body)
			return err == nil && status != 0 && status != http.StatusServiceUnavailable
		})
		return status, answer
	}
	definition := func(entry string) map[string]any {
		return map[string]any{"kind": "webhook", "endpoint": "https://receiver.invalid:8443/hooks/in", "buckets": []string{entry}}
	}
	targetOf := func(id string) []byte {
		t.Helper()
		status, body := call(id, http.MethodGet, "/targets/hook", nil)
		if status != http.StatusOK {
			t.Fatalf("GET /targets/hook through %s = %d %s", id, status, redacted(body))
		}
		return body
	}
	// heldAt17 says through a node of this release that the deployment
	// keeps to schema 17: a target that lists a sub-bucket refused for the
	// metadata level, nothing changed; one that lists the bucket defined.
	heldAt17 := func(when, id string) {
		t.Helper()
		was := targetOf(id)
		what := fmt.Sprintf("%s: a target scoped to a sub-bucket through %s to be refused for the metadata level", when, id)
		c.Eventually(what, 2*time.Minute, func() bool {
			status, _, body, err := gridCall(ctx, c, id, root, http.MethodPut, "/targets/hook", definition("photos/2026"))
			switch {
			case err != nil || status == 0:
				return false
			case status != http.StatusServiceUnavailable:
				t.Fatalf("%s: PUT /targets/hook through %s = %d %s, want 503 for the metadata level", when, id, status, redacted(body))
			}
			if belowLevel18.MatchString(problemDetail(body)) {
				return true
			}
			logged, requestID := loggedError(ctx, t, c, id, body)
			if !belowLevel18.MatchString(logged) {
				t.Logf("%s: PUT /targets/hook through %s = 503 (request %q) for another reason, %q: asked again", when, id, requestID, logged)
				return false
			}
			return true
		})
		if after := targetOf(id); !bytes.Equal(after, was) {
			t.Fatalf("%s: the target was changed by a refused request through %s:\n%s\nwas\n%s", when, id, redacted(after), redacted(was))
		}
		if status, body := call(id, http.MethodPut, "/targets/hook", definition("photos")); status != http.StatusOK {
			t.Fatalf("%s: a target that lists the bucket through %s = %d %s", when, id, status, redacted(body))
		}
		t.Logf("%s, through %s: a target scoped to a sub-bucket refused for the metadata level; one of the bucket defined", when, id)
	}
	nothingOf18 := func(when, id string) {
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
	if _, err := c.S3("node1").CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("photos")}); err != nil {
		t.Fatalf("CreateBucket photos: %v", err)
	}
	if status, body := call("node1", http.MethodPut, "/buckets/photos/subbuckets/2026", map[string]any{}); status != http.StatusOK {
		t.Fatalf("PUT the sub-bucket = %d %s", status, redacted(body))
	}
	if status, body := call("node1", http.MethodPut, "/targets/hook", definition("photos")); status != http.StatusOK {
		t.Fatalf("PUT the target at level 17 through an old node = %d %s", status, redacted(body))
	}

	// The delivery report of schema 18 (ADR-0057): a webhook that is told
	// of every put in photos, defined and named by a rule through an old
	// node. While any member runs 0.21.4 every put is still delivered, and
	// nothing of it is in the trail; once all are upgraded each is recorded
	// once, the same through every node.
	ca := newNotifyCA(t)
	bearer, path := randomToken(t), "/hooks/"+randomToken(t)
	receiver := startReceiver(ctx, t, c.Network(), buildReceiver(ctx, t), ca, path, bearer)
	status, body := call("node1", http.MethodPut, "/targets/told", map[string]any{
		"kind": "webhook", "endpoint": "https://" + receiverHost + ":" + receiverPort + path, "ca_pem": string(ca.pem),
		"buckets": []string{"photos"}, "auth": map[string]any{"mode": "bearer", "secret": bearer},
	})
	var told struct {
		SigningKey string `json:"signing_key"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &told) != nil || told.SigningKey == "" {
		t.Fatalf("PUT the webhook through an old node = %d %s", status, redacted(body))
	}
	if _, err := c.S3("node1").PutBucketNotificationConfiguration(ctx, &s3.PutBucketNotificationConfigurationInput{
		Bucket: aws.String("photos"),
		NotificationConfiguration: &types.NotificationConfiguration{
			QueueConfigurations: []types.QueueConfiguration{{
				QueueArn: aws.String("arn:cactusfs:notify:::told"), Events: []types.Event{types.EventS3ObjectCreated},
			}},
		},
	}); err != nil {
		t.Fatalf("PutBucketNotificationConfiguration through an old node: %v", err)
	}
	// deliveredKeys returns the keys the webhook was told of, signed under
	// its key.
	deliveredKeys := func() map[string]bool {
		t.Helper()
		lines, err := receiverLines(ctx, receiver)
		if err != nil {
			return nil
		}
		keys := map[string]bool{}
		for _, line := range lines {
			var got receiverRecord
			if json.Unmarshal(line, &got) != nil || !webhook.Verify([]byte(told.SigningKey), got.Timestamp, got.Body, got.Signature) {
				continue
			}
			if key, err := parseArrivalOf(got); err == nil {
				keys[key] = true
			}
		}
		return keys
	}
	// notified puts an object through a node and waits for the webhook to
	// be told of it.
	notified := func(when, id, key string) {
		t.Helper()
		c.Eventually(fmt.Sprintf("%s: PUT %s through %s", when, key, id), 2*time.Minute, func() bool {
			return c.Put(ctx, id, "photos", key, []byte("the contents of "+key)) == nil
		})
		c.Eventually(fmt.Sprintf("%s: the webhook to be told of %s", when, key), 3*time.Minute, func() bool {
			return deliveredKeys()[key]
		})
	}
	// trailOf reads, through a node, the records of notifications sent to
	// the webhook, oldest first.
	trailOf := func(id string) []auditedRecord {
		t.Helper()
		query := url.Values{"action": {"notification:*"}, "resource": {"arn:cactusfs:admin:::target/told"}, "limit": {"1000"}}
		status, body := call(id, http.MethodGet, "/audit?"+query.Encode(), nil)
		var page struct {
			Records []auditedRecord `json:"records"`
		}
		if status != http.StatusOK || json.Unmarshal(body, &page) != nil {
			t.Fatalf("GET /audit through %s = %d %s", id, status, redacted(body))
		}
		return page.Records
	}
	// unrecorded says, through a node of this release, that the trail holds
	// no record of a notification while the deployment is at level 17.
	unrecorded := func(when, id string) {
		t.Helper()
		if records := trailOf(id); len(records) != 0 {
			t.Fatalf("%s: through %s the trail holds %d records of notifications at level 17: %+v", when, id, len(records), records)
		}
	}

	notified("at level 17", "node2", "step-a.txt")
	level("node4", before)
	unrecorded("at level 17", "node4")
	heldAt17("at level 17", "node4")
	answering("node4")
	c.Stop("node4")
	nothingOf18("at level 17", "node4")
	c.Restart("node4")
	c.WaitReady("node4")

	for i, id := range voters {
		answering(id)
		c.Stop(id)
		nothingOf18(fmt.Sprintf("upgrade step %d", i), id)
		c.Upgrade(id, "")
		c.WaitReady(id)
		if i < len(voters)-1 {
			step := fmt.Sprintf("upgrade step %d", i)
			level(id, before)
			notified(step, id, fmt.Sprintf("step-%d.txt", i))
			unrecorded(step, id)
			heldAt17(step, id)
		}
	}
	for _, id := range nodes {
		level(id, mine)
	}
	t.Logf("every node upgraded and at level %d", mine)

	// At level 18 each put is recorded once, the same through every node.
	// (A put made at level 17 may be recorded too, once, and only one of
	// those: its acknowledgement made only after the rise, or - delivery is
	// at least once - its redelivery after a leader change during the
	// upgrade, reported fresh at 18. Any other key recorded is a fault.)
	at17 := []string{"step-a.txt"}
	for i := range len(voters) - 1 {
		at17 = append(at17, fmt.Sprintf("step-%d.txt", i))
	}
	upgraded := []string{"after-1.txt", "after-2.txt", "after-3.txt"}
	for i, key := range upgraded {
		notified("at level 18", nodes[i%len(nodes)], key)
	}
	recordedKeys := func(records []auditedRecord) map[string]int {
		keys := map[string]int{}
		for _, r := range records {
			keys[r.Details["key"]]++
		}
		return keys
	}
	var first []auditedRecord
	c.Eventually("a delivery recorded for each put at level 18", 3*time.Minute, func() bool {
		first = trailOf("node4")
		keys := recordedKeys(first)
		for _, key := range upgraded {
			if keys[key] == 0 {
				return false
			}
		}
		return true
	})
	events := map[string]bool{}
	for _, r := range first {
		if r.Action != "notification:Delivered" || r.Details["event_id"] == "" || events[r.Details["event_id"]] {
			t.Errorf("at level 18 the trail holds %+v: want one notification:Delivered for each event", r)
		}
		events[r.Details["event_id"]] = true
		switch key := r.Details["key"]; {
		case slices.Contains(upgraded, key):
		case slices.Contains(at17, key):
			t.Logf("%s, put at level 17, was acknowledged or redelivered after the rise and recorded then", key)
		default:
			t.Errorf("at level 18 the trail records %q, a key no put of this test made", key)
		}
	}
	for key, n := range recordedKeys(first) {
		if n != 1 {
			t.Errorf("at level 18 %s is recorded %d times, want once", key, n)
		}
	}
	for _, id := range nodes {
		if got := trailOf(id); len(got) != len(first) {
			t.Errorf("through %s %d records of notifications, through node4 %d", id, len(got), len(first))
		} else {
			for i := range got {
				if got[i].Sequence != first[i].Sequence || got[i].Hash != first[i].Hash {
					t.Errorf("through %s record %d is %d %s, through node4 %d %s", id, i, got[i].Sequence, got[i].Hash, first[i].Sequence, first[i].Hash)
				}
			}
		}
	}

	if status, body := call("node2", http.MethodPut, "/targets/hook", definition("photos/2026")); status != http.StatusOK {
		t.Fatalf("the target scoped to a sub-bucket at level 18 = %d %s", status, redacted(body))
	}
	for _, id := range nodes {
		c.Eventually("the scope through "+id, time.Minute, func() bool {
			var read struct {
				Buckets []string `json:"buckets"`
			}
			return json.Unmarshal(targetOf(id), &read) == nil && slices.Equal(read.Buckets, []string{"photos/2026"})
		})
		// The receiver is nowhere: the test fails, and says why.
		status, body := call(id, http.MethodPost, "/targets/hook/test", nil)
		var tested struct {
			Result string `json:"result"`
			Class  string `json:"class"`
		}
		if status != http.StatusOK || json.Unmarshal(body, &tested) != nil || tested.Result != "failed" || tested.Class == "" {
			t.Errorf("a test of the target through %s at level 18 = %d %s, want a failed test with its class", id, status, redacted(body))
		}
	}
	answering("node1")
	c.Stop("node1")
	if state := schema5MemberOf(t, c.MetaFile("node1", "state.db")); state.Schema != uint64(mine) {
		t.Errorf("at level 18 the state of node1 says schema %d; want %d", state.Schema, mine)
	}
	if highest, _ := raftLogSchemas(t, c.MetaFile("node1", "raft.db")); highest != mine {
		t.Errorf("at level 18 the Raft log of node1 holds no command above schema %d; want %d", highest, mine)
	}
	c.Restart("node1")
	c.WaitReady("node1")
}
