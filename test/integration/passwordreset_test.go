//go:build integration && !windows

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/albievan/cactusfs/test/clustertest"
)

const (
	sinkHost     = "smtpsink"
	sinkPort     = "2525"
	sinkMessages = "/tmp/mail.jsonl"
)

// TestResettingAPasswordByEmail (PLAN Goal W, ADR-0036): with the settings of
// email made on one node, a request on another is answered 202 and the
// relay - over STARTTLS, verified against the CA the settings name, with
// the password the KMS sealed - takes a link; the link sets the password on
// a third node, once, and the new password signs in on a fourth.
func TestResettingAPasswordByEmail(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	bin := buildProgram(ctx, t, "smtpsink")
	c := clustertest.Start(t, clustertest.Options{})
	root := gridBearer(c.AccessKey, c.SecretKey)
	ca := newNotifyCA(t)
	relayPassword := "relay-" + c.SecretKey[:20]
	sink := startSink(ctx, t, c.Network(), bin, ca, relayPassword)

	status, _, body, err := gridCall(ctx, c, "node1", root, http.MethodPut, "/mail/settings", map[string]any{
		"host": sinkHost, "port": 2525, "tls": "starttls", "username": "cactusfs", "password": relayPassword,
		"from": "cactusfs@example.com", "console_url": "https://console.example.com", "ca_pem": string(ca.pem),
	})
	if err != nil || status != http.StatusOK || bytes.Contains(body, []byte(relayPassword)) {
		t.Fatalf("PUT /mail/settings = %d %s (%v)", status, body, err)
	}
	password := "console-" + c.SecretKey[:24]
	if _, _, err := gridUser(ctx, c, "node1", root, "forgetful", map[string]any{
		"roles": []string{"read-only"}, "password": password, "email": "forgetful@example.com",
	}); err != nil {
		t.Fatal(err)
	}

	// Asked without credentials, on another node, by the address.
	c.Eventually("a link is mailed", 3*time.Minute, func() bool {
		status, _, _, err := gridCall(ctx, c, "node2", nil, http.MethodPost, "/password-reset", map[string]any{"login": "Forgetful@Example.com"})
		if err != nil || status != http.StatusAccepted {
			return false
		}
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			if lines, err := receiverFile(ctx, sink, sinkMessages); err == nil && len(lines) > 0 {
				return true
			}
			time.Sleep(time.Second)
		}
		return false
	})
	lines, err := receiverFile(ctx, sink, sinkMessages)
	if err != nil {
		t.Fatal(err)
	}
	var message struct {
		To   string `json:"to"`
		Data string `json:"data"`
	}
	if err := json.Unmarshal(lines[0], &message); err != nil || message.To != "forgetful@example.com" {
		t.Fatalf("the message = %s (%v)", lines[0], err)
	}
	token := regexp.MustCompile(`https://console\.example\.com/#/reset-password\?token=([0-9a-f]{64})`).FindStringSubmatch(message.Data)
	if token == nil {
		t.Fatalf("no link in %q", message.Data)
	}

	newPassword := "a-new-one-" + c.SecretKey[:16]
	confirm := map[string]any{"token": token[1], "password": newPassword}
	status, _, body, err = gridCall(ctx, c, "node3", nil, http.MethodPost, "/password-reset/confirm", confirm)
	if err != nil || status != http.StatusNoContent {
		t.Fatalf("confirm on node3 = %d %s (%v)", status, body, err)
	}
	status, _, body, err = gridCall(ctx, c, "node1", nil, http.MethodPost, "/password-reset/confirm", confirm)
	if err != nil || status != http.StatusBadRequest || !strings.Contains(string(body), "InvalidResetToken") {
		t.Errorf("the link used again on node1 = %d %s (%v)", status, body, err)
	}
	c.Eventually("the new password signs in on node4", 2*time.Minute, func() bool {
		status, _, _, err := gridCall(ctx, c, "node4", nil, http.MethodPost, "/session", map[string]any{"username": "forgetful", "password": newPassword})
		return err == nil && status == http.StatusOK
	})
	status, _, _, err = gridCall(ctx, c, "node4", nil, http.MethodPost, "/session", map[string]any{"username": "forgetful", "password": password})
	if err != nil || status != http.StatusUnauthorized {
		t.Errorf("the old password on node4 = %d (%v)", status, err)
	}
}

// startSink runs the SMTP sink in the product's base image on the cluster's
// network, as sinkHost, with a certificate of ca.
func startSink(ctx context.Context, t *testing.T, network, bin string, ca *notifyCA, password string) *testcontainers.DockerContainer {
	t.Helper()
	cert, key := ca.issue(t, sinkHost)
	ctr, err := testcontainers.Run(ctx, runtimeImage(t),
		testcontainers.WithEntrypoint("/smtpsink"),
		testcontainers.WithCmd("-addr", ":"+sinkPort, "-cert", "/etc/sink/tls.pem", "-key", "/etc/sink/tls.key", "-messages", sinkMessages),
		testcontainers.WithEnv(map[string]string{"SINK_USER": "cactusfs", "SINK_PASSWORD": password}),
		testcontainers.WithFiles(
			testcontainers.ContainerFile{HostFilePath: bin, ContainerFilePath: "/smtpsink", FileMode: 0o755},
			testcontainers.ContainerFile{Reader: bytes.NewReader(cert), ContainerFilePath: "/etc/sink/tls.pem", FileMode: 0o644},
			testcontainers.ContainerFile{Reader: bytes.NewReader(key), ContainerFilePath: "/etc/sink/tls.key", FileMode: 0o644},
		),
		tcnetwork.WithNetworkName([]string{sinkHost}, network),
		testcontainers.WithWaitStrategy(wait.ForLog("smtpsink listening").WithStartupTimeout(time.Minute)),
	)
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatalf("start the SMTP sink: %v", err)
	}
	return ctr
}
