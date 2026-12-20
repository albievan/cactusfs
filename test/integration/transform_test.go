//go:build integration && !windows

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/albievan/cactusfs/test/clustertest"
)

// transformCopyKey is the shape of a copy's key (ADR-0044 item 3): the
// item, then an RFC 9562 version-8 UUID, then the extension kept.
var transformCopyKey = regexp.MustCompile(`^([0-9]{6})/[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\.(jpg|png)$`)

// transformStatus is the status of a bucket's transformations as the admin
// API answers it.
type transformStatus struct {
	State   string `json:"state"`
	Pending int64  `json:"pending"`
	Copied  int64  `json:"copied"`
	Already int64  `json:"already"`
	Failed  int64  `json:"failed"`
	Lost    int64  `json:"lost"`
	Skipped []struct {
		Reason string `json:"reason"`
		Count  int64  `json:"count"`
	} `json:"skipped"`
}

// skipped is how many objects the status says were not copied for reason.
func (s transformStatus) skipped(reason string) int64 {
	for _, skip := range s.Skipped {
		if skip.Reason == reason {
			return skip.Count
		}
	}
	return 0
}

// transformStatusOf asks a node how the transformations of a bucket are
// getting on.
func transformStatusOf(ctx context.Context, c *clustertest.Cluster, id string, headers map[string]string, bucketName string) (transformStatus, error) {
	status, _, body, err := gridCall(ctx, c, id, headers, http.MethodGet, "/buckets/"+bucketName+"/transformations/status", nil)
	if err != nil {
		return transformStatus{}, err
	}
	if status != http.StatusOK {
		return transformStatus{}, fmt.Errorf("the transformation status of %s through %s = %d %s", bucketName, id, status, body)
	}
	var answer transformStatus
	if err := json.Unmarshal(body, &answer); err != nil {
		return transformStatus{}, fmt.Errorf("the transformation status of %s through %s: %w: %s", bucketName, id, err, body)
	}
	return answer, nil
}

// transformCopy is an object of the target bucket and its lineage.
type transformCopy struct {
	Key, Rule, SourceVersion, SourceName, Sequence string
}

// transformCopies lists every object of a bucket and reads the lineage of
// each, as root through a node.
func transformCopies(ctx context.Context, c *clustertest.Cluster, id, bucketName string) ([]transformCopy, error) {
	client := c.S3(id)
	var keys []string
	pages := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucketName)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list %s through %s: %w", bucketName, id, err)
		}
		for _, object := range page.Contents {
			keys = append(keys, aws.ToString(object.Key))
		}
	}
	var (
		mu     sync.Mutex
		copies = make([]transformCopy, 0, len(keys))
	)
	err := clustertest.Each(keys, 16, func(key string) error {
		head, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucketName), Key: aws.String(key)})
		if err != nil {
			return fmt.Errorf("HeadObject %s/%s through %s: %w", bucketName, key, id, err)
		}
		meta := head.Metadata
		mu.Lock()
		defer mu.Unlock()
		copies = append(copies, transformCopy{
			Key: key, Rule: meta["cactusfs-transform-rule"], SourceVersion: meta["cactusfs-source-version"],
			SourceName: meta["cactusfs-source-name"], Sequence: meta["cactusfs-sequence"],
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(copies, func(i, j int) bool { return copies[i].Key < copies[j].Key })
	return copies, nil
}

// transformVersion is a version of a source object.
type transformVersion struct {
	Key, VersionID string
	Latest         bool
}

// transformVersions lists every version of a bucket, as root through a node.
func transformVersions(ctx context.Context, c *clustertest.Cluster, id, bucketName string) ([]transformVersion, error) {
	var versions []transformVersion
	pages := s3.NewListObjectVersionsPaginator(c.S3(id), &s3.ListObjectVersionsInput{Bucket: aws.String(bucketName)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list the versions of %s through %s: %w", bucketName, id, err)
		}
		for _, v := range page.Versions {
			versions = append(versions, transformVersion{Key: aws.ToString(v.Key), VersionID: aws.ToString(v.VersionId), Latest: aws.ToBool(v.IsLatest)})
		}
		if len(page.DeleteMarkers) > 0 {
			return nil, fmt.Errorf("the versions of %s through %s hold %d delete markers: nothing was deleted", bucketName, id, len(page.DeleteMarkers))
		}
	}
	return versions, nil
}

// subBucketNames reads every page of the sub-buckets of a bucket through a
// node, as the headers say, limit names a page, and returns the names in
// the order the pages gave them, and how many pages there were.
func subBucketNames(ctx context.Context, c *clustertest.Cluster, id string, headers map[string]string, bucketName, prefix string, limit int) ([]string, int, error) {
	return subBucketChildren(ctx, c, id, headers, bucketName, "", prefix, limit)
}

// subBucketChildren is subBucketNames for the sub-buckets directly inside
// the sub-bucket at parent (ADR-0039), or those of the first level when
// parent is "". A name is the last segment of a path.
func subBucketChildren(ctx context.Context, c *clustertest.Cluster, id string, headers map[string]string, bucketName, parent, prefix string, limit int) ([]string, int, error) {
	var (
		names []string
		after string
		pages int
	)
	for {
		query := url.Values{"limit": {fmt.Sprint(limit)}}
		if after != "" {
			query.Set("start_after", after)
		}
		if prefix != "" {
			query.Set("prefix", prefix)
		}
		if parent != "" {
			query.Set("parent", parent)
		}
		status, _, body, err := gridCall(ctx, c, id, headers, http.MethodGet, "/buckets/"+bucketName+"/subbucket-pages?"+query.Encode(), nil)
		if err != nil {
			return nil, pages, err
		}
		if status != http.StatusOK {
			return nil, pages, fmt.Errorf("the sub-buckets of %s/%s after %q through %s = %d %s", bucketName, parent, after, id, status, body)
		}
		var page struct {
			Items []struct {
				Name string `json:"name"`
			} `json:"items"`
			NextStartAfter string `json:"next_start_after"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, pages, fmt.Errorf("the sub-buckets of %s through %s: %w", bucketName, id, err)
		}
		pages++
		if len(page.Items) > limit {
			return nil, pages, fmt.Errorf("a page of the sub-buckets of %s through %s holds %d, more than the limit %d", bucketName, id, len(page.Items), limit)
		}
		for _, item := range page.Items {
			names = append(names, item.Name)
		}
		if page.NextStartAfter == "" {
			return names, pages, nil
		}
		if len(page.Items) == 0 || page.NextStartAfter != page.Items[len(page.Items)-1].Name {
			return nil, pages, fmt.Errorf("a page of the sub-buckets of %s through %s goes on after %q, not after its last name", bucketName, id, page.NextStartAfter)
		}
		after = page.NextStartAfter
	}
}

// transformActivity is a run of the transformations as the admin API
// answers it.
type transformActivity struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	State   string `json:"state"`
	Listed  int64  `json:"listed"`
	Failed  int64  `json:"failed"`
	Skipped int64  `json:"skipped"`
	Copied  int64  `json:"copied"`
	Already int64  `json:"already"`
}

// transformBurst uploads every name once into a bucket through the nodes
// of ids, workers at a time, trying again - through the next node - until
// each is stored: a node may be killed meanwhile. It counts what is stored
// in done.
func transformBurst(ctx context.Context, c *clustertest.Cluster, ids, names []string, content map[string][]byte, done *atomic.Int64, bucketName string) error {
	var next atomic.Int64
	return clustertest.Each(names, 16, func(name string) error {
		deadline := time.Now().Add(5 * time.Minute)
		var last error
		for time.Now().Before(deadline) {
			id := ids[int(next.Add(1))%len(ids)]
			_, err := c.S3(id).PutObject(ctx, &s3.PutObjectInput{
				Bucket: aws.String(bucketName), Key: aws.String(name), Body: bytes.NewReader(content[name]),
			})
			if err == nil {
				done.Add(1)
				return nil
			}
			last = err
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
		}
		return fmt.Errorf("PutObject %s/%s did not succeed within 5 minutes: %w", bucketName, name, last)
	})
}

// TestTransformationsAcrossTheCluster (PLAN AJ.12, ADR-0044): name
// transformations in the product as it is deployed. A user sets, with an
// API key, Albie's rule on a bucket uploads: item 6 digits, a sequence of 1,
// an extension, into catalogue. His example names are copied into
// catalogue/<item>/<uuid>.<ext>, each sub-bucket made once, with the
// lineage and the bytes of the source. The leader is killed during a burst
// of 500 uploads: once a leader is back every source version is copied
// exactly once. A run afterwards copies nothing and finds every one copied
// already. With the owner's key revoked nothing more is copied.
func TestTransformationsAcrossTheCluster(t *testing.T) {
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
	for _, name := range []string{"uploads", "catalogue"} {
		mustAdmin("node1", root, http.StatusCreated, http.MethodPost, "/buckets", map[string]any{"name": name})
	}
	// Versions are kept, so that every write has a version ID of its own
	// and the copies can be counted by the version they were made of.
	if _, err := c.S3("node1").PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{
		Bucket:                  aws.String("uploads"),
		VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled},
	}); err != nil {
		t.Fatalf("PutBucketVersioning uploads: %v", err)
	}
	keyID, secret, err := gridUser(ctx, c, "node1", root, "curator", map[string]any{"roles": []string{"bucket-admin"}})
	if err != nil {
		t.Fatal(err)
	}
	curator := gridBearer(keyID, secret)

	answer := mustAdmin("node2", curator, http.StatusOK, http.MethodPut, "/buckets/uploads/transformations", map[string]any{"rules": []any{map[string]any{
		"label": "items", "enabled": true, "target_bucket": "catalogue",
		"pattern": map[string]any{"item_length": 6, "item_class": "digits", "sequence_length": 1, "extension": "required"},
	}}})
	var rules struct {
		Rules []struct {
			ID string `json:"id"`
		} `json:"rules"`
		Owner struct {
			User        string `json:"user"`
			AccessKeyID string `json:"access_key_id"`
			Via         string `json:"via"`
		} `json:"owner"`
	}
	if err := json.Unmarshal(answer, &rules); err != nil || len(rules.Rules) != 1 || rules.Rules[0].ID == "" {
		t.Fatalf("the rules as they are kept: %s (%v)", answer, err)
	}
	if rules.Owner.User != "curator" || rules.Owner.AccessKeyID != keyID || rules.Owner.Via != "api-key" {
		t.Errorf("the owner of the rules = %+v, want curator's API key", rules.Owner)
	}
	ruleID := rules.Rules[0].ID

	// Albie's example.
	content := map[string][]byte{}
	sourceVersion := map[string]string{}
	for _, name := range []string{"0231231.jpg", "0231232.jpg", "0249990.png"} {
		content[name] = randomBytes(t, 8192)
		out, err := c.S3("node3").PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("uploads"), Key: aws.String(name), Body: bytes.NewReader(content[name])})
		if err != nil {
			t.Fatalf("PutObject uploads/%s: %v", name, err)
		}
		sourceVersion[name] = aws.ToString(out.VersionId)
	}
	var copies []transformCopy
	c.Eventually("the three copies of the example", 2*time.Minute, func() bool {
		copies, err = transformCopies(ctx, c, "node4", "catalogue")
		return err == nil && len(copies) >= 3
	})
	if len(copies) != 3 {
		t.Fatalf("catalogue holds %d objects, want the 3 copies: %+v", len(copies), copies)
	}
	items := map[string]int{}
	for _, copied := range copies {
		match := transformCopyKey.FindStringSubmatch(copied.Key)
		name := copied.SourceName
		switch {
		case match == nil:
			t.Errorf("a copy's key %q is not <item>/<uuid>.<ext>", copied.Key)
			continue
		case content[name] == nil:
			t.Errorf("the copy %s names the source %q, which was not uploaded", copied.Key, name)
			continue
		}
		items[match[1]]++
		if match[1] != name[:6] || !strings.HasSuffix(name, "."+match[2]) {
			t.Errorf("the copy %s of %s is not under its item with its extension", copied.Key, name)
		}
		if copied.Rule != ruleID || copied.SourceVersion != sourceVersion[name] || copied.Sequence != name[6:7] {
			t.Errorf("the lineage of %s = %+v, want rule %s, source version %s, sequence %s", copied.Key, copied, ruleID, sourceVersion[name], name[6:7])
		}
		got, err := gridGet(ctx, c.S3("node1"), "catalogue", copied.Key)
		if err != nil || !bytes.Equal(got, content[name]) {
			t.Errorf("the bytes of %s are not those of %s (%v)", copied.Key, name, err)
		}
		// The name before the transformation, as a tag (PLAN Goal AW).
		tagging, err := c.S3("node2").GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String("catalogue"), Key: aws.String(copied.Key)})
		if err != nil {
			t.Errorf("GetObjectTagging catalogue/%s: %v", copied.Key, err)
		} else if len(tagging.TagSet) != 1 || aws.ToString(tagging.TagSet[0].Key) != "original_filename" || aws.ToString(tagging.TagSet[0].Value) != name {
			t.Errorf("the tags of %s = %+v, want original_filename = %s", copied.Key, tagging.TagSet, name)
		}
	}
	if want := map[string]int{"023123": 2, "024999": 1}; fmt.Sprint(items) != fmt.Sprint(want) {
		t.Errorf("copies by item = %v, want %v", items, want)
	}
	names, _, err := subBucketNames(ctx, c, "node2", root, "catalogue", "", 1000)
	if err != nil || !slices.Equal(names, []string{"023123", "024999"}) {
		t.Errorf("the sub-buckets of catalogue = %q (%v), want 023123 and 024999 once each", names, err)
	}
	c.Eventually("the status to say 3 were copied", time.Minute, func() bool {
		status, err := transformStatusOf(ctx, c, "node3", curator, "uploads")
		return err == nil && status.Copied >= 3 && status.Pending == 0
	})

	// The leader is killed during a burst of 500 uploads, made through the
	// other nodes; the uploads that fail are made again, through another.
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
	burst := make([]string, 0, 500)
	for i := range 500 {
		ext := "jpg"
		if i%3 == 0 {
			ext = "png"
		}
		name := fmt.Sprintf("%06d%d.%s", 300000+i/10, i%10, ext)
		burst = append(burst, name)
		content[name] = randomBytes(t, 1024+i)
	}
	var (
		stored   atomic.Int64
		burstErr error
		uploads  sync.WaitGroup
	)
	uploads.Go(func() { burstErr = transformBurst(ctx, c, others, burst, content, &stored, "uploads") })
	c.Eventually("100 uploads of the burst", 5*time.Minute, func() bool { return stored.Load() >= 100 })
	t.Logf("killing the leader %s after %d uploads", leader, stored.Load())
	c.Kill(leader)
	uploads.Wait()
	if burstErr != nil {
		t.Fatal(burstErr)
	}
	c.Restart(leader)

	// Every current version is copied once the cluster has recovered.
	c.Eventually("every upload to be copied after the leader was killed", 10*time.Minute, func() bool {
		status, err := transformStatusOf(ctx, c, "node4", curator, "uploads")
		if err != nil || status.Pending != 0 {
			return false
		}
		listed, err := c.S3("node2").ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("catalogue"), MaxKeys: aws.Int32(1000)})
		return err == nil && len(listed.Contents) >= len(content)
	})
	versions, err := transformVersions(ctx, c, "node2", "uploads")
	if err != nil {
		t.Fatal(err)
	}
	copies, err = transformCopies(ctx, c, "node2", "catalogue")
	if err != nil {
		t.Fatal(err)
	}
	ofVersion := map[string][]string{}
	for _, copied := range copies {
		ofVersion[copied.SourceVersion] = append(ofVersion[copied.SourceVersion], copied.Key)
	}
	current, superseded := 0, 0
	known := map[string]string{}
	for _, v := range versions {
		known[v.VersionID] = v.Key
		made := ofVersion[v.VersionID]
		switch {
		case v.Latest:
			current++
			if len(made) != 1 {
				t.Errorf("the current version %s of %s was copied %d times, want once: %q", v.VersionID, v.Key, len(made), made)
			}
		case len(made) > 1:
			t.Errorf("the version %s of %s was copied %d times: %q", v.VersionID, v.Key, len(made), made)
		default:
			superseded++
		}
	}
	if current != len(content) {
		t.Errorf("uploads holds %d current objects, want %d", current, len(content))
	}
	t.Logf("%d copies of %d current and %d superseded versions", len(copies), current, superseded)
	byKey := make(map[string]transformCopy, len(copies))
	keys := make([]string, 0, len(copies))
	for _, copied := range copies {
		byKey[copied.Key] = copied
		keys = append(keys, copied.Key)
	}
	err = clustertest.Each(keys, 16, func(key string) error {
		copied := byKey[key]
		match := transformCopyKey.FindStringSubmatch(key)
		switch {
		case match == nil:
			return fmt.Errorf("a copy's key %q is not <item>/<uuid>.<ext>", key)
		case known[copied.SourceVersion] != copied.SourceName:
			return fmt.Errorf("the copy %s names the version %s of %q, which uploads does not hold", key, copied.SourceVersion, copied.SourceName)
		case copied.Rule != ruleID || match[1] != copied.SourceName[:6] || copied.Sequence != copied.SourceName[6:7]:
			return fmt.Errorf("the copy %s does not follow its source %s: %+v", key, copied.SourceName, copied)
		}
		got, err := gridGet(ctx, c.S3("node3"), "catalogue", key)
		if err != nil {
			return err
		}
		if !bytes.Equal(got, content[copied.SourceName]) {
			return fmt.Errorf("the bytes of %s are not those of %s", key, copied.SourceName)
		}
		return nil
	})
	if err != nil {
		t.Error(err)
	}
	// Each item's sub-bucket once, whatever the number of its copies.
	var want []string
	for _, key := range keys {
		if sub := key[:6]; !slices.Contains(want, sub) {
			want = append(want, sub)
		}
	}
	slices.Sort(want)
	if names, _, err := subBucketNames(ctx, c, "node1", root, "catalogue", "", 7); err != nil || !slices.Equal(names, want) {
		t.Errorf("the sub-buckets of catalogue = %d (%v), want the %d items once each", len(names), err, len(want))
	}

	// Run now finds every one copied already.
	answer = mustAdmin("node3", curator, http.StatusAccepted, http.MethodPost, "/buckets/uploads/transformations/runs", map[string]any{})
	var run transformActivity
	if err := json.Unmarshal(answer, &run); err != nil || run.ID == "" {
		t.Fatalf("the run started: %s (%v)", answer, err)
	}
	c.Eventually("the run to end", 5*time.Minute, func() bool {
		status, _, body, err := gridCall(ctx, c, "node3", curator, http.MethodGet, "/activities/"+run.ID, nil)
		return err == nil && status == http.StatusOK && json.Unmarshal(body, &run) == nil &&
			(run.State == "done" || run.State == "failed" || run.State == "cancelled" || run.State == "interrupted")
	})
	if run.Kind != "transform-run" || run.State != "done" || run.Copied != 0 || run.Already != int64(current) || run.Failed != 0 {
		t.Errorf("the run = %+v, want done, copied 0, already %d", run, current)
	}

	// With the owner's key revoked, nothing more is copied.
	mustAdmin("node1", root, http.StatusNoContent, http.MethodDelete, "/keys/"+keyID, nil)
	before, err := transformStatusOf(ctx, c, "node2", root, "uploads")
	if err != nil {
		t.Fatal(err)
	}
	late := []string{"0777771.jpg", "0777772.jpg", "0888881.png"}
	for _, name := range late {
		if err := c.Put(ctx, "node4", "uploads", name, randomBytes(t, 512)); err != nil {
			t.Fatalf("PutObject uploads/%s: %v", name, err)
		}
	}
	c.Eventually("the status to say the late uploads were skipped, owner_gone", 3*time.Minute, func() bool {
		status, err := transformStatusOf(ctx, c, "node2", root, "uploads")
		return err == nil && status.Pending == 0 && status.skipped("owner_gone") >= before.skipped("owner_gone")+int64(len(late))
	})
	for _, item := range []string{"077777", "088888"} {
		listed, err := c.S3("node3").ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("catalogue"), Prefix: aws.String(item + "/")})
		if err != nil || len(listed.Contents) != 0 {
			t.Errorf("catalogue/%s/ after the key was revoked: %d objects (%v), want none", item, len(listed.Contents), err)
		}
		status, _, body, err := gridCall(ctx, c, "node3", root, http.MethodGet, "/buckets/catalogue/subbuckets/"+item, nil)
		if err != nil || status != http.StatusNotFound {
			t.Errorf("the sub-buckets %s after the key was revoked = %d %s (%v), want 404", item, status, body, err)
		}
	}
}

// nestedCopyKey is the shape of a copy's key under the target sub-bucket
// a/b (ADR-0045): the path, the item, a version-8 UUID, the extension.
var nestedCopyKey = regexp.MustCompile(`^a/b/([0-9]{6})/[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\.(jpg|png)$`)

// TestTransformationsIntoANestedSubBucket (PLAN AK.7, ADR-0045): a rule
// whose target is the sub-bucket a/b of catalogue, in the product as it is
// deployed, 4 nodes. The leader is killed during a burst of 300 uploads:
// once a leader is back every current version is copied exactly once, under
// a/b/<item>/, and each item is made once, as the nested sub-bucket
// a/b/<item> - one record of its creation in the audit trail - and used
// again by the copies that follow. A Deny on a/b, the second level of the
// chain, stops new copies (access_denied); the depth lowered below an
// item's level skips a new item (sub_bucket_too_deep) and uses an item that
// is there; a target sub-bucket removed while empty skips
// (no_target_sub_bucket) and is never made again. Every node answers the
// same status, with the counts the test derives.
func TestTransformationsIntoANestedSubBucket(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()
	c := clustertest.Start(t, clustertest.Options{})
	root := gridBearer(c.AccessKey, c.SecretKey)

	mustAdmin := func(id string, headers map[string]string, want int, method, path string, body any) []byte {
		t.Helper()
		var (
			status int
			answer []byte
			err    error
		)
		// A node that has just come back may not answer yet; any answer
		// other than none or 5xx is final.
		c.Eventually(fmt.Sprintf("%s %s through %s to be answered", method, path, id), 2*time.Minute, func() bool {
			status, _, answer, err = gridCall(ctx, c, id, headers, method, path, body)
			return err == nil && status != 0 && status < http.StatusInternalServerError
		})
		if status != want {
			t.Fatalf("%s %s through %s = %d %s, want %d", method, path, id, status, answer, want)
		}
		return answer
	}
	for _, name := range []string{"uploads", "catalogue"} {
		mustAdmin("node1", root, http.StatusCreated, http.MethodPost, "/buckets", map[string]any{"name": name})
	}
	if _, err := c.S3("node1").PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{
		Bucket:                  aws.String("uploads"),
		VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled},
	}); err != nil {
		t.Fatalf("PutBucketVersioning uploads: %v", err)
	}
	for _, path := range []string{"a", "a/b"} {
		mustAdmin("node1", root, http.StatusOK, http.MethodPut, nestedPath("catalogue", path), map[string]any{})
	}
	keyID, secret, err := gridUser(ctx, c, "node1", root, "curator", map[string]any{"roles": []string{"bucket-admin"}})
	if err != nil {
		t.Fatal(err)
	}
	curator := gridBearer(keyID, secret)
	ruleInto := func(id, path string) map[string]any {
		rule := map[string]any{
			"label": "items", "enabled": true, "target_bucket": "catalogue", "target_sub_bucket": path,
			"pattern": map[string]any{"item_length": 6, "item_class": "digits", "sequence_length": 1, "extension": "required"},
		}
		if id != "" {
			rule["id"] = id
		}
		return map[string]any{"rules": []any{rule}}
	}
	answer := mustAdmin("node2", curator, http.StatusOK, http.MethodPut, "/buckets/uploads/transformations", ruleInto("", "a/b"))
	var rules struct {
		Rules []struct {
			ID              string `json:"id"`
			TargetSubBucket string `json:"target_sub_bucket"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(answer, &rules); err != nil || len(rules.Rules) != 1 || rules.Rules[0].ID == "" || rules.Rules[0].TargetSubBucket != "a/b" {
		t.Fatalf("the rules as they are kept: %s (%v)", answer, err)
	}
	ruleID := rules.Rules[0].ID

	// settled waits until, through a node, every upload is done with and
	// the status says done, and returns it.
	settled := func(id, what string, done func(transformStatus) bool) transformStatus {
		t.Helper()
		var status transformStatus
		c.Eventually(what, 5*time.Minute, func() bool {
			var err error
			status, err = transformStatusOf(ctx, c, id, curator, "uploads")
			return err == nil && status.Pending == 0 && done(status)
		})
		return status
	}
	// under lists the keys of catalogue under a prefix.
	under := func(prefix string) []string {
		t.Helper()
		var keys []string
		pages := s3.NewListObjectsV2Paginator(c.S3("node3"), &s3.ListObjectsV2Input{Bucket: aws.String("catalogue"), Prefix: aws.String(prefix)})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				t.Fatalf("list catalogue/%s: %v", prefix, err)
			}
			for _, object := range page.Contents {
				keys = append(keys, aws.ToString(object.Key))
			}
		}
		return keys
	}
	upload := func(id, name string, content []byte) string {
		t.Helper()
		out, err := c.S3(id).PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("uploads"), Key: aws.String(name), Body: bytes.NewReader(content)})
		if err != nil {
			t.Fatalf("PutObject uploads/%s through %s: %v", name, id, err)
		}
		return aws.ToString(out.VersionId)
	}

	// The leader is killed during a burst of 300 uploads, made through the
	// other nodes: 30 items of 10 each.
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
		ext := "jpg"
		if i%3 == 0 {
			ext = "png"
		}
		name := fmt.Sprintf("%06d%d.%s", 400000+i/10, i%10, ext)
		burst = append(burst, name)
		content[name] = randomBytes(t, 1024+i)
	}
	var (
		stored   atomic.Int64
		burstErr error
		uploads  sync.WaitGroup
	)
	uploads.Go(func() { burstErr = transformBurst(ctx, c, others, burst, content, &stored, "uploads") })
	c.Eventually("60 uploads of the burst", 5*time.Minute, func() bool { return stored.Load() >= 60 })
	t.Logf("killing the leader %s after %d uploads", leader, stored.Load())
	c.Kill(leader)
	uploads.Wait()
	if burstErr != nil {
		t.Fatal(burstErr)
	}
	c.Restart(leader)

	c.Eventually("every upload to be copied after the leader was killed", 10*time.Minute, func() bool {
		status, err := transformStatusOf(ctx, c, "node4", curator, "uploads")
		if err != nil || status.Pending != 0 {
			return false
		}
		listed, err := c.S3("node2").ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("catalogue"), MaxKeys: aws.Int32(1000)})
		return err == nil && len(listed.Contents) >= len(content)
	})
	versions, err := transformVersions(ctx, c, "node2", "uploads")
	if err != nil {
		t.Fatal(err)
	}
	copies, err := transformCopies(ctx, c, "node2", "catalogue")
	if err != nil {
		t.Fatal(err)
	}
	ofVersion := map[string][]string{}
	for _, copied := range copies {
		ofVersion[copied.SourceVersion] = append(ofVersion[copied.SourceVersion], copied.Key)
	}
	current, superseded := 0, 0
	known := map[string]string{}
	for _, v := range versions {
		known[v.VersionID] = v.Key
		made := ofVersion[v.VersionID]
		switch {
		case v.Latest:
			current++
			if len(made) != 1 {
				t.Errorf("the current version %s of %s was copied %d times, want once: %q", v.VersionID, v.Key, len(made), made)
			}
		case len(made) > 1:
			t.Errorf("the version %s of %s was copied %d times: %q", v.VersionID, v.Key, len(made), made)
		default:
			superseded++
		}
	}
	if current != len(content) {
		t.Errorf("uploads holds %d current objects, want %d", current, len(content))
	}
	t.Logf("%d copies of %d current and %d superseded versions", len(copies), current, superseded)
	byKey := make(map[string]transformCopy, len(copies))
	keys := make([]string, 0, len(copies))
	for _, copied := range copies {
		byKey[copied.Key] = copied
		keys = append(keys, copied.Key)
	}
	err = clustertest.Each(keys, 16, func(key string) error {
		copied := byKey[key]
		match := nestedCopyKey.FindStringSubmatch(key)
		switch {
		case match == nil:
			return fmt.Errorf("a copy's key %q is not a/b/<item>/<uuid>.<ext>", key)
		case known[copied.SourceVersion] != copied.SourceName:
			return fmt.Errorf("the copy %s names the version %s of %q, which uploads does not hold", key, copied.SourceVersion, copied.SourceName)
		case copied.Rule != ruleID || match[1] != copied.SourceName[:6] || copied.Sequence != copied.SourceName[6:7]:
			return fmt.Errorf("the copy %s does not follow its source %s: %+v", key, copied.SourceName, copied)
		}
		got, err := gridGet(ctx, c.S3("node3"), "catalogue", key)
		if err != nil {
			return err
		}
		if !bytes.Equal(got, content[copied.SourceName]) {
			return fmt.Errorf("the bytes of %s are not those of %s", key, copied.SourceName)
		}
		return nil
	})
	if err != nil {
		t.Error(err)
	}
	// Each item made once, as a sub-bucket inside a/b, whatever the number
	// of its copies; nothing made at another level.
	var items []string
	for _, key := range keys {
		if item := strings.Split(key, "/")[2]; !slices.Contains(items, item) {
			items = append(items, item)
		}
	}
	slices.Sort(items)
	if len(items) != 30 {
		t.Errorf("the copies are of %d items, want 30", len(items))
	}
	// What the status of the leader that answers is to count of the burst.
	// The counts are those of the worker of the node that leads, since it
	// came to lead (ADR-0044 item 12), and it took over every row of the
	// burst: the killed leader is killed after 60 uploads, before it has
	// passed one - its worker finds a new cursor at its next look (5 s) and
	// passes a row only once it is acknowledged (1 s). Every version with a
	// copy is counted copied, or already when the killed leader had made
	// its copy; every superseded version without one - an upload made again
	// after the kill - source_gone.
	withCopy, withoutCopy := 0, 0
	for _, v := range versions {
		switch {
		case len(ofVersion[v.VersionID]) == 1:
			withCopy++
		case !v.Latest:
			withoutCopy++
		}
	}
	for _, level := range []struct {
		parent string
		want   []string
	}{{"", []string{"a"}}, {"a", []string{"b"}}, {"a/b", items}} {
		if names, _, err := subBucketChildren(ctx, c, "node1", root, "catalogue", level.parent, "", 7); err != nil || !slices.Equal(names, level.want) {
			t.Errorf("the sub-buckets inside catalogue/%s = %q (%v), want %q", level.parent, names, err, level.want)
		}
	}

	// The status of the burst, as derived above: nothing skipped for any
	// other reason, nothing failed for good, nothing lost.
	before := settled("node1", "the status after the burst", func(transformStatus) bool { return true })
	if before.Copied+before.Already != int64(withCopy) || before.skipped("source_gone") != int64(withoutCopy) ||
		len(before.Skipped) > 1 || (len(before.Skipped) == 1 && before.Skipped[0].Reason != "source_gone") || before.Lost != 0 {
		t.Errorf("after the burst the status = %+v; want copied and already %d together (%d versions with a copy), source_gone %d (superseded without one), no other skip, none lost",
			before, withCopy, withCopy, withoutCopy)
	}
	// A Deny on a/b - the second level of the chain - stops new copies: of
	// an item made and of one to be made, though the curator's role allows
	// them and a has no policy.
	mustAdmin("node3", root, http.StatusOK, http.MethodPut, nestedPath("catalogue", "a/b"), map[string]any{"policy": map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{map[string]any{
			"Effect": "Deny", "Principal": "*", "Action": "s3:PutObject", "Resource": "arn:aws:s3:::catalogue/a/b/*",
		}},
	}})
	upload("node2", "4000001.jpg", randomBytes(t, 512))
	upload("node4", "4500001.jpg", randomBytes(t, 512))
	denied := settled("node2", "the uploads under the Deny to be skipped, access_denied", func(s transformStatus) bool {
		return s.skipped("access_denied") >= before.skipped("access_denied")+2
	})
	if denied.Copied != before.Copied {
		t.Errorf("under the Deny on a/b the status says %d copied, %d before", denied.Copied, before.Copied)
	}
	if got := under("a/b/400000/"); len(got) != 10 {
		t.Errorf("catalogue/a/b/400000/ under the Deny holds %d copies, want the 10 of the burst", len(got))
	}
	if got := under("a/b/450000/"); len(got) != 0 {
		t.Errorf("catalogue/a/b/450000/ under the Deny holds %q, want nothing", got)
	}
	// Without a policy, a/b is written as before.
	mustAdmin("node3", root, http.StatusOK, http.MethodPut, nestedPath("catalogue", "a/b"), map[string]any{})

	// The depth lowered to 2: a/b/<item> is of 3 levels. An item that is
	// there is used; a new one is not made.
	mustAdmin("node4", root, http.StatusOK, http.MethodPut, "/settings/sub-buckets", map[string]any{"max_depth": 2})
	reused := upload("node1", "4000002.jpg", randomBytes(t, 512))
	upload("node3", "4600001.jpg", randomBytes(t, 512))
	shallow := settled("node3", "the new item to be skipped, sub_bucket_too_deep", func(s transformStatus) bool {
		return s.skipped("sub_bucket_too_deep") >= denied.skipped("sub_bucket_too_deep")+1 && s.Copied >= denied.Copied+1
	})
	if shallow.skipped("sub_bucket_too_deep") != denied.skipped("sub_bucket_too_deep")+1 || shallow.Copied != denied.Copied+1 {
		t.Errorf("at depth 2 the status = %+v, before %+v: want one copied and one skipped, sub_bucket_too_deep", shallow, denied)
	}
	copies, err = transformCopies(ctx, c, "node1", "catalogue")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(copies, func(made transformCopy) bool {
		return made.SourceVersion == reused && strings.HasPrefix(made.Key, "a/b/400000/")
	}) {
		t.Errorf("the version %s of 4000002.jpg was not copied into the item there, a/b/400000", reused)
	}
	status, _, body, err := gridCall(ctx, c, "node2", root, http.MethodGet, nestedPath("catalogue", "a/b/460000"), nil)
	if err != nil || status != http.StatusNotFound {
		t.Errorf("the item a/b/460000 at depth 2 = %d %s (%v), want 404", status, body, err)
	}
	mustAdmin("node4", root, http.StatusOK, http.MethodPut, "/settings/sub-buckets", map[string]any{"max_depth": 15})

	// A target sub-bucket removed while empty: skipped, and never made again.
	mustAdmin("node1", root, http.StatusOK, http.MethodPut, nestedPath("catalogue", "a/e"), map[string]any{})
	mustAdmin("node2", curator, http.StatusOK, http.MethodPut, "/buckets/uploads/transformations", ruleInto(ruleID, "a/e"))
	mustAdmin("node3", root, http.StatusNoContent, http.MethodDelete, nestedPath("catalogue", "a/e"), nil)
	upload("node4", "4700001.jpg", randomBytes(t, 512))
	gone := settled("node4", "the upload into a removed target to be skipped, no_target_sub_bucket", func(s transformStatus) bool {
		return s.skipped("no_target_sub_bucket") >= shallow.skipped("no_target_sub_bucket")+1
	})
	if gone.Copied != shallow.Copied {
		t.Errorf("with the target removed the status says %d copied, %d before", gone.Copied, shallow.Copied)
	}
	for _, path := range []string{"a/e", "a/e/470000"} {
		status, _, body, err := gridCall(ctx, c, "node1", root, http.MethodGet, nestedPath("catalogue", path), nil)
		if err != nil || status != http.StatusNotFound {
			t.Errorf("catalogue/%s after its target was removed = %d %s (%v), want 404", path, status, body, err)
		}
	}
	if got := under("a/e/"); len(got) != 0 {
		t.Errorf("catalogue/a/e/ after it was removed holds %q", got)
	}

	// Every node answers the same status, and it is the one derived: the
	// burst's, one more copied (4000002.jpg), access_denied 2 (4000001.jpg
	// and 4500001.jpg), sub_bucket_too_deep 1 (4600001.jpg) and
	// no_target_sub_bucket 1 (4700001.jpg).
	var (
		said []string
		last transformStatus
	)
	c.Eventually("every node to answer the same status", 2*time.Minute, func() bool {
		said = said[:0]
		for _, id := range clustertest.Nodes {
			status, err := transformStatusOf(ctx, c, id, curator, "uploads")
			if err != nil {
				return false
			}
			said = append(said, fmt.Sprintf("%+v", status))
			last = status
		}
		return slices.Equal(said, []string{said[0], said[0], said[0], said[0]})
	})
	t.Logf("the status through every node: %s", said[0])
	want := map[string]int64{"access_denied": 2, "sub_bucket_too_deep": 1, "no_target_sub_bucket": 1, "source_gone": int64(withoutCopy)}
	got := map[string]int64{}
	for _, skip := range last.Skipped {
		if skip.Count != 0 {
			got[skip.Reason] = skip.Count
		}
	}
	if want["source_gone"] == 0 {
		delete(want, "source_gone")
	}
	if last.Copied != before.Copied+1 || last.Already != before.Already || last.Lost != 0 || !maps.Equal(got, want) {
		t.Errorf("the final status = %+v; want copied %d and already %d (%d versions of the burst with a copy, and 4000002.jpg), skipped %v, none lost",
			last, before.Copied+1, before.Already, withCopy, want)
	}
	if total := last.Copied + last.Already; total != int64(withCopy)+1 {
		t.Errorf("the final status counts %d copied or already; want %d: the %d versions of the burst with a copy and 4000002.jpg", total, withCopy+1, withCopy)
	}

	// Each item's sub-bucket was created once, by the curator, as the audit
	// trail says: one successful s3:PutSubBucket of catalogue/a/b/<item> for
	// each of the 30 items of the burst, and of 450000 - made under the Deny
	// on a/b, which refuses the copy (s3:PutObject on its key) and not the
	// creation, which the curator's role allows as s3:PutSubBucket on the
	// bucket (ADR-0045, Consequences: the residual of an item's sub-bucket
	// made and its copy refused). None of 460000 (too deep), nor of anything
	// under a/e, which was gone.
	created := map[string]int{}
	for _, record := range transformAudit(ctx, t, c, "node2", root) {
		if record.Action != "s3:PutSubBucket" || record.Resource != "arn:aws:s3:::catalogue" || record.Outcome != "success" {
			continue
		}
		sub := record.Details["sub_bucket"]
		if strings.HasPrefix(sub, "a/e/") {
			t.Errorf("the audit trail records the creation of catalogue/%s, inside the removed target", sub)
		}
		if !strings.HasPrefix(sub, "a/b/") {
			continue
		}
		created[strings.TrimPrefix(sub, "a/b/")]++
		if record.Actor != "user/curator" {
			t.Errorf("the sub-bucket catalogue/%s was created by %q, want the curator, the owner of the rules", sub, record.Actor)
		}
	}
	wantCreated := map[string]int{"450000": 1}
	for _, item := range items {
		wantCreated[item] = 1
	}
	if !maps.Equal(created, wantCreated) {
		t.Errorf("the audit trail records these creations inside catalogue/a/b: %v; want each of the %d items of the burst and 450000 once", created, len(items))
	}
}

// transformAuditRecord is a record of the audit trail, as GET /audit gives
// it, with the details a sub-bucket's creation names it by.
type transformAuditRecord struct {
	Sequence int64             `json:"sequence"`
	Actor    string            `json:"actor"`
	Action   string            `json:"action"`
	Resource string            `json:"resource"`
	Outcome  string            `json:"outcome"`
	Details  map[string]string `json:"details"`
}

// transformAudit reads the whole audit trail through a node, a page after
// another.
func transformAudit(ctx context.Context, t *testing.T, c *clustertest.Cluster, id string, root map[string]string) []transformAuditRecord {
	t.Helper()
	var all []transformAuditRecord
	after := int64(0)
	for {
		status, _, body, err := gridCall(ctx, c, id, root, http.MethodGet, "/audit?limit=1000&after="+strconv.FormatInt(after, 10), nil)
		var page struct {
			Records []transformAuditRecord `json:"records"`
		}
		if err != nil || status != http.StatusOK || json.Unmarshal(body, &page) != nil {
			t.Fatalf("GET /audit through %s = %d %s (%v)", id, status, body, err)
		}
		if len(page.Records) == 0 {
			return all
		}
		all = append(all, page.Records...)
		after = page.Records[len(page.Records)-1].Sequence
	}
}
