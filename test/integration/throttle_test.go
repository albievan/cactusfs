//go:build integration && !windows

package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/albievan/cactusfs/test/clustertest"
)

// throttleSettings is a throttle document of revision that limits the user
// tenant to rateMilli (thousandths of a request a second) with a burst of
// burst, in mode divided, queues on or off.
func throttleSettings(revision int64, rateMilli, burst int, queue bool) map[string]any {
	none := map[string]any{"rate_milli": 0}
	return map[string]any{
		"revision": revision, "enabled": true, "mode": "divided",
		"defaults": map[string]any{"user": none, "access_key": none, "address": none, "bucket": none},
		"queue":    map[string]any{"enabled": queue, "max_wait_ms": 10000, "depth": 64, "node_capacity": 1024},
		"entries":  []map[string]any{{"scope": "user", "key": "tenant", "rate_milli": rateMilli, "burst": burst}},
	}
}

// throttleNode is what the status says of one node.
type throttleNode struct {
	Node      string `json:"node"`
	Enforcing bool   `json:"enforcing"`
	Revision  int64  `json:"revision"`
	Gateways  int    `json:"gateways"`
	Counters  struct {
		Admitted          int64 `json:"admitted"`
		AdmittedAfterWait int64 `json:"admitted_after_wait"`
		RefusedQueueOff   int64 `json:"refused_queue_off"`
	} `json:"counters"`
	Top []struct {
		Scope string `json:"scope"`
		Key   string `json:"key"`
	} `json:"top"`
}

// throttleStatus asks a node how throttling stands on every node.
func throttleStatus(ctx context.Context, c *clustertest.Cluster, id, query string) (map[string]throttleNode, []string, error) {
	status, data, err := c.AdminJSON(ctx, id, http.MethodGet, "/throttling/status"+query, nil)
	if err != nil {
		return nil, nil, err
	}
	if status != http.StatusOK {
		return nil, nil, fmt.Errorf("GET /throttling/status through %s = %d: %s", id, status, data)
	}
	var answer struct {
		Nodes      []throttleNode `json:"nodes"`
		Unanswered []string       `json:"unanswered"`
	}
	if err := json.Unmarshal(data, &answer); err != nil {
		return nil, nil, fmt.Errorf("GET /throttling/status: %w", err)
	}
	nodes := map[string]throttleNode{}
	for _, n := range answer.Nodes {
		nodes[n.Node] = n
	}
	return nodes, answer.Unanswered, nil
}

// slowDown reports whether err is S3's 503 SlowDown.
func slowDown(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "SlowDown"
}

// TestThrottlingAcrossTheCluster (PLAN BR.17; ADR-0059): on a cluster of four
// gateways, node4 started with --throttle-enforce=false (break glass), a
// limit of 4 requests a second for the user tenant in mode divided is 1 a
// second on each node:
//   - every node applies a change within 2 s of its answer;
//   - with queues off a second request at once on one node is S3 503 SlowDown with
//     Retry-After, while another node still admits one, and node4 admits every one;
//   - the management API answers the same user 429 Throttled, scope user, with
//     Retry-After;
//   - aws-sdk-go-v2's standard retryer recovers from SlowDown by itself;
//   - with queues on, requests sent one after another to one node all succeed, in
//     the order they were sent, a second apart;
//   - the status names every node, G = 4, node4 not enforcing, the waits counted,
//     and with top=true the tenant among the busiest keys.
func TestThrottlingAcrossTheCluster(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	c := clustertest.Start(t, clustertest.Options{
		NodeEnv: map[string]map[string]string{"node4": {"CACTUSFS_THROTTLE_ENFORCE": "false"}},
	})
	root := gridBearer(c.AccessKey, c.SecretKey)
	tenantID, tenantSecret, err := gridUser(ctx, c, "node1", root, "tenant", map[string]any{"roles": []string{"read-write"}})
	if err != nil {
		t.Fatal(err)
	}
	tenant := gridBearer(tenantID, tenantSecret)
	if _, err := c.S3("node1").CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("paced")}); err != nil {
		t.Fatal(err)
	}
	if err := c.Put(ctx, "node1", "paced", "a.txt", []byte("paced")); err != nil {
		t.Fatal(err)
	}
	stores := map[string]*s3.Client{}
	for _, id := range clustertest.Nodes {
		stores[id] = gridS3(c, id, tenantID, tenantSecret)
		c.Eventually("the tenant's key works on "+id, 2*time.Minute, func() bool {
			_, err := stores[id].GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("paced"), Key: aws.String("a.txt")})
			return err == nil
		})
	}
	get := func(id string) error {
		out, err := stores[id].GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("paced"), Key: aws.String("a.txt")})
		if err == nil {
			_ = out.Body.Close()
		}
		return err
	}
	// applied puts a document and waits until every node holds its
	// revision, by the status asked of node1, within 2 s of the answer.
	applied := func(doc map[string]any) {
		t.Helper()
		status, data, err := c.AdminJSON(ctx, "node2", http.MethodPut, "/settings/throttling", doc)
		if err != nil || status != http.StatusOK {
			t.Fatalf("PUT /settings/throttling = %d, %v: %s", status, err, redacted(data))
		}
		var kept struct {
			Revision int64 `json:"revision"`
		}
		if err := json.Unmarshal(data, &kept); err != nil {
			t.Fatal(err)
		}
		answered := time.Now()
		for {
			asked := time.Now()
			nodes, unanswered, err := throttleStatus(ctx, c, "node1", "")
			all := err == nil && len(unanswered) == 0 && len(nodes) == len(clustertest.Nodes)
			for _, n := range nodes {
				all = all && n.Revision == kept.Revision
			}
			if all {
				t.Logf("revision %d held by every node %v after the answer", kept.Revision, asked.Sub(answered).Round(time.Millisecond))
				return
			}
			if asked.Sub(answered) > 2*time.Second {
				t.Fatalf("revision %d not held by every node within 2 s of the answer: %+v, %v, %v", kept.Revision, nodes, unanswered, err)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}

	// Divided, queues off: 4 a second, burst 4, is 1 a second, burst 1, on
	// each of the four gateways.
	applied(throttleSettings(0, 4000, 4, false))
	time.Sleep(1100 * time.Millisecond)
	if err := get("node1"); err != nil {
		t.Fatalf("the first request through node1 = %v", err)
	}
	err = get("node1")
	if !slowDown(err) {
		t.Fatalf("a second request at once through node1 = %v, want 503 SlowDown", err)
	}
	var withResponse interface{ HTTPStatusCode() int }
	if !errors.As(err, &withResponse) || withResponse.HTTPStatusCode() != http.StatusServiceUnavailable {
		t.Errorf("SlowDown came as %v, want status 503", err)
	}
	if err := get("node2"); err != nil {
		t.Errorf("node2's own share after node1's was used = %v", err)
	}
	for i := range 5 {
		if err := get("node4"); err != nil {
			t.Errorf("request %d through node4, which enforces nothing = %v", i, err)
		}
	}

	// The management API: 429 Throttled, the scope, Retry-After.
	time.Sleep(1100 * time.Millisecond)
	if status, _, body, err := gridCall(ctx, c, "node1", tenant, http.MethodGet, "/buckets", nil); err != nil || status != http.StatusOK {
		t.Fatalf("the tenant's first GET /buckets through node1 = %d, %v: %s", status, err, body)
	}
	status, header, body, err := gridCall(ctx, c, "node1", tenant, http.MethodGet, "/buckets", nil)
	if err != nil || status != http.StatusTooManyRequests {
		t.Fatalf("the tenant's second GET /buckets through node1 = %d, %v: %s; want 429", status, err, body)
	}
	var problem struct {
		Code  string `json:"code"`
		Scope string `json:"scope"`
	}
	if err := json.Unmarshal(body, &problem); err != nil || problem.Code != "Throttled" || problem.Scope != "user" || header.Get("Retry-After") != "1" {
		t.Errorf("the 429 = %s, Retry-After %q; want Throttled, scope user, Retry-After 1", body, header.Get("Retry-After"))
	}
	if strings.Contains(string(body), "tenant") || strings.Contains(string(body), "4000") {
		t.Errorf("the 429 names a key or a rate: %s", body)
	}

	// aws-sdk-go-v2 retries SlowDown with back-off and gets through.
	retrying := s3.NewFromConfig(aws.Config{
		Region:      "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider(tenantID, tenantSecret, ""),
		HTTPClient:  c.HTTP("node1"),
		Retryer:     func() aws.Retryer { return retry.AddWithMaxAttempts(retry.NewStandard(), 10) },
	}, func(o *s3.Options) {
		o.BaseEndpoint = aws.String("https://node1:9000")
		o.UsePathStyle = true
	})
	for i := range 3 {
		out, err := retrying.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("paced"), Key: aws.String("a.txt")})
		if err != nil {
			t.Fatalf("request %d of a retrying client = %v", i, err)
		}
		_ = out.Body.Close()
	}

	// Queues on: one after another, all succeed, in order, a second apart.
	// The queued requests go over connections opened beforehand: the
	// cluster's transport opens one per request, and a TLS handshake of
	// varying length could let a request sent later reach the node first.
	const queued = 3
	pooled, ok := c.HTTP("node1").Transport.(*http.Transport)
	if !ok {
		t.Fatalf("the cluster's transport is a %T", c.HTTP("node1").Transport)
	}
	pooled = pooled.Clone()
	pooled.DisableKeepAlives = false
	pooled.MaxIdleConnsPerHost = queued
	defer pooled.CloseIdleConnections()
	inOrder := s3.NewFromConfig(aws.Config{
		Region:      "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider(tenantID, tenantSecret, ""),
		HTTPClient:  &http.Client{Transport: pooled, Timeout: 2 * time.Minute},
		Retryer:     func() aws.Retryer { return retry.AddWithMaxAttempts(retry.NewStandard(), 1) },
	}, func(o *s3.Options) {
		o.BaseEndpoint = aws.String("https://node1:9000")
		o.UsePathStyle = true
	})
	getInOrder := func() error {
		out, err := inOrder.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("paced"), Key: aws.String("a.txt")})
		if err == nil {
			_ = out.Body.Close()
		}
		return err
	}
	// Warm the pool while queues are still off: requests at once, each on a
	// connection of its own, admitted or refused - what they are told does
	// not matter, only that their connections stay open.
	var warm sync.WaitGroup
	for range queued {
		warm.Go(func() { _ = getInOrder() })
	}
	warm.Wait()
	applied(throttleSettings(1, 4000, 4, true))
	time.Sleep(1100 * time.Millisecond)
	var (
		mu       sync.Mutex
		finished []int
		failures []error
		wg       sync.WaitGroup
	)
	began := time.Now()
	for i := range queued {
		wg.Go(func() {
			err := getInOrder()
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failures = append(failures, fmt.Errorf("queued request %d: %w", i, err))
				return
			}
			finished = append(finished, i)
		})
		// Sent one after another, 400 ms apart: each reaches the queue after
		// the one before, and all are queued within the first second.
		time.Sleep(400 * time.Millisecond)
	}
	wg.Wait()
	took := time.Since(began)
	if len(failures) != 0 {
		t.Fatalf("with queues on: %v", failures)
	}
	for i, n := range finished {
		if n != i {
			t.Errorf("queued requests finished in the order %v, want the order they were sent", finished)
			break
		}
	}
	if took < time.Duration(queued-1)*time.Second-200*time.Millisecond {
		t.Errorf("%d queued requests at 1 a second took %v: they were not held back", queued, took)
	}

	// The status of every node, and the busiest keys.
	nodes, unanswered, err := throttleStatus(ctx, c, "node3", "?top=true")
	if err != nil || len(unanswered) != 0 || len(nodes) != len(clustertest.Nodes) {
		t.Fatalf("the status through node3 = %+v, %v, %v", nodes, unanswered, err)
	}
	for id, n := range nodes {
		if n.Gateways != len(clustertest.Nodes) || n.Enforcing != (id != "node4") {
			t.Errorf("the status of %s = %+v; want G 4, enforcing unless node4", id, n)
		}
	}
	if n := nodes["node1"]; n.Counters.AdmittedAfterWait < queued-1 || n.Counters.RefusedQueueOff < 2 {
		t.Errorf("node1 counted %+v; want at least %d admitted after a wait and 2 refused with queues off", n.Counters, queued-1)
	}
	topped := false
	for _, k := range nodes["node1"].Top {
		topped = topped || k.Scope == "user" && k.Key == "tenant"
	}
	if !topped {
		t.Errorf("node1's busiest keys = %+v; want the user tenant", nodes["node1"].Top)
	}
	if len(nodes["node4"].Top) != 0 {
		t.Errorf("node4, which enforces nothing, keeps busy keys: %+v", nodes["node4"].Top)
	}
}
