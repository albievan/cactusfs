//go:build integration

package integration_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/albievan/cactusfs/test/clustertest"
)

// Upload limits across the cluster (PLAN AM.8, ADR-0046).

// The sizes are those of PLAN AM.8 halved and more, so that every upload the
// test sends whole and is refused is declared within the bound a node reads
// of a refused body (httpdrain.DefaultBytes, 8 MiB): a refusal of a larger
// one that the node does not read reaches the client through Docker
// Desktop's published ports as a reset connection, not as the answer
// (PLAN, Decisions 2026-12-18).
const (
	limitMiB = 1 << 20
	// limitDefault is the deployment's default the test sets, and
	// limitAlice alice's own limit, above it; limitAliceLowered hers once
	// it is lowered under what her parts hold.
	limitDefault      = 4 * limitMiB
	limitAlice        = 16 * limitMiB
	limitAliceLowered = 12 * limitMiB
	// limitOver is the size of an upload over the default.
	limitOver = 5 * limitMiB
	// limitLowered is the default after it is lowered, before the leader is
	// killed.
	limitLowered = 2 * limitMiB
	// limitBucket is the bucket the uploads go to.
	limitBucket = "media"
)

// limitRefused reports whether an error of the SDK is S3's refusal of an
// upload for its size: 400 EntityTooLarge.
func limitRefused(err error) bool {
	return statusOf(err) == http.StatusBadRequest && apiCode(err) == "EntityTooLarge"
}

// limitListed returns the keys of the bucket under prefix, through a node.
func limitListed(ctx context.Context, c *clustertest.Cluster, id, prefix string) ([]string, error) {
	out, err := c.S3(id).ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(limitBucket), Prefix: aws.String(prefix)})
	if err != nil {
		return nil, err
	}
	keys := []string{}
	for _, object := range out.Contents {
		keys = append(keys, aws.ToString(object.Key))
	}
	return keys, nil
}

// limitStream sends a PutObject whose length is not declared: an aws-chunked
// body (STREAMING-UNSIGNED-PAYLOAD-TRAILER) without
// x-amz-decoded-content-length, in a chunked transfer, as a client streams
// what it does not know the length of. It returns the status and the S3
// error code of the answer.
func limitStream(ctx context.Context, c *clustertest.Cluster, id, accessKey, secretKey, key string, data []byte) (int, string, error) {
	const chunk = 64 << 10
	var framed bytes.Buffer
	for rest := data; len(rest) > 0; {
		piece := rest[:min(len(rest), chunk)]
		rest = rest[len(piece):]
		fmt.Fprintf(&framed, "%x\r\n%s\r\n", len(piece), piece)
	}
	sum := binary.BigEndian.AppendUint32(nil, crc32.ChecksumIEEE(data))
	fmt.Fprintf(&framed, "0\r\nx-amz-checksum-crc32:%s\r\n\r\n", base64.StdEncoding.EncodeToString(sum))
	// A reader of no known length: net/http sends it chunked, with no
	// Content-Length.
	body := io.MultiReader(&framed)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, "https://"+id+":9000/"+limitBucket+"/"+key, body)
	if err != nil {
		return 0, "", err
	}
	req.ContentLength = -1
	const payload = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
	req.Header.Set("X-Amz-Content-Sha256", payload)
	req.Header.Set("Content-Encoding", "aws-chunked")
	req.Header.Set("X-Amz-Trailer", "x-amz-checksum-crc32")
	credentials := aws.Credentials{AccessKeyID: accessKey, SecretAccessKey: secretKey}
	if err := v4.NewSigner().SignHTTP(ctx, credentials, req, payload, "s3", "us-east-1", time.Now()); err != nil {
		return 0, "", err
	}
	resp, err := c.HTTP(id).Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, "", err
	}
	var problem struct {
		Code string `xml:"Code"`
	}
	_ = xml.Unmarshal(answer, &problem)
	return resp.StatusCode, problem.Code, nil
}

// limitServed returns the last line a node logged of a request of the
// operation: what it answered, and how long it took.
func limitServed(ctx context.Context, c *clustertest.Cluster, id, operation string) string {
	last := ""
	for line := range strings.SplitSeq(c.LogsContext(ctx, id), "\n") {
		if strings.Contains(line, `"msg":"s3 request"`) && strings.Contains(line, `"operation":"`+operation+`"`) {
			last = line
		}
	}
	return last
}

// limitConsoleUpload sends the console's upload of an object - the admin
// API's putObject - with the headers that say who asks, and returns the
// status and the problem's code and detail.
func limitConsoleUpload(ctx context.Context, c *clustertest.Cluster, id string, headers map[string]string, key string, data []byte) (int, string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, "https://"+id+":9001/api/v1/buckets/"+limitBucket+"/object?key="+key, bytes.NewReader(data))
	if err != nil {
		return 0, "", "", err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := c.Admin(id).Do(req)
	if err != nil {
		return 0, "", "", err
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, "", "", err
	}
	var problem struct {
		Code   string `json:"code"`
		Detail string `json:"detail"`
	}
	_ = json.Unmarshal(answer, &problem)
	return resp.StatusCode, problem.Code, problem.Detail, nil
}

// limitMultipart uploads data as a multipart upload of parts of partSize,
// and completes it.
func limitMultipart(ctx context.Context, client *s3.Client, bucketName, key string, data []byte, partSize int) error {
	upload, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(bucketName), Key: aws.String(key)})
	if err != nil {
		return err
	}
	var parts []types.CompletedPart
	for number, offset := int32(1), 0; offset < len(data); number, offset = number+1, offset+partSize {
		out, err := client.UploadPart(ctx, &s3.UploadPartInput{
			Bucket: aws.String(bucketName), Key: aws.String(key), UploadId: upload.UploadId, PartNumber: aws.Int32(number),
			Body: bytes.NewReader(data[offset:min(offset+partSize, len(data))]),
		})
		if err != nil {
			return fmt.Errorf("part %d: %w", number, err)
		}
		parts = append(parts, types.CompletedPart{PartNumber: aws.Int32(number), ETag: out.ETag})
	}
	_, err = client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: aws.String(bucketName), Key: aws.String(key), UploadId: upload.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	})
	return err
}

// limitAuditRecord is a record of the audit trail with its details.
type limitAuditRecord struct {
	Sequence int64             `json:"sequence"`
	Actor    string            `json:"actor"`
	Action   string            `json:"action"`
	Resource string            `json:"resource"`
	Outcome  string            `json:"outcome"`
	Details  map[string]string `json:"details"`
}

// limitAudit reads the whole audit trail through a node.
func limitAudit(ctx context.Context, t *testing.T, c *clustertest.Cluster, id string, root map[string]string) []limitAuditRecord {
	t.Helper()
	var all []limitAuditRecord
	after := int64(0)
	for {
		status, _, body, err := gridCall(ctx, c, id, root, http.MethodGet, "/audit?limit=1000&after="+strconv.FormatInt(after, 10), nil)
		var page struct {
			Records []limitAuditRecord `json:"records"`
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

// TestUploadLimitsAcrossTheCluster: upload limits in the product as it is
// deployed (ADR-0046), on four nodes.
//
// Root sets the default to 4 MiB through node1; alice is made with a limit
// of her own of 16 MiB, bob without one. Through every node: bob's PutObject
// of 5 MiB is refused 400 EntityTooLarge, as is his stream of no declared
// length past 4 MiB, and neither is listed; root, who has no user record, is
// held to the default as well. Alice's multipart upload of 10 MiB is
// completed; one of 20 MiB is refused at the part that takes it past 16
// MiB, and - her limit lowered to 12 MiB, under the 15 its parts hold - at
// completion. Bob's CopyObject and UploadPartCopy of her 10 MiB object are
// refused, and a transformation he owns skips an upload of hers of 5 MiB,
// too_large. His console upload of 5 MiB is 413 with the limit in its
// detail. The default is lowered to 2 MiB and the leader killed: once a
// leader is back, every node holds bob to 2 MiB.
// The changes of the default and of alice's limit are in the audit trail.
// Last, the collector: no shard of the refused writes is left.
//
// Not parallel: the container tests of milestone 8 are not.
func TestUploadLimitsAcrossTheCluster(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()
	c := clustertest.Start(t, clustertest.Options{Env: map[string]string{
		// The collector passes every two seconds; the grace is the least.
		"CACTUSFS_GC_INTERVAL": "2s", "CACTUSFS_GC_GRACE": quotaGrace,
	}})
	nodes := clustertest.Nodes
	root := gridBearer(c.AccessKey, c.SecretKey)

	mustAdmin := func(id string, headers map[string]string, want int, method, path string, body any) []byte {
		t.Helper()
		status, _, answer, err := gridCall(ctx, c, id, headers, method, path, body)
		if err != nil || status != want {
			t.Fatalf("%s %s through %s = %d %s (%v), want %d", method, path, id, status, answer, err, want)
		}
		return answer
	}
	for _, name := range []string{limitBucket, "uploads", "catalogue"} {
		mustAdmin("node1", root, http.StatusCreated, http.MethodPost, "/buckets", map[string]any{"name": name})
	}
	// The default is taken once the cluster writes at metadata level 13
	// (503 until every node has registered).
	c.Eventually("the default upload limit to be set through node1", 2*time.Minute, func() bool {
		status, _, body, err := gridCall(ctx, c, "node1", root, http.MethodPut, "/settings/uploads", map[string]any{"default_max_upload_bytes": limitDefault})
		switch {
		case err != nil || status == http.StatusServiceUnavailable:
			return false
		case status != http.StatusOK:
			t.Fatalf("PUT /settings/uploads through node1 = %d %s", status, body)
		}
		return true
	})
	aliceKey, aliceSecret, err := gridUser(ctx, c, "node2", root, "alice", map[string]any{"roles": []string{"bucket-admin"}, "max_upload_bytes": limitAlice})
	if err != nil {
		t.Fatal(err)
	}
	bobKey, bobSecret, err := gridUser(ctx, c, "node3", root, "bob", map[string]any{"roles": []string{"bucket-admin"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range nodes {
		answer := mustAdmin(id, root, http.StatusOK, http.MethodGet, "/settings/uploads", nil)
		var settings struct {
			DefaultMaxUploadBytes int64 `json:"default_max_upload_bytes"`
		}
		if err := json.Unmarshal(answer, &settings); err != nil || settings.DefaultMaxUploadBytes != limitDefault {
			t.Errorf("the default through %s = %s (%v), want %d", id, answer, err, limitDefault)
		}
		var alice struct {
			MaxUploadBytes int64 `json:"max_upload_bytes"`
		}
		if err := json.Unmarshal(mustAdmin(id, root, http.StatusOK, http.MethodGet, "/users/alice", nil), &alice); err != nil || alice.MaxUploadBytes != limitAlice {
			t.Errorf("alice's limit through %s = %d (%v), want %d", id, alice.MaxUploadBytes, err, limitAlice)
		}
	}
	// What each node holds before anything is refused: the refused writes
	// are to leave nothing behind.
	shardsBefore := map[string]int{}
	for _, id := range nodes {
		_, shardsBefore[id] = quotaShards(t, c, id)
	}

	// Bob, held to the default, through every node.
	over := randomBytes(t, limitOver)
	for _, id := range nodes {
		bob := gridS3(c, id, bobKey, bobSecret)
		key := "bob-declared-" + id
		begun := time.Now()
		_, err := bob.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(limitBucket), Key: aws.String(key), Body: bytes.NewReader(over)})
		if !limitRefused(err) {
			t.Errorf("bob's PutObject of 5 MiB through %s, after %v: %v (status %d), want 400 EntityTooLarge; %s logged %s",
				id, time.Since(begun), err, statusOf(err), id, limitServed(ctx, c, id, "PutObject"))
		}
		streamed := "bob-streamed-" + id
		status, code, err := limitStream(ctx, c, id, bobKey, bobSecret, streamed, over)
		if err != nil || status != http.StatusBadRequest || code != "EntityTooLarge" {
			t.Errorf("bob's stream of 5 MiB of no declared length through %s = %d %s (%v), want 400 EntityTooLarge", id, status, code, err)
		}
		// A stream within the limit is taken: the refusal is for the size.
		if status, code, err := limitStream(ctx, c, id, bobKey, bobSecret, "bob-small-"+id, over[:limitMiB]); err != nil || status != http.StatusOK {
			t.Errorf("bob's stream of 1 MiB of no declared length through %s = %d %s (%v), want 200", id, status, code, err)
		}
		// Root has no user record, and is held to the default.
		begun = time.Now()
		if err := c.Put(ctx, id, limitBucket, "root-"+id, over); !limitRefused(err) {
			t.Errorf("root's PutObject of 5 MiB through %s, after %v: %v (status %d), want 400 EntityTooLarge; %s logged %s",
				id, time.Since(begun), err, statusOf(err), id, limitServed(ctx, c, id, "PutObject"))
		}
	}
	for _, id := range nodes {
		for _, prefix := range []string{"bob-declared-", "bob-streamed-", "root-"} {
			if keys, err := limitListed(ctx, c, id, prefix); err != nil || len(keys) != 0 {
				t.Errorf("through %s the bucket lists %q under %s (%v): a refused upload was stored", id, keys, prefix, err)
			}
		}
	}
	t.Logf("bob's and root's uploads of 5 MiB refused through every node, declared and streamed")

	// Alice: 10 MiB in parts is within her 16; 20 MiB is not.
	alice := gridS3(c, "node2", aliceKey, aliceSecret)
	if err := limitMultipart(ctx, alice, limitBucket, "alice-10", randomBytes(t, 10*limitMiB), 5*limitMiB); err != nil {
		t.Fatalf("alice's multipart upload of 10 MiB: %v", err)
	}
	upload, err := gridS3(c, "node3", aliceKey, aliceSecret).CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(limitBucket), Key: aws.String("alice-20")})
	if err != nil {
		t.Fatal(err)
	}
	var completed []types.CompletedPart
	for number := int32(1); number <= 4; number++ {
		through := nodes[int(number)%len(nodes)]
		out, err := gridS3(c, through, aliceKey, aliceSecret).UploadPart(ctx, &s3.UploadPartInput{
			Bucket: aws.String(limitBucket), Key: aws.String("alice-20"), UploadId: upload.UploadId,
			PartNumber: aws.Int32(number), Body: bytes.NewReader(randomBytes(t, 5*limitMiB)),
		})
		if number <= 3 {
			if err != nil {
				t.Fatalf("alice's part %d of 5 MiB through %s, within 16 MiB: %v", number, through, err)
			}
			completed = append(completed, types.CompletedPart{PartNumber: aws.Int32(number), ETag: out.ETag})
			continue
		}
		if !limitRefused(err) {
			t.Errorf("alice's part 4 through %s, past 16 MiB: %v (status %d), want 400 EntityTooLarge", through, err, statusOf(err))
		}
	}
	// Her limit lowered under what the four parts hold: the completion is
	// judged by the limit of then, and the upload is kept.
	mustAdmin("node4", root, http.StatusOK, http.MethodPut, "/users/alice", map[string]any{
		"groups": []string{}, "roles": []string{"bucket-admin"}, "disabled": false, "max_upload_bytes": limitAliceLowered,
	})
	_, err = gridS3(c, "node1", aliceKey, aliceSecret).CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: aws.String(limitBucket), Key: aws.String("alice-20"), UploadId: upload.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: completed},
	})
	if !limitRefused(err) {
		t.Errorf("the completion of alice's 15 MiB under a limit of 12 MiB: %v (status %d), want 400 EntityTooLarge", err, statusOf(err))
	}
	if keys, err := limitListed(ctx, c, "node2", "alice-20"); err != nil || len(keys) != 0 {
		t.Errorf("alice-20 is listed after its completion was refused: %q (%v)", keys, err)
	}
	if _, err := alice.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: aws.String(limitBucket), Key: aws.String("alice-20"), UploadId: upload.UploadId}); err != nil {
		t.Errorf("the refused upload is not there to abort: %v", err)
	}
	t.Logf("alice's 10 MiB in parts completed; her 20 MiB refused at the fourth part and, under 12 MiB, at completion")

	// Bob copies her 10 MiB: refused, whole and as a part.
	bob := gridS3(c, "node4", bobKey, bobSecret)
	_, err = bob.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(limitBucket), Key: aws.String("bob-copy"), CopySource: aws.String(limitBucket + "/alice-10")})
	if !limitRefused(err) {
		t.Errorf("bob's CopyObject of 10 MiB: %v (status %d), want 400 EntityTooLarge", err, statusOf(err))
	}
	bobUpload, err := bob.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(limitBucket), Key: aws.String("bob-parts")})
	if err != nil {
		t.Fatal(err)
	}
	_, err = bob.UploadPartCopy(ctx, &s3.UploadPartCopyInput{
		Bucket: aws.String(limitBucket), Key: aws.String("bob-parts"), UploadId: bobUpload.UploadId, PartNumber: aws.Int32(1),
		CopySource: aws.String(limitBucket + "/alice-10"),
	})
	if !limitRefused(err) {
		t.Errorf("bob's UploadPartCopy of 10 MiB: %v (status %d), want 400 EntityTooLarge", err, statusOf(err))
	}
	if _, err := bob.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: aws.String(limitBucket), Key: aws.String("bob-parts"), UploadId: bobUpload.UploadId}); err != nil {
		t.Fatal(err)
	}
	if keys, err := limitListed(ctx, c, "node1", "bob-copy"); err != nil || len(keys) != 0 {
		t.Errorf("bob's refused copy is listed: %q (%v)", keys, err)
	}

	// A transformation bob owns skips an upload of alice's over his limit.
	mustAdmin("node2", gridBearer(bobKey, bobSecret), http.StatusOK, http.MethodPut, "/buckets/uploads/transformations", map[string]any{"rules": []any{map[string]any{
		"label": "items", "enabled": true, "target_bucket": "catalogue",
		"pattern": map[string]any{"item_length": 6, "item_class": "digits", "sequence_length": 1, "extension": "required"},
	}}})
	if _, err := alice.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("uploads"), Key: aws.String("0231231.jpg"), Body: bytes.NewReader(over)}); err != nil {
		t.Fatalf("alice's PutObject of 5 MiB into uploads: %v", err)
	}
	c.Eventually("bob's transformation to skip the upload, too_large", 3*time.Minute, func() bool {
		status, err := transformStatusOf(ctx, c, "node3", root, "uploads")
		return err == nil && status.Pending == 0 && status.skipped("too_large") >= 1
	})
	if copies, err := transformCopies(ctx, c, "node1", "catalogue"); err != nil || len(copies) != 0 {
		t.Errorf("catalogue holds %d copies (%v), want none", len(copies), err)
	}

	// The console's upload, over bob's limit: 413, the limit said.
	status, code, detail, err := limitConsoleUpload(ctx, c, "node1", gridBearer(bobKey, bobSecret), "bob-console", over)
	if err != nil || status != http.StatusRequestEntityTooLarge || code != "EntityTooLarge" || detail != fmt.Sprintf("the upload limit is %d bytes", limitDefault) {
		t.Errorf("bob's console upload of 5 MiB = %d %s %q (%v), want 413 EntityTooLarge naming %d bytes", status, code, detail, err, limitDefault)
	}

	// The default lowered, and the leader killed: once a leader is back,
	// every node holds bob to the new default.
	mustAdmin("node1", root, http.StatusOK, http.MethodPut, "/settings/uploads", map[string]any{"default_max_upload_bytes": limitLowered})
	leader, err := askLeader(ctx, c, "node1")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("killing the leader %s after the default was lowered to 2 MiB", leader)
	c.Kill(leader)
	c.Restart(leader)
	c.WaitReady(nodes...)
	three := randomBytes(t, 3*limitMiB)
	for _, id := range nodes {
		client := gridS3(c, id, bobKey, bobSecret)
		c.Eventually("bob's 3 MiB to be refused through "+id, 2*time.Minute, func() bool {
			_, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(limitBucket), Key: aws.String("bob-three-" + id), Body: bytes.NewReader(three)})
			if err != nil && !limitRefused(err) {
				t.Logf("bob's 3 MiB through %s: %v (asked again)", id, err)
				return false
			}
			if err == nil {
				t.Errorf("bob's 3 MiB through %s was taken after the default was lowered to 2 MiB", id)
			}
			return true
		})
		if _, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(limitBucket), Key: aws.String("bob-one-" + id), Body: bytes.NewReader(three[:limitMiB])}); err != nil {
			t.Errorf("bob's 1 MiB through %s under the default of 2 MiB: %v", id, err)
		}
	}

	// The changes are in the audit trail.
	c.Eventually("the changes of the limits in the audit trail", time.Minute, func() bool {
		var defaults, alices []string
		for _, record := range limitAudit(ctx, t, c, "node3", root) {
			switch {
			case record.Action == "admin:PutUploadSettings" && record.Outcome == "success":
				defaults = append(defaults, record.Details["default_max_upload_bytes"])
			case record.Action == "admin:PutUser" && record.Outcome == "success" && record.Resource == "arn:cactusfs:admin:::user/alice":
				alices = append(alices, record.Details["max_upload_bytes"])
			}
		}
		return fmt.Sprint(defaults) == fmt.Sprint([]string{strconv.Itoa(limitDefault), strconv.Itoa(limitLowered)}) &&
			fmt.Sprint(alices) == fmt.Sprint([]string{strconv.Itoa(limitAlice), strconv.Itoa(limitAliceLowered)})
	})

	// The collector: the refused writes left no shard. Every shard file is
	// aged past the grace period; after two passes each node holds the
	// shards of exactly the data it held before and of what was made since:
	// bob's small streams and his 1 MiB puts, a data ID each, the two
	// parts of alice-10, each a data ID of its own, and her upload of 5 MiB
	// into uploads.
	made := 2 + 1
	for _, prefix := range []string{"bob-small-", "bob-one-"} {
		keys, err := limitListed(ctx, c, "node1", prefix)
		if err != nil {
			t.Fatal(err)
		}
		made += len(keys)
	}
	for _, id := range nodes {
		quotaShardsAged(c, id)
	}
	passesAfter := map[string]int64{}
	for _, id := range nodes {
		if passesAfter[id], err = quotaMetric(ctx, c, id, root, "cactusfs_gc_passes_total"); err != nil {
			t.Fatal(err)
		}
	}
	c.Eventually("two passes of the collector on every node since the shards were aged", 2*time.Minute, func() bool {
		for _, id := range nodes {
			passes, err := quotaMetric(ctx, c, id, root, "cactusfs_gc_passes_total")
			if err != nil || passes-passesAfter[id] < 2 {
				return false
			}
		}
		return true
	})
	for _, id := range nodes {
		if _, data := quotaShards(t, c, id); data != shardsBefore[id]+made {
			t.Errorf("%s holds shards of %d data IDs after the collector; want %d, %d before and the %d made since", id, data, shardsBefore[id]+made, shardsBefore[id], made)
		}
	}
}
