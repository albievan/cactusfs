package adminapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// decoded is the JSON of a reply.
func decoded(t *testing.T, r reply) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(r.body, &out); err != nil {
		t.Fatalf("the reply is no JSON object: %v: %s", err, r.body)
	}
	return out
}

// listOf is the JSON list of a reply.
func listOf(t *testing.T, r reply) []map[string]any {
	t.Helper()
	var out []map[string]any
	if err := json.Unmarshal(r.body, &out); err != nil {
		t.Fatalf("the reply is no JSON list: %v: %s", err, r.body)
	}
	return out
}

// firstOf is the first of a JSON list, as an object.
func firstOf(list []any) (map[string]any, bool) {
	if len(list) == 0 {
		return nil, false
	}
	first, ok := list[0].(map[string]any)
	return first, ok
}

// runBackup starts a backup of the plan nightly through the API and runs it
// to its end on the fixture's engine, as the scheduler's pass would; it
// returns its ID.
func runBackup(t *testing.T, f *fixture) string {
	t.Helper()
	r := f.must(http.StatusAccepted, call{method: "POST", path: "/backup/plans/nightly/run", bearer: f.root, headers: map[string]string{"Content-Type": "application/json"}})
	id, _ := decoded(t, r)["id"].(string)
	if err := f.backupEngine.Run(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if state := decoded(t, f.must(http.StatusOK, call{method: "GET", path: "/backups/" + id, bearer: f.root}))["state"]; state != "succeeded" {
		t.Fatalf("the backup %s is %v", id, state)
	}
	return id
}

// TestBackupsThroughTheAPI: destinations, plans, runs, their contents, their
// verification and deletion, and restores, as the contract has them. The
// recovery key of a repository is in the first answer only: a repeat under
// the same key answers without it. A test of a destination is carried out
// each time it is asked. A backup is deleted only from a console, with the
// password of its session.
func TestBackupsThroughTheAPI(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	vault := map[string]any{"kind": "filesystem", "purpose": "data", "dir": "vault"}
	keyed := map[string]string{"Idempotency-Key": "define-vault"}
	first := f.must(http.StatusOK, call{method: "PUT", path: "/backup/destinations/vault", bearer: f.root, body: vault, headers: keyed})
	made := decoded(t, first)
	recoveryKey, _ := made["recovery_key"].(string)
	if recoveryKey == "" {
		t.Fatalf("a new destination came without its recovery key: %s", first.body)
	}
	again := f.must(http.StatusOK, call{method: "PUT", path: "/backup/destinations/vault", bearer: f.root, body: vault, headers: keyed})
	if again.header.Get("Idempotent-Replayed") != "true" {
		t.Errorf("the repeat was carried out again: %s", again.body)
	}
	if strings.Contains(string(again.body), recoveryKey) || decoded(t, again)["recovery_key"] != nil {
		t.Errorf("the repeat gives the recovery key again: %s", again.body)
	}
	if d, _ := decoded(t, again)["destination"].(map[string]any); d["name"] != "vault" || d["connected"] != true {
		t.Errorf("the repeat answers %s", again.body)
	}
	f.must(http.StatusOK, call{method: "PUT", path: "/backup/destinations/conf", bearer: f.root, body: map[string]any{"kind": "filesystem", "purpose": "config", "dir": "conf"}})
	if got := listOf(t, f.must(http.StatusOK, call{method: "GET", path: "/backup/destinations", bearer: f.root})); len(got) != 2 {
		t.Errorf("the destinations = %v", got)
	}

	// A test is never answered from a kept answer.
	for range 2 {
		r := f.must(http.StatusOK, call{
			method: "POST", path: "/backup/destinations/vault/test", bearer: f.root,
			headers: map[string]string{"Idempotency-Key": "test-vault", "Content-Type": "application/json"},
		})
		if got := decoded(t, r); got["ok"] != true || got["node"] != "node-a" || r.header.Get("Idempotent-Replayed") != "" {
			t.Errorf("the test = %s, replayed %q", r.body, r.header.Get("Idempotent-Replayed"))
		}
	}

	plan := decoded(t, f.must(http.StatusOK, call{
		method: "PUT", path: "/backup/plans/nightly", bearer: f.root,
		body: map[string]any{"data_destination": "vault", "config_destination": "conf", "schedule": "0 2 * * *"},
	}))
	if next, _ := plan["next_runs"].([]any); plan["enabled"] != true || plan["zone"] != "UTC" || plan["concurrency"] != float64(4) || len(next) != 5 {
		t.Errorf("the plan = %v", plan)
	}
	// Without a schedule a plan is started only when asked.
	byHand := decoded(t, f.must(http.StatusOK, call{
		method: "PUT", path: "/backup/plans/nightly", bearer: f.root,
		body: map[string]any{"data_destination": "vault", "config_destination": "conf"},
	}))
	if next, _ := byHand["next_runs"].([]any); byHand["enabled"] != false || len(next) != 0 {
		t.Errorf("the plan without a schedule = %v", byHand)
	}
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", bearer: f.root, body: map[string]any{"name": "photos"}})
	f.must(http.StatusOK, call{method: "PUT", path: "/buckets/photos/object?key=a", bearer: f.root, raw: []byte("alpha")})
	older := runBackup(t, f)
	id := runBackup(t, f)

	for _, tc := range []struct {
		query string
		want  int
	}{
		{"?plan=nightly", 2},
		{"?state=succeeded", 2},
		{"?state=failed", 0},
		{"?plan=weekly", 0},
	} {
		if got := listOf(t, f.must(http.StatusOK, call{method: "GET", path: "/backups" + tc.query, bearer: f.root})); len(got) != tc.want {
			t.Errorf("GET /backups%s = %d backups, want %d", tc.query, len(got), tc.want)
		}
	}
	contents := decoded(t, f.must(http.StatusOK, call{method: "GET", path: "/backups/" + id + "/contents", bearer: f.root}))
	if buckets, _ := contents["buckets"].([]any); len(buckets) != 1 {
		t.Errorf("the buckets held = %v", contents)
	}
	versions := decoded(t, f.must(http.StatusOK, call{method: "GET", path: "/backups/" + id + "/contents?bucket=photos", bearer: f.root}))
	list, _ := versions["versions"].([]any)
	if held, _ := firstOf(list); len(list) != 1 || held["key"] != "a" {
		t.Errorf("the versions held = %v", versions)
	}
	if got := decoded(t, f.must(http.StatusAccepted, call{method: "POST", path: "/backups/" + id + "/verify", bearer: f.root, body: map[string]any{"mode": "quick"}})); got["id"] != id {
		t.Errorf("the verification answers %v", got)
	}

	// Deleting a backup: never with an API key, only with the password of
	// the console session it is asked from.
	f.must(http.StatusForbidden, call{method: "DELETE", path: "/backups/" + older, bearer: f.root, body: map[string]any{"password": consolePassword()}})
	admin := consoleOf(t, f, "carol", "cluster-admin")
	f.must(http.StatusForbidden, call{
		method: "DELETE", path: "/backups/" + older, client: admin.client, headers: admin.changing(""),
		body: map[string]any{"password": "not-carols-password"},
	})
	f.must(http.StatusNoContent, call{
		method: "DELETE", path: "/backups/" + older, client: admin.client, headers: admin.changing(""),
		body: map[string]any{"password": consolePassword()},
	})
	f.must(http.StatusNotFound, call{method: "GET", path: "/backups/" + older, bearer: f.root})
	// The fifth wrong password ends the session that asked, and clears
	// its cookie, as for an unlock.
	guesser := consoleOf(t, f, "gina", "cluster-admin")
	for i := range 4 {
		f.must(http.StatusForbidden, call{
			method: "DELETE", path: "/backups/" + id, client: guesser.client, headers: guesser.changing(""),
			body: map[string]any{"password": fmt.Sprintf("guess number %d", i)},
		})
	}
	fifth := f.do(call{
		method: "DELETE", path: "/backups/" + id, client: guesser.client, headers: guesser.changing(""),
		body: map[string]any{"password": "the fifth guess"},
	})
	if fifth.status != http.StatusUnauthorized || fifth.problem(t)["code"] != "Unauthenticated" {
		t.Errorf("the fifth wrong password = %d %s", fifth.status, fifth.body)
	}
	if !strings.Contains(fifth.header.Get("Set-Cookie"), "Max-Age=0") {
		t.Errorf("Set-Cookie = %q; want the cookie cleared", fifth.header.Get("Set-Cookie"))
	}
	if r := f.do(call{method: "GET", path: "/session", headers: map[string]string{"Cookie": guesser.cookie}}); r.status != http.StatusUnauthorized {
		t.Errorf("the session after the fifth wrong password = %d", r.status)
	}
	f.must(http.StatusOK, call{method: "GET", path: "/backups/" + id, bearer: f.root})

	request := map[string]any{
		"kind": "data", "backup": id, "mode": "current", "dry_run": true,
		"selections": []any{map[string]any{"bucket": "photos", "target": "photos-copy"}},
	}
	dry := decoded(t, f.must(http.StatusOK, call{method: "POST", path: "/restores", bearer: f.root, body: request}))
	selections, _ := dry["selections"].([]any)
	if len(selections) != 1 {
		t.Fatalf("the dry run = %v", dry)
	}
	if s, _ := firstOf(selections); s["creates_target"] != true || s["versions"] != float64(1) || s["denied"] != float64(0) {
		t.Errorf("the selection = %v", s)
	}
	if stats, _ := dry["stats"].(map[string]any); stats["versions"] != float64(1) {
		t.Errorf("the dry run's stats = %v", dry["stats"])
	}
	request["dry_run"] = false
	started := decoded(t, f.must(http.StatusAccepted, call{method: "POST", path: "/restores", bearer: f.root, body: request}))
	if started["state"] != "running" || started["backup"] != id {
		t.Errorf("the restore = %v", started)
	}
	restoreID, _ := started["id"].(string)
	if got := listOf(t, f.must(http.StatusOK, call{method: "GET", path: "/restores", bearer: f.root})); len(got) != 1 {
		t.Errorf("the restores = %v", got)
	}
	if got := decoded(t, f.must(http.StatusOK, call{
		method: "POST", path: "/restores/" + restoreID + "/cancel", bearer: f.root,
		headers: map[string]string{"Content-Type": "application/json"},
	})); got["cancel_requested"] != true {
		t.Errorf("the cancelled restore = %v", got)
	}

	// A destination a plan names stays; the plan goes, then it does.
	f.must(http.StatusConflict, call{method: "DELETE", path: "/backup/destinations/conf", bearer: f.root})
	if strings.Contains(f.logs.String(), recoveryKey) {
		t.Error("the recovery key is in the log")
	}
}
