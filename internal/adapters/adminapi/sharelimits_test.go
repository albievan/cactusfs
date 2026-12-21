package adminapi_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/share"
	"github.com/albievan/cactusfs/internal/ports"
)

// shareLimitsOf are the max_share_bytes and max_shares_per_day of an
// answer, 0 for each it has not.
func shareLimitsOf(t *testing.T, body []byte) (int64, int) {
	t.Helper()
	var holder struct {
		Bytes  *int64 `json:"max_share_bytes"`
		PerDay *int   `json:"max_shares_per_day"`
	}
	if err := json.Unmarshal(body, &holder); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	var bytes int64
	var perDay int
	if holder.Bytes != nil {
		bytes = *holder.Bytes
	}
	if holder.PerDay != nil {
		perDay = *holder.PerDay
	}
	return bytes, perDay
}

// TestAUsersSharingLimits (PLAN AY.10, ADR-0053): a user is made with
// sharing limits of their own or without, read with them on get and list; a
// change keeps them when it names none and removes either with 0; a limit
// out of its bounds is a 400 and saves nothing; each change is audited with
// what it did; and the availability of sending tells the caller their own
// limits, or the global ones.
func TestAUsersSharingLimits(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	update := func(extra map[string]any) map[string]any {
		body := map[string]any{"groups": []string{}, "roles": []string{iam.RoleReadWrite}, "disabled": false}
		for k, v := range extra {
			body[k] = v
		}
		return body
	}
	created := f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{
		"name": "alice", "roles": []string{iam.RoleReadWrite}, "max_share_bytes": 8 << 30, "max_shares_per_day": 50,
	}})
	for _, c := range []struct {
		name       string
		body       []byte
		bytes      int64
		perDay     int
		textInBody string
	}{
		{"made", created.body, 8 << 30, 50, ""},
		{"read", f.must(http.StatusOK, call{method: "GET", path: "/users/alice"}).body, 8 << 30, 50, ""},
		{"kept by a change that names none", f.must(http.StatusOK, call{method: "PUT", path: "/users/alice", body: update(nil)}).body, 8 << 30, 50, ""},
		{"one lowered below the global", f.must(http.StatusOK, call{method: "PUT", path: "/users/alice", body: update(map[string]any{"max_shares_per_day": 1})}).body, 8 << 30, 1, ""},
		{"listed", f.must(http.StatusOK, call{method: "GET", path: "/users"}).body, 0, 0, `"max_share_bytes":8589934592,"max_shares_per_day":1`},
		{"one removed", f.must(http.StatusOK, call{method: "PUT", path: "/users/alice", body: update(map[string]any{"max_share_bytes": 0})}).body, 0, 1, ""},
	} {
		if c.textInBody != "" {
			if !strings.Contains(string(c.body), c.textInBody) {
				t.Errorf("%s: %s", c.name, c.body)
			}
			continue
		}
		if bytes, perDay := shareLimitsOf(t, c.body); bytes != c.bytes || perDay != c.perDay {
			t.Errorf("%s: %d, %d; want %d, %d", c.name, bytes, perDay, c.bytes, c.perDay)
		}
	}
	for _, bad := range []map[string]any{
		{"name": "carol", "max_share_bytes": 0},
		{"name": "carol", "max_share_bytes": iam.MaxShareObjectBytes + 1},
		{"name": "carol", "max_shares_per_day": 0},
		{"name": "carol", "max_shares_per_day": iam.MaxSharesPerDay + 1},
	} {
		f.must(http.StatusBadRequest, call{method: "POST", path: "/users", body: bad})
	}
	f.must(http.StatusNotFound, call{method: "GET", path: "/users/carol"})
	f.must(http.StatusBadRequest, call{method: "PUT", path: "/users/alice", body: update(map[string]any{"max_shares_per_day": -1})})
	if bytes, perDay := shareLimitsOf(t, f.must(http.StatusOK, call{method: "GET", path: "/users/alice"}).body); bytes != 0 || perDay != 1 {
		t.Errorf("a refused change left alice with %d, %d", bytes, perDay)
	}
	audited := map[string]string{}
	for _, r := range f.trail() {
		if r.Action == string(iam.ActionPutUser) && r.Outcome == audit.Succeeded && r.Resource == "arn:cactusfs:admin:::user/alice" {
			for _, k := range []string{"max_share_bytes", "max_shares_per_day"} {
				if v, ok := r.Details[k]; ok {
					audited[k] += v + ";"
				}
			}
		}
	}
	if audited["max_share_bytes"] != "8589934592;removed;" || audited["max_shares_per_day"] != "50;1;" {
		t.Errorf("the trail says %v", audited)
	}

	// The availability tells the caller their own, or the global ones.
	global := share.DefaultSettings()
	global.MaxSharesPerDay = 7
	if err := f.shares.PutSharingSettings(t.Context(), global, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	bob := f.userKey("bob", iam.RoleReadWrite)
	f.must(http.StatusOK, call{method: "PUT", path: "/users/bob", body: update(map[string]any{"max_share_bytes": 1 << 20})})
	dave := f.userKey("dave", iam.RoleReadOnly)
	for name, c := range map[string]struct {
		bearer string
		bytes  int64
		perDay int
	}{
		"bob, with his own largest file": {bob, 1 << 20, 7},
		"dave, with none of his own":     {dave, global.MaxObjectBytes, 7},
	} {
		var available struct {
			MaxObjectBytes  int64 `json:"max_object_bytes"`
			MaxSharesPerDay *int  `json:"max_shares_per_day"`
		}
		f.must(http.StatusOK, call{method: "GET", path: "/email-shares/availability", bearer: c.bearer}).decode(t, &available)
		if available.MaxObjectBytes != c.bytes || available.MaxSharesPerDay == nil || *available.MaxSharesPerDay != c.perDay {
			t.Errorf("%s: the availability says %d bytes and %v a day", name, available.MaxObjectBytes, available.MaxSharesPerDay)
		}
	}
}

// TestNoSharingLimitsBelowLevel17: while a member of the cluster does not
// know entry schema 17, a user is neither made nor changed with sharing
// limits - each a 503 that names the level and saves nothing - and a user
// is made without them.
func TestNoSharingLimitsBelowLevel17(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.store.IAMLevel = ports.Level16
	r := f.must(http.StatusServiceUnavailable, call{method: "POST", path: "/users", body: map[string]any{"name": "alice", "roles": []string{iam.RoleReadWrite}, "max_shares_per_day": 5}})
	if detail, _ := r.problem(t)["detail"].(string); !strings.Contains(detail, "metadata level 16") || !strings.Contains(detail, "from 17") {
		t.Errorf("the refusal says %s", r.body)
	}
	f.must(http.StatusNotFound, call{method: "GET", path: "/users/alice"})
	f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{"name": "bob", "groups": []string{}, "roles": []string{iam.RoleReadOnly}}})
	before := f.must(http.StatusOK, call{method: "GET", path: "/users/bob"}).body
	f.must(http.StatusServiceUnavailable, call{method: "PUT", path: "/users/bob", body: map[string]any{"groups": []string{}, "roles": []string{iam.RoleReadWrite}, "disabled": true, "max_share_bytes": 1 << 20}})
	if after := f.must(http.StatusOK, call{method: "GET", path: "/users/bob"}).body; string(after) != string(before) {
		t.Errorf("bob was changed by a refused request:\n%s\nwas\n%s", after, before)
	}
}
