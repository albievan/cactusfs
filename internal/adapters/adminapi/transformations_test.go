package adminapi_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/api/openapi"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// The name transformations of a bucket through the management API
// (ADR-0044, PLAN AJ.10): the handlers translate; TransformService
// authorizes, validates and audits the rules, and ActivityService runs them
// over the objects there are.

// transformsAnswer is what the contract answers of the transformations of a
// bucket.
type transformsAnswer struct {
	Rules []struct {
		ID           string `json:"id"`
		Label        string `json:"label"`
		Enabled      bool   `json:"enabled"`
		Prefix       string `json:"prefix"`
		TargetBucket string `json:"target_bucket"`
		Pattern      struct {
			ItemLength     int    `json:"item_length"`
			ItemClass      string `json:"item_class"`
			SequenceLength int    `json:"sequence_length"`
			Extension      string `json:"extension"`
		} `json:"pattern"`
	} `json:"rules"`
	Owner *struct {
		User        string `json:"user"`
		AccessKeyID string `json:"access_key_id"`
		Via         string `json:"via"`
	} `json:"owner"`
	SetAt *time.Time `json:"set_at"`
}

// albiesRule is Albie's example (ADR-0044): an item of 6 digits, a sequence
// of 1, an extension, copied into target.
func albiesRule(target string) map[string]any {
	return map[string]any{
		"label": "Items by number", "enabled": true, "target_bucket": target,
		"pattern": map[string]any{"item_length": 6, "item_class": "digits", "sequence_length": 1, "extension": "required"},
	}
}

// ruleID matches the ID of a rule as the server gives it.
var ruleID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// TestTransformationOperationsAreDeclared: each operation is declared with
// the action its use case asks first, and each that changes something - and
// the test of a name, a POST - with Idempotency-Key and X-CSRF-Token.
func TestTransformationOperationsAreDeclared(t *testing.T) {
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
	get, put := string(iam.ActionGetBucketTransformation), string(iam.ActionPutBucketTransformation)
	for _, want := range []struct{ path, method, id, action string }{
		{"/buckets/{bucket}/transformations", "get", "getBucketTransformations", get},
		{"/buckets/{bucket}/transformations", "put", "putBucketTransformations", put},
		{"/buckets/{bucket}/transformations", "delete", "deleteBucketTransformations", put},
		{"/buckets/{bucket}/transformations/test", "post", "testBucketTransformations", get},
		{"/buckets/{bucket}/transformations/status", "get", "getBucketTransformationStatus", get},
		{"/buckets/{bucket}/transformations/runs", "post", "startBucketTransformationRun", put},
	} {
		operation, ok := doc.Paths[want.path][want.method]
		if !ok || operation.OperationID != want.id || operation.Action != want.action {
			t.Errorf("%s %s: %s needs %q, want %s needing %q", want.method, want.path, operation.OperationID, operation.Action, want.id, want.action)
			continue
		}
		var refs []string
		for _, p := range operation.Parameters {
			refs = append(refs, p.Ref)
		}
		for _, p := range []string{"#/components/parameters/IdempotencyKey", "#/components/parameters/CSRFToken"} {
			if mutating := want.method != "get"; mutating != slices.Contains(refs, p) {
				t.Errorf("%s %s: parameters %v, %s declared: %v", want.method, want.path, refs, p, !mutating)
			}
		}
	}
}

// TestTransformations: the rules are set, read, kept by their IDs, tried,
// reported on, run and removed through the API.
func TestTransformations(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, name := range []string{"photos", "items"} {
		f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": name}})
	}
	path := "/buckets/photos/transformations"
	start := len(f.trail())

	// None yet: 200, an empty list and no owner.
	none := f.must(http.StatusOK, call{method: "GET", path: path})
	if got := strings.TrimSpace(string(none.body)); got != `{"rules":[]}` {
		t.Errorf("the transformations of a bucket without = %s", got)
	}

	// Set by a console user, with a key that makes it safe to repeat: each
	// rule is given an ID, the user is the owner, and the repeat is the
	// answer that was given.
	admin := consoleOf(t, f, "albie", iam.RoleClusterAdmin)
	second := map[string]any{
		"enabled": false, "prefix": "scans/", "target_bucket": "items",
		"pattern": map[string]any{"item_length": 4, "item_class": "alnum", "sequence_length": 0, "extension": "optional"},
	}
	put := call{
		method: "PUT", path: path, client: admin.client, headers: admin.changing("transform-1"),
		body: map[string]any{"rules": []any{albiesRule("items"), second}},
	}
	first := f.do(put)
	if first.status != http.StatusOK {
		t.Fatalf("PUT = %d %s", first.status, first.body)
	}
	var kept transformsAnswer
	first.decode(t, &kept)
	if len(kept.Rules) != 2 || !ruleID.MatchString(kept.Rules[0].ID) || !ruleID.MatchString(kept.Rules[1].ID) || kept.Rules[0].ID == kept.Rules[1].ID {
		t.Fatalf("the rules as kept = %+v", kept.Rules)
	}
	if r := kept.Rules[0]; r.Label != "Items by number" || !r.Enabled || r.Prefix != "" || r.TargetBucket != "items" ||
		r.Pattern.ItemLength != 6 || r.Pattern.ItemClass != "digits" || r.Pattern.SequenceLength != 1 || r.Pattern.Extension != "required" {
		t.Errorf("the first rule = %+v", r)
	}
	if r := kept.Rules[1]; r.Enabled || r.Prefix != "scans/" || r.Pattern.ItemClass != "alnum" || r.Pattern.Extension != "optional" {
		t.Errorf("the second rule = %+v", r)
	}
	if kept.Owner == nil || kept.Owner.User != "albie" || kept.Owner.Via != "console" || kept.Owner.AccessKeyID != "" ||
		kept.SetAt == nil || !kept.SetAt.Equal(testNow) {
		t.Errorf("owner %+v, set at %v", kept.Owner, kept.SetAt)
	}
	if again := f.do(put); again.status != http.StatusOK || again.header.Get("Idempotent-Replayed") != "true" || !bytes.Equal(again.body, first.body) {
		t.Errorf("the repeat of a PUT: %d, replayed %q", again.status, again.header.Get("Idempotent-Replayed"))
	}
	if n := succeeded(f, start, string(iam.ActionPutBucketTransformation), "photos"); n != 1 {
		t.Errorf("a PUT sent twice with one key was recorded %d times", n)
	}
	if read := f.must(http.StatusOK, call{method: "GET", path: path}); !bytes.Equal(read.body, first.body) {
		t.Errorf("GET after PUT = %s, want %s", read.body, first.body)
	}

	// Set again by root, keeping the IDs: the IDs stay, and root - named
	// by the public ID of its key, never its secret - owns them now.
	edited := albiesRule("items")
	edited["id"] = kept.Rules[0].ID
	edited["prefix"] = "incoming/"
	resetSecond := second
	resetSecond["id"] = kept.Rules[1].ID
	var byRoot transformsAnswer
	r := f.must(http.StatusOK, call{method: "PUT", path: path, body: map[string]any{"rules": []any{edited, resetSecond}}})
	r.decode(t, &byRoot)
	rootID, rootSecret, _ := strings.Cut(f.root, ":")
	if len(byRoot.Rules) != 2 || byRoot.Rules[0].ID != kept.Rules[0].ID || byRoot.Rules[1].ID != kept.Rules[1].ID || byRoot.Rules[0].Prefix != "incoming/" {
		t.Errorf("the IDs were not kept: %+v", byRoot.Rules)
	}
	if byRoot.Owner == nil || byRoot.Owner.Via != "root" || byRoot.Owner.User != "" || byRoot.Owner.AccessKeyID != rootID {
		t.Errorf("owner after root set them = %+v", byRoot.Owner)
	}
	if bytes.Contains(r.body, []byte(rootSecret)) || strings.Contains(fmt.Sprint(f.trail()), rootSecret) {
		t.Fatal("the secret of the root key is in an answer or the audit trail")
	}

	// Rules that cannot be kept: 400 InvalidArgument, and the rules the
	// bucket had are kept.
	many := make([]any, 101)
	for i := range many {
		many[i] = albiesRule("items")
	}
	unknown := albiesRule("items")
	unknown["id"] = strings.Repeat("ab", 16)
	badPattern := albiesRule("items")
	badPattern["pattern"] = map[string]any{"item_length": 0, "item_class": "digits", "sequence_length": 1, "extension": "required"}
	badClass := albiesRule("items")
	badClass["pattern"] = map[string]any{"item_length": 6, "item_class": "letters", "sequence_length": 1, "extension": "required"}
	noTarget := albiesRule("no-such-bucket")
	noPattern := albiesRule("items")
	delete(noPattern, "pattern")
	for name, body := range map[string]any{
		"an ID the bucket does not have": map[string]any{"rules": []any{unknown}},
		"a target that is not there":     map[string]any{"rules": []any{noTarget}},
		"an item of no characters":       map[string]any{"rules": []any{badPattern}},
		"a class of item there is not":   map[string]any{"rules": []any{badClass}},
		"101 rules":                      map[string]any{"rules": many},
		"no rules":                       map[string]any{"rules": []any{}},
		"a rule without a pattern":       map[string]any{"rules": []any{noPattern}},
		"a body without rules":           map[string]any{},
	} {
		r := f.do(call{method: "PUT", path: path, bearer: f.root, body: body})
		if r.status != http.StatusBadRequest || r.problem(t)["code"] != "InvalidArgument" {
			t.Errorf("%s: PUT = %d %s, want 400 InvalidArgument", name, r.status, r.body)
		}
	}
	current := f.must(http.StatusOK, call{method: "GET", path: path})
	var still transformsAnswer
	current.decode(t, &still)
	if len(still.Rules) != 2 || still.Rules[0].Prefix != "incoming/" {
		t.Errorf("the rules after refused ones = %s", current.body)
	}

	// A name tried: Albie's example matches the first rule - the second is
	// not enabled and says nothing - a name under no prefix, and one that
	// does not fit, do not. Its key is accepted and does nothing: each is
	// answered anew.
	tried := []struct {
		name string
		want string
	}{
		{"incoming/0231231.jpg", `{"results":[{"extension":"jpg","item":"023123","label":"Items by number","matched":true,"rule_id":"` +
			kept.Rules[0].ID + `","sequence":"1","target_bucket":"items","target_key":"023123/00000000-0000-8000-8000-000000000000.jpg"}]}`},
		{"0231231.jpg", `{"results":[{"label":"Items by number","matched":false,"reason":"prefix","rule_id":"` + kept.Rules[0].ID + `","target_bucket":"items"}]}`},
		{"incoming/023123.jpg", `{"results":[{"label":"Items by number","matched":false,"reason":"pattern","rule_id":"` + kept.Rules[0].ID + `","target_bucket":"items"}]}`},
	}
	for _, try := range tried {
		c := call{method: "POST", path: path + "/test", body: map[string]any{"name": try.name}, headers: map[string]string{"Idempotency-Key": "try-1"}}
		for range 2 {
			r := f.must(http.StatusOK, c)
			if got := strings.TrimSpace(string(r.body)); got != try.want || r.header.Get("Idempotent-Replayed") != "" {
				t.Errorf("trying %s = %s (replayed %q), want %s", try.name, got, r.header.Get("Idempotent-Replayed"), try.want)
			}
		}
	}
	if r := f.do(call{method: "POST", path: path + "/test", bearer: f.root, body: map[string]any{"name": ""}}); r.status != http.StatusBadRequest {
		t.Errorf("trying no name = %d %s", r.status, r.body)
	}

	// How they stand, as the leader says: the reasons in their order.
	at := testNow.Add(-time.Minute)
	f.transformLeader.set(ports.TransformStatus{
		State: ports.DeliveryRetrying, Pending: 5, OldestPendingAt: at, LastSuccessAt: testNow, Copied: 3, Already: 3, Failed: 1, Lost: 2,
		LastErrorClass: "unavailable", Skipped: map[string]uint64{"sse_c": 1, "gave_up": 2, "access_denied": 4},
	}, nil)
	status := f.must(http.StatusOK, call{method: "GET", path: path + "/status"})
	wantStatus := `{"already":3,"copied":3,"failed":1,"last_error_class":"unavailable","last_success_at":"` + testNow.Format(time.RFC3339) +
		`","lost":2,"oldest_pending_at":"` + at.Format(time.RFC3339) + `","pending":5,"skipped":[{"count":4,"reason":"access_denied"},` +
		`{"count":2,"reason":"gave_up"},{"count":1,"reason":"sse_c"}],"state":"retrying"}`
	if got := strings.TrimSpace(string(status.body)); got != wantStatus {
		t.Errorf("status = %s\nwant %s", got, wantStatus)
	}
	// A leader of a release that cannot say; none to ask.
	f.transformLeader.set(ports.TransformStatus{}, fmt.Errorf("%w: old", domain.ErrNotSupported))
	if got := strings.TrimSpace(string(f.must(http.StatusOK, call{method: "GET", path: path + "/status"}).body)); got !=
		`{"already":0,"copied":0,"failed":0,"lost":0,"pending":0,"skipped":[],"state":"unsupported"}` {
		t.Errorf("status of an old leader = %s", got)
	}
	f.transformLeader.set(ports.TransformStatus{}, fmt.Errorf("%w: no leader", domain.ErrUnavailable))
	if p := f.must(http.StatusServiceUnavailable, call{method: "GET", path: path + "/status"}).problem(t); p["code"] != "ServiceUnavailable" {
		t.Errorf("status without a leader: %v", p)
	}
	if p := f.must(http.StatusNotFound, call{method: "GET", path: "/buckets/items/transformations/status"}).problem(t); p["code"] != "NoSuchEntity" {
		t.Errorf("status of a bucket without transformations: %v", p)
	}

	// Run now: the objects there are, under the rules' prefix, are copied
	// into sub-buckets of the target; a second run finds them copied.
	for _, key := range []string{"incoming/0231231.jpg", "incoming/0231232.jpg", "incoming/7777771.png", "incoming/notes.txt", "0231231.jpg"} {
		f.must(http.StatusOK, call{method: "PUT", path: "/buckets/photos/object?key=" + key, raw: []byte("bytes of " + key)})
	}
	run := func(want int64, wantAlready int64) {
		t.Helper()
		var started struct {
			ID      string `json:"id"`
			Kind    string `json:"kind"`
			Bucket  string `json:"bucket"`
			State   string `json:"state"`
			Copied  *int64 `json:"copied"`
			Already *int64 `json:"already"`
		}
		r := f.must(http.StatusAccepted, call{method: "POST", path: path + "/runs", body: map[string]any{}})
		r.decode(t, &started)
		if r.header.Get("Location") != "/api/v1/activities/"+started.ID || started.Kind != "transform-run" || started.Bucket != "photos" ||
			started.Copied == nil || started.Already == nil {
			t.Fatalf("started = %+v, Location %q", started, r.header.Get("Location"))
		}
		ended := started
		deadline := time.Now().Add(20 * time.Second)
		for ended.State != "done" {
			if time.Now().After(deadline) {
				t.Fatalf("the run is still %+v", ended)
			}
			time.Sleep(5 * time.Millisecond)
			f.must(http.StatusOK, call{method: "GET", path: "/activities/" + started.ID}).decode(t, &ended)
		}
		if *ended.Copied != want || *ended.Already != wantAlready {
			t.Errorf("the run copied %d and found %d copied, want %d and %d", *ended.Copied, *ended.Already, want, wantAlready)
		}
	}
	run(3, 0)
	run(0, 3)
	var copies struct {
		Objects []struct {
			Key string `json:"key"`
		} `json:"objects"`
	}
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/items/objects"}).decode(t, &copies)
	copyKey := regexp.MustCompile(`^(023123|777777)/[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\.(jpg|png)$`)
	if len(copies.Objects) != 3 {
		t.Errorf("the target holds %+v", copies.Objects)
	}
	for _, o := range copies.Objects {
		if !copyKey.MatchString(o.Key) {
			t.Errorf("a copy named %q", o.Key)
		}
	}
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/items/subbuckets/023123"})
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/items/subbuckets/777777"})

	// A run of a rule the bucket does not have, or one not enabled: 400.
	for name, body := range map[string]any{
		"a rule the bucket does not have": map[string]any{"rule_id": strings.Repeat("cd", 16)},
		"a rule that is not enabled":      map[string]any{"rule_id": kept.Rules[1].ID},
	} {
		r := f.do(call{method: "POST", path: path + "/runs", bearer: f.root, body: body})
		if r.status != http.StatusBadRequest || r.problem(t)["code"] != "InvalidArgument" {
			t.Errorf("%s: run = %d %s, want 400 InvalidArgument", name, r.status, r.body)
		}
	}

	// Removed: none after, and a repeat of the removal is no error.
	f.must(http.StatusNoContent, call{method: "DELETE", path: path, headers: map[string]string{"Idempotency-Key": "transform-delete"}})
	if got := strings.TrimSpace(string(f.must(http.StatusOK, call{method: "GET", path: path}).body)); got != `{"rules":[]}` {
		t.Errorf("after DELETE = %s", got)
	}
	f.must(http.StatusNoContent, call{method: "DELETE", path: path})
	if r := f.do(call{method: "POST", path: path + "/runs", bearer: f.root, body: map[string]any{}}); r.status != http.StatusBadRequest {
		t.Errorf("a run of a bucket without rules = %d %s, want 400", r.status, r.body)
	}

	// No such bucket: 404 NoSuchBucket, to a caller who may ask.
	for _, c := range []call{
		{method: "GET", path: "/buckets/no-such-bucket/transformations"},
		{method: "PUT", path: "/buckets/no-such-bucket/transformations", body: map[string]any{"rules": []any{albiesRule("items")}}},
		{method: "POST", path: "/buckets/no-such-bucket/transformations/test", body: map[string]any{"name": "0231231.jpg"}},
		{method: "GET", path: "/buckets/no-such-bucket/transformations/status"},
	} {
		if p := f.must(http.StatusNotFound, c).problem(t); p["code"] != "NoSuchBucket" {
			t.Errorf("%s %s: problem = %v", c.method, c.path, p)
		}
	}
}

// TestTransformationsAreAuthorized: without a credential every operation is
// 401, and the failure audited; a caller who holds neither action is
// refused every one with 403, each refusal audited, and nothing changes.
func TestTransformationsAreAuthorized(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, name := range []string{"photos", "items"} {
		f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": name}})
	}
	path := "/buckets/photos/transformations"
	set := f.must(http.StatusOK, call{method: "PUT", path: path, body: map[string]any{"rules": []any{albiesRule("items")}}})
	calls := []call{
		{method: "GET", path: path},
		{method: "PUT", path: path, body: map[string]any{"rules": []any{albiesRule("items")}}},
		{method: "DELETE", path: path},
		{method: "POST", path: path + "/test", body: map[string]any{"name": "0231231.jpg"}},
		{method: "GET", path: path + "/status"},
		{method: "POST", path: path + "/runs", body: map[string]any{}},
	}
	from := len(f.trail())
	for _, c := range calls {
		for name, bearer := range map[string]string{"no credential": "", "a credential that is none": "AKIDNOBODY:not-a-secret"} {
			asked := withBearer(c, bearer)
			if r := f.do(asked); r.status != http.StatusUnauthorized || r.problem(t)["code"] != "Unauthenticated" {
				t.Errorf("%s %s with %s = %d: %s", c.method, c.path, name, r.status, r.body)
			}
		}
	}
	failures := 0
	for _, r := range f.trail()[from:] {
		if r.Action == "auth:Authenticate" && r.Outcome == "failed" {
			failures++
		}
	}
	if failures == 0 {
		t.Error("the failed authentications left nothing in the audit trail")
	}

	// read-write may read and write objects, but holds neither action of
	// transformations; an auditor neither.
	for _, user := range []struct{ name, role string }{{"writer", iam.RoleReadWrite}, {"watcher", iam.RoleAuditor}} {
		bearer := f.userKey(user.name, user.role)
		from := len(f.trail())
		for _, c := range calls {
			refusedWithoutDetail(t, fmt.Sprintf("%s %s by %s", c.method, c.path, user.role), f.do(withBearer(c, bearer)))
		}
		for _, action := range []iam.Action{iam.ActionGetBucketTransformation, iam.ActionPutBucketTransformation} {
			if !deniedIn(f, from, "user/"+user.name, string(action), "") {
				t.Errorf("no refusal of %s to %s in the audit trail", action, user.name)
			}
		}
	}

	// A bucket's administrator may set them, and owns them from then on,
	// named by the public ID of their key and never by its secret.
	owner := f.userKey("owner", iam.RoleBucketAdmin)
	r := f.do(call{method: "PUT", path: path, bearer: owner, body: map[string]any{"rules": []any{albiesRule("items")}}})
	if r.status != http.StatusOK {
		t.Fatalf("PUT by a bucket administrator = %d %s", r.status, r.body)
	}
	var byOwner transformsAnswer
	r.decode(t, &byOwner)
	if byOwner.Owner == nil || byOwner.Owner.User != "owner" || byOwner.Owner.Via != "api-key" || !strings.HasPrefix(owner, byOwner.Owner.AccessKeyID+":") {
		t.Errorf("owner = %+v", byOwner.Owner)
	}
	if bytes.Contains(r.body, []byte(strings.SplitN(owner, ":", 2)[1])) {
		t.Fatal("the secret of the owner's key is in the answer")
	}
	if bytes.Equal(r.body, set.body) {
		t.Error("the rules were not set again by the bucket administrator")
	}
}

// TestSubBucketPages (ADR-0043): the sub-buckets of a bucket in pages, in
// name order, with what to give for the next page only while one follows,
// filtered by a prefix; a limit outside 1 to 1000 is 400; a caller who may
// not list the bucket is refused and the refusal audited.
func TestSubBucketPages(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "items"}})
	names := []string{"023123", "023124", "777777", "abc", "abd"}
	for _, name := range names {
		f.must(http.StatusOK, call{method: "PUT", path: "/buckets/items/subbuckets/" + name, body: map[string]any{}})
	}
	type page struct {
		Items []struct {
			Name      string    `json:"name"`
			CreatedAt time.Time `json:"created_at"`
		} `json:"items"`
		Next *string `json:"next_start_after"`
	}
	read := func(query string) page {
		t.Helper()
		var p page
		f.must(http.StatusOK, call{method: "GET", path: "/buckets/items/subbucket-pages" + query}).decode(t, &p)
		return p
	}
	var walked []string
	query := "?limit=2"
	for pages := 0; ; pages++ {
		if pages > len(names) {
			t.Fatalf("the pages do not end: %v", walked)
		}
		p := read(query)
		for _, item := range p.Items {
			walked = append(walked, item.Name)
		}
		if p.Next == nil {
			break
		}
		query = "?limit=2&start_after=" + *p.Next
	}
	if !slices.Equal(walked, names) {
		t.Errorf("the pages walked %v, want %v", walked, names)
	}
	all := read("")
	if len(all.Items) != len(names) || all.Next != nil {
		t.Errorf("one page of everything = %+v", all)
	}
	filtered := read("?prefix=0231")
	if len(filtered.Items) != 2 || filtered.Items[0].Name != "023123" || filtered.Items[1].Name != "023124" || filtered.Next != nil {
		t.Errorf("the page of prefix 0231 = %+v", filtered)
	}
	for _, limit := range []string{"0", "1001", "-1", "many"} {
		r := f.do(call{method: "GET", path: "/buckets/items/subbucket-pages?limit=" + limit, bearer: f.root})
		if r.status != http.StatusBadRequest || r.problem(t)["code"] != "InvalidArgument" {
			t.Errorf("limit %s = %d %s, want 400 InvalidArgument", limit, r.status, r.body)
		}
	}
	if p := f.must(http.StatusNotFound, call{method: "GET", path: "/buckets/no-such-bucket/subbucket-pages"}).problem(t); p["code"] != "NoSuchBucket" {
		t.Errorf("pages of no such bucket: %v", p)
	}
	watcher := f.userKey("watcher", iam.RoleAuditor)
	from := len(f.trail())
	refusedWithoutDetail(t, "pages for an auditor", f.do(call{method: "GET", path: "/buckets/items/subbucket-pages", bearer: watcher}))
	if !deniedIn(f, from, "user/watcher", string(iam.ActionListSubBuckets), "") {
		t.Errorf("the refusal is not in the audit trail: %+v", f.trail()[from:])
	}
}

// TestAChangeMadeWithRulesNotStoppedIsMade (ADR-0044): when the sessions of
// a user are ended - a new password, a revocation, a password reset - and
// the name transformations they set cannot be turned off now, the change
// was made all the same and is not told as failed: a change of the user or
// a reset is 503 OwnedNotStopped, which says so; a revocation is answered
// as made, with transformations_not_stopped. Once they can be, the rules of
// a console user are turned off.
func TestAChangeMadeWithRulesNotStoppedIsMade(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, name := range []string{"photos", "items"} {
		f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": name}})
	}
	carol := consoleOf(t, f, "carol", iam.RoleClusterAdmin)
	f.must(http.StatusOK, call{
		method: "PUT", path: "/buckets/photos/transformations", client: carol.client, headers: carol.changing(""),
		body: map[string]any{"rules": []any{albiesRule("items")}},
	})
	cause := fmt.Errorf("%w: the metadata cannot be changed now", domain.ErrUnavailable)
	f.stopFails.Store(&cause)

	// A new password: the change is made - the new password signs in - and
	// the answer says the rules are not stopped.
	update := f.do(call{method: "PUT", path: "/users/carol", bearer: f.root, body: map[string]any{
		"groups": []string{}, "roles": []string{iam.RoleClusterAdmin}, "disabled": false, "password": "a second password here",
	}})
	if p := update.problem(t); update.status != http.StatusServiceUnavailable || p["code"] != "OwnedNotStopped" ||
		!strings.Contains(fmt.Sprint(p["detail"]), "change was made") || !strings.Contains(fmt.Sprint(p["detail"]), "disable the user") {
		t.Errorf("a change of the user whose rules were not stopped = %d %s", update.status, update.body)
	}
	if _, _, r := signIn(t, f, "carol", "a second password here"); r.status != http.StatusOK {
		t.Errorf("the new password does not sign in: %d", r.status)
	}

	// A revocation: answered as made, saying the rules are not stopped.
	var revoked map[string]any
	f.must(http.StatusOK, call{method: "POST", path: "/users/carol/revoke", headers: map[string]string{"Content-Type": "application/json"}}).decode(t, &revoked)
	if revoked["sessions_ended"] != true || revoked["transformations_not_stopped"] != true {
		t.Errorf("a revocation whose rules were not stopped = %v", revoked)
	}

	// The keys cannot be listed as well: that is a failure, and is not
	// answered as a change that was made.
	listing := fmt.Errorf("%w: the keys cannot be read now", domain.ErrUnavailable)
	f.keyListing.fail.Store(&listing)
	both := f.do(call{method: "POST", path: "/users/carol/revoke", bearer: f.root, headers: map[string]string{"Content-Type": "application/json"}})
	if p := both.problem(t); both.status != http.StatusServiceUnavailable || p["code"] != "ServiceUnavailable" {
		t.Errorf("a revocation whose keys could not be listed and whose rules were not stopped = %d %s", both.status, both.body)
	}
	f.keyListing.fail.Store(nil)

	// Once they can be stopped, asking again stops them, and says nothing
	// of them.
	f.stopFails.Store(nil)
	var again map[string]any
	f.must(http.StatusOK, call{method: "POST", path: "/users/carol/revoke", headers: map[string]string{"Content-Type": "application/json"}}).decode(t, &again)
	if _, said := again["transformations_not_stopped"]; said || again["sessions_ended"] != true {
		t.Errorf("a revocation whose rules were stopped = %v", again)
	}
	var after transformsAnswer
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/photos/transformations"}).decode(t, &after)
	if len(after.Rules) != 1 || after.Rules[0].Enabled {
		t.Errorf("the rules of a user whose sessions were ended = %+v", after.Rules)
	}
}

// TestAResetStopsTheRulesOfItsUser (ADR-0044): a password reset with a link
// ends the user's sessions, and so turns off the name transformations the
// user set through the console.
func TestAResetStopsTheRulesOfItsUser(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, name := range []string{"photos", "items"} {
		f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": name}})
	}
	f.must(http.StatusOK, call{method: "PUT", path: "/mail/settings", body: map[string]any{
		"host": "smtp.example.com", "port": 587, "tls": "starttls", "username": "relay", "password": "relay-secret-1",
		"from": "cactusfs@example.com", "console_url": "https://console.example.com",
	}})
	f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{
		"name": "carol", "password": "the first password", "email": "carol@example.com",
	}})
	created, err := f.store.GetUser(t.Context(), "carol")
	if err != nil {
		t.Fatal(err)
	}
	// Rules carol set through the console, before the reset.
	rules := bucket.Transformations{
		Version: bucket.TransformationsVersion, SetAt: testNow.Add(-time.Hour),
		Owner: activity.Initiator{User: "carol", UserCreatedAt: created.CreatedAt, Via: activity.ViaConsole},
		Rules: []bucket.TransformRule{{
			ID: strings.Repeat("ab", 16), Enabled: true, TargetBucket: "items",
			Pattern: bucket.NamePattern{ItemLength: 6, ItemClass: bucket.ItemDigits, SequenceLength: 1, Extension: bucket.ExtensionRequired},
		}},
	}
	document, err := rules.Document()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.meta.SetBucketConfig(t.Context(), "photos", bucket.ConfigTransformations, document); err != nil {
		t.Fatal(err)
	}
	f.must(http.StatusAccepted, call{method: "POST", path: "/password-reset", body: map[string]any{"login": "carol"}})
	f.resets.Drain(t.Context())
	sent := f.mailer.Sent()
	if len(sent) != 1 {
		t.Fatalf("sent %+v", sent)
	}
	token := regexp.MustCompile(`token=([0-9a-f]{64})`).FindStringSubmatch(string(sent[0].Data))
	if token == nil {
		t.Fatalf("no link in %s", sent[0].Data)
	}
	f.must(http.StatusNoContent, call{method: "POST", path: "/password-reset/confirm", body: map[string]any{"token": token[1], "password": "a brand new password"}})
	var after transformsAnswer
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/photos/transformations"}).decode(t, &after)
	if len(after.Rules) != 1 || after.Rules[0].Enabled {
		t.Errorf("the rules of carol after a reset = %+v", after.Rules)
	}
}

// TestARuleIntoASubBucket (PLAN AK.5, ADR-0045): a rule's target_sub_bucket
// is a path that round-trips through PUT and GET, and the test of a name
// shows it and a target key under it. A target sub-bucket the target bucket
// does not have is 400 InvalidArgument, one whose items would be deeper
// than the setting is 400 SubBucketTooDeep, a target_sub_bucket of "" is
// 400, and below metadata level 12 a rule into a sub-bucket is 503; none of
// them saves anything, and a rule without one is still saved as version 1.
func TestARuleIntoASubBucket(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, name := range []string{"photos", "items"} {
		f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": name}})
	}
	for _, path := range []string{"catalogue", "catalogue%2F2026"} {
		f.must(http.StatusOK, call{method: "PUT", path: "/buckets/items/subbuckets/" + path, body: map[string]any{}})
	}
	path := "/buckets/photos/transformations"
	into := func(target string) map[string]any {
		rule := albiesRule("items")
		rule["target_sub_bucket"] = target
		return rule
	}
	none := func(what string) {
		t.Helper()
		if got := strings.TrimSpace(string(f.must(http.StatusOK, call{method: "GET", path: path}).body)); got != `{"rules":[]}` {
			t.Errorf("after %s the bucket has %s", what, got)
		}
	}

	// Refused, and nothing saved.
	for name, tt := range map[string]struct {
		target, code string
		depth        int
	}{
		"no such target sub-bucket": {target: "catalogue/2027", code: "InvalidArgument"},
		"an empty path":             {target: "", code: "InvalidArgument"},
		"not a path":                {target: "Catalogue", code: "InvalidArgument"},
		"its items too deep":        {target: "catalogue/2026", code: "SubBucketTooDeep", depth: 2},
	} {
		depth := 15
		if tt.depth != 0 {
			depth = tt.depth
		}
		f.must(http.StatusOK, call{method: "PUT", path: "/settings/sub-buckets", body: map[string]any{"max_depth": depth}})
		r := f.must(http.StatusBadRequest, call{method: "PUT", path: path, body: map[string]any{"rules": []any{albiesRule("items"), into(tt.target)}}})
		if p := r.problem(t); p["code"] != tt.code {
			t.Errorf("%s: problem = %s, want %s", name, r.body, tt.code)
		}
		none(name)
	}
	f.must(http.StatusOK, call{method: "PUT", path: "/settings/sub-buckets", body: map[string]any{"max_depth": 15}})

	// Saved and read back with its path.
	set := f.must(http.StatusOK, call{method: "PUT", path: path, body: map[string]any{"rules": []any{albiesRule("items"), into("catalogue/2026")}}})
	type targets struct {
		Rules []struct {
			TargetBucket    string  `json:"target_bucket"`
			TargetSubBucket *string `json:"target_sub_bucket"`
		} `json:"rules"`
	}
	for _, r := range []reply{set, f.must(http.StatusOK, call{method: "GET", path: path})} {
		var got targets
		r.decode(t, &got)
		if len(got.Rules) != 2 || got.Rules[0].TargetSubBucket != nil || got.Rules[1].TargetSubBucket == nil ||
			*got.Rules[1].TargetSubBucket != "catalogue/2026" || got.Rules[1].TargetBucket != "items" {
			t.Errorf("the rules = %s", r.body)
		}
	}
	document, err := f.meta.GetBucketConfig(t.Context(), "photos", bucket.ConfigTransformations)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := bucket.TransformationsDocumentVersion(document); err != nil || v != bucket.TransformationsVersion2 {
		t.Errorf("the stored document is of version %d, %v; want %d", v, err, bucket.TransformationsVersion2)
	}

	// The test of a name shows the path and a key under it.
	var tried struct {
		Results []struct {
			TargetSubBucket *string `json:"target_sub_bucket"`
			TargetKey       *string `json:"target_key"`
		} `json:"results"`
	}
	r := f.must(http.StatusOK, call{method: "POST", path: path + "/test", body: map[string]any{"name": "0231231.jpg"}})
	r.decode(t, &tried)
	if len(tried.Results) != 2 || tried.Results[0].TargetSubBucket != nil || tried.Results[1].TargetSubBucket == nil ||
		*tried.Results[1].TargetSubBucket != "catalogue/2026" || tried.Results[1].TargetKey == nil ||
		!strings.HasPrefix(*tried.Results[1].TargetKey, "catalogue/2026/023123/") {
		t.Errorf("the test of a name = %s", r.body)
	}

	// Without one, the rules go back to version 1.
	f.must(http.StatusOK, call{method: "PUT", path: path, body: map[string]any{"rules": []any{albiesRule("items")}}})
	if document, err = f.meta.GetBucketConfig(t.Context(), "photos", bucket.ConfigTransformations); err != nil {
		t.Fatal(err)
	}
	if v, err := bucket.TransformationsDocumentVersion(document); err != nil || v != bucket.TransformationsVersion {
		t.Errorf("the stored document is of version %d, %v; want %d", v, err, bucket.TransformationsVersion)
	}
	if bytes.Contains(document, []byte("target_sub_bucket")) {
		t.Errorf("a document of version 1 = %s", document)
	}

	// Below metadata level 12, 503 and nothing changed.
	f.must(http.StatusNoContent, call{method: "DELETE", path: path})
	f.meta.Level = ports.Level12 - 1
	r = f.must(http.StatusServiceUnavailable, call{method: "PUT", path: path, body: map[string]any{"rules": []any{into("catalogue/2026")}}})
	if p := r.problem(t); p["code"] != "ServiceUnavailable" {
		t.Errorf("below level 12: problem = %s", r.body)
	}
	none("a rule into a sub-bucket below level 12")
	f.must(http.StatusOK, call{method: "PUT", path: path, body: map[string]any{"rules": []any{albiesRule("items")}}})
}
