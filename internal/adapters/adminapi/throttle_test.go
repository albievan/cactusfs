package adminapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/api/openapi"
	"github.com/albievan/cactusfs/internal/adapters/adminapi"
	"github.com/albievan/cactusfs/internal/adapters/adminapi/api"
	"github.com/albievan/cactusfs/internal/domain/throttle"
)

// throttleDocument is a whole document of throttling settings as a client
// sends it: no default limits, the queue as given, and entries.
func throttleDocument(revision int64, queue bool, entries ...map[string]any) map[string]any {
	limit := map[string]any{"rate_milli": 0}
	if entries == nil {
		entries = []map[string]any{}
	}
	return map[string]any{
		"revision": revision, "enabled": true, "mode": "divided", "entries": entries,
		"defaults": map[string]any{"user": limit, "access_key": limit, "address": limit, "bucket": limit},
		"queue":    map[string]any{"enabled": queue, "max_wait_ms": 5000, "depth": 8, "node_capacity": 64},
	}
}

// rootAtOneASecond is an entry that holds root to one request a second.
func rootAtOneASecond() map[string]any {
	return map[string]any{"scope": "user", "key": throttle.RootKey, "rate_milli": 1000, "burst": 1}
}

// TestThrottleSettingsAreReadAndChanged (PLAN BR.11; ADR-0059 items 9, 10
// and 34): the built-in document is read at revision 0; a change names the
// revision it replaces and is answered at the next, with whether each
// entry's key is there - a new entry of what is not there is refused; a
// change of an older revision is a conflict; a
// document without a field the contract requires - at its top, in an entry,
// in a default or in the queue - is refused before anything is changed.
func TestThrottleSettingsAreReadAndChanged(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	var got api.ThrottleSettings
	f.must(http.StatusOK, call{method: http.MethodGet, path: "/settings/throttling"}).decode(t, &got)
	if got.Revision != 0 || got.Enabled || len(got.Entries) != 0 {
		t.Fatalf("the built-in document = %+v", got)
	}

	f.must(http.StatusCreated, call{method: http.MethodPost, path: "/buckets", body: map[string]any{"name": "photos"}})
	f.must(http.StatusOK, call{method: http.MethodPut, path: "/settings/throttling", body: throttleDocument(0, false, rootAtOneASecond(),
		map[string]any{"scope": "bucket", "key": "photos", "rate_milli": 50000, "queue": "on", "max_wait_ms": 2000})}).decode(t, &got)
	if got.Revision != 1 || !got.Enabled || len(got.Entries) != 2 {
		t.Fatalf("the changed document = %+v", got)
	}
	bucket := got.Entries[1]
	if bucket.Scope != "bucket" || bucket.Key != "photos" || bucket.RateMilli != 50000 || bucket.Queue == nil || *bucket.Queue != "on" ||
		bucket.MaxWaitMs == nil || *bucket.MaxWaitMs != 2000 || bucket.Burst != nil || bucket.Exists == nil || !*bucket.Exists {
		t.Errorf("the bucket's entry = %+v, want photos at 50 a second, queued, said to be there", bucket)
	}
	if got.Entries[0].Exists == nil || !*got.Entries[0].Exists {
		t.Errorf("root's entry is said not to be there: %+v", got.Entries[0])
	}

	gone := throttleDocument(1, false, map[string]any{"scope": "bucket", "key": "nowhere", "rate_milli": 1000})
	if r := f.do(call{method: http.MethodPut, path: "/settings/throttling", bearer: f.root, body: gone}); r.status != http.StatusBadRequest {
		t.Errorf("a new entry of a bucket that is not there = %d, want 400: %s", r.status, r.body)
	}
	stale := f.do(call{method: http.MethodPut, path: "/settings/throttling", bearer: f.root, body: throttleDocument(0, false)})
	if stale.status != http.StatusConflict {
		t.Errorf("a change of revision 0 after 1 = %d, want 409: %s", stale.status, stale.body)
	}

	missing := []struct {
		name string
		drop func(doc map[string]any)
	}{
		{"the revision", func(doc map[string]any) { delete(doc, "revision") }},
		{"the entries", func(doc map[string]any) { delete(doc, "entries") }},
		{"an entry's rate", func(doc map[string]any) {
			doc["entries"] = []map[string]any{{"scope": "user", "key": "alice"}}
		}},
		{"a default's rate", func(doc map[string]any) {
			defaults, _ := doc["defaults"].(map[string]any)
			defaults["bucket"] = map[string]any{"burst": 4}
		}},
		{"a default", func(doc map[string]any) {
			defaults, _ := doc["defaults"].(map[string]any)
			delete(defaults, "address")
		}},
		{"the queue's switch", func(doc map[string]any) {
			queue, _ := doc["queue"].(map[string]any)
			delete(queue, "enabled")
		}},
	}
	for _, m := range missing {
		doc := throttleDocument(1, false)
		m.drop(doc)
		r := f.do(call{method: http.MethodPut, path: "/settings/throttling", bearer: f.root, body: doc})
		if r.status != http.StatusBadRequest {
			t.Errorf("a document without %s = %d, want 400: %s", m.name, r.status, r.body)
		}
	}
	bad := throttleDocument(1, false, map[string]any{"scope": "planet", "key": "mars", "rate_milli": 1})
	if r := f.do(call{method: http.MethodPut, path: "/settings/throttling", bearer: f.root, body: bad}); r.status != http.StatusBadRequest {
		t.Errorf("an entry of no scope = %d, want 400: %s", r.status, r.body)
	}
	f.must(http.StatusOK, call{method: http.MethodGet, path: "/settings/throttling"}).decode(t, &got)
	if got.Revision != 1 {
		t.Errorf("a refused change changed the document: revision %d", got.Revision)
	}
}

// TestTheAdminAPIIsThrottled (PLAN BR.11; ADR-0059 items 18, 21 and 27): an
// authenticated request above its limit is answered 429 Throttled with the
// scope of the limit and Retry-After; the throttle's own operations and the
// session's are never held back; with the queue on, the request waits and
// is carried out.
func TestTheAdminAPIIsThrottled(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusOK, call{method: http.MethodPut, path: "/settings/throttling", body: throttleDocument(0, false, rootAtOneASecond())})
	if err := f.throttler.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.must(http.StatusOK, call{method: http.MethodGet, path: "/buckets"})
	r := f.do(call{method: http.MethodGet, path: "/buckets", bearer: f.root})
	if r.status != http.StatusTooManyRequests {
		t.Fatalf("a second request within the second = %d, want 429: %s", r.status, r.body)
	}
	if p := r.problem(t); p["code"] != "Throttled" || p["scope"] != "user" {
		t.Errorf("the problem = %s, want Throttled of scope user", r.body)
	}
	if got := r.header.Get("Retry-After"); got != "1" {
		t.Errorf("Retry-After = %q, want 1", got)
	}
	// What undoes a bad setting is never held back.
	for range 3 {
		f.must(http.StatusOK, call{method: http.MethodGet, path: "/settings/throttling"})
		f.must(http.StatusOK, call{method: http.MethodGet, path: "/throttling/status"})
	}

	// With the queue on, the request waits its turn and is carried out.
	f.must(http.StatusOK, call{method: http.MethodPut, path: "/settings/throttling", body: throttleDocument(1, true, rootAtOneASecond())})
	if err := f.throttler.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.timers.Advance(time.Second)
	f.must(http.StatusOK, call{method: http.MethodGet, path: "/buckets"})
	done := make(chan reply, 1)
	go func() { done <- f.do(call{method: http.MethodGet, path: "/buckets", bearer: f.root}) }()
	if err := f.timers.AwaitWaiting(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		t.Fatalf("a queued request was answered %d before its turn: %s", r.status, r.body)
	default:
	}
	f.timers.Advance(time.Second)
	if r := <-done; r.status != http.StatusOK {
		t.Errorf("a queued request = %d, want 200 once its turn came: %s", r.status, r.body)
	}

	// A request waiting when the node stops is answered at once: 503 and
	// a second, as any other refusal of a node that stops (ADR-0059 item 16).
	go func() { done <- f.do(call{method: http.MethodGet, path: "/buckets", bearer: f.root}) }()
	if err := f.timers.AwaitWaiting(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	f.throttler.Close()
	r = <-done
	if r.status != http.StatusServiceUnavailable || r.header.Get("Retry-After") != "1" {
		t.Errorf("a request queued when the node stops = %d, Retry-After %q: %s", r.status, r.header.Get("Retry-After"), r.body)
	}
	if strings.Contains(f.logs.String(), `"level":"ERROR"`) {
		t.Errorf("a refusal of the throttle is logged as an error: %s", f.logs.String())
	}
}

// TestTheThrottleIsExplainedAndItsStatusTold (PLAN BR.11; ADR-0059 items 29
// and 30): an explanation names every limit that applies to the facts it is
// asked about, with the entry it comes from; the status tells this node's
// counters.
func TestTheThrottleIsExplainedAndItsStatusTold(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusOK, call{method: http.MethodPut, path: "/settings/throttling", body: throttleDocument(0, false,
		map[string]any{"scope": "address", "key": "10.1.0.0/16", "rate_milli": 2000, "burst": 3},
		map[string]any{"scope": "user", "key": throttle.RootKey, "rate_milli": 1_000_000})})
	if err := f.throttler.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	var explained api.ThrottleExplanation
	f.must(http.StatusOK, call{method: http.MethodGet, path: "/throttling/explain?user=alice&address=10.1.2.3"}).decode(t, &explained)
	if explained.Revision != 1 || !explained.Enabled || explained.Gateways != 1 || len(explained.Limits) != 1 {
		t.Fatalf("the explanation = %+v", explained)
	}
	l := explained.Limits[0]
	if l.Scope != "address" || l.Key != "10.1.2.3/32" || l.IntervalUs != 500_000 || l.Burst != 3 || l.Entry == nil || *l.Entry != "10.1.0.0/16" {
		t.Errorf("the limit = %+v, want the address 10.1.2.3/32 at one per 500 ms, burst 3, of entry 10.1.0.0/16", l)
	}
	if r := f.do(call{method: http.MethodGet, path: "/throttling/explain?address=not-an-address", bearer: f.root}); r.status != http.StatusBadRequest {
		t.Errorf("an explanation of no address = %d, want 400: %s", r.status, r.body)
	}

	f.must(http.StatusOK, call{method: http.MethodGet, path: "/buckets"})
	var status api.ThrottleStatus
	f.must(http.StatusOK, call{method: http.MethodGet, path: "/throttling/status?top=true"}).decode(t, &status)
	if len(status.Nodes) != 1 || len(status.Unanswered) != 0 {
		t.Fatalf("the status = %+v", status)
	}
	n := status.Nodes[0]
	if n.Node != "node-a" || !n.Enforcing || !n.Enabled || n.Revision != 1 || n.Counters.Admitted == 0 || n.Overflow == nil || *n.Overflow || n.Top == nil {
		t.Errorf("this node's status = %+v", n)
	}
	if strings.Contains(string(f.do(call{method: http.MethodGet, path: "/throttling/status", bearer: f.root}).body), f.root) {
		t.Error("the status tells a credential")
	}
}

// TestTheRequiredFieldsOfTheThrottleDocumentAreTheContracts: what the
// adapter requires of the objects inside the throttling settings is what
// the contract requires of them, and no other.
func TestTheRequiredFieldsOfTheThrottleDocumentAreTheContracts(t *testing.T) {
	t.Parallel()
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Required []string `json:"required"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(openapi.AdminJSON(), &doc); err != nil {
		t.Fatal(err)
	}
	schemas := map[string]string{
		"defaults": "ThrottleDefaults", "queue": "ThrottleQueueSettings",
		"defaults.user": "ThrottleLimit", "defaults.access_key": "ThrottleLimit",
		"defaults.address": "ThrottleLimit", "defaults.bucket": "ThrottleLimit",
	}
	pattern := "PUT " + adminapi.BasePath + "/settings/throttling"
	got := adminapi.RequiredObjectFields()
	if len(got) != 1 || len(got[pattern]) != len(schemas) {
		t.Fatalf("the objects required are %v", got)
	}
	for path, schema := range schemas {
		want := slices.Sorted(slices.Values(doc.Components.Schemas[schema].Required))
		fields := slices.Sorted(slices.Values(got[pattern][path]))
		if len(want) == 0 || fmt.Sprint(fields) != fmt.Sprint(want) {
			t.Errorf("%s must give %v; the contract requires %v", path, fields, want)
		}
	}
}
