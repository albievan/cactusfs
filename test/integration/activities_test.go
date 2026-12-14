//go:build integration && !windows

package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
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
	Listed    int64 `json:"listed"`
	Deleted   int64 `json:"deleted"`
	Failed    int64 `json:"failed"`
	Skipped   int64 `json:"skipped"`
	Threads   int   `json:"threads"`
	MayCancel bool  `json:"may_cancel"`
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
}
