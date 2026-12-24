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
// management API of one node carries original_filepath,
// original_clientuploadip and filetype, read through another node; an S3
// upload carries none and may not set one; S3's PutObjectTagging keeps them;
// and a transformation's copy carries them beside original_filename.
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
	// bucket lower-cases its tags; the path keeps its case.
	headers := map[string]string{"X-CactusFS-Original-Path": "Holiday%2F2026%2F0231231.png", "X-CactusFS-Tagging": "Stage=Draft"}
	headers["Authorization"] = root["Authorization"]
	if status, body, err := autoUpload(ctx, c, "node2", headers, "uploads", "0231231.png", autoPNG); err != nil || status != http.StatusOK {
		t.Fatalf("the upload through node2 = %d %s (%v)", status, body, err)
	}
	var got map[string]string
	c.Eventually("the tags of the upload through node4", time.Minute, func() bool {
		got, err = objectTagsThrough(ctx, c.S3("node4"), "uploads", "0231231.png")
		return err == nil
	})
	if got["original_filepath"] != "Holiday/2026/0231231.png" || got["filetype"] != "image" || got["stage"] != "draft" || len(got) != 4 {
		t.Errorf("the tags of the upload through node4 = %v", got)
	}
	if addr, err := netip.ParseAddr(got["original_clientuploadip"]); err != nil || addr.String() != got["original_clientuploadip"] {
		t.Errorf("original_clientuploadip = %q, not an address in its canonical form (%v)", got["original_clientuploadip"], err)
	}
	automatic := maps.Clone(got)
	maps.DeleteFunc(automatic, func(key, _ string) bool { return !object.IsAutomaticTag(key) })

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

	// The transformation's copy carries them beside original_filename.
	var copies []transformCopy
	c.Eventually("the copy of the upload", 2*time.Minute, func() bool {
		copies, err = transformCopies(ctx, c, "node4", "catalogue")
		return err == nil && len(copies) >= 1
	})
	if len(copies) != 1 {
		t.Fatalf("catalogue holds %+v, want one copy", copies)
	}
	tags, err := objectTagsThrough(ctx, c.S3("node2"), "catalogue", copies[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	if tags["original_filename"] != "0231231.png" {
		t.Errorf("the copy's original_filename = %q", tags["original_filename"])
	}
	for key, value := range automatic {
		if tags[key] != value {
			t.Errorf("the copy's %s = %q, want %q (all: %v)", key, tags[key], value, tags)
		}
	}
}
