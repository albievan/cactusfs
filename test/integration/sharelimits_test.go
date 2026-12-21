//go:build integration && !windows

package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/albievan/cactusfs/test/clustertest"
)

// TestShareLimitsAcrossTheCluster (PLAN AY.12, ADR-0053): four nodes send
// files by email, with Settings › Sharing at 2 MiB and one file a day. The
// sender is given limits of their own through node2 - 4 MiB and two a day,
// both above the global ones - and every node reads them on the user and
// tells the sender them in the availability of sending. A file of 3 MiB is
// sent, then a second file the same day; a third is refused, 429, whichever
// node it goes through. The sender's size limit is then lowered to 1 MiB,
// below the global one, through node3: a code for the 3 MiB file is refused
// 413 through every node, and the availability says 1 MiB. Removed with 0,
// the global settings hold again. The changes are in the audit trail.
//
// Not parallel: the container tests of milestone 8 are not.
func TestShareLimitsAcrossTheCluster(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()
	large, small, other := randomBytes(t, 3<<20), randomBytes(t, 64<<10), randomBytes(t, 64<<10)
	bin := buildProgram(ctx, t, "smtpsink")
	c := clustertest.Start(t, clustertest.Options{})
	sink, root, session, password := startSharing(ctx, t, c, bin, map[string][]byte{
		"docs/large.bin": large, "docs/small.bin": small, "docs/other.bin": other,
	})
	global := map[string]any{
		"enabled": true, "link_ttl_minutes": 120, "max_object_bytes": 2 << 20, "max_shares_per_day": 1, "record_retention_days": 90,
	}
	if status, _, body, err := gridCall(ctx, c, "node1", root, http.MethodPut, "/settings/sharing", global); err != nil || status != http.StatusOK {
		t.Fatalf("PUT /settings/sharing = %d %s (%v)", status, body, err)
	}
	limit := func(id string, limits map[string]any) {
		t.Helper()
		body := map[string]any{"groups": []string{}, "roles": []string{"bucket-admin"}, "disabled": false}
		for k, v := range limits {
			body[k] = v
		}
		if status, _, answer, err := gridCall(ctx, c, id, root, http.MethodPut, "/users/sender", body); err != nil || status != http.StatusOK {
			t.Fatalf("the sender's limits %v through %s = %d %s (%v)", limits, id, status, answer, err)
		}
	}
	// everywhere waits for every node to read the sender's limits, on the
	// user and in the availability, as bytes and perDay (0: none of their
	// own on the user, the global value in the availability).
	everywhere := func(bytes, perDay, availableBytes, availablePerDay int64) {
		t.Helper()
		for _, id := range clustertest.Nodes {
			c.Eventually(fmt.Sprintf("%s to read the sender's limits as %d bytes and %d a day", id, bytes, perDay), time.Minute, func() bool {
				var user struct {
					Bytes  int64 `json:"max_share_bytes"`
					PerDay int64 `json:"max_shares_per_day"`
				}
				status, _, body, err := gridCall(ctx, c, id, root, http.MethodGet, "/users/sender", nil)
				if err != nil || status != http.StatusOK || json.Unmarshal(body, &user) != nil || user.Bytes != bytes || user.PerDay != perDay {
					return false
				}
				var available struct {
					MaxObjectBytes  int64 `json:"max_object_bytes"`
					MaxSharesPerDay int64 `json:"max_shares_per_day"`
				}
				status, _, body, err = gridCall(ctx, c, id, session.headers(), http.MethodGet, "/email-shares/availability", nil)
				return err == nil && status == http.StatusOK && json.Unmarshal(body, &available) == nil &&
					available.MaxObjectBytes == availableBytes && available.MaxSharesPerDay == availablePerDay
			})
		}
	}
	// refused asks for a code of key through id and, when one is given,
	// sends it through the next node; it says the refusal's status.
	refused := func(i int, key string) int {
		t.Helper()
		id, next := clustertest.Nodes[i%len(clustertest.Nodes)], clustertest.Nodes[(i+1)%len(clustertest.Nodes)]
		skip := sinkCount(ctx, sink)
		status, _, body, err := gridCall(ctx, c, id, session.headers(), http.MethodPost, "/email-shares/codes", map[string]any{"bucket": "shared", "key": key})
		if err != nil {
			t.Fatal(err)
		}
		if status != http.StatusAccepted {
			return status
		}
		var issued struct {
			RequestID string `json:"request_id"`
		}
		if err := json.Unmarshal(body, &issued); err != nil {
			t.Fatal(err)
		}
		code := mailedSecret(ctx, t, c, sink, skip, "sender@example.com", shareCodeInMail)
		status, _, body, err = gridCall(ctx, c, next, session.headers(), http.MethodPost, "/email-shares", map[string]any{
			"request_id": issued.RequestID, "destination_email": "bob@example.org", "password": password, "code": code,
		})
		if err != nil || status == http.StatusAccepted {
			t.Fatalf("a send of %s through %s, past the sender's limits = %d %s (%v)", key, next, status, body, err)
		}
		return status
	}

	limit("node2", map[string]any{"max_share_bytes": 4 << 20, "max_shares_per_day": 2})
	everywhere(4<<20, 2, 4<<20, 2)
	sendShare(ctx, t, c, sink, session, password, "shared", "docs/large.bin", "bob@example.org")
	sendShare(ctx, t, c, sink, session, password, "shared", "docs/small.bin", "carol@example.org")
	for i := range clustertest.Nodes {
		if status := refused(i, "docs/other.bin"); status != http.StatusTooManyRequests {
			t.Errorf("a third file of the day, asked through %s = %d, want 429", clustertest.Nodes[i], status)
		}
	}
	t.Log("with limits of their own above the global ones, the sender sent 3 MiB and two files in a day; a third refused through every node")

	limit("node3", map[string]any{"max_share_bytes": 1 << 20})
	everywhere(1<<20, 2, 1<<20, 2)
	for i := range clustertest.Nodes {
		if status := refused(i, "docs/large.bin"); status != http.StatusRequestEntityTooLarge {
			t.Errorf("a file of 3 MiB over the sender's 1 MiB, asked through %s = %d, want 413", clustertest.Nodes[i], status)
		}
	}
	limit("node4", map[string]any{"max_share_bytes": 0, "max_shares_per_day": 0})
	everywhere(0, 0, 2<<20, 1)

	// The audit trail holds each change of the sender's limits.
	c.Eventually("the changes of the sender's limits in the audit trail", time.Minute, func() bool {
		counts := senderLimitsAudited(ctx, c, "node1", root)
		return counts["max_share_bytes"] == 3 && counts["max_shares_per_day"] == 2
	})
}

// senderLimitsAudited counts the admin:PutUser records of the sender in the
// whole audit trail, read through id a page after another, that name
// max_share_bytes and max_shares_per_day; nil when id does not answer.
func senderLimitsAudited(ctx context.Context, c *clustertest.Cluster, id string, root map[string]string) map[string]int {
	counts := map[string]int{}
	after := uint64(0)
	for {
		status, _, body, err := gridCall(ctx, c, id, root, http.MethodGet, "/audit?limit=1000&after="+strconv.FormatUint(after, 10), nil)
		var page struct {
			Records []struct {
				Sequence uint64            `json:"sequence"`
				Action   string            `json:"action"`
				Resource string            `json:"resource"`
				Details  map[string]string `json:"details"`
			} `json:"records"`
		}
		if err != nil || status != http.StatusOK || json.Unmarshal(body, &page) != nil {
			return nil
		}
		if len(page.Records) == 0 {
			return counts
		}
		for _, r := range page.Records {
			if r.Action != "admin:PutUser" || r.Resource != "arn:cactusfs:admin:::user/sender" {
				continue
			}
			for _, detail := range []string{"max_share_bytes", "max_shares_per_day"} {
				if _, ok := r.Details[detail]; ok {
					counts[detail]++
				}
			}
		}
		after = page.Records[len(page.Records)-1].Sequence
	}
}
