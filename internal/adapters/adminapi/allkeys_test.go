package adminapi_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/adminapi/api"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// Every API key, and the last sign-in, through the management API (PLAN
// AP.6, ADR-0047). Who may list every key is the use case's to decide.

// TestListAllAPIKeys: GET /keys lists every key of the deployment with its
// owner, sorted by owner and key, and no secret in any form, to a
// cluster-admin and an auditor; a user allowed one user's keys, or none, is
// refused 403 as problem+json, audited.
func TestListAllAPIKeys(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	admin := f.userKey("admin2", iam.RoleClusterAdmin)
	watcher := f.userKey("watcher", iam.RoleAuditor)
	reader := f.userKey("reader", iam.RoleReadOnly)
	secrets := []string{admin, watcher, reader}
	for _, owner := range []string{"zed", "amy"} {
		secrets = append(secrets, f.userKey(owner, iam.RoleReadOnly))
	}
	stored, err := f.store.ListAPIKeys(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, bearer := range []string{"", admin, watcher} {
		r := f.must(http.StatusOK, call{method: "GET", path: "/keys", bearer: bearer})
		var keys []api.APIKey
		r.decode(t, &keys)
		if len(keys) != len(stored) {
			t.Errorf("GET /keys listed %d keys of %d", len(keys), len(stored))
		}
		if !slices.IsSortedFunc(keys, func(a, b api.APIKey) int {
			if c := strings.Compare(a.Owner, b.Owner); c != 0 {
				return c
			}
			return strings.Compare(a.AccessKeyId, b.AccessKeyId)
		}) {
			t.Error("the keys are not sorted by owner and key")
		}
		body := string(r.body)
		for _, credential := range secrets {
			secret := credential[strings.IndexByte(credential, ':')+1:]
			if strings.Contains(body, secret) {
				t.Fatal("a secret is in the list of keys")
			}
		}
		for _, word := range []string{"secret", "ciphertext", "wrapped", "nonce", "kms"} {
			if strings.Contains(strings.ToLower(body), word) {
				t.Errorf("the list of keys says %q: %s", word, body)
			}
		}
	}
	// One user's keys, or nothing: refused, audited.
	f.must(http.StatusCreated, call{method: "POST", path: "/policies", body: map[string]any{"name": "amy-keys", "document": map[string]any{
		"Version": "2012-10-17", "Statement": []any{map[string]any{"Effect": "Allow", "Action": "admin:ListAPIKeys", "Resource": "arn:cactusfs:admin:::user/amy"}},
	}}})
	f.must(http.StatusCreated, call{method: "POST", path: "/roles", body: map[string]any{"name": "amy-keys", "policies": []string{"amy-keys"}}})
	helpdesk := f.userKey("helpdesk", "amy-keys")
	f.must(http.StatusOK, call{method: "GET", path: "/users/amy/keys", bearer: helpdesk})
	from := len(f.trail())
	for name, bearer := range map[string]string{"helpdesk": helpdesk, "reader": reader} {
		r := f.do(call{method: "GET", path: "/keys", bearer: bearer})
		refusedWithoutDetail(t, "GET /keys by "+name, r)
		if ct := r.header.Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
			t.Errorf("the refusal of %s is %s", name, ct)
		}
		if !deniedIn(f, from, "user/"+name, string(iam.ActionListKeys), "") {
			t.Errorf("the refusal of %s is not in the audit trail", name)
		}
	}
}

// TestUsersCarryTheLastSignIn: a user who signed in has last_sign_in_at on
// GET /users/{name} and in GET /users, in UTC; one who has not has none; a
// change of the user keeps it.
func TestUsersCarryTheLastSignIn(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const password = "correct horse battery"
	for _, name := range []string{"alice", "bob"} {
		f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{"name": name, "roles": []string{iam.RoleReadOnly}, "password": password}})
	}
	if _, _, r := signIn(t, f, "alice", password); r.status != http.StatusOK {
		t.Fatalf("signing in = %d", r.status)
	}
	var alice, bob api.User
	f.must(http.StatusOK, call{method: "GET", path: "/users/alice"}).decode(t, &alice)
	f.must(http.StatusOK, call{method: "GET", path: "/users/bob"}).decode(t, &bob)
	if alice.LastSignInAt == nil || alice.LastSignInAt.IsZero() || alice.LastSignInAt.Location() != time.UTC {
		t.Fatalf("alice after signing in = %+v", alice.LastSignInAt)
	}
	if bob.LastSignInAt != nil {
		t.Errorf("bob never signed in, and last_sign_in_at = %v", bob.LastSignInAt)
	}
	raw := f.must(http.StatusOK, call{method: "GET", path: "/users/bob"})
	if strings.Contains(string(raw.body), "last_sign_in_at") {
		t.Errorf("a user who never signed in carries the field: %s", raw.body)
	}
	var users []api.User
	f.must(http.StatusOK, call{method: "GET", path: "/users"}).decode(t, &users)
	for _, u := range users {
		if u.Name == "alice" && (u.LastSignInAt == nil || !u.LastSignInAt.Equal(*alice.LastSignInAt)) {
			t.Errorf("GET /users says alice signed in at %v", u.LastSignInAt)
		}
	}
	f.must(http.StatusOK, call{method: "PUT", path: "/users/alice", body: map[string]any{"roles": []string{iam.RoleReadWrite}, "groups": []string{}, "disabled": false}})
	var changed api.User
	f.must(http.StatusOK, call{method: "GET", path: "/users/alice"}).decode(t, &changed)
	if changed.LastSignInAt == nil || !changed.LastSignInAt.Equal(*alice.LastSignInAt) {
		t.Errorf("a change of alice moved her sign-in to %v", changed.LastSignInAt)
	}
	// Below metadata level 14 a sign-in records nothing.
	f.store.IAMLevel = ports.Level13
	if _, _, r := signIn(t, f, "bob", password); r.status != http.StatusOK {
		t.Fatalf("signing in below level 14 = %d", r.status)
	}
	f.must(http.StatusOK, call{method: "GET", path: "/users/bob"}).decode(t, &bob)
	if bob.LastSignInAt != nil {
		t.Errorf("below level 14 bob's sign-in was recorded: %v", bob.LastSignInAt)
	}
}
