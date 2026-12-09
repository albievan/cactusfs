//go:build integration && !windows

package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/albievan/cactusfs/test/clustertest"
)

// TestBucketListShowsTheCallersBuckets (PLAN Goal R, ADR-0034): a user whose
// one policy names one bucket, without s3:ListAllMyBuckets, sees that bucket
// and no other - in GET /api/v1/buckets and in S3 ListBuckets alike, through
// a node other than the one that took the changes - and root sees them all.
func TestBucketListShowsTheCallersBuckets(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	c := clustertest.Start(t, clustertest.Options{})
	root := gridBearer(c.AccessKey, c.SecretKey)

	mustAdmin := func(want int, method, path string, body any) {
		t.Helper()
		status, _, answer, err := gridCall(ctx, c, "node1", root, method, path, body)
		if err != nil {
			t.Fatal(err)
		}
		if status != want {
			t.Fatalf("%s %s = %d %s, want %d", method, path, status, answer, want)
		}
	}
	for _, name := range []string{"citydeep", "cactuscontrol-a", "cactuscontrol-b"} {
		mustAdmin(http.StatusCreated, http.MethodPost, "/buckets", map[string]any{"name": name})
	}
	// The policy of the case that started Goal R: one bucket, no s3:ListAllMyBuckets.
	mustAdmin(http.StatusCreated, http.MethodPost, "/policies", map[string]any{"name": "citydeep-only", "document": map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{
			map[string]any{
				"Effect": "Allow", "Resource": "arn:aws:s3:::citydeep",
				"Action": []string{"s3:ListBucket", "s3:GetBucketLocation", "s3:ListBucketMultipartUploads"},
			},
			map[string]any{
				"Effect": "Allow", "Resource": "arn:aws:s3:::citydeep/*",
				"Action": []string{"s3:GetObject", "s3:PutObject", "s3:AbortMultipartUpload", "s3:ListMultipartUploadParts"},
			},
		},
	}})
	mustAdmin(http.StatusCreated, http.MethodPost, "/roles", map[string]any{"name": "citydeep-only", "policies": []string{"citydeep-only"}})
	accessKeyID, secretKey, err := gridUser(ctx, c, "node1", root, "citydeep", map[string]any{"roles": []string{"citydeep-only"}})
	if err != nil {
		t.Fatal(err)
	}

	adminList := func(headers map[string]string) ([]string, error) {
		status, _, body, err := gridCall(ctx, c, "node2", headers, http.MethodGet, "/buckets", nil)
		if err != nil || status != http.StatusOK {
			return nil, fmt.Errorf("GET /buckets = %d %s: %w", status, body, err)
		}
		var buckets []struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(body, &buckets); err != nil {
			return nil, err
		}
		names := make([]string, len(buckets))
		for i, b := range buckets {
			names[i] = b.Name
		}
		return names, nil
	}
	s3List := func(client *s3.Client) ([]string, error) {
		out, err := client.ListBuckets(ctx, &s3.ListBucketsInput{})
		if err != nil {
			return nil, err
		}
		var names []string
		for _, b := range out.Buckets {
			names = append(names, *b.Name)
		}
		return names, nil
	}

	user := gridS3(c, "node2", accessKeyID, secretKey)
	want := []string{"citydeep"}
	all := []string{"cactuscontrol-a", "cactuscontrol-b", "citydeep"}
	// The user and policy were made through node1; node2 follows.
	c.Eventually("the user's list of buckets through node2", 2*time.Minute, func() bool {
		viaAdmin, err := adminList(gridBearer(accessKeyID, secretKey))
		if err != nil {
			return false
		}
		viaS3, err := s3List(user)
		if err != nil {
			return false
		}
		if !slices.Equal(viaAdmin, want) || !slices.Equal(viaS3, want) {
			t.Fatalf("the user sees %v through the admin API and %v through S3, want %v", viaAdmin, viaS3, want)
		}
		return true
	})
	if got, err := adminList(root); err != nil || !slices.Equal(got, all) {
		t.Fatalf("root sees %v through the admin API (%v), want %v", got, err, all)
	}
	if got, err := s3List(gridS3(c, "node2", c.AccessKey, c.SecretKey)); err != nil || !slices.Equal(got, all) {
		t.Fatalf("root sees %v through S3 (%v), want %v", got, err, all)
	}
}
