//go:build integration && !windows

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
	"sort"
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
		status, _, body, err := gridCall(ctx, c, id, headers, http.MethodGet, "/buckets/"+bucketName+"/subbucket-pages?"+query.Encode(), nil)
		if err != nil {
			return nil, pages, err
		}
		if status != http.StatusOK {
			return nil, pages, fmt.Errorf("the sub-buckets of %s after %q through %s = %d %s", bucketName, after, id, status, body)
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
