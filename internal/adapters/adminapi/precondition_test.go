package adminapi_test

import (
	"net/http"
	"testing"
)

// TestChangesAtAVersionOverHTTP (PLAN Goal AA): a user and a group carry
// their version; a change with If-Match from a version that is gone is 412
// PreconditionFailed and changes nothing; policies of a user's own go there
// and back.
func TestChangesAtAVersionOverHTTP(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{"name": "carol", "policies": []string{"read-only"}}})
	var user struct {
		Policies []string `json:"policies"`
		Version  string   `json:"version"`
		Disabled bool     `json:"disabled"`
	}
	f.must(http.StatusOK, call{method: "GET", path: "/users/carol"}).decode(t, &user)
	if len(user.Policies) != 1 || user.Policies[0] != "read-only" || user.Version == "" {
		t.Fatalf("the user as read = %+v", user)
	}
	read := user.Version
	// The first change from the version read is made; quoted as an ETag is.
	first := f.must(http.StatusOK, call{
		method: "PUT", path: "/users/carol", headers: map[string]string{"If-Match": `"` + read + `"`},
		body: map[string]any{"groups": []string{}, "roles": []string{}, "disabled": true},
	})
	first.decode(t, &user)
	if !user.Disabled || user.Version == read || len(user.Policies) != 1 {
		t.Errorf("after the first change = %+v", user)
	}
	// The second, from the same version, is refused.
	second := f.must(http.StatusPreconditionFailed, call{
		method: "PUT", path: "/users/carol", headers: map[string]string{"If-Match": read},
		body: map[string]any{"groups": []string{}, "roles": []string{"cluster-admin"}, "disabled": false},
	})
	if code := second.problem(t)["code"]; code != "PreconditionFailed" {
		t.Errorf("the second change = %v", code)
	}
	f.must(http.StatusOK, call{method: "GET", path: "/users/carol"}).decode(t, &user)
	if !user.Disabled {
		t.Error("the refused change was made")
	}

	// "*", a weak tag and a list name no version.
	for _, header := range []string{"*", `W/"` + read + `"`, read + ", " + read} {
		f.must(http.StatusBadRequest, call{
			method: "PUT", path: "/users/carol", headers: map[string]string{"If-Match": header},
			body: map[string]any{"groups": []string{}, "roles": []string{}, "disabled": true},
		})
	}

	f.must(http.StatusCreated, call{method: "POST", path: "/groups", body: map[string]any{"name": "crew", "roles": []string{"read-only"}}})
	var group struct {
		Version string `json:"version"`
	}
	f.must(http.StatusOK, call{method: "GET", path: "/groups/crew"}).decode(t, &group)
	f.must(http.StatusOK, call{method: "PUT", path: "/groups/crew", headers: map[string]string{"If-Match": group.Version}, body: map[string]any{"roles": []string{}}})
	f.must(http.StatusPreconditionFailed, call{
		method: "PUT", path: "/groups/crew", headers: map[string]string{"If-Match": group.Version},
		body: map[string]any{"roles": []string{"cluster-admin"}},
	})
}
