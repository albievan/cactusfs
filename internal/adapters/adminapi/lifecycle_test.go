package adminapi_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/api/openapi"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
)

// The lifecycle rules of a bucket through the management API (ADR-0013,
// PLAN AJ.1). The document is the one S3's ?lifecycle reads and writes: the
// handlers translate, BucketService authorizes, validates and audits.

// lifecycleAnswer is what the contract answers of the rules of a bucket.
type lifecycleAnswer struct {
	Rules []map[string]any `json:"rules"`
}

// lifecycleOf reads the rules an answer carries; the list is never null.
func lifecycleOf(t *testing.T, r reply) lifecycleAnswer {
	t.Helper()
	if !bytes.Contains(r.body, []byte(`"rules":[`)) {
		t.Errorf("the rules of an answer are not a list: %s", r.body)
	}
	var answer lifecycleAnswer
	r.decode(t, &answer)
	return answer
}

// TestLifecycleOperationsAreDeclared: each operation is declared with the
// action its use case asks, and each that changes something with
// Idempotency-Key and X-CSRF-Token.
func TestLifecycleOperationsAreDeclared(t *testing.T) {
	t.Parallel()
	var doc struct {
		Paths map[string]map[string]struct {
			OperationID string `json:"operationId"`
			Action      string `json:"x-cactusfs-action"`
			Parameters  []struct {
				Ref string `json:"$ref"`
			} `json:"parameters"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(openapi.AdminJSON(), &doc); err != nil {
		t.Fatal(err)
	}
	operations := doc.Paths["/buckets/{bucket}/lifecycle"]
	for method, want := range map[string]struct{ id, action string }{
		"get":    {"getBucketLifecycle", string(iam.ActionGetLifecycle)},
		"put":    {"putBucketLifecycle", string(iam.ActionPutLifecycle)},
		"delete": {"deleteBucketLifecycle", string(iam.ActionPutLifecycle)},
	} {
		operation, ok := operations[method]
		if !ok {
			t.Errorf("the contract has no %s /buckets/{bucket}/lifecycle", method)
			continue
		}
		if operation.OperationID != want.id || operation.Action != want.action {
			t.Errorf("%s: %s needs %q, want %s needing %q", method, operation.OperationID, operation.Action, want.id, want.action)
		}
		var refs []string
		for _, p := range operation.Parameters {
			refs = append(refs, p.Ref)
		}
		for _, p := range []string{"#/components/parameters/IdempotencyKey", "#/components/parameters/CSRFToken"} {
			if mutating := method != "get"; mutating != slices.Contains(refs, p) {
				t.Errorf("%s: parameters %v, %s declared: %v", method, refs, p, !mutating)
			}
		}
	}
}

// TestBucketLifecycle: GET, PUT and DELETE /buckets/{bucket}/lifecycle - the
// rules S3's GetBucketLifecycleConfiguration and
// PutBucketLifecycleConfiguration read and write.
func TestBucketLifecycle(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "some-bucket"}})
	path := "/buckets/some-bucket/lifecycle"
	start := len(f.trail())

	// None yet: 200, and an empty list.
	if got := lifecycleOf(t, f.must(http.StatusOK, call{method: "GET", path: path})); len(got.Rules) != 0 {
		t.Errorf("the rules of a bucket without = %+v", got)
	}

	// Set, with a key that makes it safe to repeat: answered as kept, in
	// the order given, a field that does nothing left out. The repeat is
	// the answer that was given, and the change is recorded once.
	rules := []any{
		map[string]any{"id": "logs", "enabled": true, "prefix": "logs/", "expiration_days": 30, "noncurrent_days": 7},
		map[string]any{"id": "end-of-year", "enabled": false, "expiration_date": "2027-01-01", "abort_incomplete_days": 2},
		map[string]any{"enabled": true, "expired_object_delete_marker": true},
	}
	want := `{"rules":[` +
		`{"enabled":true,"expiration_days":30,"id":"logs","noncurrent_days":7,"prefix":"logs/"},` +
		`{"abort_incomplete_days":2,"enabled":false,"expiration_date":"2027-01-01","id":"end-of-year"},` +
		`{"enabled":true,"expired_object_delete_marker":true}]}`
	put := call{method: "PUT", path: path, body: map[string]any{"rules": rules}, headers: map[string]string{"Idempotency-Key": "lifecycle-1"}}
	first := f.must(http.StatusOK, put)
	if got := strings.TrimSpace(string(first.body)); got != want {
		t.Errorf("PUT answered %s, want %s", got, want)
	}
	again := f.must(http.StatusOK, put)
	if again.header.Get("Idempotent-Replayed") != "true" || !bytes.Equal(again.body, first.body) || first.header.Get("Idempotent-Replayed") != "" {
		t.Errorf("the repeat of a PUT: replayed %q, body %s", again.header.Get("Idempotent-Replayed"), again.body)
	}
	if n := succeeded(f, start, string(iam.ActionPutLifecycle), "some-bucket"); n != 1 {
		t.Errorf("a PUT sent twice with one key was recorded %d times", n)
	}
	if read := f.must(http.StatusOK, call{method: "GET", path: path}); !bytes.Equal(read.body, first.body) {
		t.Errorf("GET after PUT = %s, want %s", read.body, first.body)
	}

	// What is kept is the document S3's ?lifecycle reads: the domain's
	// rules, the date at midnight UTC.
	stored, err := f.meta.GetBucketConfig(t.Context(), "some-bucket", bucket.ConfigLifecycle)
	if err != nil {
		t.Fatal(err)
	}
	var kept bucket.Lifecycle
	if err := json.Unmarshal(stored, &kept); err != nil {
		t.Fatalf("the stored rules %s: %v", stored, err)
	}
	wantKept := bucket.Lifecycle{Rules: []bucket.LifecycleRule{
		{ID: "logs", Enabled: true, Prefix: "logs/", ExpirationDays: 30, NoncurrentDays: 7},
		{ID: "end-of-year", ExpirationDate: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), AbortIncompleteDays: 2},
		{Enabled: true, ExpiredObjectDeleteMarker: true},
	}}
	if !reflect.DeepEqual(kept, wantKept) {
		t.Errorf("the stored rules = %+v, want %+v", kept, wantKept)
	}

	// And what S3's PutBucketLifecycleConfiguration keeps is what this API
	// answers.
	fromS3, err := json.Marshal(bucket.Lifecycle{Rules: []bucket.LifecycleRule{
		{ID: "from-s3", Enabled: true, ExpirationDate: time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.meta.SetBucketConfig(t.Context(), "some-bucket", bucket.ConfigLifecycle, fromS3); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(f.must(http.StatusOK, call{method: "GET", path: path}).body)); got != `{"rules":[{"enabled":true,"expiration_date":"2030-06-01","id":"from-s3"}]}` {
		t.Errorf("GET of rules set through S3 = %s", got)
	}
	if err := f.meta.SetBucketConfig(t.Context(), "some-bucket", bucket.ConfigLifecycle, stored); err != nil {
		t.Fatal(err)
	}

	// Rules that cannot be kept: 400 InvalidArgument, and the rules the
	// bucket had are kept.
	many := make([]any, 1001)
	for i := range many {
		many[i] = map[string]any{"enabled": true, "expiration_days": 1}
	}
	refused := map[string]any{
		"a date that is not a day":          map[string]any{"rules": []any{map[string]any{"enabled": true, "expiration_date": "2027-02-30"}}},
		"a date with a time":                map[string]any{"rules": []any{map[string]any{"enabled": true, "expiration_date": "2027-01-01T00:00:00Z"}}},
		"1001 rules":                        map[string]any{"rules": many},
		"no rules":                          map[string]any{"rules": []any{}},
		"rules that are null":               map[string]any{"rules": nil},
		"a body without rules":              map[string]any{},
		"a rule that does not say enabled":  map[string]any{"rules": []any{map[string]any{"expiration_days": 1}}},
		"a rule that does nothing":          map[string]any{"rules": []any{map[string]any{"enabled": true}}},
		"days and a date":                   map[string]any{"rules": []any{map[string]any{"enabled": true, "expiration_days": 1, "expiration_date": "2027-01-01"}}},
		"more days than a rule may name":    map[string]any{"rules": []any{map[string]any{"enabled": true, "noncurrent_days": bucket.MaxLifecycleDays + 1}}},
		"a number of days below none":       map[string]any{"rules": []any{map[string]any{"enabled": true, "abort_incomplete_days": -1}}},
		"one ID given twice":                map[string]any{"rules": []any{map[string]any{"id": "a", "enabled": true, "expiration_days": 1}, map[string]any{"id": "a", "enabled": true, "expiration_days": 2}}},
		"an ID that is too long":            map[string]any{"rules": []any{map[string]any{"id": strings.Repeat("i", 256), "enabled": true, "expiration_days": 1}}},
		"a number of days that is a string": map[string]any{"rules": []any{map[string]any{"enabled": true, "expiration_days": "30"}}},
		"no days beside another action":     map[string]any{"rules": []any{map[string]any{"enabled": true, "expiration_days": 0, "noncurrent_days": 5}}},
		"the zero date":                     map[string]any{"rules": []any{map[string]any{"enabled": true, "expiration_date": "0001-01-01"}}},
	}
	for name, body := range refused {
		r := f.do(call{method: "PUT", path: path, bearer: f.root, body: body})
		if r.status != http.StatusBadRequest {
			t.Errorf("%s: PUT = %d %s, want 400", name, r.status, r.body)
			continue
		}
		if p := r.problem(t); p["code"] != "InvalidArgument" {
			t.Errorf("%s: problem = %s", name, r.body)
		}
	}
	if r := f.must(http.StatusOK, call{method: "GET", path: path}); !bytes.Equal(r.body, first.body) {
		t.Errorf("the rules after refused ones = %s, want %s", r.body, first.body)
	}

	// Refused to who may not set rules, and audited; the rules stay.
	reader := f.userKey("reader", iam.RoleReadOnly)
	from := len(f.trail())
	for _, c := range []call{
		{method: "PUT", path: path, body: map[string]any{"rules": rules[:1]}},
		{method: "DELETE", path: path},
	} {
		r := f.do(withBearer(c, reader))
		if r.status != http.StatusForbidden || r.problem(t)["code"] != "AccessDenied" {
			t.Errorf("%s by a reader = %d %s, want 403 AccessDenied", c.method, r.status, r.body)
		}
	}
	if !deniedIn(f, from, "user/reader", string(iam.ActionPutLifecycle), "") {
		t.Errorf("the refusals are not in the audit trail: %+v", f.trail()[from:])
	}
	if r := f.must(http.StatusOK, call{method: "GET", path: path}); !bytes.Equal(r.body, first.body) {
		t.Errorf("the rules after refused changes = %s, want %s", r.body, first.body)
	}

	// Removed, with a key: the repeat is the answer that was given, the
	// change recorded once more.
	del := call{method: "DELETE", path: path, headers: map[string]string{"Idempotency-Key": "lifecycle-2"}}
	f.must(http.StatusNoContent, del)
	if again := f.must(http.StatusNoContent, del); again.header.Get("Idempotent-Replayed") != "true" {
		t.Errorf("the repeat of a DELETE was not replayed")
	}
	if n := succeeded(f, start, string(iam.ActionPutLifecycle), "some-bucket"); n != 2 {
		t.Errorf("a PUT and a DELETE sent twice with one key each were recorded %d times", n)
	}
	if got := lifecycleOf(t, f.must(http.StatusOK, call{method: "GET", path: path})); len(got.Rules) != 0 {
		t.Errorf("the rules after DELETE = %+v", got)
	}
	if stored, err := f.meta.GetBucketConfig(t.Context(), "some-bucket", bucket.ConfigLifecycle); err != nil || stored != nil {
		t.Errorf("the stored rules after DELETE = %s, %v", stored, err)
	}

	// No such bucket: 404 NoSuchBucket, to a caller who may ask.
	for _, c := range []call{
		{method: "GET", path: "/buckets/no-such-bucket/lifecycle"},
		{method: "PUT", path: "/buckets/no-such-bucket/lifecycle", body: map[string]any{"rules": rules[:1]}},
		{method: "DELETE", path: "/buckets/no-such-bucket/lifecycle"},
	} {
		if p := f.must(http.StatusNotFound, c).problem(t); p["code"] != "NoSuchBucket" {
			t.Errorf("%s %s: problem = %v", c.method, c.path, p)
		}
	}
}
