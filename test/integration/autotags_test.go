//go:build integration && !windows

package integration_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/test/clustertest"
)

// autoPNG begins as a PNG does: its filetype is image.
var autoPNG = append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), bytes.Repeat([]byte{7}, 4000)...)

// autoUpload stores data at bucketName/key through the management API of a
// node (putObject), with the headers given, and returns the status and the
// body of the answer.
func autoUpload(ctx context.Context, c *clustertest.Cluster, id string, headers map[string]string, bucketName, key string, data []byte) (int, []byte, error) {
	target := "https://" + id + ":9001/api/v1/buckets/" + bucketName + "/object?key=" + url.QueryEscape(key)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, bytes.NewReader(data))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := c.Admin(id).Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("upload %s/%s through %s: %w", bucketName, key, id, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, body, err
}

// objectTagsThrough reads the tags of bucketName/key with S3's
// GetObjectTagging through a node.
func objectTagsThrough(ctx context.Context, client *s3.Client, bucketName, key string) (map[string]string, error) {
	out, err := client.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String(bucketName), Key: aws.String(key)})
	if err != nil {
		return nil, fmt.Errorf("GetObjectTagging %s/%s: %w", bucketName, key, err)
	}
	return tagsOf(out.TagSet), nil
}

// TestAutomaticTagsAcrossTheCluster (ADR-0054): an upload through the
// management API of one node carries original_filepath, original_filename
// (PLAN Goal BS), original_clientuploadip and filetype, read through
// another node; one without a path carries the key's name (PLAN BS.8); an
// S3 upload carries none and may not set one; S3's
// PutObjectTagging keeps them; and a transformation's copy carries them,
// its original_filename the source's, while the copy of an S3 upload is
// given the name of its source's key. In a bucket whose tag rules have
// s3_original_filename on (ADR-0054 item 12), set through one node, S3's
// PutObject and CompleteMultipartUpload through others give
// original_filename, the key's file name, but not beside 10 tags of the
// client's own, which are not refused; turned off, S3 uploads carry their
// client's tags alone.
func TestAutomaticTagsAcrossTheCluster(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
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
	keyID, secret, err := gridUser(ctx, c, "node1", root, "curator", map[string]any{"roles": []string{"bucket-admin"}})
	if err != nil {
		t.Fatal(err)
	}
	mustAdmin("node1", gridBearer(keyID, secret), http.StatusOK, http.MethodPut, "/buckets/uploads/transformations", map[string]any{"rules": []any{map[string]any{
		"label": "items", "enabled": true, "target_bucket": "catalogue",
		"pattern": map[string]any{"item_length": 6, "item_class": "digits", "sequence_length": 1, "extension": "required"},
	}}})

	// An upload through node2's management API, read through node4. The
	// bucket lower-cases its tags; the path and the name keep their case.
	headers := map[string]string{"X-CactusFS-Original-Path": "Holiday%5C2026%5CBeach%20Day.PNG", "X-CactusFS-Tagging": "Stage=Draft"}
	headers["Authorization"] = root["Authorization"]
	if status, body, err := autoUpload(ctx, c, "node2", headers, "uploads", "0231231.png", autoPNG); err != nil || status != http.StatusOK {
		t.Fatalf("the upload through node2 = %d %s (%v)", status, body, err)
	}
	var got map[string]string
	c.Eventually("the tags of the upload through node4", time.Minute, func() bool {
		got, err = objectTagsThrough(ctx, c.S3("node4"), "uploads", "0231231.png")
		return err == nil
	})
	if got["original_filepath"] != "Holiday/2026/Beach Day.PNG" || got["original_filename"] != "Beach Day.PNG" ||
		got["filetype"] != "image" || got["stage"] != "draft" || len(got) != 5 {
		t.Errorf("the tags of the upload through node4 = %v", got)
	}
	if addr, err := netip.ParseAddr(got["original_clientuploadip"]); err != nil || addr.String() != got["original_clientuploadip"] {
		t.Errorf("original_clientuploadip = %q, not an address in its canonical form (%v)", got["original_clientuploadip"], err)
	}
	automatic := maps.Clone(got)
	maps.DeleteFunc(automatic, func(key, _ string) bool { return !object.IsAutomaticTag(key) })

	// An upload through the management API without a path - an API
	// client - carries the key's name and no original_filepath (PLAN
	// BS.8).
	plain := map[string]string{"Authorization": root["Authorization"]}
	if status, body, err := autoUpload(ctx, c, "node3", plain, "uploads", "docs/Plain Name.TXT", []byte("words")); err != nil || status != http.StatusOK {
		t.Fatalf("the upload without a path through node3 = %d %s (%v)", status, body, err)
	}
	if tags, err := objectTagsThrough(ctx, c.S3("node1"), "uploads", "docs/Plain Name.TXT"); err != nil ||
		tags["original_filename"] != "Plain Name.TXT" || tags["filetype"] != "text" || tags["original_filepath"] != "" {
		t.Errorf("the tags of an upload without a path = %v (%v), want original_filename Plain Name.TXT and no path", tags, err)
	}

	// An S3 upload carries none of them, and may not set one.
	if _, err := c.S3("node3").PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("uploads"), Key: aws.String("notes.txt"), Body: bytes.NewReader([]byte("words")), Tagging: aws.String("stage=draft"),
	}); err != nil {
		t.Fatalf("PutObject uploads/notes.txt through node3: %v", err)
	}
	if tags, err := objectTagsThrough(ctx, c.S3("node1"), "uploads", "notes.txt"); err != nil || !maps.Equal(tags, map[string]string{"stage": "draft"}) {
		t.Errorf("the tags of an S3 upload = %v (%v), want only stage", tags, err)
	}
	_, err = c.S3("node3").PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("uploads"), Key: aws.String("forged.txt"), Body: bytes.NewReader([]byte("words")), Tagging: aws.String("filetype=pdf"),
	})
	if err := mustRefuseTag("PutObject with filetype through node3", err); err != nil {
		t.Error(err)
	}
	_, err = c.S3("node3").PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("uploads"), Key: aws.String("forged.txt"), Body: bytes.NewReader([]byte("words")), Tagging: aws.String("Original_Filename=a.txt"),
	})
	if err := mustRefuseTag("PutObject with original_filename through node3", err); err != nil {
		t.Error(err)
	}

	// S3's PutObjectTagging replaces the client's tags and keeps them; one
	// of their keys is refused.
	if _, err := c.S3("node1").PutObjectTagging(ctx, &s3.PutObjectTaggingInput{
		Bucket: aws.String("uploads"), Key: aws.String("0231231.png"),
		Tagging: &types.Tagging{TagSet: []types.Tag{{Key: aws.String("team"), Value: aws.String("web")}}},
	}); err != nil {
		t.Fatalf("PutObjectTagging through node1: %v", err)
	}
	want := maps.Clone(automatic)
	want["team"] = "web"
	if tags, err := objectTagsThrough(ctx, c.S3("node3"), "uploads", "0231231.png"); err != nil || !maps.Equal(tags, want) {
		t.Errorf("the tags after PutObjectTagging = %v (%v), want %v", tags, err, want)
	}
	_, err = c.S3("node1").PutObjectTagging(ctx, &s3.PutObjectTaggingInput{
		Bucket: aws.String("uploads"), Key: aws.String("0231231.png"),
		Tagging: &types.Tagging{TagSet: []types.Tag{{Key: aws.String("Original_FilePath"), Value: aws.String("forged")}}},
	})
	if err := mustRefuseTag("PutObjectTagging of original_filepath through node1", err); err != nil {
		t.Error(err)
	}

	// An S3 upload the rule copies too: it has no original_filename.
	if _, err := c.S3("node3").PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("uploads"), Key: aws.String("0249991.txt"), Body: bytes.NewReader([]byte("words")),
	}); err != nil {
		t.Fatalf("PutObject uploads/0249991.txt through node3: %v", err)
	}

	// The transformation's copy of the admin upload carries its automatic
	// tags, original_filename the source's and no second one; the copy of
	// the S3 upload is given the name of its source's key.
	var copies []transformCopy
	c.Eventually("the copies of the two uploads", 2*time.Minute, func() bool {
		copies, err = transformCopies(ctx, c, "node4", "catalogue")
		return err == nil && len(copies) >= 2
	})
	if len(copies) != 2 {
		t.Fatalf("catalogue holds %+v, want two copies", copies)
	}
	for _, copied := range copies {
		tags, err := objectTagsThrough(ctx, c.S3("node2"), "catalogue", copied.Key)
		if err != nil {
			t.Fatal(err)
		}
		switch copied.SourceName {
		case "0231231.png":
			// Its own tags are those the source had when it was copied.
			maps.DeleteFunc(tags, func(key, _ string) bool { return !object.IsAutomaticTag(key) })
			if !maps.Equal(tags, automatic) {
				t.Errorf("the automatic tags of the copy of the admin upload = %v, want %v", tags, automatic)
			}
		case "0249991.txt":
			if !maps.Equal(tags, map[string]string{"original_filename": "0249991.txt"}) {
				t.Errorf("the tags of the copy of the S3 upload = %v, want original_filename alone", tags)
			}
		default:
			t.Errorf("a copy of %q, which was not uploaded", copied.SourceName)
		}
	}

	s3OriginalFilename(ctx, t, c, mustAdmin)
}

// s3OriginalFilename is the part of TestAutomaticTagsAcrossTheCluster that
// asks the bucket setting s3_original_filename (ADR-0054 item 12, PLAN
// BS.17).
func s3OriginalFilename(ctx context.Context, t *testing.T, c *clustertest.Cluster,
	mustAdmin func(id string, headers map[string]string, want int, method, path string, body any) []byte,
) {
	t.Helper()
	root := gridBearer(c.AccessKey, c.SecretKey)
	mustAdmin("node1", root, http.StatusCreated, http.MethodPost, "/buckets", map[string]any{"name": "s3names"})
	on := map[string]any{"lowercase": true, "catalogue_only": false, "required": []any{}, "s3_original_filename": true}
	mustAdmin("node2", root, http.StatusOK, http.MethodPut, "/buckets/s3names/tag-rules", on)
	if answer := mustAdmin("node4", root, http.StatusOK, http.MethodGet, "/buckets/s3names/tag-rules", nil); !bytes.Contains(answer, []byte(`"s3_original_filename":true`)) {
		t.Errorf("the tag rules read through node4 = %s", answer)
	}

	// PutObject through node3, read through node1.
	if _, err := c.S3("node3").PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("s3names"), Key: aws.String("scans/Big Report.PDF"), Body: bytes.NewReader([]byte("words")), Tagging: aws.String("Stage=Draft"),
	}); err != nil {
		t.Fatalf("PutObject s3names/scans/Big Report.PDF through node3: %v", err)
	}
	if tags, err := objectTagsThrough(ctx, c.S3("node1"), "s3names", "scans/Big Report.PDF"); err != nil ||
		!maps.Equal(tags, map[string]string{"stage": "draft", "original_filename": "Big Report.PDF"}) {
		t.Errorf("the tags of an S3 upload into s3names = %v (%v), want stage and the key's name", tags, err)
	}
	// A client still may not set it.
	_, err := c.S3("node3").PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("s3names"), Key: aws.String("forged.txt"), Body: bytes.NewReader([]byte("words")), Tagging: aws.String("original_filename=a.txt"),
	})
	if err := mustRefuseTag("PutObject with original_filename into s3names through node3", err); err != nil {
		t.Error(err)
	}
	// Ten of the client's own: stored as they are, not refused.
	ten := "t0=v&t1=v&t2=v&t3=v&t4=v&t5=v&t6=v&t7=v&t8=v&t9=v"
	if _, err := c.S3("node2").PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("s3names"), Key: aws.String("full.txt"), Body: bytes.NewReader([]byte("words")), Tagging: aws.String(ten),
	}); err != nil {
		t.Fatalf("PutObject with ten tags into s3names through node2: %v", err)
	}
	if tags, err := objectTagsThrough(ctx, c.S3("node4"), "s3names", "full.txt"); err != nil || len(tags) != 10 || tags["original_filename"] != "" {
		t.Errorf("the tags of an S3 upload with ten of its own = %v (%v), want those ten", tags, err)
	}

	// A multipart upload begun through node1, completed through node2.
	created, err := c.S3("node1").CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String("s3names"), Key: aws.String("films/Long Take.mov"), Tagging: aws.String("stage=draft"),
	})
	if err != nil {
		t.Fatalf("CreateMultipartUpload into s3names through node1: %v", err)
	}
	sent, err := c.S3("node3").UploadPart(ctx, &s3.UploadPartInput{
		Bucket: aws.String("s3names"), Key: aws.String("films/Long Take.mov"), UploadId: created.UploadId, PartNumber: aws.Int32(1),
		Body: bytes.NewReader([]byte("the whole of it")),
	})
	if err != nil {
		t.Fatalf("UploadPart into s3names through node3: %v", err)
	}
	if _, err := c.S3("node2").CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: aws.String("s3names"), Key: aws.String("films/Long Take.mov"), UploadId: created.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{{PartNumber: aws.Int32(1), ETag: sent.ETag, ChecksumCRC32: sent.ChecksumCRC32}}},
	}); err != nil {
		t.Fatalf("CompleteMultipartUpload into s3names through node2: %v", err)
	}
	if tags, err := objectTagsThrough(ctx, c.S3("node4"), "s3names", "films/Long Take.mov"); err != nil ||
		!maps.Equal(tags, map[string]string{"stage": "draft", "original_filename": "Long Take.mov"}) {
		t.Errorf("the tags of a multipart upload into s3names = %v (%v), want stage and the key's name", tags, err)
	}

	// Turned off - by a client that leaves the field out - S3 uploads carry
	// their client's tags alone again.
	mustAdmin("node3", root, http.StatusOK, http.MethodPut, "/buckets/s3names/tag-rules",
		map[string]any{"lowercase": true, "catalogue_only": false, "required": []any{}})
	if _, err := c.S3("node4").PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("s3names"), Key: aws.String("scans/after.txt"), Body: bytes.NewReader([]byte("words")), Tagging: aws.String("stage=final"),
	}); err != nil {
		t.Fatalf("PutObject into s3names after the setting was turned off: %v", err)
	}
	if tags, err := objectTagsThrough(ctx, c.S3("node1"), "s3names", "scans/after.txt"); err != nil || !maps.Equal(tags, map[string]string{"stage": "final"}) {
		t.Errorf("the tags of an S3 upload after the setting was turned off = %v (%v), want stage alone", tags, err)
	}
}
