//go:build integration && !windows

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"

	"github.com/albievan/cactusfs/internal/adapters/exportdir"
	"github.com/albievan/cactusfs/internal/adapters/s3api"
	"github.com/albievan/cactusfs/internal/adapters/s3client"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/test/clustertest"
)

// standaloneCall sends a request of the management API to a standalone
// node, as root, and returns the status and the body.
func standaloneCall(ctx context.Context, s *clustertest.Standalone, method, path string, body any) (int, []byte, error) {
	var reader io.Reader = http.NoBody
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://"+s.Name+":9001/api/v1"+path, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.AccessKey+":"+s.SecretKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.Admin().Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, data, err
}

// TestExportToADirectory (PLAN AS.11, ADR-0050): the exporter - the use
// case, the S3 reader and the directory sink "cactusfs export" wires - reads
// a staging bucket of a standalone deployment with a read-only key of its
// own and writes what is below the prefix into a directory, under the rest
// of each key: a key that makes no portable path is refused, a second pass
// writes nothing, and a revoked key fails the pass.
func TestExportToADirectory(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	network, err := tcnetwork.New(ctx)
	if err != nil {
		t.Fatalf("a network for the node: %v", err)
	}
	t.Cleanup(func() { _ = network.Remove(context.WithoutCancel(ctx)) })
	node := clustertest.StartStandalone(t, network.Name, "staging-site")

	root := node.S3()
	if _, err := root.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("staging")}); err != nil {
		t.Fatalf("create the staging bucket: %v", err)
	}
	objects := map[string]string{
		"export/photo-0001.jpg":     "the first photograph",
		"export/item-7/copy-2.jpg":  "the second copy of item 7",
		"export/CON.jpg":            "a name Windows reserves",
		"export/with space.jpg":     "a name that is not portable",
		"elsewhere/not-exported.go": "outside the prefix",
	}
	for key, body := range objects {
		if _, err := root.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("staging"), Key: aws.String(key), Body: bytes.NewReader([]byte(body))}); err != nil {
			t.Fatalf("put %s: %v", key, err)
		}
	}

	// The exporter's own key: a user that may read and nothing else.
	status, body, err := standaloneCall(ctx, node, http.MethodPost, "/users", map[string]any{
		"name": "exporter", "roles": []string{"read-only"}, "password": "exporter-" + node.SecretKey[:24],
	})
	if err != nil || status != http.StatusCreated {
		t.Fatalf("create the exporter's user = %d %s (%v)", status, body, err)
	}
	status, body, err = standaloneCall(ctx, node, http.MethodPost, "/users/exporter/keys", map[string]any{})
	if err != nil || status != http.StatusCreated {
		t.Fatalf("create the exporter's key = %d (%v)", status, err)
	}
	var key struct {
		Key struct {
			AccessKeyID string `json:"access_key_id"`
		} `json:"key"`
		SecretKey string `json:"secret_key"`
	}
	if err := json.Unmarshal(body, &key); err != nil || key.Key.AccessKeyID == "" || key.SecretKey == "" {
		t.Fatalf("the exporter's key: %v", err)
	}

	// The reader as "cactusfs export" makes it; only its connection is the
	// harness's, which reaches the node's published port by its name and
	// trusts the node's CA.
	reader, err := s3client.NewReader("https://"+node.Name+":9000", key.Key.AccessKeyID, []byte(key.SecretKey), nil, s3client.ReaderOptions{
		Transport: func(http.RoundTripper) http.RoundTripper { return node.HTTP().Transport },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	to := t.TempDir()
	dir, err := exportdir.Open(to)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	exporter, err := app.NewExporter(app.ExporterConfig{
		Source: reader, Sink: dir, Bucket: "staging", Prefix: "export/", ETagHash: s3api.NewETagHash,
	})
	if err != nil {
		t.Fatal(err)
	}

	pass, err := exporter.Pass(ctx)
	if err != nil || pass != (app.ExportPass{Written: 2, Refused: 2}) {
		t.Fatalf("the first pass = %+v, %v", pass, err)
	}
	for path, want := range map[string]string{
		"photo-0001.jpg": objects["export/photo-0001.jpg"], "item-7/copy-2.jpg": objects["export/item-7/copy-2.jpg"],
	} {
		got, err := fs.ReadFile(os.DirFS(to), path)
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", path, got, err, want)
		}
	}
	entries, err := os.ReadDir(to)
	if err != nil || len(entries) != 2 {
		t.Errorf("the directory holds %v (%v); want photo-0001.jpg and item-7 alone", entries, err)
	}

	// Nothing has changed: the second pass writes nothing.
	pass, err = exporter.Pass(ctx)
	if err != nil || pass != (app.ExportPass{Present: 2, Refused: 2}) {
		t.Fatalf("the second pass = %+v, %v", pass, err)
	}

	// A revoked key fails the pass, and nothing at the destination goes.
	status, body, err = standaloneCall(ctx, node, http.MethodPost, "/users/exporter/revoke", map[string]any{})
	if err != nil || status != http.StatusOK {
		t.Fatalf("revoke the exporter = %d %s (%v)", status, body, err)
	}
	var lastErr error
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		if _, lastErr = exporter.Pass(ctx); errors.Is(lastErr, domain.ErrAccessDenied) {
			break
		}
		time.Sleep(time.Second)
	}
	if !errors.Is(lastErr, domain.ErrAccessDenied) {
		t.Errorf("a pass with the revoked key = %v, want %v", lastErr, domain.ErrAccessDenied)
	}
	if _, err := os.Stat(filepath.Join(to, "photo-0001.jpg")); err != nil {
		t.Errorf("a file went from the destination: %v", err)
	}
}
