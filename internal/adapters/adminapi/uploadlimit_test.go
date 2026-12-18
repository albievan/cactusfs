package adminapi_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// limitOf is the max_upload_bytes of an answer that has one, and 0 when it
// has none.
func limitOf(t *testing.T, body []byte) int64 {
	t.Helper()
	var holder struct {
		MaxUploadBytes *int64 `json:"max_upload_bytes"`
	}
	if err := json.Unmarshal(body, &holder); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	if holder.MaxUploadBytes == nil {
		return 0
	}
	return *holder.MaxUploadBytes
}

// defaultOf is the default_max_upload_bytes of an answer.
func defaultOf(t *testing.T, body []byte) int64 {
	t.Helper()
	var settings struct {
		DefaultMaxUploadBytes int64 `json:"default_max_upload_bytes"`
	}
	if err := json.Unmarshal(body, &settings); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return settings.DefaultMaxUploadBytes
}

// TestAnUploadLimit (PLAN AM.6, ADR-0046): the default upload limit is read
// and set under Settings › Uploads by whoever may, and audited; a user is
// made with a limit of their own or without one, and a change keeps it when
// it names none and removes it with 0; a limit out of range is a 400 and
// saves nothing; an upload over the caller's limit is a 413 whose detail
// names the limit in bytes, counted as a refusal for the limit; and the
// answer of GET /session says the caller's limit.
func TestAnUploadLimit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const eightMiB = 8 << 20

	// The default: 5 TiB until set, set by root, audited with its bytes.
	if got := defaultOf(t, f.must(http.StatusOK, call{method: "GET", path: "/settings/uploads"}).body); got != object.MaxMultipartSize {
		t.Errorf("the default before any is set = %d", got)
	}
	if got := defaultOf(t, f.must(http.StatusOK, call{method: "PUT", path: "/settings/uploads", body: map[string]any{"default_max_upload_bytes": eightMiB}}).body); got != eightMiB {
		t.Errorf("PUT answered the default %d", got)
	}
	if got := defaultOf(t, f.must(http.StatusOK, call{method: "GET", path: "/settings/uploads"}).body); got != eightMiB {
		t.Errorf("the default after it was set = %d", got)
	}
	var recorded bool
	for _, r := range f.trail() {
		recorded = recorded || r.Action == string(iam.ActionPutUploadSettings) && r.Outcome == audit.Succeeded && r.Details["default_max_upload_bytes"] == "8388608"
	}
	if !recorded {
		t.Error("the change of the default is not in the audit trail")
	}
	for _, bad := range []int64{0, -1, object.MaxMultipartSize + 1} {
		r := f.must(http.StatusBadRequest, call{method: "PUT", path: "/settings/uploads", body: map[string]any{"default_max_upload_bytes": bad}})
		if p := r.problem(t); p["code"] == nil {
			t.Errorf("a default of %d: %s", bad, r.body)
		}
	}
	if got := defaultOf(t, f.must(http.StatusOK, call{method: "GET", path: "/settings/uploads"}).body); got != eightMiB {
		t.Errorf("after the refusals the default is %d", got)
	}
	// Whoever may not change it is refused, and the refusal audited.
	bob := f.userKey("bob", iam.RoleReadWrite)
	f.must(http.StatusForbidden, call{method: "PUT", path: "/settings/uploads", bearer: bob, body: map[string]any{"default_max_upload_bytes": 1}})
	var denied bool
	for _, r := range f.trail() {
		denied = denied || r.Action == string(iam.ActionPutUploadSettings) && r.Outcome == audit.Denied
	}
	if !denied {
		t.Error("the refused change of the default is not in the audit trail")
	}

	// A user's own limit: made with it, kept when a change names none,
	// removed by 0.
	created := f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{"name": "alice", "roles": []string{iam.RoleReadWrite}, "max_upload_bytes": 32 << 20}})
	if got := limitOf(t, created.body); got != 32<<20 {
		t.Errorf("alice was made with a limit of %d", got)
	}
	if got := limitOf(t, f.must(http.StatusOK, call{method: "GET", path: "/users/alice"}).body); got != 32<<20 {
		t.Errorf("alice is read with a limit of %d", got)
	}
	update := func(extra map[string]any) map[string]any {
		body := map[string]any{"groups": []string{}, "roles": []string{iam.RoleReadWrite}, "disabled": false}
		for k, v := range extra {
			body[k] = v
		}
		return body
	}
	if got := limitOf(t, f.must(http.StatusOK, call{method: "PUT", path: "/users/alice", body: update(nil)}).body); got != 32<<20 {
		t.Errorf("a change that names no limit left alice with %d", got)
	}
	listed := f.must(http.StatusOK, call{method: "GET", path: "/users"}).body
	if !strings.Contains(string(listed), `"max_upload_bytes":33554432`) {
		t.Errorf("the list of users does not show alice's limit: %s", listed)
	}
	removed := f.must(http.StatusOK, call{method: "PUT", path: "/users/alice", body: update(map[string]any{"max_upload_bytes": 0})})
	if strings.Contains(string(removed.body), "max_upload_bytes") {
		t.Errorf("a user without a limit is shown with one: %s", removed.body)
	}
	for _, bad := range []map[string]any{
		{"name": "carol", "roles": []string{iam.RoleReadWrite}, "max_upload_bytes": 0},
		{"name": "carol", "roles": []string{iam.RoleReadWrite}, "max_upload_bytes": object.MaxMultipartSize + 1},
	} {
		f.must(http.StatusBadRequest, call{method: "POST", path: "/users", body: bad})
	}
	f.must(http.StatusNotFound, call{method: "GET", path: "/users/carol"})
	f.must(http.StatusBadRequest, call{method: "PUT", path: "/users/alice", body: update(map[string]any{"max_upload_bytes": -1})})
	if got := limitOf(t, f.must(http.StatusOK, call{method: "GET", path: "/users/alice"}).body); got != 0 {
		t.Errorf("a refused change left alice with a limit of %d", got)
	}

	// An upload over the caller's limit: 413, the limit in the detail,
	// nothing stored, counted.
	f.must(http.StatusOK, call{method: "PUT", path: "/users/bob", body: update(map[string]any{"max_upload_bytes": 10})})
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "media"}})
	over := f.do(call{method: "PUT", path: "/buckets/media/object?key=big", bearer: bob, raw: []byte("eleven byte")})
	if over.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("an upload over bob's limit = %d: %s", over.status, over.body)
	}
	if p := over.problem(t); p["code"] != "EntityTooLarge" || p["detail"] != "the upload limit is 10 bytes" {
		t.Errorf("the refusal is %s", over.body)
	}
	if _, err := f.meta.GetObject(t.Context(), "media", "big"); err == nil {
		t.Error("an upload over the limit was stored")
	}
	f.must(http.StatusOK, call{method: "PUT", path: "/buckets/media/object?key=small", bearer: bob, raw: []byte("ten bytes!")})
	f.seenMu.Lock()
	var counted int
	for _, o := range f.seen {
		if o.OverUploadLimit {
			counted++
		}
	}
	f.seenMu.Unlock()
	if counted != 1 {
		t.Errorf("%d requests were counted as refused for the limit, want 1", counted)
	}

	// The caller's limit, as GET /session says it.
	if got := limitOf(t, f.must(http.StatusOK, call{method: "GET", path: "/session", bearer: bob}).body); got != 10 {
		t.Errorf("GET /session tells bob a limit of %d", got)
	}
	if got := limitOf(t, f.must(http.StatusOK, call{method: "GET", path: "/session"}).body); got != eightMiB {
		t.Errorf("GET /session tells root a limit of %d", got)
	}
}

// TestNoUploadLimitBelowLevel13: while a member of the cluster does not know
// entry schema 13, the default is neither read nor set, and a user is
// neither made nor changed with a limit - each a 503 that saves nothing;
// a user is made without one, and GET /session says the built-in default.
func TestNoUploadLimitBelowLevel13(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.store.IAMLevel = ports.Level12
	f.must(http.StatusServiceUnavailable, call{method: "GET", path: "/settings/uploads"})
	f.must(http.StatusServiceUnavailable, call{method: "PUT", path: "/settings/uploads", body: map[string]any{"default_max_upload_bytes": 8 << 20}})
	f.must(http.StatusServiceUnavailable, call{method: "POST", path: "/users", body: map[string]any{"name": "alice", "roles": []string{iam.RoleReadWrite}, "max_upload_bytes": 32 << 20}})
	f.must(http.StatusNotFound, call{method: "GET", path: "/users/alice"})
	f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{"name": "bob", "groups": []string{}, "roles": []string{iam.RoleReadOnly}}})
	before := f.must(http.StatusOK, call{method: "GET", path: "/users/bob"}).body
	f.must(http.StatusServiceUnavailable, call{method: "PUT", path: "/users/bob", body: map[string]any{"groups": []string{}, "roles": []string{iam.RoleReadWrite}, "disabled": true, "max_upload_bytes": 8 << 20}})
	if after := f.must(http.StatusOK, call{method: "GET", path: "/users/bob"}).body; string(after) != string(before) {
		t.Errorf("bob was changed by a refused request:\n%s\nwas\n%s", after, before)
	}
	if got := limitOf(t, f.must(http.StatusOK, call{method: "GET", path: "/session"}).body); got != object.MaxMultipartSize {
		t.Errorf("GET /session below level 13 tells a limit of %d", got)
	}
}
