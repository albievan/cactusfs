//go:build integration && !windows

package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/testcontainers/testcontainers-go"

	"github.com/albievan/cactusfs/internal/adapters/events/webhook"
	"github.com/albievan/cactusfs/test/clustertest"
)

// The bucket and targets of TestNotificationsAreAuditedAcrossTheCluster.
const (
	auditedBucket = "audited"
	// auditedHook is told of every put; auditedLocked is given the wrong
	// bearer secret, so the receiver refuses it 401, until it is given the
	// right one; auditedTrail is sent the audit trail.
	auditedHook   = "told"
	auditedLocked = "locked"
	auditedTrail  = "trail-out"
)

// auditedRecord is a record of the audit trail as GET /audit gives it.
type auditedRecord struct {
	Sequence uint64            `json:"sequence"`
	Action   string            `json:"action"`
	Resource string            `json:"resource"`
	Outcome  string            `json:"outcome"`
	Hash     string            `json:"hash"`
	Details  map[string]string `json:"details"`
}

// signedArrivals counts the notifications the receiver took that are
// signed under signingKey, by event ID.
func signedArrivals(ctx context.Context, receiver *testcontainers.DockerContainer, signingKey string) (map[string]int, error) {
	lines, err := receiverLines(ctx, receiver)
	if err != nil {
		return nil, err
	}
	ids := map[string]int{}
	for _, line := range lines {
		var got receiverRecord
		if err := json.Unmarshal(line, &got); err != nil {
			return nil, fmt.Errorf("a line of the receiver's records: %w", err)
		}
		if got.Type == "cactusfs.notification.object.v1" && webhook.Verify([]byte(signingKey), got.Timestamp, got.Body, got.Signature) {
			ids[got.ID]++
		}
	}
	return ids, nil
}

// TestNotificationsAreAuditedAcrossTheCluster: the notifications sent, and
// where, in the audit trail of the product as it is deployed (ADR-0057,
// PLAN BO.12), on four nodes, to a webhook receiver that is also sent the
// audit trail.
//
// Every put told to the target is recorded once as notification:Delivered,
// with every field of ADR-0057 and neither the path nor the secret of the
// target; the records read through two nodes are the same records, hash for
// hash. The leader is killed, and the puts after it are recorded once each
// too. A target the receiver refuses 401 is recorded notification:Failed,
// then notification:Stalled; given the right secret, its notifications are
// recorded Delivered with more than one attempt. The exported trail holds
// the records and no path, secret or signing key. Once nothing is written,
// the trail of notifications does not grow for 30 s: the target that is sent
// the trail does not feed itself.
func TestNotificationsAreAuditedAcrossTheCluster(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()
	bin := buildReceiver(ctx, t)
	c := clustertest.Start(t, clustertest.Options{})
	nodes := clustertest.Nodes
	root := gridBearer(c.AccessKey, c.SecretKey)
	ca := newNotifyCA(t)
	bearer, wrong, path := randomToken(t), randomToken(t), "/hooks/"+randomToken(t)
	receiver := startReceiver(ctx, t, c.Network(), bin, ca, path, bearer)

	call := func(id, method, apiPath string, body any) (int, []byte) {
		t.Helper()
		var (
			status int
			answer []byte
		)
		c.Eventually(fmt.Sprintf("%s %s through %s to be answered", method, apiPath, id), 2*time.Minute, func() bool {
			var err error
			status, _, answer, err = gridCall(ctx, c, id, root, method, apiPath, body)
			return err == nil && status != 0 && status != http.StatusServiceUnavailable
		})
		return status, answer
	}
	define := func(name string, buckets []string, audited bool, secret string) string {
		t.Helper()
		status, body := call("node2", http.MethodPut, "/targets/"+name, map[string]any{
			"kind": "webhook", "endpoint": "https://" + receiverHost + ":" + receiverPort + path, "ca_pem": string(ca.pem),
			"buckets": buckets, "audit": audited, "auth": map[string]any{"mode": "bearer", "secret": secret},
		})
		var made struct {
			SigningKey string `json:"signing_key"`
		}
		if status != http.StatusOK || json.Unmarshal(body, &made) != nil {
			t.Fatalf("PUT the target %s = %d %s", name, status, redacted(body))
		}
		return made.SigningKey
	}
	hookKey := define(auditedHook, []string{auditedBucket}, false, bearer)
	trailKey := define(auditedTrail, []string{}, true, bearer)
	lockedKey := define(auditedLocked, []string{auditedBucket}, false, wrong)

	if _, err := c.S3("node1").CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(auditedBucket)}); err != nil {
		t.Fatalf("CreateBucket %s: %v", auditedBucket, err)
	}
	created := []types.Event{types.EventS3ObjectCreated}
	if _, err := c.S3("node3").PutBucketNotificationConfiguration(ctx, &s3.PutBucketNotificationConfigurationInput{
		Bucket: aws.String(auditedBucket),
		NotificationConfiguration: &types.NotificationConfiguration{
			QueueConfigurations: []types.QueueConfiguration{
				{QueueArn: aws.String("arn:cactusfs:notify:::" + auditedHook), Events: created},
				{QueueArn: aws.String("arn:cactusfs:notify:::" + auditedLocked), Events: created},
			},
		},
	}); err != nil {
		t.Fatalf("PutBucketNotificationConfiguration: %v", err)
	}
	put := func(from, to int, through []string) {
		t.Helper()
		for i := from; i < to; i++ {
			key := fmt.Sprintf("k%02d.txt", i)
			id := through[i%len(through)]
			c.Eventually(fmt.Sprintf("PUT %s through %s", key, id), 2*time.Minute, func() bool {
				return c.Put(ctx, id, auditedBucket, key, []byte("the contents of "+key)) == nil
			})
		}
	}
	// records reads, through a node, every record of the action (exact or
	// ending in *) on the target named, oldest first.
	records := func(id, action, target string) []auditedRecord {
		t.Helper()
		query := url.Values{"action": {action}, "resource": {"arn:cactusfs:admin:::target/" + target}, "limit": {"1000"}}
		status, body := call(id, http.MethodGet, "/audit?"+query.Encode(), nil)
		var page struct {
			Records []auditedRecord `json:"records"`
		}
		if status != http.StatusOK || json.Unmarshal(body, &page) != nil {
			t.Fatalf("GET /audit for %s on %s through %s = %d %s", action, target, id, status, redacted(body))
		}
		return page.Records
	}
	// once says that every record of Delivered of the hook is of an event
	// of its own, and that there are want of them.
	once := func(when, id string, want int) []auditedRecord {
		t.Helper()
		var got []auditedRecord
		c.Eventually(fmt.Sprintf("%s: %d deliveries recorded through %s", when, want, id), 4*time.Minute, func() bool {
			got = records(id, "notification:Delivered", auditedHook)
			return len(got) >= want
		})
		seen := map[string]bool{}
		for _, r := range got {
			if seen[r.Details["event_id"]] {
				t.Errorf("%s: the event %s is recorded delivered more than once", when, r.Details["event_id"])
			}
			seen[r.Details["event_id"]] = true
		}
		if len(got) != want {
			t.Errorf("%s: %d deliveries recorded, want %d", when, len(got), want)
		}
		return got
	}
	secrets := []string{path, bearer, wrong, hookKey, trailKey, lockedKey}
	clean := func(what string, values map[string]string) {
		t.Helper()
		for k, v := range values {
			for _, secret := range secrets {
				if strings.Contains(v, secret) {
					t.Errorf("%s holds a path, secret or key of a target in %s", what, k)
				}
			}
		}
	}

	// Ten puts, each recorded once with every field.
	put(0, 10, nodes)
	c.Eventually("the receiver to be told of the ten puts", 3*time.Minute, func() bool {
		ids, err := signedArrivals(ctx, receiver, hookKey)
		if err != nil {
			t.Fatal(err)
		}
		return len(ids) >= 10
	})
	delivered := once("ten puts", "node4", 10)
	for _, r := range delivered {
		d := r.Details
		if r.Outcome != "success" || d["target"] != auditedHook || d["kind"] != "webhook" || d["endpoint"] != "https://"+receiverHost+":"+receiverPort ||
			d["endpoint_path_set"] != "true" || d["bucket"] != auditedBucket || !strings.HasPrefix(d["key"], "k") || d["event"] != "put" ||
			d["attempts"] == "" || d["status"] != "2xx" || d["node"] == "" || d["event_id"] == "" {
			t.Errorf("a record of a delivery lacks a field of ADR-0057: %+v", r)
		}
		clean("a record of a delivery", d)
	}
	hashes := func(rs []auditedRecord) []string {
		var out []string
		for _, r := range rs {
			out = append(out, strconv.FormatUint(r.Sequence, 10)+" "+r.Hash)
		}
		return out
	}
	if other := records("node1", "notification:Delivered", auditedHook); !slices.Equal(hashes(other), hashes(delivered)) {
		t.Errorf("the records of the deliveries through node1 and node4 differ:\n%v\n%v", hashes(other), hashes(delivered))
	}

	// The target the receiver refuses: Failed, then Stalled.
	var failed []auditedRecord
	c.Eventually("the refused target to be recorded failed", 3*time.Minute, func() bool {
		failed = records("node2", "notification:Failed", auditedLocked)
		return len(failed) > 0
	})
	if d := failed[0].Details; d["class"] != "auth" || d["target"] != auditedLocked {
		t.Errorf("the record of the failure: %+v", failed[0])
	}
	clean("a record of a failure", failed[0].Details)
	c.Eventually("the refused target to be recorded stalled", 5*time.Minute, func() bool {
		return len(records("node3", "notification:Stalled", auditedLocked)) > 0
	})

	// The leader is killed; what is put after it is recorded once too.
	victim, err := askLeader(ctx, c, "node4")
	if err != nil {
		t.Fatalf("who leads before the kill: %v", err)
	}
	c.Kill(victim)
	var left []string
	for _, id := range nodes {
		if id != victim {
			left = append(left, id)
		}
	}
	put(10, 15, left)
	after := once("after the kill of "+victim, left[0], 15)
	if other := records(left[1], "notification:Delivered", auditedHook); !slices.Equal(hashes(other), hashes(after)) {
		t.Errorf("after the kill the records through %s and %s differ", left[0], left[1])
	}

	// Given the right secret, the refused target takes what waited: more
	// than one attempt each.
	status, body := call(left[0], http.MethodPut, "/targets/"+auditedLocked, map[string]any{
		"kind": "webhook", "endpoint": "https://" + receiverHost + ":" + receiverPort + path, "ca_pem": string(ca.pem),
		"buckets": []string{auditedBucket}, "auth": map[string]any{"mode": "bearer", "secret": bearer},
	})
	if status != http.StatusOK {
		t.Fatalf("the refused target given the right secret = %d %s", status, redacted(body))
	}
	var recovered []auditedRecord
	c.Eventually("the recovered target's deliveries to be recorded", 5*time.Minute, func() bool {
		recovered = records(left[1], "notification:Delivered", auditedLocked)
		return len(recovered) >= 15
	})
	if attempts, _ := strconv.Atoi(recovered[0].Details["attempts"]); attempts < 2 {
		t.Errorf("the first delivery of the recovered target took %d attempts, want more than one: %+v", attempts, recovered[0])
	}

	// The exported trail holds the records, and no secret.
	c.Eventually("the exported trail to hold every delivery", 5*time.Minute, func() bool {
		held, _, err := receiverTrail(ctx, receiver, trailKey)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, r := range held {
			if r.Action == "notification:Delivered" && strings.HasSuffix(r.Resource, "/"+auditedHook) {
				clean("an exported record", r.Details)
				count++
			}
		}
		return count >= 15
	})

	// Nothing is written now: the trail of notifications stays as it is.
	count := func() int {
		total := 0
		for _, target := range []string{auditedHook, auditedLocked, auditedTrail} {
			total += len(records(left[0], "notification:*", target))
		}
		return total
	}
	settled := count()
	time.Sleep(30 * time.Second)
	if now := count(); now != settled {
		t.Errorf("the records of notifications grew from %d to %d in 30 s with nothing written", settled, now)
	}
}
