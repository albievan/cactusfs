//go:build integration && !windows

package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/albievan/cactusfs/test/clustertest"
)

// numberedCopyKey is the shape of a numbered copy's key (ADR-0049):
// <item>/<item>_<n:4>.jpg, the item the folder of its source.
var numberedCopyKey = regexp.MustCompile(`^(item-[0-9]{2})/(item-[0-9]{2})_([0-9]{4,})\.jpg$`)

// TestNumberedTransformationsAcrossTheCluster (PLAN AS.9, ADR-0049): a rule
// that takes the item from the folder and numbers its copies, in the product
// as it is deployed, 4 nodes. The leader is killed during a burst of 300
// uploads into 30 folders: once a leader is back every current version is
// copied exactly once, and the numbers of each item are distinct and begin
// at 1 - claimed through Raft, so no leader gives one twice. A run
// afterwards copies nothing and finds every one copied already.
func TestNumberedTransformationsAcrossTheCluster(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()
	c := clustertest.Start(t, clustertest.Options{})
	root := gridBearer(c.AccessKey, c.SecretKey)
	mustAdmin := func(id string, headers map[string]string, want int, method, path string, body any) []byte {
		t.Helper()
		status, _, answer, err := gridCall(ctx, c, id, headers, method, path, body)
		if err != nil || status != want {
			t.Fatalf("%s %s through %s = %d %s (%v), want %d", method, path, id, status, answer, err, want)
		}
		return answer
	}
	for _, name := range []string{"photos", "numbered"} {
		mustAdmin("node1", root, http.StatusCreated, http.MethodPost, "/buckets", map[string]any{"name": name})
	}
	// Versions are kept, so that the copies can be counted by the version
	// they were made of: an upload tried again after the leader was killed
	// may have been written twice.
	if _, err := c.S3("node1").PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{
		Bucket:                  aws.String("photos"),
		VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled},
	}); err != nil {
		t.Fatalf("PutBucketVersioning photos: %v", err)
	}
	keyID, secret, err := gridUser(ctx, c, "node1", root, "curator", map[string]any{"roles": []string{"bucket-admin"}})
	if err != nil {
		t.Fatal(err)
	}
	curator := gridBearer(keyID, secret)
	answer := mustAdmin("node2", curator, http.StatusOK, http.MethodPut, "/buckets/photos/transformation-rules", map[string]any{"rules": []any{map[string]any{
		"label": "numbered", "enabled": true, "scope": map[string]any{"prefix": "in/"},
		"name": map[string]any{
			"parts":     []any{map[string]any{"rest": true, "class": "any", "role": "ignore"}},
			"extension": "required", "item_from": "folder",
		},
		"target": map[string]any{"bucket": "numbered", "template": "{item}/{item}_{n:4}.{ext}"},
	}}})
	var rules struct {
		Rules []struct {
			ID string `json:"id"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(answer, &rules); err != nil || len(rules.Rules) != 1 {
		t.Fatalf("the rules as they are kept: %s (%v)", answer, err)
	}
	ruleID := rules.Rules[0].ID

	leader, err := askLeader(ctx, c, "node1")
	if err != nil {
		t.Fatal(err)
	}
	var others []string
	for _, id := range clustertest.Nodes {
		if id != leader {
			others = append(others, id)
		}
	}
	content := map[string][]byte{}
	burst := make([]string, 0, 300)
	for i := range 300 {
		name := fmt.Sprintf("in/item-%02d/f-%03d.jpg", i%30, i)
		burst = append(burst, name)
		content[name] = randomBytes(t, 512+i)
	}
	var (
		stored   atomic.Int64
		burstErr error
		uploads  sync.WaitGroup
	)
	uploads.Go(func() { burstErr = transformBurst(ctx, c, others, burst, content, &stored, "photos") })
	c.Eventually("100 uploads of the burst", 5*time.Minute, func() bool { return stored.Load() >= 100 })
	t.Logf("killing the leader %s after %d uploads", leader, stored.Load())
	c.Kill(leader)
	uploads.Wait()
	if burstErr != nil {
		t.Fatal(burstErr)
	}
	c.Restart(leader)

	c.Eventually("every upload to be copied after the leader was killed", 10*time.Minute, func() bool {
		status, err := transformStatusOf(ctx, c, "node4", curator, "photos")
		if err != nil || status.Pending != 0 {
			return false
		}
		listed, err := c.S3("node2").ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("numbered"), MaxKeys: aws.Int32(1000)})
		return err == nil && len(listed.Contents) >= len(content)
	})
	versions, err := transformVersions(ctx, c, "node2", "photos")
	if err != nil {
		t.Fatal(err)
	}
	copies, err := transformCopies(ctx, c, "node2", "numbered")
	if err != nil {
		t.Fatal(err)
	}
	ofVersion := map[string][]string{}
	numbers := map[string][]int{}
	for _, copied := range copies {
		match := numberedCopyKey.FindStringSubmatch(copied.Key)
		if match == nil || match[1] != match[2] || copied.Rule != ruleID {
			t.Errorf("a copy %s is not <item>/<item>_<n>.jpg of rule %s: %+v", copied.Key, ruleID, copied)
			continue
		}
		n, _ := strconv.Atoi(match[3])
		numbers[match[1]] = append(numbers[match[1]], n)
		ofVersion[copied.SourceVersion] = append(ofVersion[copied.SourceVersion], copied.Key)
	}
	current := 0
	for _, v := range versions {
		made := ofVersion[v.VersionID]
		switch {
		case v.Latest:
			current++
			if len(made) != 1 {
				t.Errorf("the current version %s of %s was copied %d times, want once: %q", v.VersionID, v.Key, len(made), made)
			}
		case len(made) > 1:
			t.Errorf("the version %s of %s was copied %d times: %q", v.VersionID, v.Key, len(made), made)
		}
	}
	if current != len(content) {
		t.Errorf("photos holds %d current objects, want %d", current, len(content))
	}
	if len(numbers) != 30 {
		t.Errorf("copies of %d items, want 30", len(numbers))
	}
	for item, got := range numbers {
		slices.Sort(got)
		if len(slices.Compact(slices.Clone(got))) != len(got) || got[0] != 1 {
			t.Errorf("the numbers of %s = %v, want distinct numbers from 1", item, got)
		}
	}
	t.Logf("%d copies of %d current versions in %d items", len(copies), current, len(numbers))

	// Run now finds every one copied already.
	answer = mustAdmin("node3", curator, http.StatusAccepted, http.MethodPost, "/buckets/photos/transformations/runs", map[string]any{})
	var run transformActivity
	if err := json.Unmarshal(answer, &run); err != nil || run.ID == "" {
		t.Fatalf("the run started: %s (%v)", answer, err)
	}
	c.Eventually("the run to end", 5*time.Minute, func() bool {
		status, _, body, err := gridCall(ctx, c, "node3", curator, http.MethodGet, "/activities/"+run.ID, nil)
		return err == nil && status == http.StatusOK && json.Unmarshal(body, &run) == nil &&
			(run.State == "done" || run.State == "failed" || run.State == "cancelled" || run.State == "interrupted")
	})
	if run.State != "done" || run.Copied != 0 || run.Already != int64(current) || run.Failed != 0 {
		t.Errorf("the run = %+v, want done, copied 0, already %d", run, current)
	}
	if after, err := transformCopies(ctx, c, "node1", "numbered"); err != nil || len(after) != len(copies) {
		t.Errorf("the run made copies: %d before, %d after (%v)", len(copies), len(after), err)
	}
}
