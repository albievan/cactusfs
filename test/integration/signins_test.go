//go:build integration && !windows

package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/albievan/cactusfs/test/clustertest"
)

// The last sign-in across the cluster (PLAN AP.9, ADR-0047).

// signInPassword is the password of the console users of these tests, put
// together here so that no credential is written into the source.
func signInPassword() string {
	return strings.Join([]string{"a", "password", "to", "sign", "in", "with"}, " ")
}

// signInSlack is how far the time a node records may be from the clock of
// the test: the nodes and the test run on one host, and the time is read
// with a precision of a second at worst.
const signInSlack = 2 * time.Second

// signInUser is what the management API says of a user that these tests
// look at.
type signInUser struct {
	Name         string     `json:"name"`
	Roles        []string   `json:"roles"`
	Version      string     `json:"version"`
	LastSignInAt *time.Time `json:"last_sign_in_at"`
	CreatedAt    time.Time  `json:"created_at"`
}

// signIn signs a user in to the console through a node and returns the
// status of the answer. The answer holds a session: it is never put into an
// error or a log.
func signIn(ctx context.Context, c *clustertest.Cluster, id, user, password string) (int, error) {
	status, header, body, err := gridCall(ctx, c, id, nil, http.MethodPost, "/session", map[string]any{"username": user, "password": password})
	if err != nil {
		return 0, err
	}
	if status != http.StatusOK {
		return status, nil
	}
	var session struct {
		CSRFToken string `json:"csrf_token"`
	}
	cookie := strings.SplitN(header.Get("Set-Cookie"), ";", 2)[0]
	if err := json.Unmarshal(body, &session); err != nil || session.CSRFToken == "" || !strings.HasPrefix(cookie, "__Host-cactusfs-session=") {
		return status, fmt.Errorf("signing %s in through %s: an answer of 200 without a session: %w", user, id, err)
	}
	return status, nil
}

// signInRead reads a user through a node, alone and in the list of users,
// and fails when the two differ in the last sign-in.
func signInRead(ctx context.Context, c *clustertest.Cluster, id string, root map[string]string, name string) (signInUser, error) {
	var user signInUser
	status, _, body, err := gridCall(ctx, c, id, root, http.MethodGet, "/users/"+name, nil)
	if err != nil {
		return user, err
	}
	if status != http.StatusOK {
		return user, fmt.Errorf("GET /users/%s through %s = %d %s", name, id, status, body)
	}
	if err := json.Unmarshal(body, &user); err != nil {
		return user, fmt.Errorf("GET /users/%s through %s: %w: %s", name, id, err, body)
	}
	status, _, body, err = gridCall(ctx, c, id, root, http.MethodGet, "/users", nil)
	if err != nil {
		return user, err
	}
	var listed []signInUser
	if status != http.StatusOK || json.Unmarshal(body, &listed) != nil {
		return user, fmt.Errorf("GET /users through %s = %d %s", id, status, body)
	}
	for _, other := range listed {
		if other.Name == name {
			if !sameSignIn(other.LastSignInAt, user.LastSignInAt) {
				return user, fmt.Errorf("%w: through %s the list says %s signed in at %s, the user %s", errWrongAnswer, id, name,
					shownSignIn(other.LastSignInAt), shownSignIn(user.LastSignInAt))
			}
			return user, nil
		}
	}
	return user, fmt.Errorf("%w: GET /users through %s does not list %s", errWrongAnswer, id, name)
}

// sameSignIn reports whether two last sign-ins are the same, none alike.
func sameSignIn(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// shownSignIn is a last sign-in in words.
func shownSignIn(at *time.Time) string {
	if at == nil {
		return "none"
	}
	return at.UTC().Format(time.RFC3339Nano)
}

// TestLastSignInAcrossTheCluster (PLAN AP.9, ADR-0047): the last sign-in in
// the product as it is deployed, on four nodes. Before any, no node says
// one. A sign-in through node3 is read through every node, in the user and
// in the list of users, at a time within the sign-in's. A wrong password
// through node2 changes nothing. A second sign-in through node3 and an
// administrator's change of the user through node1 with If-Match of the
// version read before it, sent at the same moment: both are taken - the
// sign-in is no part of the version - and every node says both, the newer
// time and the new role. The user deleted and made again under the same
// name: no node says a sign-in.
//
// Not parallel: the container tests of milestone 8 are not.
func TestLastSignInAcrossTheCluster(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()
	c := clustertest.Start(t, clustertest.Options{})
	nodes := clustertest.Nodes
	root := gridBearer(c.AccessKey, c.SecretKey)

	// everyNode waits until every node says of carol what judge accepts,
	// and fails at once on a wrong answer.
	everyNode := func(what string, judge func(id string, user signInUser) error) {
		t.Helper()
		for _, id := range nodes {
			told := ""
			c.Eventually(what+" through "+id, 2*time.Minute, func() bool {
				user, err := signInRead(ctx, c, id, root, "carol")
				if err == nil {
					err = judge(id, user)
				}
				if errors.Is(err, errWrongAnswer) {
					t.Fatalf("%s: %v", what, err)
				}
				if err != nil && err.Error() != told {
					told = err.Error()
					t.Logf("%s, not yet: %v", what, err)
				}
				return err == nil
			})
		}
	}
	none := func(id string, user signInUser) error {
		if user.LastSignInAt != nil {
			return fmt.Errorf("%w: through %s carol signed in at %s, want none", errWrongAnswer, id, shownSignIn(user.LastSignInAt))
		}
		return nil
	}
	within := func(from, to time.Time) func(string, signInUser) error {
		return func(id string, user signInUser) error {
			switch at := user.LastSignInAt; {
			case at == nil:
				// Every read is consistent: a sign-in answered 200 was
				// committed before it.
				return fmt.Errorf("%w: through %s carol has no sign-in, want one between %s and %s", errWrongAnswer, id,
					from.UTC().Format(time.RFC3339Nano), to.UTC().Format(time.RFC3339Nano))
			case at.Before(from.Add(-signInSlack)) || at.After(to.Add(signInSlack)):
				return fmt.Errorf("%w: through %s carol signed in at %s, want between %s and %s", errWrongAnswer, id,
					shownSignIn(at), from.UTC().Format(time.RFC3339Nano), to.UTC().Format(time.RFC3339Nano))
			}
			return nil
		}
	}
	mustSignIn := func(id string) (from, to time.Time) {
		t.Helper()
		from = time.Now()
		status, err := signIn(ctx, c, id, "carol", signInPassword())
		if err != nil || status != http.StatusOK {
			t.Fatalf("carol's sign-in through %s = %d (%v), want 200", id, status, err)
		}
		return from, time.Now()
	}
	create := func() {
		t.Helper()
		status, _, body, err := gridCall(ctx, c, "node1", root, http.MethodPost, "/users", map[string]any{
			"name": "carol", "roles": []string{"read-only"}, "password": signInPassword(),
		})
		if err != nil || status != http.StatusCreated {
			t.Fatalf("create carol = %d %s (%v)", status, body, err)
		}
	}

	create()
	everyNode("no sign-in before the first", none)

	from, to := mustSignIn("node3")
	everyNode("the sign-in through node3", within(from, to))
	first, err := signInRead(ctx, c, "node1", root, "carol")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("carol signed in through node3 at %s; every node says so", shownSignIn(first.LastSignInAt))

	// A wrong password: 401, and the time stays.
	if status, err := signIn(ctx, c, "node2", "carol", signInPassword()+" not"); err != nil || status != http.StatusUnauthorized {
		t.Fatalf("carol's sign-in through node2 with a wrong password = %d (%v), want 401", status, err)
	}
	everyNode("the time after a wrong password", func(id string, user signInUser) error {
		if !sameSignIn(user.LastSignInAt, first.LastSignInAt) {
			return fmt.Errorf("%w: through %s carol signed in at %s after a wrong password, want %s still", errWrongAnswer, id,
				shownSignIn(user.LastSignInAt), shownSignIn(first.LastSignInAt))
		}
		return nil
	})

	// A sign-in and an administrator's change made from the version read
	// before it, at the same moment: neither undoes nor refuses the other.
	var (
		wg                   sync.WaitGroup
		signedIn, changed    int
		signInErr, changeErr error
		body                 []byte
	)
	from = time.Now()
	wg.Go(func() { signedIn, signInErr = signIn(ctx, c, "node3", "carol", signInPassword()) })
	wg.Go(func() {
		headers := map[string]string{"If-Match": first.Version}
		for name, value := range root {
			headers[name] = value
		}
		changed, _, body, changeErr = gridCall(ctx, c, "node1", headers, http.MethodPut, "/users/carol", map[string]any{
			"groups": []string{}, "roles": []string{"read-write"}, "disabled": false,
		})
	})
	wg.Wait()
	to = time.Now()
	if signInErr != nil || signedIn != http.StatusOK {
		t.Fatalf("carol's second sign-in through node3 = %d (%v), want 200", signedIn, signInErr)
	}
	if changeErr != nil || changed != http.StatusOK {
		t.Fatalf("carol changed through node1 with If-Match %s at the sign-in = %d %s (%v), want 200", first.Version, changed, body, changeErr)
	}
	inTime := within(from, to)
	everyNode("the second sign-in and the change together", func(id string, user signInUser) error {
		if err := inTime(id, user); err != nil {
			return err
		}
		if !user.LastSignInAt.After(*first.LastSignInAt) {
			return fmt.Errorf("%w: through %s carol signed in last at %s, not after the first sign-in at %s", errWrongAnswer, id,
				shownSignIn(user.LastSignInAt), shownSignIn(first.LastSignInAt))
		}
		if strings.Join(user.Roles, ",") != "read-write" {
			return fmt.Errorf("%w: through %s carol's roles are %q after the change, want read-write", errWrongAnswer, id, user.Roles)
		}
		return nil
	})
	t.Logf("a sign-in and an If-Match change of carol at the same moment: both kept on every node")

	// Deleted and made again: the new carol has not signed in.
	if status, _, body, err := gridCall(ctx, c, "node4", root, http.MethodDelete, "/users/carol", nil); err != nil || status != http.StatusNoContent {
		t.Fatalf("delete carol = %d %s (%v)", status, body, err)
	}
	create()
	everyNode("no sign-in of carol made again", none)
}
