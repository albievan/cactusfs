package adminapi_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain/iam"
)

// TestAnUploadLimitIsNotSavedYet: the default upload limit and a user's own
// are in the contract (PLAN AM.2, ADR-0046) before their use cases and entry
// schema 13 (AM.3 to AM.6). Until then reading or setting the default, and
// any create or change that names max_upload_bytes - 0 included - answer
// 501 and save nothing: never a user made or changed without the limit it
// names.
func TestAnUploadLimitIsNotSavedYet(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{"name": "bob", "groups": []string{}, "roles": []string{iam.RoleReadOnly}}})
	before := f.must(http.StatusOK, call{method: "GET", path: "/users/bob"}).body

	tests := []struct {
		name string
		call call
	}{
		{"read the default", call{method: "GET", path: "/settings/uploads"}},
		{"set the default", call{method: "PUT", path: "/settings/uploads", body: map[string]any{"default_max_upload_bytes": 8 << 20}}},
		{"create a user with a limit", call{method: "POST", path: "/users", body: map[string]any{"name": "alice", "roles": []string{iam.RoleReadWrite}, "max_upload_bytes": 32 << 20}}},
		{"give a user a limit", call{method: "PUT", path: "/users/bob", body: map[string]any{"groups": []string{}, "roles": []string{iam.RoleReadWrite}, "disabled": true, "max_upload_bytes": 8 << 20}}},
		{"take a user's limit away", call{method: "PUT", path: "/users/bob", body: map[string]any{"groups": []string{}, "roles": []string{iam.RoleReadWrite}, "disabled": true, "max_upload_bytes": 0}}},
	}
	for _, tt := range tests {
		r := f.must(http.StatusNotImplemented, tt.call)
		if !strings.Contains(string(r.body), `"NotImplemented"`) {
			t.Errorf("%s: %s", tt.name, r.body)
		}
	}

	f.must(http.StatusNotFound, call{method: "GET", path: "/users/alice"})
	after := f.must(http.StatusOK, call{method: "GET", path: "/users/bob"}).body
	if string(after) != string(before) {
		t.Errorf("bob was changed by a refused request:\n%s\nwas\n%s", after, before)
	}
	var bob map[string]any
	if err := json.Unmarshal(after, &bob); err != nil {
		t.Fatal(err)
	}
	if _, ok := bob["max_upload_bytes"]; ok {
		t.Errorf("a user without a limit is shown with one: %s", after)
	}
}
