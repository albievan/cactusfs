package adminapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/adapters/adminapi/api"
	"github.com/albievan/cactusfs/internal/adapters/httpsession"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// Nested sub-buckets through the management API (ADR-0039, PLAN AC.6): the
// handlers carry a path in {name} percent-encoded, a parent and its
// continuations in the pages, the deployment's depth, and the sub-bucket a
// cited statement is in. Who may do what, and how deep, is the use cases'.

// nestedPolicy is a policy of the sub-bucket at path of some-bucket that
// lets dora read its keys.
func nestedPolicy(path string) map[string]any {
	return map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{map[string]any{
			"Effect": "Allow", "Principal": map[string]any{"AWS": "arn:aws:iam:::user/dora"},
			"Action": "s3:GetObject", "Resource": "arn:aws:s3:::some-bucket/" + path + "/*",
		}},
	}
}

// subBucketPath is the path of the operations on the sub-bucket at path of
// some-bucket, its slashes percent-encoded as the contract says.
func subBucketPath(path string) string {
	return "/buckets/some-bucket/subbuckets/" + url.PathEscape(path)
}

// TestSubBucketSettingsOverHTTP (ADR-0039): the depth is 15 until it is
// set; a PUT keeps 1 to 15, is safe to repeat with one Idempotency-Key and
// is audited once; out of range or missing is 400; the depth is enforced on
// a create; an auditor may read it and not change it, a read-only user may
// do neither, each refusal audited; a console session needs its CSRF
// token; below metadata level 12 both are 503.
func TestSubBucketSettingsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	path := "/settings/sub-buckets"
	depth := func(r reply) int {
		t.Helper()
		var s api.SubBucketSettings
		r.decode(t, &s)
		return s.MaxDepth
	}
	if got := depth(f.must(http.StatusOK, call{method: "GET", path: path})); got != 15 {
		t.Errorf("the depth before it was set = %d, want 15", got)
	}

	start := len(f.trail())
	put := call{method: "PUT", path: path, body: map[string]any{"max_depth": 2}, headers: map[string]string{"Idempotency-Key": "depth-1"}}
	first := f.must(http.StatusOK, put)
	if got := depth(first); got != 2 {
		t.Errorf("PUT answered %s", first.body)
	}
	if again := f.must(http.StatusOK, put); again.header.Get("Idempotent-Replayed") != "true" || string(again.body) != string(first.body) {
		t.Errorf("the repeat of a PUT: replayed %q, body %s", again.header.Get("Idempotent-Replayed"), again.body)
	}
	changes := 0
	for _, r := range f.trail()[start:] {
		if r.Action == string(iam.ActionPutSubBucketSettings) && r.Outcome == audit.Succeeded {
			changes++
			if r.Details["max_depth"] != "2" {
				t.Errorf("the record of the change = %+v", r)
			}
		}
	}
	if changes != 1 {
		t.Errorf("a PUT sent twice with one key was recorded %d times", changes)
	}
	if got := depth(f.must(http.StatusOK, call{method: "GET", path: path})); got != 2 {
		t.Errorf("the depth after it was set = %d, want 2", got)
	}

	// Enforced on a create: a third level is too deep for a depth of 2.
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "some-bucket"}})
	for _, p := range []string{"a", "a/b"} {
		f.must(http.StatusOK, call{method: "PUT", path: subBucketPath(p), body: map[string]any{}})
	}
	if p := f.must(http.StatusBadRequest, call{method: "PUT", path: subBucketPath("a/b/c"), body: map[string]any{}}).problem(t); p["code"] != "SubBucketTooDeep" {
		t.Errorf("a create too deep: problem = %v", p)
	}

	for name, body := range map[string]map[string]any{
		"below zero": {"max_depth": -1}, "sixteen": {"max_depth": 16}, "none": {}, "a word": {"max_depth": "deep"},
	} {
		if p := f.must(http.StatusBadRequest, call{method: "PUT", path: path, body: body}).problem(t); p["code"] != "InvalidArgument" {
			t.Errorf("%s: problem = %v", name, p)
		}
	}
	if got := depth(f.must(http.StatusOK, call{method: "GET", path: path})); got != 2 {
		t.Errorf("the depth after refused PUTs = %d, want 2", got)
	}

	// Who may: an auditor reads, a read-only user does not.
	auditor := f.userKey("watcher", iam.RoleAuditor)
	reader := f.userKey("reader", iam.RoleReadOnly)
	if r := f.do(call{method: "GET", path: path, bearer: auditor}); r.status != http.StatusOK {
		t.Errorf("GET by an auditor = %d %s", r.status, r.body)
	}
	from := len(f.trail())
	refusedWithoutDetail(t, "PUT by an auditor", f.do(call{method: "PUT", path: path, body: map[string]any{"max_depth": 3}, bearer: auditor}))
	refusedWithoutDetail(t, "GET by a reader", f.do(call{method: "GET", path: path, bearer: reader}))
	if !deniedIn(f, from, "user/watcher", string(iam.ActionPutSubBucketSettings), "") ||
		!deniedIn(f, from, "user/reader", string(iam.ActionGetSubBucketSettings), "") {
		t.Errorf("the refusals are not in the audit trail: %+v", f.trail()[from:])
	}

	// A console session's change needs its CSRF token.
	const password = "correct horse battery"
	f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{
		"name": "admin2", "roles": []string{iam.RoleClusterAdmin}, "password": password,
	}})
	client, csrf, signedIn := signIn(t, f, "admin2", password)
	if signedIn.status != http.StatusOK || csrf == "" {
		t.Fatalf("signing in = %d", signedIn.status)
	}
	session := call{method: "PUT", path: path, body: map[string]any{"max_depth": 15}, client: client, headers: map[string]string{}}
	if r := f.do(session); r.status != http.StatusForbidden || r.problem(t)["code"] != "CSRFTokenInvalid" {
		t.Errorf("PUT without the CSRF token = %d %s", r.status, r.body)
	}
	session.headers[httpsession.CSRFHeader] = csrf
	if got := depth(f.must(http.StatusOK, session)); got != 15 {
		t.Errorf("PUT with the CSRF token answered %d", got)
	}

	// Below metadata level 12 sub-buckets do not nest: 503, nothing set.
	f.meta.Level = ports.Level12 - 1
	for _, c := range []call{{method: "GET", path: path}, {method: "PUT", path: path, body: map[string]any{"max_depth": 4}}} {
		if p := f.must(http.StatusServiceUnavailable, c).problem(t); p["code"] != "ServiceUnavailable" {
			t.Errorf("%s below level 12: problem = %v", c.method, p)
		}
	}
	f.meta.Level = ports.Level12
	if got := depth(f.must(http.StatusOK, call{method: "GET", path: path})); got != 15 {
		t.Errorf("the depth after a refusal below level 12 = %d, want 15", got)
	}
}

// TestNoDepthLimitIsSaved (ADR-0047): a PUT of 0 keeps no limit of depth,
// answered and read back as unlimited with max_depth 15; it is audited as 0;
// a sub-bucket of 20 levels is then made; below metadata level 14 a PUT of 0
// is 503 and changes nothing.
func TestNoDepthLimitIsSaved(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	path := "/settings/sub-buckets"
	settings := func(r reply) api.SubBucketSettings {
		t.Helper()
		var s api.SubBucketSettings
		r.decode(t, &s)
		return s
	}
	unlimited := func(s api.SubBucketSettings) bool { return s.Unlimited != nil && *s.Unlimited }
	if got := settings(f.must(http.StatusOK, call{method: "GET", path: path})); got.MaxDepth != 15 || unlimited(got) {
		t.Errorf("the settings before any were set = %+v", got)
	}

	// Below level 14: 503, nothing set.
	f.meta.Level = ports.Level13
	if p := f.must(http.StatusServiceUnavailable, call{method: "PUT", path: path, body: map[string]any{"max_depth": 0}}).problem(t); p["code"] != "ServiceUnavailable" {
		t.Errorf("0 below level 14: problem = %v", p)
	}
	f.meta.Level = ports.Level14
	if got := settings(f.must(http.StatusOK, call{method: "GET", path: path})); got.MaxDepth != 15 || unlimited(got) {
		t.Errorf("after a refusal below level 14 the settings are %+v", got)
	}

	start := len(f.trail())
	put := f.must(http.StatusOK, call{method: "PUT", path: path, body: map[string]any{"max_depth": 0}})
	if got := settings(put); got.MaxDepth != 15 || !unlimited(got) {
		t.Errorf("PUT of 0 answered %s", put.body)
	}
	if got := settings(f.must(http.StatusOK, call{method: "GET", path: path})); got.MaxDepth != 15 || !unlimited(got) {
		t.Errorf("the settings after 0 = %+v", got)
	}
	recorded := false
	for _, r := range f.trail()[start:] {
		recorded = recorded || r.Action == string(iam.ActionPutSubBucketSettings) && r.Outcome == audit.Succeeded && r.Details["max_depth"] == "0"
	}
	if !recorded {
		t.Errorf("the change to no limit is not in the trail: %+v", f.trail()[start:])
	}
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "some-bucket"}})
	for level := 1; level <= 20; level++ {
		f.must(http.StatusOK, call{method: "PUT", path: subBucketPath(strings.TrimSuffix(strings.Repeat("a/", level), "/")), body: map[string]any{}})
	}
	// A number again is that number, and unlimited is gone.
	if got := settings(f.must(http.StatusOK, call{method: "PUT", path: path, body: map[string]any{"max_depth": 5}})); got.MaxDepth != 5 || unlimited(got) {
		t.Errorf("PUT of 5 after no limit = %+v", got)
	}
}

// TestNestedSubBucketsOverHTTP (ADR-0039): {name} is a path with its
// slashes percent-encoded - a%2Fb%2Fc reaches the sub-bucket a/b/c for a
// get, a put, the validation of its policy and a delete - and is never
// taken for more segments of the URL; a sub-bucket without its parent is
// 404 NoSuchParentSubBucket; one with a child is not deleted.
func TestNestedSubBucketsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "some-bucket"}})
	f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{"name": "dora", "roles": []string{iam.RoleReadOnly}}})
	if got := subBucketPath("a/b/c"); !strings.HasSuffix(got, "/subbuckets/a%2Fb%2Fc") {
		t.Fatalf("the path is %s", got)
	}
	for _, p := range []string{"a", "a/b"} {
		f.must(http.StatusOK, call{method: "PUT", path: subBucketPath(p), body: map[string]any{}})
	}
	put := call{method: "PUT", path: subBucketPath("a/b/c"), body: map[string]any{"policy": nestedPolicy("a/b/c")}, headers: map[string]string{"Idempotency-Key": "nested-1"}}
	made := f.must(http.StatusOK, put)
	if again := f.must(http.StatusOK, put); again.header.Get("Idempotent-Replayed") != "true" {
		t.Errorf("the repeat of a PUT of a path was not replayed")
	}
	for _, r := range []reply{made, f.must(http.StatusOK, call{method: "GET", path: subBucketPath("a/b/c")})} {
		var sub struct {
			Name   string          `json:"name"`
			Path   string          `json:"path"`
			Policy json.RawMessage `json:"policy"`
		}
		r.decode(t, &sub)
		if sub.Name != "c" || sub.Path != "a/b/c" || !strings.Contains(string(sub.Policy), "some-bucket/a/b/c/*") {
			t.Errorf("the sub-bucket a/b/c = %s", r.body)
		}
	}

	// The validation of its policy judges the path: its own keys, not its
	// parent's.
	validate := subBucketPath("a/b/c") + "/policy/validation"
	for document, valid := range map[string]bool{"a/b/c": true, "a/b": false} {
		var answer struct {
			Valid bool `json:"valid"`
		}
		f.must(http.StatusOK, call{method: "POST", path: validate, body: map[string]any{"policy": nestedPolicy(document)}}).decode(t, &answer)
		if answer.Valid != valid {
			t.Errorf("a policy of %s for a/b/c: valid = %v, want %v", document, answer.Valid, valid)
		}
	}
	if p := f.must(http.StatusBadRequest, call{method: "PUT", path: subBucketPath("a/b/c"), body: map[string]any{"policy": nestedPolicy("a/b")}}).problem(t); p["code"] != "InvalidPolicy" {
		t.Errorf("a policy of the parent's keys put on a/b/c: problem = %v", p)
	}

	// Unencoded, the slashes are segments of the URL: no operation has that
	// many, and nothing is reached.
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		if r := f.do(call{method: method, path: "/buckets/some-bucket/subbuckets/a/b/c", body: map[string]any{}, bearer: f.root}); r.status != http.StatusNotFound {
			t.Errorf("%s with the slashes as they are = %d %s", method, r.status, r.body)
		}
	}
	if p := f.must(http.StatusNotFound, call{method: "PUT", path: subBucketPath("x/y"), body: map[string]any{}}).problem(t); p["code"] != "NoSuchParentSubBucket" {
		t.Errorf("a sub-bucket without its parent: problem = %v", p)
	}
	if p := f.must(http.StatusBadRequest, call{method: "PUT", path: subBucketPath("a//b"), body: map[string]any{}}).problem(t); p["code"] != "InvalidArgument" {
		t.Errorf("a path with an empty segment: problem = %v", p)
	}

	// A parent with a child is not deleted; the child first, then the parent.
	if p := f.must(http.StatusConflict, call{method: "DELETE", path: subBucketPath("a/b")}).problem(t); p["code"] != "SubBucketNotEmpty" {
		t.Errorf("deleting a parent with a child: problem = %v", p)
	}
	f.must(http.StatusNoContent, call{method: "DELETE", path: subBucketPath("a/b/c")})
	if p := f.must(http.StatusNotFound, call{method: "GET", path: subBucketPath("a/b/c")}).problem(t); p["code"] != "NoSuchSubBucket" {
		t.Errorf("GET of a deleted a/b/c: problem = %v", p)
	}
	f.must(http.StatusNoContent, call{method: "DELETE", path: subBucketPath("a/b")})
	f.must(http.StatusOK, call{method: "GET", path: subBucketPath("a")})
}

// TestSubBucketPagesByParent (ADR-0039, ADR-0043): with parent, a page holds
// the sub-buckets directly inside it, named by their last segment and with
// their whole path; start_after, prefix and next_start_after are last
// segments; a parent no sub-bucket can have, an empty one, or a start_after
// or prefix with a slash is 400; a parent that is not there is 404
// NoSuchSubBucket; below metadata level 12 a parent is 503.
func TestSubBucketPagesByParent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "some-bucket"}})
	children := []string{"b1", "b2", "c1", "c2", "d"}
	for _, p := range []string{"a", "a-other", "a/b1", "a/b2", "a/c1", "a/c2", "a/d", "a/b1/deep"} {
		f.must(http.StatusOK, call{method: "PUT", path: subBucketPath(p), body: map[string]any{}})
	}
	type page struct {
		Items []struct {
			Name string `json:"name"`
			Path string `json:"path"`
		} `json:"items"`
		Next *string `json:"next_start_after"`
	}
	pages := "/buckets/some-bucket/subbucket-pages"
	read := func(query url.Values) page {
		t.Helper()
		var p page
		f.must(http.StatusOK, call{method: "GET", path: pages + "?" + query.Encode()}).decode(t, &p)
		return p
	}

	var walked []string
	query := url.Values{"parent": {"a"}, "limit": {"2"}}
	for n := 0; ; n++ {
		if n > len(children) {
			t.Fatalf("the pages do not end: %v", walked)
		}
		p := read(query)
		for _, item := range p.Items {
			if item.Path != "a/"+item.Name {
				t.Errorf("an item of a = %+v", item)
			}
			walked = append(walked, item.Name)
		}
		if p.Next == nil {
			break
		}
		if strings.Contains(*p.Next, "/") {
			t.Errorf("next_start_after is a path: %q", *p.Next)
		}
		query.Set("start_after", *p.Next)
	}
	if !slices.Equal(walked, children) {
		t.Errorf("the pages of a walked %v, want %v", walked, children)
	}
	if p := read(url.Values{"parent": {"a"}, "prefix": {"c"}}); len(p.Items) != 2 || p.Items[0].Path != "a/c1" || p.Items[1].Path != "a/c2" || p.Next != nil {
		t.Errorf("the page of a with prefix c = %+v", p)
	}
	if p := read(url.Values{"parent": {"a"}, "start_after": {"c1"}}); len(p.Items) != 2 || p.Items[0].Path != "a/c2" || p.Items[1].Path != "a/d" {
		t.Errorf("the page of a after c1 = %+v", p)
	}
	if p := read(url.Values{"parent": {"a/b1"}}); len(p.Items) != 1 || p.Items[0].Name != "deep" || p.Items[0].Path != "a/b1/deep" {
		t.Errorf("the page of a/b1 = %+v", p)
	}
	if p := read(url.Values{"parent": {"a/b2"}}); len(p.Items) != 0 || p.Next != nil {
		t.Errorf("the page of a/b2 = %+v", p)
	}
	if p := read(url.Values{}); len(p.Items) != 2 || p.Items[0].Path != "a" || p.Items[1].Path != "a-other" {
		t.Errorf("the first level = %+v", p)
	}

	fifteen := strings.TrimSuffix(strings.Repeat("s/", 15), "/")
	tooLong := strings.TrimSuffix(strings.Repeat("s/", 480), "/")
	for name, query := range map[string]url.Values{
		"a parent no sub-bucket can have": {"parent": {"A"}},
		"an empty parent":                 {"parent": {""}},
		"a parent of 959 bytes":           {"parent": {tooLong}},
		"a start_after with a slash":      {"parent": {"a"}, "start_after": {"b1/deep"}},
		"a prefix with a slash":           {"parent": {"a"}, "prefix": {"b1/"}},
		"a slash at the first level":      {"start_after": {"a/b1"}},
	} {
		r := f.do(call{method: "GET", path: pages + "?" + query.Encode(), bearer: f.root})
		if r.status != http.StatusBadRequest || r.problem(t)["code"] != "InvalidArgument" {
			t.Errorf("%s = %d %s, want 400 InvalidArgument", name, r.status, r.body)
		}
	}
	if p := f.must(http.StatusNotFound, call{method: "GET", path: pages + "?parent=x"}).problem(t); p["code"] != "NoSuchSubBucket" {
		t.Errorf("a parent that is not there: problem = %v", p)
	}
	// A parent of 15 levels may hold sub-buckets from metadata level 14
	// (ADR-0047): this one is not there. Below 14 it cannot be one.
	if p := f.must(http.StatusNotFound, call{method: "GET", path: pages + "?" + url.Values{"parent": {fifteen}}.Encode()}).problem(t); p["code"] != "NoSuchSubBucket" {
		t.Errorf("a parent of 15 levels at level 14: problem = %v", p)
	}
	f.meta.Level = ports.Level13
	if p := f.must(http.StatusBadRequest, call{method: "GET", path: pages + "?" + url.Values{"parent": {fifteen}}.Encode()}).problem(t); p["code"] != "InvalidArgument" {
		t.Errorf("a parent of 15 levels below level 14: problem = %v", p)
	}
	f.meta.Level = ports.Level12 - 1
	if p := f.must(http.StatusServiceUnavailable, call{method: "GET", path: pages + "?parent=a"}).problem(t); p["code"] != "ServiceUnavailable" {
		t.Errorf("a parent below level 12: problem = %v", p)
	}
}

// TestExplainCitesTheSubBucketOfAStatement (ADR-0039): a statement in the
// policy of a nested sub-bucket is cited with the path of that sub-bucket,
// to a caller who may read it; a Deny higher up the chain decides.
func TestExplainCitesTheSubBucketOfAStatement(t *testing.T) {
	t.Parallel()
	f, _ := explainFixture(t)
	deny := map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{map[string]any{
			"Sid": "closed", "Effect": "Deny", "Principal": map[string]any{"AWS": "arn:aws:iam:::user/dora"},
			"Action": "s3:GetObject", "Resource": "arn:aws:s3:::some-bucket/reports/*",
		}},
	}
	f.must(http.StatusOK, call{method: "PUT", path: subBucketPath("reports"), body: map[string]any{"policy": deny}})
	f.must(http.StatusOK, call{method: "PUT", path: subBucketPath("reports/q3"), body: map[string]any{}})
	query := url.Values{"user": {"dora"}, "action": {"s3:GetObject"}, "bucket": {"some-bucket"}, "key": {"reports/q3/sales.csv"}}
	r := f.must(http.StatusOK, call{method: "GET", path: explainPath(query)})
	var e api.AccessExplanation
	r.decode(t, &e)
	if e.Allowed == nil || *e.Allowed || e.Statements == nil {
		t.Fatalf("explanation = %s", r.body)
	}
	cited := false
	for _, c := range *e.Statements {
		if c.Source != api.DecisionSourceSubBucketPolicy {
			if c.SubBucket != nil {
				t.Errorf("a citation of %s names a sub-bucket: %+v", c.Source, c)
			}
			continue
		}
		cited = true
		if !c.Readable || c.SubBucket == nil || *c.SubBucket != "reports" || c.Sid == nil || *c.Sid != "closed" {
			t.Errorf("the citation of the sub-bucket's statement = %s", fmt.Sprint(c))
		}
	}
	if !cited || !strings.Contains(string(r.body), `"sub_bucket":"reports"`) {
		t.Errorf("no statement of a sub-bucket is cited: %s", r.body)
	}
}
