package adminapi_test

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// scriptedTester is the node that leads as the use case of targets asks it
// for a test: it answers what a test sets, and counts what it was asked.
type scriptedTester struct {
	mu     sync.Mutex
	answer ports.TargetTest
	err    error
	asked  int
}

func (s *scriptedTester) set(answer ports.TargetTest, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answer, s.err = answer, err
}

func (s *scriptedTester) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asked
}

func (s *scriptedTester) TestTarget(context.Context, string, string) (ports.TargetTest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked++
	return s.answer, s.err
}

// TestTargetTestAnswers: POST /targets/{name}/test answers what came of the
// test as the contract has it - a class only when it failed - to who may
// test; it is carried out again whatever Idempotency-Key it comes with;
// past the leader's bounds it is 429 with Retry-After; an older leader is
// 503; another deployment is 400; nothing of the endpoint is in an answer.
func TestTargetTestAnswers(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	auditor := f.userKey("auditor", iam.RoleAuditor)
	media := map[string]string{"Content-Type": "application/json"}
	f.must(http.StatusOK, call{method: "PUT", path: "/targets/hook", body: map[string]any{
		"kind": "webhook", "endpoint": "https://hooks.example.com" + concealedPathMark, "buckets": []string{"photos"},
	}})
	id := "0123456789abcdef0123456789abcdef"

	f.tester.set(ports.TargetTest{Result: delivery.TestOK, TestID: id, Took: 42 * time.Millisecond}, nil)
	keyed := map[string]string{"Content-Type": "application/json", "Idempotency-Key": "test-1"}
	for range 2 {
		var got map[string]any
		r := f.must(http.StatusOK, call{method: "POST", path: "/targets/hook/test", headers: keyed})
		r.decode(t, &got)
		if want := map[string]any{"result": "ok", "test_id": id, "took_ms": float64(42)}; !reflect.DeepEqual(got, want) {
			t.Errorf("the answer is %v, want %v", got, want)
		}
		if r.header.Get("Idempotent-Replayed") != "" {
			t.Error("a test was answered from a kept answer")
		}
	}
	if n := f.tester.count(); n != 2 {
		t.Errorf("the leader was asked %d times, want 2: a test is made again with the same key", n)
	}

	f.tester.set(ports.TargetTest{Result: delivery.TestFailed, Class: delivery.ClassAuth, TestID: id}, nil)
	var got map[string]any
	f.must(http.StatusOK, call{method: "POST", path: "/targets/hook/test", headers: media}).decode(t, &got)
	if want := map[string]any{"result": "failed", "class": "auth", "test_id": id, "took_ms": float64(0)}; !reflect.DeepEqual(got, want) {
		t.Errorf("a failed test answers %v, want %v", got, want)
	}

	// The tests are in the trail, with the origin and never the path.
	tests := 0
	for _, r := range f.trail() {
		if r.Action == string(iam.ActionTestTarget) && r.Outcome == audit.Succeeded {
			tests++
			if r.Details["endpoint"] != "https://hooks.example.com" || strings.Contains(fmt.Sprint(r.Details), concealedPathMark) {
				t.Errorf("the record of a test says %v", r.Details)
			}
		}
	}
	if tests != 3 {
		t.Errorf("%d tests in the trail, want 3", tests)
	}

	f.tester.set(ports.TargetTest{}, &ports.ThrottledError{What: "tests of the target", RetryAfter: 12500 * time.Millisecond})
	r := f.do(withBearer(call{method: "POST", path: "/targets/hook/test", headers: media}, f.root))
	if p := r.problem(t); r.status != http.StatusTooManyRequests || p["code"] != "TooManyRequests" || r.header.Get("Retry-After") != "13" {
		t.Errorf("a throttled test = %d %s, Retry-After %q", r.status, r.body, r.header.Get("Retry-After"))
	}

	f.must(http.StatusOK, call{method: "PUT", path: "/targets/site-b", body: map[string]any{
		"kind": "s3", "endpoint": "https://site-b.example.com", "region": "us-east-1", "buckets": []string{"photos"},
		"auth": map[string]any{"mode": "sigv4", "id": "AKIDSITEB", "secret": "secret-of-site-b"},
	}})
	f.tester.set(ports.TargetTest{}, fmt.Errorf("rpc: %w", domain.ErrNotSupported))
	for name, tt := range map[string]struct {
		c      call
		status int
		code   string
	}{
		"no credential":            {call{method: "POST", path: "/targets/hook/test", headers: media, bearer: "AKIDNOBODY:not-a-secret"}, http.StatusUnauthorized, "Unauthenticated"},
		"the auditor":              {call{method: "POST", path: "/targets/hook/test", headers: media, bearer: auditor}, http.StatusForbidden, "AccessDenied"},
		"the auditor, no target":   {call{method: "POST", path: "/targets/missing/test", headers: media, bearer: auditor}, http.StatusForbidden, "AccessDenied"},
		"no such target":           {call{method: "POST", path: "/targets/missing/test", headers: media}, http.StatusNotFound, "NoSuchEntity"},
		"another deployment":       {call{method: "POST", path: "/targets/site-b/test", headers: media}, http.StatusBadRequest, ""},
		"a leader of an older one": {call{method: "POST", path: "/targets/hook/test", headers: media}, http.StatusServiceUnavailable, "ServiceUnavailable"},
	} {
		if tt.c.bearer == "" {
			tt.c.bearer = f.root
		}
		r := f.do(tt.c)
		if r.status != tt.status {
			t.Errorf("%s: %d, want %d: %s", name, r.status, tt.status, r.body)
			continue
		}
		if p := r.problem(t); tt.code != "" && p["code"] != tt.code {
			t.Errorf("%s: problem = %s, want code %s", name, r.body, tt.code)
		}
		if strings.Contains(string(r.body), "hooks.example") || strings.Contains(string(r.body), concealedPathMark) {
			t.Errorf("%s: the answer names the endpoint: %s", name, r.body)
		}
	}
}

// TestAuditIsFiltered: GET /audit with action and resource answers the
// records they choose, in either order, with the filter as it was taken;
// a filter that cannot be is 400.
func TestAuditIsFiltered(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, name := range []string{"hook", "bus", "hook"} {
		f.must(http.StatusOK, call{method: "PUT", path: "/targets/" + name, body: map[string]any{
			"kind": "webhook", "endpoint": "https://hooks.example.com", "buckets": []string{"photos"},
		}})
	}
	var page struct {
		Records []struct {
			Sequence int64  `json:"sequence"`
			Action   string `json:"action"`
			Resource string `json:"resource"`
		} `json:"records"`
		Filter         map[string]any `json:"filter"`
		NextAfter      *int64         `json:"next_after"`
		NextBefore     *int64         `json:"next_before"`
		LatestSequence *int64         `json:"latest_sequence"`
		ScannedTo      *int64         `json:"scanned_to"`
	}
	f.must(http.StatusOK, call{method: "GET", path: "/audit?action=admin:PutTarget&resource=arn:cactusfs:admin:::target/hook"}).decode(t, &page)
	if len(page.Records) != 2 || page.NextAfter != nil || page.ScannedTo != nil {
		t.Fatalf("the filtered page is %+v", page)
	}
	for _, r := range page.Records {
		if r.Action != "admin:PutTarget" || r.Resource != "arn:cactusfs:admin:::target/hook" {
			t.Errorf("a record of the page is %+v", r)
		}
	}
	if want := map[string]any{"action": []any{"admin:PutTarget"}, "resource": "arn:cactusfs:admin:::target/hook"}; !reflect.DeepEqual(page.Filter, want) {
		t.Errorf("the filter is said as %v", page.Filter)
	}
	// Newest first, a page of one: the next one is below it.
	page.Records = nil
	f.must(http.StatusOK, call{method: "GET", path: "/audit?order=desc&limit=1&action=admin:Put*&action=admin:Delete*"}).decode(t, &page)
	if len(page.Records) != 1 || page.NextBefore == nil || *page.NextBefore != page.Records[0].Sequence || page.LatestSequence == nil {
		t.Fatalf("the newest page is %+v", page)
	}
	first := page.Records[0].Sequence
	page.Records, page.NextBefore = nil, nil
	f.must(http.StatusOK, call{method: "GET", path: fmt.Sprintf("/audit?order=desc&limit=5&action=admin:Put*&before=%d", first)}).decode(t, &page)
	if len(page.Records) != 2 || page.Records[0].Sequence >= first || page.NextBefore != nil {
		t.Errorf("the page below is %+v", page)
	}
	for name, path := range map[string]string{
		"a star inside":   "/audit?action=admin:*Target",
		"nine actions":    "/audit?action=a&action=b&action=c&action=d&action=e&action=f&action=g&action=h&action=i",
		"an empty action": "/audit?action=",
	} {
		if r := f.do(withBearer(call{method: "GET", path: path}, f.root)); r.status != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
}
