package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	"github.com/albievan/cactusfs/internal/adapters/s3api"
	"github.com/albievan/cactusfs/internal/domain/throttle"
)

// throttleSettingsBody is a whole document of throttling settings that
// holds root to one request a second, with the queue as given.
func throttleSettingsBody(revision int, queue bool) string {
	return fmt.Sprintf(`{"revision":%d,"enabled":true,"mode":"divided",`+
		`"defaults":{"user":{"rate_milli":0},"access_key":{"rate_milli":0},"address":{"rate_milli":0},"bucket":{"rate_milli":0}},`+
		`"queue":{"enabled":%t,"max_wait_ms":5000,"depth":8,"node_capacity":64},`+
		`"entries":[{"scope":"user","key":%q,"rate_milli":1000,"burst":1}]}`, revision, queue, throttle.RootKey)
}

// TestTheServedNodeThrottles is the binary test of PLAN BR.13: a standalone
// node started as the binary starts it (runServer) is given throttling
// settings through its management API over HTTP - root held to one request
// a second - and applies them within a couple of seconds: a second S3
// request within the second is answered 503 SlowDown with Retry-After;
// with the queue on, it waits its turn and is carried out. Changing the
// settings, and reading the status, are never held back.
func TestTheServedNodeThrottles(t *testing.T) {
	t.Parallel()
	call, s3Addr, root, stop := servedNodeWith(t, nil)
	defer stop()
	keyID, secret, _ := strings.Cut(root, ":")
	list := func() (int, string, http.Header) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+s3Addr+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		const emptyPayload = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
		req.Header.Set("X-Amz-Content-Sha256", emptyPayload)
		if err := v4.NewSigner().SignHTTP(t.Context(), aws.Credentials{AccessKeyID: keyID, SecretAccessKey: secret}, req, emptyPayload, "s3", s3api.DefaultRegion, time.Now()); err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body), resp.Header
	}
	applied := func(revision int64) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			status, answer := call(http.MethodGet, "/api/v1/throttling/status", root, "")
			var got struct {
				Nodes []struct {
					Revision  int64 `json:"revision"`
					Enforcing bool  `json:"enforcing"`
				} `json:"nodes"`
			}
			if status == http.StatusOK && json.Unmarshal([]byte(answer), &got) == nil && len(got.Nodes) == 1 && got.Nodes[0].Revision == revision {
				if !got.Nodes[0].Enforcing {
					t.Fatalf("the node does not enforce: %s", answer)
				}
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("revision %d was not applied: %d %s", revision, status, answer)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}

	if status, answer := call(http.MethodPut, "/api/v1/settings/throttling", root, throttleSettingsBody(0, false)); status != http.StatusOK {
		t.Fatalf("PUT /settings/throttling = %d %s", status, answer)
	}
	applied(1)
	if status, body, _ := list(); status != http.StatusOK {
		t.Fatalf("the first request = %d %s", status, body)
	}
	status, body, header := list()
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "<Code>SlowDown</Code>") || header.Get("Retry-After") != "1" {
		t.Fatalf("a second request within the second = %d %s, Retry-After %q; want 503 SlowDown, 1", status, body, header.Get("Retry-After"))
	}

	// With the queue on, the second request waits its turn.
	if status, answer := call(http.MethodPut, "/api/v1/settings/throttling", root, throttleSettingsBody(1, true)); status != http.StatusOK {
		t.Fatalf("PUT /settings/throttling = %d %s", status, answer)
	}
	applied(2)
	time.Sleep(time.Second)
	if status, body, _ := list(); status != http.StatusOK {
		t.Fatalf("the first request = %d %s", status, body)
	}
	began := time.Now()
	if status, body, _ := list(); status != http.StatusOK {
		t.Fatalf("a queued request = %d %s, want 200 once its turn came", status, body)
	}
	if waited := time.Since(began); waited < 500*time.Millisecond {
		t.Errorf("a request over the limit was answered after %v: it did not wait its turn", waited)
	}
}

// TestThrottleEnforceIsBreakGlass (ADR-0059 item 26): throttling is
// enforced unless a node is told otherwise by --throttle-enforce=false or
// CACTUSFS_THROTTLE_ENFORCE=false; such a node says so in its log when it
// starts, and in its status.
func TestThrottleEnforceIsBreakGlass(t *testing.T) {
	t.Parallel()
	base := []string{
		"--dev-plaintext", "--data", t.TempDir(), "--kms", "vault", "--vault-addr", "https://vault.test:8200",
		"--vault-key", "cactusfs", "--vault-token-file", "/run/secrets/vault-token",
	}
	tests := []struct {
		name    string
		args    []string
		env     map[string]string
		enforce bool
	}{
		{"by default", nil, nil, true},
		{"the flag", []string{"--throttle-enforce=false"}, nil, false},
		{"the variable", nil, map[string]string{envThrottleEnforce: "false"}, false},
		{"the flag over the variable", []string{"--throttle-enforce=true"}, map[string]string{envThrottleEnforce: "false"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := parseServerConfig(append(append([]string{}, base...), tt.args...), envMap(tt.env), io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ThrottleNotEnforced == tt.enforce {
				t.Errorf("enforced = %t, want %t", !cfg.ThrottleNotEnforced, tt.enforce)
			}
		})
	}

	cfg := nodeConfig(t.TempDir())
	cfg.ThrottleNotEnforced = true
	s := mustStart(t, cfg)
	if !strings.Contains(s.logs, "throttling is NOT enforced on this node") {
		t.Errorf("the log does not say that throttling is not enforced: %s", s.logs)
	}
	if status := s.node.throttler.LocalStatus(false); status.Enforcing {
		t.Error("the status says a node told not to enforce enforces")
	}
}
