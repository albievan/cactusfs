package adminapi_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/adapters/httpsession"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
)

// keyOfNobody makes a user with no role and a key of theirs, and returns
// the key as a bearer credential.
func keyOfNobody(t *testing.T, f *fixture, name string) string {
	t.Helper()
	f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{"name": name, "roles": []string{}}})
	var created struct {
		Key struct {
			AccessKeyID string `json:"access_key_id"`
		} `json:"key"`
		SecretKey string `json:"secret_key"`
	}
	f.must(http.StatusCreated, call{method: "POST", path: "/users/" + name + "/keys", body: map[string]any{}}).decode(t, &created)
	return created.Key.AccessKeyID + ":" + created.SecretKey
}

// countedBucket makes the bucket "counted": three objects, and the
// sub-buckets docs - whose policy lets subby list it - and media.
func countedBucket(t *testing.T, f *fixture) {
	t.Helper()
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "counted"}})
	for _, key := range []string{"a.txt", "docs/1.txt", "docs/2.txt"} {
		f.must(http.StatusOK, call{method: "PUT", path: "/buckets/counted/object?key=" + url.QueryEscape(key), raw: []byte("hello")})
	}
	subby := map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{
		"Effect": "Allow", "Principal": map[string]any{"AWS": "arn:aws:iam:::user/subby"},
		"Action": "s3:ListBucket", "Resource": "arn:aws:s3:::counted",
	}}}
	f.must(http.StatusOK, call{method: "PUT", path: "/buckets/counted/subbuckets/docs", body: map[string]any{"policy": subby}})
	f.must(http.StatusOK, call{method: "PUT", path: "/buckets/counted/subbuckets/media", body: map[string]any{}})
}

// TestCountUnderPrefixes: the counts endpoint (PLAN BC.2) - one count for
// each prefix, in the order asked; refused prefixes said, and nothing
// counted of them; and the problems the contract names.
func TestCountUnderPrefixes(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	countedBucket(t, f)
	subby := keyOfNobody(t, f, "subby")
	stranger := keyOfNobody(t, f, "stranger")
	reader := f.userKey("reader", iam.RoleReadOnly)
	start := len(f.trail())
	counts := func(bucketName string, body any, bearer string) call {
		return call{method: "POST", path: "/buckets/" + bucketName + "/counts", body: body, bearer: bearer}
	}

	r := f.must(http.StatusOK, counts("counted", map[string]any{"prefixes": []string{"", "docs/", "none/", "docs/"}}, f.root))
	want := `{"counts":[{"complete":true,"objects":3,"prefix":"","sub_buckets":2},` +
		`{"complete":true,"objects":2,"prefix":"docs/","sub_buckets":0},` +
		`{"complete":true,"objects":0,"prefix":"none/","sub_buckets":0},` +
		`{"complete":true,"objects":2,"prefix":"docs/","sub_buckets":0}]}`
	if got := strings.TrimSpace(string(r.body)); got != want || r.header.Get("Content-Type") != "application/json" {
		t.Errorf("counts = %s (%s)\nwant     %s", got, r.header.Get("Content-Type"), want)
	}
	r = f.must(http.StatusOK, counts("counted", map[string]any{"prefixes": []string{""}}, reader))
	if !strings.Contains(string(r.body), `"objects":3`) {
		t.Errorf("counts by a reader = %s", r.body)
	}

	// subby may list docs/ and nothing else: the rest is refused, and
	// counts nothing.
	r = f.must(http.StatusOK, counts("counted", map[string]any{"prefixes": []string{"", "docs/", "media/"}}, subby))
	var got struct {
		Counts []struct {
			Prefix     string `json:"prefix"`
			Objects    int64  `json:"objects"`
			SubBuckets int64  `json:"sub_buckets"`
			Complete   bool   `json:"complete"`
			Refused    *bool  `json:"refused"`
		} `json:"counts"`
	}
	r.decode(t, &got)
	if len(got.Counts) != 3 || got.Counts[0].Refused == nil || !*got.Counts[0].Refused || got.Counts[0].Complete || got.Counts[0].Objects != 0 ||
		got.Counts[1].Refused != nil || got.Counts[1].Objects != 2 || !got.Counts[1].Complete ||
		got.Counts[2].Refused == nil || !*got.Counts[2].Refused {
		t.Errorf("counts by subby = %s", r.body)
	}
	// The two prefixes refused leave one denial for the call, naming them.
	if trail := f.trail(); len(trail) != start+1 || trail[start].Outcome != audit.Denied ||
		trail[start].Details["refused"] != "2" || trail[start].Details["prefix"] != "" {
		t.Errorf("counts left %+v, want one denial of 2 prefixes", trail[start:])
	}

	// What is no request.
	for name, body := range map[string]any{
		"no prefixes":           map[string]any{},
		"an empty list":         map[string]any{"prefixes": []string{}},
		"too many":              map[string]any{"prefixes": make([]string, 1001)},
		"a prefix too long":     map[string]any{"prefixes": []string{strings.Repeat("a", 1025)}},
		"prefixes not a list":   map[string]any{"prefixes": "docs/"},
		"a prefix not a string": map[string]any{"prefixes": []any{1}},
	} {
		r := f.do(counts("counted", body, f.root))
		if r.status != http.StatusBadRequest || r.problem(t)["code"] != "InvalidArgument" {
			t.Errorf("%s = %d %s, want 400 InvalidArgument", name, r.status, r.body)
		}
	}
	// A valid request may be larger than the bound of other bodies: 1000
	// prefixes of 200 control characters, each escaped in six bytes, are
	// 1.2 MB. One of more than 8 MiB is not taken.
	escaped := `"` + strings.Repeat(`\u0001`, 200) + `"`
	large := []byte(`{"prefixes":[` + strings.TrimSuffix(strings.Repeat(escaped+",", 1000), ",") + `]}`)
	if len(large) <= 1<<20 {
		t.Fatalf("the large request is %d bytes", len(large))
	}
	r = f.do(call{method: "POST", path: "/buckets/counted/counts", raw: large, headers: map[string]string{"Content-Type": "application/json"}, bearer: f.root})
	var large1000 struct {
		Counts []json.RawMessage `json:"counts"`
	}
	if r.status != http.StatusOK || json.Unmarshal(r.body, &large1000) != nil || len(large1000.Counts) != 1000 {
		t.Errorf("a request of %d bytes = %d %.200s", len(large), r.status, r.body)
	}
	huge := []byte(`{"prefixes":["` + strings.Repeat("a", 9<<20) + `"]}`)
	if r = f.do(call{method: "POST", path: "/buckets/counted/counts", raw: huge, headers: map[string]string{"Content-Type": "application/json"}, bearer: f.root}); r.status < 400 {
		t.Errorf("a request of %d bytes = %d", len(huge), r.status)
	}
	r = f.do(call{method: "POST", path: "/buckets/counted/counts", raw: []byte("not json"), headers: map[string]string{"Content-Type": "application/json"}, bearer: f.root})
	if r.status != http.StatusBadRequest {
		t.Errorf("a body that is not JSON = %d %s", r.status, r.body)
	}

	// Who may list none of them is refused, audited once, and not told
	// whether the bucket is there; who may list is told it is not.
	for _, bucketName := range []string{"counted", "no-such-bucket"} {
		before := len(f.trail())
		r = f.do(counts(bucketName, map[string]any{"prefixes": []string{"", "docs/"}}, stranger))
		if r.status != http.StatusForbidden || r.problem(t)["code"] != "AccessDenied" {
			t.Errorf("counts in %s by a stranger = %d %s", bucketName, r.status, r.body)
		}
		if !deniedIn(f, before, "user/stranger", "s3:ListBucket", "") || len(f.trail()) != before+1 {
			t.Errorf("the refusal in %s is not in the trail once: %+v", bucketName, f.trail()[before:])
		}
	}
	r = f.do(counts("no-such-bucket", map[string]any{"prefixes": []string{""}}, f.root))
	if r.status != http.StatusNotFound || r.problem(t)["code"] != "NoSuchBucket" {
		t.Errorf("counts in a bucket that is not there = %d %s", r.status, r.body)
	}
}

// TestCountsKeepNoKeyAndNeedTheCSRFToken: a count changes nothing, takes
// Idempotency-Key and does nothing with it, and - made with a console
// session - needs the session's CSRF token, as every POST does.
func TestCountsKeepNoKeyAndNeedTheCSRFToken(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	countedBucket(t, f)
	admin := consoleOf(t, f, "counter", iam.RoleClusterAdmin)
	records := f.watched.idempotent.Load()
	for _, prefixes := range [][]string{{""}, {"docs/"}} {
		body, err := json.Marshal(map[string]any{"prefixes": prefixes})
		if err != nil {
			t.Fatal(err)
		}
		r := f.must(http.StatusOK, call{
			method: "POST", path: "/buckets/counted/counts", raw: body, client: admin.client,
			headers: map[string]string{"Content-Type": "application/json", httpsession.CSRFHeader: admin.csrf, "Idempotency-Key": "one-key"},
		})
		if r.header.Get("Idempotent-Replayed") != "" || !strings.Contains(string(r.body), `"prefix":"`+prefixes[0]+`"`) {
			t.Errorf("POST counts of %v was answered from a record: %s", prefixes, r.body)
		}
	}
	r := f.do(call{
		method: "POST", path: "/buckets/counted/counts", raw: []byte(`{"prefixes":[""]}`), client: admin.client,
		headers: map[string]string{"Content-Type": "application/json"},
	})
	if r.status != http.StatusForbidden || r.problem(t)["code"] != "CSRFTokenInvalid" {
		t.Errorf("POST counts with a session and no CSRF token = %d %s", r.status, r.body)
	}
	if n := f.watched.idempotent.Load(); n != records {
		t.Errorf("counts reserved %d idempotency keys", n-records)
	}
}

// TestSearchFindsSubBucketsByScope: a search answers sub-buckets with their
// kind and path and nothing of an object; a scope leaves out the other
// kinds (PLAN BB.3).
func TestSearchFindsSubBucketsByScope(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	countedBucket(t, f)
	f.must(http.StatusOK, call{method: "PUT", path: "/buckets/counted/object?key=" + url.QueryEscape("docs/docs.txt"), raw: []byte("hello")})
	search := func(q string) string { return "/search?q=" + url.QueryEscape(q) }

	r := f.must(http.StatusOK, call{method: "GET", path: search("docs")})
	want := `"results":[{"bucket":"counted","kind":"sub_bucket","path":"docs"},` +
		`{"bucket":"counted","etag":`
	if !strings.Contains(string(r.body), want) || !strings.Contains(string(r.body), `"key":"docs/docs.txt"`) {
		t.Errorf("a search of everything = %s", r.body)
	}
	r = f.must(http.StatusOK, call{method: "GET", path: search("Bucket: docs")})
	if got := string(r.body); !strings.Contains(got, `"results":[{"bucket":"counted","kind":"sub_bucket","path":"docs"}]`) || !strings.Contains(got, `"examined":0`) {
		t.Errorf("a search of buckets and sub-buckets = %s", got)
	}
	r = f.must(http.StatusOK, call{method: "GET", path: search("obj:docs")})
	if got := string(r.body); strings.Contains(got, "sub_bucket") || !strings.Contains(got, `"key":"docs/1.txt"`) {
		t.Errorf("a search of objects = %s", got)
	}
	r = f.do(call{method: "GET", path: search("obj:"), bearer: f.root})
	if r.status != http.StatusBadRequest || !strings.Contains(string(r.body), "obj: is followed by what to search for") {
		t.Errorf("a scope and nothing = %d %s", r.status, r.body)
	}
}
