//go:build integration && !windows

package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/testcontainers/testcontainers-go"

	"github.com/albievan/cactusfs/internal/adapters/events/webhook"
	"github.com/albievan/cactusfs/test/clustertest"
)

// The bucket, sub-bucket and target of TestTargetsAreTestedAndScopedToSubBuckets.
const (
	scopedBucket = "scoped"
	scopedSub    = "2026"
	scopedTarget = "probe"
	// typeTargetTest is the X-Cactusfs-Event-Type of a test message
	// (ADR-0056).
	typeTargetTest = "cactusfs.target.test.v1"
)

// shownTargetTest is what POST /targets/{name}/test answers.
type shownTargetTest struct {
	Result string `json:"result"`
	Class  string `json:"class"`
	TestID string `json:"test_id"`
}

// shownAuditPage is what GET /audit answers, as far as these tests read it.
type shownAuditPage struct {
	Records []struct {
		Action   string            `json:"action"`
		Resource string            `json:"resource"`
		Outcome  string            `json:"outcome"`
		Details  map[string]string `json:"details"`
	} `json:"records"`
}

// receiverRecordsOf reads what the receiver took of one type, in the order it
// took it, each signed under signingKey.
func receiverRecordsOf(ctx context.Context, receiver *testcontainers.DockerContainer, signingKey, kind string) ([]receiverRecord, error) {
	lines, err := receiverLines(ctx, receiver)
	if err != nil {
		return nil, err
	}
	var records []receiverRecord
	for _, line := range lines {
		var got receiverRecord
		if err := json.Unmarshal(line, &got); err != nil {
			return nil, fmt.Errorf("a line of the receiver's records: %w", err)
		}
		if !webhook.Verify([]byte(signingKey), got.Timestamp, got.Body, got.Signature) {
			return nil, fmt.Errorf("message %s: the signature %q does not verify", got.ID, got.Signature)
		}
		if got.Type == kind {
			records = append(records, got)
		}
	}
	return records, nil
}

// TestTargetsAreTestedAndScopedToSubBuckets: tests of targets and targets
// scoped to a sub-bucket in the product as it is deployed (ADR-0056,
// ADR-0057; PLAN BN.7, BO.7), on four nodes, to a webhook receiver.
//
// The target is scoped to the sub-bucket scoped/2026, and a target scoped
// to a sub-bucket that is not there is refused. A test asked through every
// node is sent by the leader - the receiver takes four test messages, each
// with the ID its answer named, signed as a notification is - and each is
// in the audit trail as admin:TestTarget. Of two puts in the bucket only the
// one under the sub-bucket is told, and its delivery is in the audit trail,
// read through every node, as notification:Delivered. Then the leader is
// killed: a test through a node that is left is answered by the new leader.
func TestTargetsAreTestedAndScopedToSubBuckets(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()
	bin := buildReceiver(ctx, t)
	c := clustertest.Start(t, clustertest.Options{})
	nodes := clustertest.Nodes
	root := gridBearer(c.AccessKey, c.SecretKey)
	ca := newNotifyCA(t)
	bearer, path := randomToken(t), "/hooks/"+randomToken(t)
	receiver := startReceiver(ctx, t, c.Network(), bin, ca, path, bearer)

	call := func(id, method, apiPath string, body any) (int, []byte) {
		t.Helper()
		headers := root
		if method == http.MethodPost && body == nil {
			// Every POST says its body is JSON, even one that has none.
			headers = map[string]string{"Authorization": root["Authorization"], "Content-Type": "application/json"}
		}
		var (
			status int
			answer []byte
		)
		c.Eventually(fmt.Sprintf("%s %s through %s to be answered", method, apiPath, id), 2*time.Minute, func() bool {
			var err error
			status, _, answer, err = gridCall(ctx, c, id, headers, method, apiPath, body)
			return err == nil && status != 0 && status != http.StatusServiceUnavailable
		})
		return status, answer
	}

	if _, err := c.S3("node1").CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(scopedBucket)}); err != nil {
		t.Fatalf("CreateBucket %s: %v", scopedBucket, err)
	}
	if status, body := call("node2", http.MethodPut, "/buckets/"+scopedBucket+"/subbuckets/"+scopedSub, map[string]any{}); status != http.StatusOK {
		t.Fatalf("PUT the sub-bucket = %d %s", status, redacted(body))
	}
	definition := func(entry string) map[string]any {
		return map[string]any{
			"kind": "webhook", "endpoint": "https://" + receiverHost + ":" + receiverPort + path, "ca_pem": string(ca.pem),
			"buckets": []string{entry}, "auth": map[string]any{"mode": "bearer", "secret": bearer},
		}
	}
	if status, body := call("node3", http.MethodPut, "/targets/"+scopedTarget, definition(scopedBucket+"/nothere")); status != http.StatusBadRequest {
		t.Fatalf("a target scoped to a sub-bucket that is not there = %d %s, want 400", status, redacted(body))
	}
	status, body := call("node3", http.MethodPut, "/targets/"+scopedTarget, definition(scopedBucket+"/"+scopedSub))
	var made struct {
		SigningKey string `json:"signing_key"`
		Target     struct {
			Buckets []string `json:"buckets"`
		} `json:"target"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &made) != nil || made.SigningKey == "" ||
		!slices.Equal(made.Target.Buckets, []string{scopedBucket + "/" + scopedSub}) {
		t.Fatalf("PUT the target scoped to %s/%s = %d %s", scopedBucket, scopedSub, status, redacted(body))
	}

	// A test through every node.
	resource := "arn:cactusfs:admin:::target/" + scopedTarget
	test := func(id string) shownTargetTest {
		t.Helper()
		status, body := call(id, http.MethodPost, "/targets/"+scopedTarget+"/test", nil)
		var shown shownTargetTest
		if status != http.StatusOK || json.Unmarshal(body, &shown) != nil || shown.Result != "ok" || len(shown.TestID) != 32 {
			t.Fatalf("POST /targets/%s/test through %s = %d %s", scopedTarget, id, status, redacted(body))
		}
		return shown
	}
	var ids []string
	for _, id := range nodes {
		ids = append(ids, test(id).TestID)
	}
	var tests []receiverRecord
	c.Eventually("the receiver to take the four test messages", 2*time.Minute, func() bool {
		var err error
		tests, err = receiverRecordsOf(ctx, receiver, made.SigningKey, typeTargetTest)
		if err != nil {
			t.Fatal(err)
		}
		return len(tests) >= len(ids)
	})
	for i, got := range tests {
		var message struct{ Event, Target, TestID string }
		if err := json.Unmarshal(got.Body, &message); err != nil || message.Event != "s3:TestEvent" || message.Target != scopedTarget || message.TestID != ids[i] {
			t.Errorf("test message %d: %s (%v), want the test %s", i, got.Body, err, ids[i])
		}
	}
	audited := func(id, action string, want int) shownAuditPage {
		t.Helper()
		query := url.Values{"action": {action}, "resource": {resource}}
		var page shownAuditPage
		c.Eventually(fmt.Sprintf("%d records of %s through %s", want, action, id), 2*time.Minute, func() bool {
			status, body := call(id, http.MethodGet, "/audit?"+query.Encode(), nil)
			page = shownAuditPage{}
			return status == http.StatusOK && json.Unmarshal(body, &page) == nil && len(page.Records) >= want
		})
		return page
	}
	page := audited("node4", "admin:TestTarget", len(ids))
	for i, r := range page.Records {
		if r.Details["result"] != "ok" || r.Details["test_id"] != ids[i] || r.Details["endpoint_path_set"] != "true" {
			t.Errorf("the record of test %d: %+v", i, r)
		}
	}

	// Of two puts only the one under the sub-bucket is told.
	if _, err := c.S3("node2").PutBucketNotificationConfiguration(ctx, &s3.PutBucketNotificationConfigurationInput{
		Bucket: aws.String(scopedBucket),
		NotificationConfiguration: &types.NotificationConfiguration{
			QueueConfigurations: []types.QueueConfiguration{{
				QueueArn: aws.String("arn:cactusfs:notify:::" + scopedTarget), Events: []types.Event{types.EventS3ObjectCreated},
			}},
		},
	}); err != nil {
		t.Fatalf("PutBucketNotificationConfiguration: %v", err)
	}
	for _, key := range []string{"elsewhere.txt", scopedSub + "/inside.txt"} {
		if err := c.Put(ctx, "node3", scopedBucket, key, []byte("the contents of "+key)); err != nil {
			t.Fatalf("PUT %s: %v", key, err)
		}
	}
	var told []receiverRecord
	c.Eventually("the receiver to be told of the put under the sub-bucket", 2*time.Minute, func() bool {
		var err error
		told, err = receiverRecordsOf(ctx, receiver, made.SigningKey, "cactusfs.notification.object.v1")
		if err != nil {
			t.Fatal(err)
		}
		return len(told) > 0
	})
	for _, id := range nodes {
		records := audited(id, "notification:Delivered", 1).Records
		if len(records) != 1 || records[0].Details["key"] != scopedSub+"/inside.txt" || records[0].Details["bucket"] != scopedBucket {
			t.Errorf("the deliveries in the audit trail through %s: %+v, want the one put under the sub-bucket", id, records)
		}
	}
	told, err := receiverRecordsOf(ctx, receiver, made.SigningKey, "cactusfs.notification.object.v1")
	if err != nil {
		t.Fatal(err)
	}
	for _, got := range told {
		arrival, err := parseArrivalOf(got)
		if err != nil || arrival != scopedSub+"/inside.txt" {
			t.Errorf("the target scoped to %s/%s was told of %q (%v)", scopedBucket, scopedSub, arrival, err)
		}
	}

	// The leader is killed; a test through a node that is left is
	// answered by the next.
	victim, err := askLeader(ctx, c, "node4")
	if err != nil {
		t.Fatalf("who leads before the kill: %v", err)
	}
	c.Kill(victim)
	other := nodes[0]
	if other == victim {
		other = nodes[1]
	}
	after := test(other)
	c.Eventually("the receiver to take the test after the kill", 2*time.Minute, func() bool {
		tests, err := receiverRecordsOf(ctx, receiver, made.SigningKey, typeTargetTest)
		if err != nil {
			t.Fatal(err)
		}
		for _, got := range tests {
			var message struct{ TestID string }
			if json.Unmarshal(got.Body, &message) == nil && message.TestID == after.TestID {
				return true
			}
		}
		return false
	})
	t.Logf("the leader %s was killed; the test %s through %s was sent by the next", victim, after.TestID, other)
}

// secretFields are the fields of an answer that a failure never prints: a
// signing key, a secret, the CA certificates of a target.
var secretFields = []string{"signing_key", "secret", "ca_pem"}

// redacted returns an answer as a failure may print it: JSON without its
// secret fields, at whatever depth; an answer that is not JSON only by its
// length.
func redacted(body []byte) string {
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		return fmt.Sprintf("(%d bytes, not JSON)", len(body))
	}
	var strip func(any)
	strip = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			for _, name := range secretFields {
				if _, ok := t[name]; ok {
					t[name] = "(redacted)"
				}
			}
			for _, inner := range t {
				strip(inner)
			}
		case []any:
			for _, inner := range t {
				strip(inner)
			}
		}
	}
	strip(value)
	out, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprintf("(%d bytes)", len(body))
	}
	return string(out)
}

// parseArrivalOf returns the key of the S3 record of a notification the
// receiver took.
func parseArrivalOf(got receiverRecord) (string, error) {
	var record notifyRecord
	if err := json.Unmarshal(got.Body, &record); err != nil {
		return "", fmt.Errorf("message %s: %w: %s", got.ID, err, got.Body)
	}
	if len(record.Records) != 1 {
		return "", fmt.Errorf("message %s holds %d records: %s", got.ID, len(record.Records), got.Body)
	}
	return url.QueryUnescape(record.Records[0].S3.Object.Key)
}
