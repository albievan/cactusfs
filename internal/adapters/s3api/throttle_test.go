package s3api

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain/throttle"
)

// fakeThrottle is a Throttle that records what it was asked and answers as
// it is told.
type fakeThrottle struct {
	mu      sync.Mutex
	facts   []throttle.Facts
	charged []netip.Addr
	peeked  int
	// refuse and refusePeek, when set, are the refusals of Admit and Peek.
	refuse     error
	refusePeek error
	// entered and release, when set, hold Admit until release is closed.
	entered chan struct{}
	release chan struct{}
}

func (f *fakeThrottle) Admit(ctx context.Context, facts throttle.Facts, _ func(time.Duration)) (time.Duration, error) {
	f.mu.Lock()
	f.facts = append(f.facts, facts)
	refuse, entered, release := f.refuse, f.entered, f.release
	f.mu.Unlock()
	if entered != nil {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	return 0, refuse
}

func (f *fakeThrottle) Peek(netip.Addr) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.peeked++
	return f.refusePeek
}

func (f *fakeThrottle) ChargeFailedAuth(addr netip.Addr) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.charged = append(f.charged, addr)
}

func (f *fakeThrottle) asked() ([]throttle.Facts, []netip.Addr, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]throttle.Facts(nil), f.facts...), append([]netip.Addr(nil), f.charged...), f.peeked
}

// throttledServer is a test server whose requests pass through f.
func throttledServer(t *testing.T, f *fakeThrottle) *testServer {
	t.Helper()
	return startTestServer(t, "", false, func(c *Config) { c.Throttle = f })
}

// TestThrottledRequestsAreAnsweredSlowDown (PLAN BR.10; ADR-0059 items 18,
// 21 and 27): an authenticated request is admitted with its user, key,
// address, bucket and key before it is routed; a refusal is 503 SlowDown
// with Retry-After in whole seconds, and is no fault of the node in the
// log; an address its own limit refuses is refused before the signature is
// judged, and a failed authentication is charged to the address.
func TestThrottledRequestsAreAnsweredSlowDown(t *testing.T) {
	t.Parallel()
	loopback := netip.MustParseAddr("127.0.0.1")
	tests := []struct {
		name        string
		throttle    *fakeThrottle
		call        call
		wantStatus  int
		wantCode    string
		wantRetry   string
		wantFacts   *throttle.Facts
		wantCharged bool
	}{
		{
			name: "a put admitted with root's facts", throttle: &fakeThrottle{},
			call: call{method: http.MethodPut, path: "/media/2026/a.jpg", body: []byte("x")}, wantStatus: http.StatusOK,
			wantFacts: &throttle.Facts{User: throttle.RootKey, AccessKey: "", Address: loopback, Bucket: "media", Key: "2026/a.jpg"},
		},
		{
			name: "a listing admitted with its prefix", throttle: &fakeThrottle{},
			call: call{method: http.MethodGet, path: "/media?list-type=2&prefix=2026/"}, wantStatus: http.StatusOK,
			wantFacts: &throttle.Facts{User: throttle.RootKey, Address: loopback, Bucket: "media", ListPrefix: "2026/"},
		},
		{
			// Deliberately not the bucket's or the key's limits (review of
			// BR.10): unsigned requests from anyone must not use up a
			// private bucket's limit before they are authorized.
			name: "an anonymous read limited as the anonymous user and its address only, never the bucket's", throttle: &fakeThrottle{},
			call: call{method: http.MethodGet, path: "/media/a.jpg", unsigned: true}, wantStatus: http.StatusForbidden, wantCode: "AccessDenied",
			wantFacts: &throttle.Facts{User: throttle.AnonymousKey, Address: loopback},
		},
		{
			name: "an anonymous listing limited without its bucket or prefix", throttle: &fakeThrottle{},
			call: call{method: http.MethodGet, path: "/media?list-type=2&prefix=2026/", unsigned: true}, wantStatus: http.StatusForbidden, wantCode: "AccessDenied",
			wantFacts: &throttle.Facts{User: throttle.AnonymousKey, Address: loopback},
		},
		{
			name:     "a refusal of a user's limit",
			throttle: &fakeThrottle{refuse: &throttle.RefusedError{Scope: throttle.ScopeUser, Reason: throttle.ReasonQueueOff, RetryAfter: 1500 * time.Millisecond}},
			call:     call{method: http.MethodPut, path: "/media/b.jpg", body: []byte("x")}, wantStatus: http.StatusServiceUnavailable, wantCode: "SlowDown", wantRetry: "2",
			wantFacts: &throttle.Facts{User: throttle.RootKey, Address: loopback, Bucket: "media", Key: "b.jpg"},
		},
		{
			name:     "a request that waited while the node stops",
			throttle: &fakeThrottle{refuse: &throttle.RefusedError{Scope: throttle.ScopeNode, RetryAfter: time.Second, Stopping: true}},
			call:     call{method: http.MethodGet, path: "/media/a.jpg"}, wantStatus: http.StatusServiceUnavailable, wantCode: "SlowDown", wantRetry: "1",
			wantFacts: &throttle.Facts{User: throttle.RootKey, Address: loopback, Bucket: "media", Key: "a.jpg"},
		},
		{
			name:     "an address refused before its signature is judged",
			throttle: &fakeThrottle{refusePeek: &throttle.RefusedError{Scope: throttle.ScopeAddress, Reason: throttle.ReasonQueueOff, RetryAfter: 3 * time.Second}},
			call:     call{method: http.MethodGet, path: "/media/a.jpg", key: []byte("not the secret")}, wantStatus: http.StatusServiceUnavailable, wantCode: "SlowDown", wantRetry: "3",
		},
		{
			name: "a failed authentication charged to its address", throttle: &fakeThrottle{},
			call: call{method: http.MethodGet, path: "/media/a.jpg", key: []byte("not the secret")}, wantStatus: http.StatusForbidden, wantCode: "SignatureDoesNotMatch",
			wantCharged: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// The bucket is made with nothing refused.
			refuse, refusePeek := tt.throttle.refuse, tt.throttle.refusePeek
			tt.throttle.refuse, tt.throttle.refusePeek = nil, nil
			s := throttledServer(t, tt.throttle)
			s.createBucket("media")
			tt.throttle.mu.Lock()
			tt.throttle.facts, tt.throttle.refuse, tt.throttle.refusePeek = nil, refuse, refusePeek
			tt.throttle.mu.Unlock()
			r := s.do(tt.call)
			if status, code := answer(r); status != tt.wantStatus || code != tt.wantCode && tt.wantCode != "" {
				t.Fatalf("= %d %s, want %d %s", status, code, tt.wantStatus, tt.wantCode)
			}
			if got := r.header.Get("Retry-After"); got != tt.wantRetry {
				t.Errorf("Retry-After = %q, want %q", got, tt.wantRetry)
			}
			facts, charged, peeked := tt.throttle.asked()
			if peeked == 0 {
				t.Error("the address was not looked at before authentication")
			}
			if tt.wantFacts == nil && len(facts) != 0 || tt.wantFacts != nil && (len(facts) != 1 || !sameFacts(facts[0], *tt.wantFacts)) {
				t.Errorf("admitted with %+v, want %+v", facts, tt.wantFacts)
			}
			if tt.wantCharged != (len(charged) == 1 && charged[0] == loopback) {
				t.Errorf("charged %v", charged)
			}
			if tt.wantCode == "SlowDown" {
				if strings.Contains(s.logs.String(), "s3 request failed") {
					t.Error("a refusal of the throttle is logged as a fault of the node")
				}
				if _, err := s.meta.GetObject(t.Context(), "media", "b.jpg"); err == nil {
					t.Error("a refused put was stored")
				}
			}
		})
	}
}

// sameFacts compares facts but the access key, which is root's own.
func sameFacts(got, want throttle.Facts) bool {
	got.AccessKey, want.AccessKey = "", ""
	return got == want
}

// TestAQueuedPutReadsNoBodyAndSendsNoContinue (ADR-0059 item 18): while a
// PUT waits in the queues its body stays on the wire and a client that
// asked "100-continue" is not told to go on; once admitted it is, and the
// object is stored.
func TestAQueuedPutReadsNoBodyAndSendsNoContinue(t *testing.T) {
	t.Parallel()
	f := &fakeThrottle{}
	s := throttledServer(t, f)
	s.createBucket("media")
	f.mu.Lock()
	f.entered, f.release = make(chan struct{}), make(chan struct{})
	f.mu.Unlock()

	body := []byte("the body of a queued put")
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPut, s.URL+"/media/queued", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Host = r.URL.Host
	sum := sha256.Sum256(body)
	signRequest(r, s.keyID, s.key, serverNow, hex.EncodeToString(sum[:]))
	r.Header.Set("Expect", "100-continue")
	var dialer net.Dialer
	conn, err := dialer.DialContext(t.Context(), "tcp", s.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	var head strings.Builder
	fmt.Fprintf(&head, "PUT %s HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n", r.URL.RequestURI(), r.Host, len(body))
	if err := r.Header.Write(&head); err != nil {
		t.Fatal(err)
	}
	head.WriteString("\r\n")
	if _, err := conn.Write([]byte(head.String())); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the put was never admitted")
	}
	reader := bufio.NewReader(conn)
	// While it waits, nothing is said to the client.
	if err := conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if b, err := reader.Peek(1); err == nil || !isTimeout(err) {
		t.Fatalf("while queued the server said %q, %v; want nothing", b, err)
	}
	close(f.release)
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(reader, nil)
	if err != nil || resp.StatusCode != http.StatusContinue {
		t.Fatalf("once admitted the server said %v, %v; want 100 Continue", resp, err)
	}
	_ = resp.Body.Close()
	if _, err := conn.Write(body); err != nil {
		t.Fatal(err)
	}
	if resp, err = http.ReadResponse(reader, nil); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("the put = %v, %v", resp, err)
	}
	_ = resp.Body.Close()
	if _, err := s.meta.GetObject(t.Context(), "media", "queued"); err != nil {
		t.Errorf("the admitted put was not stored: %v", err)
	}
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
