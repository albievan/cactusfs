//go:build integration && !windows

package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/albievan/cactusfs/test/clustertest"
)

// clusterActivity is an activity as the admin API answers it.
type clusterActivity struct {
	ID        string `json:"id"`
	Node      string `json:"node"`
	State     string `json:"state"`
	Initiator struct {
		User        string `json:"user"`
		AccessKeyID string `json:"access_key_id"`
		Via         string `json:"via"`
	} `json:"initiator"`
	Listed     int64  `json:"listed"`
	Deleted    int64  `json:"deleted"`
	Failed     int64  `json:"failed"`
	Skipped    int64  `json:"skipped"`
	Threads    int    `json:"threads"`
	MayCancel  bool   `json:"may_cancel"`
	Kind       string `json:"kind"`
	Bucket     string `json:"bucket"`
	Bytes      int64  `json:"bytes"`
	BytesTotal int64  `json:"bytes_total"`
}

// clusterActivities lists the activities a node reports of the cluster.
func clusterActivities(ctx context.Context, c *clustertest.Cluster, id string, headers map[string]string, query string) []clusterActivity {
	status, _, body, err := gridCall(ctx, c, id, headers, http.MethodGet, "/activities"+query, nil)
	if err != nil || status != http.StatusOK {
		return nil
	}
	var list struct {
		Activities []clusterActivity `json:"activities"`
	}
	if json.Unmarshal(body, &list) != nil {
		return nil
	}
	return list.Activities
}

// TestActivitiesAcrossTheCluster (PLAN Goal AG): a bulk deletion started on
// one node runs there in the background as its user; another node lists it
// with who started it and its workers; a third stops it, and what it had
// not reached is still there; another user does not see it.
func TestActivitiesAcrossTheCluster(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	c := clustertest.Start(t, clustertest.Options{})
	root := gridBearer(c.AccessKey, c.SecretKey)
	cleanerID, cleanerSecret, err := gridUser(ctx, c, "node1", root, "cleaner", map[string]any{"roles": []string{"read-write"}})
	if err != nil {
		t.Fatal(err)
	}
	otherID, otherSecret, err := gridUser(ctx, c, "node1", root, "other", map[string]any{"roles": []string{"read-write"}})
	if err != nil {
		t.Fatal(err)
	}
	cleaner, other := gridBearer(cleanerID, cleanerSecret), gridBearer(otherID, otherSecret)

	const objects = 3000
	store := gridS3(c, "node1", cleanerID, cleanerSecret)
	c.Eventually("the user's key works on node1", 2*time.Minute, func() bool {
		_, err := store.ListBuckets(ctx, &s3.ListBucketsInput{})
		return err == nil
	})
	if _, err := gridS3(c, "node1", c.AccessKey, c.SecretKey).CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("sweep")}); err != nil {
		t.Fatal(err)
	}
	var (
		puts    sync.WaitGroup
		turn    = make(chan struct{}, 32)
		failed  sync.Once
		putFail error
	)
	for i := range objects {
		turn <- struct{}{}
		puts.Go(func() {
			defer func() { <-turn }()
			if _, err := store.PutObject(ctx, &s3.PutObjectInput{
				Bucket: aws.String("sweep"), Key: aws.String(fmt.Sprintf("logs/%05d", i)), Body: strings.NewReader("x"),
			}); err != nil {
				failed.Do(func() { putFail = err })
			}
		})
	}
	puts.Wait()
	if putFail != nil {
		t.Fatal(putFail)
	}

	// Started on node1, with uploads going on there meanwhile.
	status, _, body, err := gridCall(ctx, c, "node1", cleaner, http.MethodPost, "/buckets/sweep/deletions", map[string]any{"all": true})
	if err != nil || status != http.StatusAccepted {
		t.Fatalf("POST /buckets/sweep/deletions = %d %s (%v)", status, body, err)
	}
	var started clusterActivity
	if err := json.Unmarshal(body, &started); err != nil {
		t.Fatal(err)
	}
	var uploads sync.WaitGroup
	stopUploads := make(chan struct{})
	uploads.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stopUploads:
				return
			default:
			}
			_, _ = store.PutObject(ctx, &s3.PutObjectInput{
				Bucket: aws.String("sweep"), Key: aws.String(fmt.Sprintf("new/%05d", i)), Body: strings.NewReader("y"),
			})
		}
	})
	defer func() {
		close(stopUploads)
		uploads.Wait()
	}()

	// node2 lists it, with who started it and its workers.
	var seen clusterActivity
	c.Eventually("node2 lists the deletion while it runs", time.Minute, func() bool {
		status, _, body, err := gridCall(ctx, c, "node2", root, http.MethodGet, "/activities?state=running", nil)
		if err != nil || status != http.StatusOK {
			return false
		}
		var list struct {
			Activities []clusterActivity `json:"activities"`
		}
		if json.Unmarshal(body, &list) != nil {
			return false
		}
		for _, a := range list.Activities {
			if a.ID == started.ID && a.Threads > 0 {
				seen = a
				return true
			}
		}
		return false
	})
	if seen.Node != started.Node || seen.Initiator.User != "cleaner" || seen.Initiator.AccessKeyID != cleanerID || seen.Initiator.Via != "api-key" {
		t.Errorf("node2 lists %+v", seen)
	}
	// Another user sees none of it.
	status, _, body, err = gridCall(ctx, c, "node3", other, http.MethodGet, "/activities", nil)
	if err != nil || status != http.StatusOK || strings.Contains(string(body), started.ID) {
		t.Errorf("another user's list = %d %s (%v)", status, body, err)
	}

	// node3 stops it.
	status, _, body, err = gridCall(ctx, c, "node3", root, http.MethodPost, "/activities/"+started.ID+"/cancel", map[string]any{})
	if err != nil || status != http.StatusAccepted {
		t.Fatalf("the kill from node3 = %d %s (%v)", status, body, err)
	}
	var ended clusterActivity
	c.Eventually("the deletion ends", 2*time.Minute, func() bool {
		status, _, body, err := gridCall(ctx, c, "node2", cleaner, http.MethodGet, "/activities/"+started.ID, nil)
		return err == nil && status == http.StatusOK && json.Unmarshal(body, &ended) == nil &&
			(ended.State == "cancelled" || ended.State == "done")
	})
	if ended.Deleted+ended.Failed+ended.Skipped != ended.Listed {
		t.Errorf("ended %+v: deleted, failed and skipped do not add up to listed", ended)
	}
	if ended.State == "cancelled" && ended.Deleted >= objects {
		t.Errorf("stopped, yet every object was deleted: %+v", ended)
	}
	// What it did not delete is still there.
	left := 0
	paginator := s3.NewListObjectsV2Paginator(store, &s3.ListObjectsV2Input{Bucket: aws.String("sweep"), Prefix: aws.String("logs/")})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		left += len(page.Contents)
	}
	if int64(left) != objects-ended.Deleted {
		t.Errorf("%d objects left, after %d of %d were deleted", left, ended.Deleted, objects)
	}

	// An upload is an activity of its uploader too: one whose client has
	// stopped sending, on node1, is listed from node2 and killed from
	// node3, and nothing of it is stored.
	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	go func() { _, _ = writer.Write([]byte("the first bytes of a stalled upload")) }()
	stalled, err := http.NewRequestWithContext(ctx, http.MethodPut, "https://node1:9001/api/v1/buckets/sweep/object?key=stalled", reader)
	if err != nil {
		t.Fatal(err)
	}
	stalled.ContentLength = 1 << 20
	stalled.Header.Set("Content-Type", "application/octet-stream")
	for name, value := range cleaner {
		stalled.Header.Set(name, value)
	}
	answered := make(chan int, 1)
	go func() {
		resp, err := c.Admin("node1").Do(stalled)
		if err != nil {
			answered <- 0
			return
		}
		_ = resp.Body.Close()
		answered <- resp.StatusCode
	}()
	var upload clusterActivity
	c.Eventually("node2 lists the upload", time.Minute, func() bool {
		for _, a := range clusterActivities(ctx, c, "node2", root, "?state=running") {
			if a.Kind == "upload" && a.Bucket == "sweep" && a.Initiator.User == "cleaner" && a.BytesTotal == 1<<20 && a.Bytes > 0 {
				upload = a
				return true
			}
		}
		return false
	})
	if upload.Node != started.Node || upload.Threads != 1 {
		t.Errorf("the upload as node2 lists it: %+v", upload)
	}
	status, _, body, err = gridCall(ctx, c, "node3", root, http.MethodPost, "/activities/"+upload.ID+"/cancel", map[string]any{})
	if err != nil || status != http.StatusAccepted {
		t.Fatalf("the kill of the upload from node3 = %d %s (%v)", status, body, err)
	}
	select {
	case code := <-answered:
		if code >= 200 && code < 300 {
			t.Errorf("a killed upload was answered %d", code)
		}
	case <-time.After(time.Minute):
		t.Fatal("the killed upload was never answered")
	}
	if _, err := store.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("sweep"), Key: aws.String("stalled")}); err == nil {
		t.Error("a killed upload was stored")
	}

	// The nodes' own work is listed too, as the node's.
	c.Eventually("a pass of a node's own work is listed", 3*time.Minute, func() bool {
		for _, a := range clusterActivities(ctx, c, "node4", root, "") {
			if a.Initiator.Via == "service" {
				return true
			}
		}
		return false
	})
	for _, a := range clusterActivities(ctx, c, "node4", other, "") {
		if a.Initiator.Via == "service" {
			t.Errorf("another user sees the node's own work: %+v", a)
		}
	}
}

// fillBucket stores n objects under prefix in a new bucket, as root.
func fillBucket(ctx context.Context, t *testing.T, c *clustertest.Cluster, name, prefix string, n int) {
	t.Helper()
	root := gridS3(c, "node1", c.AccessKey, c.SecretKey)
	if _, err := root.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(name)}); err != nil {
		t.Fatal(err)
	}
	var (
		puts    sync.WaitGroup
		turn    = make(chan struct{}, 32)
		failed  sync.Once
		putFail error
	)
	for i := range n {
		turn <- struct{}{}
		puts.Go(func() {
			defer func() { <-turn }()
			if _, err := root.PutObject(ctx, &s3.PutObjectInput{
				Bucket: aws.String(name), Key: aws.String(fmt.Sprintf("%s%05d", prefix, i)), Body: strings.NewReader("x"),
			}); err != nil {
				failed.Do(func() { putFail = err })
			}
		})
	}
	puts.Wait()
	if putFail != nil {
		t.Fatal(putFail)
	}
}

// startAndWatch starts a delete-all of a bucket on a node as root and waits
// until it has deleted at least min objects and had the time to checkpoint.
func startAndWatch(ctx context.Context, t *testing.T, c *clustertest.Cluster, node, bucket string, least int64) clusterActivity {
	t.Helper()
	root := gridBearer(c.AccessKey, c.SecretKey)
	status, _, body, err := gridCall(ctx, c, node, root, http.MethodPost, "/buckets/"+bucket+"/deletions", map[string]any{"all": true})
	if err != nil || status != http.StatusAccepted {
		t.Fatalf("POST /buckets/%s/deletions on %s = %d %s (%v)", bucket, node, status, body, err)
	}
	var started struct {
		clusterActivity
		Durable bool `json:"durable"`
	}
	if err := json.Unmarshal(body, &started); err != nil {
		t.Fatal(err)
	}
	if !started.Durable {
		t.Fatalf("a deletion on a cluster of schema 10 is not stored: %s", body)
	}
	begun := time.Now()
	c.Eventually("the deletion to be well under way", 2*time.Minute, func() bool {
		status, _, body, err := gridCall(ctx, c, node, root, http.MethodGet, "/activities/"+started.ID, nil)
		var a clusterActivity
		return err == nil && status == http.StatusOK && json.Unmarshal(body, &a) == nil && a.Deleted >= least && time.Since(begun) > 7*time.Second
	})
	return started.clusterActivity
}

// TestADeletionResumesAfterItsNodeStops (PLAN AG.11, ADR-0041): a stored
// deletion whose node is killed is claimed by another once its lease runs
// out and ends with nothing left; one whose node restarts is taken back by
// that node.
func TestADeletionResumesAfterItsNodeStops(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()
	c := clustertest.Start(t, clustertest.Options{})
	root := gridBearer(c.AccessKey, c.SecretKey)
	left := func(bucket string) int {
		n := 0
		paginator := s3.NewListObjectsV2Paginator(gridS3(c, "node1", c.AccessKey, c.SecretKey), &s3.ListObjectsV2Input{Bucket: aws.String(bucket)})
		for paginator.HasMorePages() {
			page, err := paginator.NextPage(ctx)
			if err != nil {
				t.Fatal(err)
			}
			n += len(page.Contents)
		}
		return n
	}
	ended := func(node, id string, what string) clusterActivity {
		var a clusterActivity
		c.Eventually(what, 5*time.Minute, func() bool {
			status, _, body, err := gridCall(ctx, c, node, root, http.MethodGet, "/activities/"+id, nil)
			return err == nil && status == http.StatusOK && json.Unmarshal(body, &a) == nil && a.State == "done"
		})
		return a
	}

	// Killed: another node takes it over.
	fillBucket(ctx, t, c, "killed", "k/", 8000)
	a := startAndWatch(ctx, t, c, "node2", "killed", 1500)
	c.Kill("node2")
	done := ended("node1", a.ID, "another node to finish the deletion of the killed node")
	if done.Node == "node2" || done.Deleted+done.Failed+done.Skipped != done.Listed {
		t.Errorf("after the takeover: %+v", done)
	}
	if n := left("killed"); n != 0 {
		t.Errorf("%d objects left after the takeover", n)
	}

	// Restarted: its own node takes it back.
	fillBucket(ctx, t, c, "restarted", "r/", 8000)
	b := startAndWatch(ctx, t, c, "node3", "restarted", 1500)
	c.Restart("node3")
	c.WaitReady("node3")
	back := ended("node1", b.ID, "the restarted node to finish its own deletion")
	if back.Node != "node3" || back.Deleted+back.Failed+back.Skipped != back.Listed {
		t.Errorf("after the restart: %+v", back)
	}
	if n := left("restarted"); n != 0 {
		t.Errorf("%d objects left after the restart", n)
	}
}
