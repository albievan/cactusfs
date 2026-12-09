//go:build integration && !windows

package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/albievan/cactusfs/test/clustertest"
)

// TestRevokingAUserAcrossTheCluster (PLAN Goal Y): revoking a user through
// one node ends their console session on another and stops their API key
// on a third; the user can sign in again.
func TestRevokingAUserAcrossTheCluster(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	c := clustertest.Start(t, clustertest.Options{})
	root := gridBearer(c.AccessKey, c.SecretKey)
	password := "console-" + c.SecretKey[:24]
	keyID, secret, err := gridUser(ctx, c, "node1", root, "leaver", map[string]any{"roles": []string{"read-only"}, "password": password})
	if err != nil {
		t.Fatal(err)
	}
	signIn := func(id string) (map[string]string, error) {
		status, header, body, err := gridCall(ctx, c, id, nil, http.MethodPost, "/session", map[string]any{"username": "leaver", "password": password})
		if err != nil || status != http.StatusOK {
			return nil, errorsJoin("signing in on "+id, status, body, err)
		}
		return map[string]string{"Cookie": strings.SplitN(header.Get("Set-Cookie"), ";", 2)[0]}, nil
	}
	var session map[string]string
	c.Eventually("the user signs in on node2", 2*time.Minute, func() bool {
		session, err = signIn("node2")
		return err == nil
	})
	key := gridS3(c, "node3", keyID, secret)
	c.Eventually("the user's key works on node3", 2*time.Minute, func() bool {
		_, err := key.ListBuckets(ctx, &s3.ListBucketsInput{})
		return err == nil
	})

	status, _, body, err := gridCall(ctx, c, "node1", root, http.MethodPost, "/users/leaver/revoke", map[string]any{})
	if err != nil || status != http.StatusOK {
		t.Fatalf("POST /users/leaver/revoke = %d %s (%v)", status, body, err)
	}
	var done struct {
		SessionsEnded bool     `json:"sessions_ended"`
		KeysRevoked   []string `json:"keys_revoked"`
		KeysLeft      []string `json:"keys_left"`
	}
	if err := json.Unmarshal(body, &done); err != nil || !done.SessionsEnded || len(done.KeysRevoked) != 1 || done.KeysRevoked[0] != keyID || len(done.KeysLeft) != 0 {
		t.Fatalf("the revocation = %s (%v)", body, err)
	}

	c.Eventually("the session on node2 ends", 2*time.Minute, func() bool {
		status, _, _, err := gridCall(ctx, c, "node2", session, http.MethodGet, "/session", nil)
		return err == nil && status == http.StatusUnauthorized
	})
	c.Eventually("the key on node3 is refused", 2*time.Minute, func() bool {
		_, err := key.ListBuckets(ctx, &s3.ListBucketsInput{})
		return sdkStatus(err) == http.StatusForbidden
	})
	// The user is still there, and signs in again.
	if _, err := signIn("node3"); err != nil {
		t.Errorf("the revoked user signs in again: %v", err)
	}
}

// errorsJoin says what a call answered when it was not what was wanted.
func errorsJoin(what string, status int, body []byte, err error) error {
	return &callError{what: what, status: status, body: string(body), err: err}
}

type callError struct {
	what   string
	status int
	body   string
	err    error
}

func (e *callError) Error() string {
	if e.err != nil {
		return e.what + ": " + e.err.Error()
	}
	return e.what + ": " + http.StatusText(e.status) + " " + e.body
}

func (e *callError) Unwrap() error { return e.err }
