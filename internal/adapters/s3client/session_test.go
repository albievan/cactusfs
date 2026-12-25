package s3client_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/adapters/egress"
	"github.com/albievan/cactusfs/internal/adapters/s3api"
	"github.com/albievan/cactusfs/internal/adapters/s3client"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// TestNewSession refuses what is no session's configuration, repeating
// nothing of it.
func TestNewSession(t *testing.T) {
	t.Parallel()
	client, _, err := egress.NewClient(egress.Policy{})
	if err != nil {
		t.Fatal(err)
	}
	following, _, err := egress.NewClient(egress.Policy{Redirects: 1})
	if err != nil {
		t.Fatal(err)
	}
	open := func(context.Context) ([]byte, error) { return []byte("s3cr3t-value"), nil }
	good := s3client.SessionConfig{Endpoint: "https://s3.example:9000", Region: "us-east-1", AccessKeyID: "AK", OpenSecret: open, Client: client}
	for _, tc := range []struct {
		name   string
		change func(c *s3client.SessionConfig)
	}{
		{"http", func(c *s3client.SessionConfig) { c.Endpoint = "http://s3.example" }},
		{"path", func(c *s3client.SessionConfig) { c.Endpoint = "https://s3.example/secret-path" }},
		{"user", func(c *s3client.SessionConfig) { c.Endpoint = "https://u:p@s3.example" }},
		{"no region", func(c *s3client.SessionConfig) { c.Region = "" }},
		{"no key", func(c *s3client.SessionConfig) { c.AccessKeyID = "" }},
		{"no secret", func(c *s3client.SessionConfig) { c.OpenSecret = nil }},
		{"no client", func(c *s3client.SessionConfig) { c.Client = nil }},
		{"redirects", func(c *s3client.SessionConfig) { c.Client = following }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := good
			tc.change(&cfg)
			_, err := s3client.NewSession(cfg)
			if !errors.Is(err, domain.ErrInvalidArgument) || strings.Contains(err.Error(), "secret-path") || strings.Contains(err.Error(), "u:p") {
				t.Errorf("NewSession = %v", err)
			}
		})
	}
	s, err := s3client.NewSession(good)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%#v", s); got != "s3 session of s3.example:9000" {
		t.Errorf("printed = %q", got)
	}
	if _, err := s.Do(t.Context(), s3client.Request{Op: "Bad", Method: http.MethodGet, Bucket: "Not A Bucket"}, 0); !errors.Is(err, domain.ErrInvalidBucketName) && !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("Do of a bad bucket = %v", err)
	}
	if resp, err := s.Open(t.Context(), s3client.Request{Op: "Bad", Method: http.MethodGet, Bucket: "ok-bucket", Key: strings.Repeat("k", 2000)}); err == nil {
		_ = resp.Body.Close()
		t.Error("Open of a key too long succeeded")
	}
}

// TestSessionAgainstTheServer: a session's requests are signed as the S3
// API verifies them, and a refusal's code is read.
func TestSessionAgainstTheServer(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.createPlain("plain", false)
	session, err := s3client.NewSession(s3client.SessionConfig{
		Endpoint: s.endpoint(), Region: s3api.DefaultRegion, AccessKeyID: s.keyID,
		OpenSecret: func(context.Context) ([]byte, error) { return append([]byte(nil), s.key...), nil },
		Client:     s.egressClient(0), Clock: porttest.NewClock(siteNow),
	})
	if err != nil {
		t.Fatal(err)
	}
	put, err := session.Do(t.Context(), s3client.Request{Op: "Put", Method: http.MethodPut, Bucket: "plain", Key: "k", Body: []byte("hello")}, 0)
	if err != nil || put.Status != http.StatusOK {
		t.Fatalf("Put = %+v, %v", put, err)
	}
	stream, err := session.Do(t.Context(), s3client.Request{Op: "Put", Method: http.MethodPut, Bucket: "plain", Key: "s", Stream: strings.NewReader("streamed"), Size: 8}, 0)
	if err != nil || stream.Status != http.StatusOK {
		t.Fatalf("Put of a stream = %+v, %v", stream, err)
	}
	resp, err := session.Open(t.Context(), s3client.Request{Op: "Get", Method: http.MethodGet, Bucket: "plain", Key: "missing"})
	if err != nil {
		t.Fatal(err)
	}
	code := s3client.ErrorCode(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || code != "NoSuchKey" {
		t.Errorf("Get of nothing = %d %s", resp.StatusCode, code)
	}
	got, err := session.Do(t.Context(), s3client.Request{Op: "Get", Method: http.MethodGet, Bucket: "plain", Key: "s"}, 1<<10)
	if err != nil || string(got.Body) != "streamed" {
		t.Errorf("Get = %q, %v", got.Body, err)
	}
}
