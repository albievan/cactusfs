//go:build integration && !windows

package integration_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/test/clustertest"
)

// Every API key across the cluster (PLAN AP.9, ADR-0047).

// allKeysKey is an API key as GET /keys lists it.
type allKeysKey struct {
	AccessKeyID string `json:"access_key_id"`
	Owner       string `json:"owner"`
}

// allKeysList reads GET /keys through a node as the caller the headers name
// and returns the status, the keys of a 200 and the body.
func allKeysList(ctx context.Context, c *clustertest.Cluster, id string, headers map[string]string) (int, []allKeysKey, []byte, error) {
	status, _, body, err := gridCall(ctx, c, id, headers, http.MethodGet, "/keys", nil)
	if err != nil || status != http.StatusOK {
		return status, nil, body, err
	}
	var keys []allKeysKey
	if err := json.Unmarshal(body, &keys); err != nil {
		return status, nil, body, fmt.Errorf("GET /keys through %s: %w: %s", id, err, body)
	}
	return status, keys, body, nil
}

// TestEveryAPIKeyAcrossTheCluster (PLAN AP.9, ADR-0047): GET /keys in the
// product as it is deployed, on four nodes. Three owners - alice with one
// key, bob with two, erin with one - are made through different nodes.
// Through every node root and an auditor are given the same list: every key
// made, with its owner, sorted by owner and key, and no secret in any form.
// A user allowed admin:ListAPIKeys on user/alice only reads alice's keys,
// and is refused GET /keys with 403 through every node; each refusal is in
// the audit trail.
//
// Not parallel: the container tests of milestone 8 are not.
func TestEveryAPIKeyAcrossTheCluster(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()
	c := clustertest.Start(t, clustertest.Options{})
	nodes := clustertest.Nodes
	root := gridBearer(c.AccessKey, c.SecretKey)
	mustAdmin := func(id string, want int, method, path string, body any) []byte {
		t.Helper()
		status, _, answer, err := gridCall(ctx, c, id, root, method, path, body)
		if err != nil || status != want {
			t.Fatalf("%s %s through %s = %d %s (%v), want %d", method, path, id, status, answer, err, want)
		}
		return answer
	}

	// The keys the test makes, by access key ID: the owner of each.
	made := map[string]string{}
	secrets := []string{}
	owner := func(id, name string, roles ...string) map[string]string {
		t.Helper()
		keyID, secret, err := gridUser(ctx, c, id, root, name, map[string]any{"roles": roles})
		if err != nil {
			t.Fatal(err)
		}
		made[keyID] = name
		secrets = append(secrets, secret)
		return gridBearer(keyID, secret)
	}
	owner("node1", "alice", "read-only")
	owner("node2", "bob", "read-write")
	owner("node3", "erin", "read-only")
	// Bob's second key, made through node4. The answer holds the secret.
	var second struct {
		Key struct {
			AccessKeyID string `json:"access_key_id"`
		} `json:"key"`
		SecretKey string `json:"secret_key"`
	}
	if err := json.Unmarshal(mustAdmin("node4", http.StatusCreated, http.MethodPost, "/users/bob/keys", map[string]any{"description": "the second"}), &second); err != nil || second.Key.AccessKeyID == "" {
		t.Fatalf("bob's second key: %v", err)
	}
	made[second.Key.AccessKeyID] = "bob"
	secrets = append(secrets, second.SecretKey)
	auditor := owner("node4", "audrey", "auditor")
	mustAdmin("node1", http.StatusCreated, http.MethodPost, "/policies", map[string]any{"name": "alice-keys", "document": map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{map[string]any{
			"Effect": "Allow", "Action": "admin:ListAPIKeys", "Resource": "arn:cactusfs:admin:::user/alice",
		}},
	}})
	mustAdmin("node2", http.StatusCreated, http.MethodPost, "/roles", map[string]any{"name": "alice-keys", "policies": []string{"alice-keys"}})
	helpdesk := owner("node3", "helpdesk", "alice-keys")

	// judge accepts a list that holds every key made, with its owner,
	// sorted, without a secret.
	judge := func(who, id string, keys []allKeysKey, body []byte) error {
		listed := map[string]string{}
		for _, key := range keys {
			listed[key.AccessKeyID] = key.Owner
		}
		for keyID, name := range made {
			if listed[keyID] != name {
				return fmt.Errorf("GET /keys as %s through %s lists %s as %q's, want %s's: %s", who, id, keyID, listed[keyID], name, body)
			}
		}
		if !slices.IsSortedFunc(keys, func(a, b allKeysKey) int {
			return cmp.Or(cmp.Compare(a.Owner, b.Owner), cmp.Compare(a.AccessKeyID, b.AccessKeyID))
		}) {
			return fmt.Errorf("GET /keys as %s through %s is not sorted by owner and key: %s", who, id, body)
		}
		for _, secret := range secrets {
			if bytes.Contains(body, []byte(secret)) {
				return fmt.Errorf("GET /keys as %s through %s holds a secret", who, id)
			}
		}
		for _, word := range []string{"secret", "ciphertext", "wrapped", "nonce"} {
			if strings.Contains(strings.ToLower(string(body)), word) {
				return fmt.Errorf("GET /keys as %s through %s says %q: %s", who, id, word, body)
			}
		}
		return nil
	}
	// The keys and their owners, as the first list said them: every other
	// says the same. When a key was last used is not compared - the lists
	// are read with keys.
	first := ""
	for _, id := range nodes {
		for who, headers := range map[string]map[string]string{"root": root, "audrey": auditor} {
			var (
				keys []allKeysKey
				body []byte
			)
			c.Eventually(fmt.Sprintf("GET /keys as %s through %s", who, id), 2*time.Minute, func() bool {
				var (
					status int
					err    error
				)
				status, keys, body, err = allKeysList(ctx, c, id, headers)
				if err != nil || status != http.StatusOK {
					t.Logf("GET /keys as %s through %s = %d %s (%v)", who, id, status, body, err)
					return false
				}
				return true
			})
			if err := judge(who, id, keys, body); err != nil {
				t.Fatal(err)
			}
			said := fmt.Sprint(keys)
			if first == "" {
				first = said
			} else if said != first {
				t.Errorf("GET /keys as %s through %s lists %s, and through node1 %s", who, id, said, first)
			}
		}
	}
	t.Logf("every node lists the %d keys made, to root and to the auditor, alike", len(made))

	// A grant on one user's keys reads those, and not the list of all.
	for _, id := range nodes {
		status, _, body, err := gridCall(ctx, c, id, helpdesk, http.MethodGet, "/users/alice/keys", nil)
		if err != nil || status != http.StatusOK {
			t.Errorf("GET /users/alice/keys as helpdesk through %s = %d %s (%v), want 200", id, status, body, err)
		}
		status, _, body, err = gridCall(ctx, c, id, helpdesk, http.MethodGet, "/keys", nil)
		if err != nil || status != http.StatusForbidden || problemCode(body) != "AccessDenied" {
			t.Errorf("GET /keys as helpdesk through %s = %d %s (%v), want 403 AccessDenied", id, status, body, err)
		}
		if bytes.Contains(body, []byte("access_key_id")) {
			t.Errorf("the refusal of GET /keys through %s names a key: %s", id, body)
		}
	}
	c.Eventually("the four refusals of helpdesk in the audit trail", time.Minute, func() bool {
		refused := 0
		for _, record := range limitAudit(ctx, t, c, "node2", root) {
			if record.Action == "admin:ListAPIKeys" && record.Outcome == "denied" && record.Actor == "user/helpdesk" {
				refused++
			}
		}
		return refused == len(nodes)
	})
}
