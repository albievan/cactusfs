package noderpc_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/albievan/cactusfs/internal/adapters/noderpc"
	nodev1 "github.com/albievan/cactusfs/internal/adapters/noderpc/nodev1/cactusfs/node/v1"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/ports"
)

// testerMark stands for the words of a failure and an endpoint, which never
// cross the wire.
const testerMark = "https://MARK-tester-31b7.example/path"

// scriptedTester answers a test as it is told, and records who asked.
type scriptedTester struct {
	mu     sync.Mutex
	answer ports.TargetTest
	err    error
	asked  []string
}

func (s *scriptedTester) TestTarget(_ context.Context, target, caller string) (ports.TargetTest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, target+" by "+caller)
	return s.answer, s.err
}

// TestTargetTestOverMutualTLS: the node that leads tests the target for the
// caller the asking node names, and the answer crosses as words; a node
// that does not lead is unavailable, one past its bounds says how long to
// wait, one of an older release cannot be asked; the words of an error never
// cross.
func TestTargetTestOverMutualTLS(t *testing.T) {
	t.Parallel()
	id := "0123456789abcdef0123456789abcdef"
	for name, tt := range map[string]struct {
		answer ports.TargetTest
		err    error
		// old serves no tester.
		old  bool
		want ports.TargetTest
		is   error
		wait time.Duration
	}{
		"taken": {
			answer: ports.TargetTest{Result: delivery.TestOK, TestID: id, Took: 120 * time.Millisecond},
			want:   ports.TargetTest{Result: delivery.TestOK, TestID: id, Took: 120 * time.Millisecond},
		},
		"refused": {
			answer: ports.TargetTest{Result: delivery.TestFailed, Class: delivery.ClassAuth, TestID: id},
			want:   ports.TargetTest{Result: delivery.TestFailed, Class: delivery.ClassAuth, TestID: id},
		},
		"not the leader": {err: fmt.Errorf("%w: %s", domain.ErrNotLeader, testerMark), is: domain.ErrUnavailable},
		"not there":      {err: fmt.Errorf("%w: %s", domain.ErrEntityNotFound, testerMark), is: domain.ErrEntityNotFound},
		"another kind":   {err: fmt.Errorf("%w: %s", domain.ErrInvalidArgument, testerMark), is: domain.ErrInvalidArgument},
		"throttled": {
			err: fmt.Errorf("x: %w", &ports.ThrottledError{What: testerMark, RetryAfter: 2500 * time.Millisecond}),
			is:  domain.ErrTooManyRequests, wait: 2 * time.Second,
		},
		"an older release": {old: true, is: domain.ErrNotSupported},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPKI(t)
			tester := &scriptedTester{answer: tt.answer, err: tt.err}
			var node *served
			if tt.old {
				node = serve(t, p, "meta-1")
			} else {
				node = serveWith(t, p, "meta-1", func(cfg *noderpc.ServerConfig) { cfg.Tester = tester })
			}
			client := clientFor(t, p.identity("gateway-1"), map[string]string{"meta-1": node.address})
			got, err := client.TestTarget(t.Context(), "meta-1", "hook", "user/alice")
			if tt.is != nil {
				if !errors.Is(err, tt.is) {
					t.Fatalf("TestTarget = %+v, %v; want %v", got, err, tt.is)
				}
				if strings.Contains(fmt.Sprint(err), "MARK-tester") {
					t.Errorf("the words of the other node's error came across: %v", err)
				}
				var limited *ports.ThrottledError
				if tt.wait != 0 && (!errors.As(err, &limited) || limited.RetryAfter != tt.wait) {
					t.Errorf("the wait is %+v, want %s", limited, tt.wait)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("TestTarget = %+v, %v; want %+v", got, err, tt.want)
			}
			if len(tester.asked) != 1 || tester.asked[0] != "hook by user/alice" {
				t.Errorf("the leader was asked %v", tester.asked)
			}
		})
	}
}

// TestTargetTestRefusesWhatNoTargetIs: a name no target has is none, and a
// caller that is not named is refused, before the tester is asked.
func TestTargetTestRefusesWhatNoTargetIs(t *testing.T) {
	t.Parallel()
	p := newPKI(t)
	tester := &scriptedTester{answer: ports.TargetTest{Result: delivery.TestOK}}
	node := serveWith(t, p, "meta-1", func(cfg *noderpc.ServerConfig) { cfg.Tester = tester })
	client := clientFor(t, p.identity("gateway-1"), map[string]string{"meta-1": node.address})
	if _, err := client.TestTarget(t.Context(), "meta-1", "Not A Name", "user/alice"); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("a name no target has: %v", err)
	}
	if _, err := client.TestTarget(t.Context(), "meta-1", "hook", ""); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("no caller: %v", err)
	}
	if _, err := client.TestTarget(t.Context(), "meta-1", "hook", strings.Repeat("u", 257)); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("a caller too long: %v", err)
	}
	if len(tester.asked) != 0 {
		t.Errorf("the tester was asked %v", tester.asked)
	}
}

// hostileTester answers TestTarget with whatever it is given.
type hostileTester struct {
	nodev1.UnimplementedNodeServiceServer
	answer *nodev1.TestTargetResponse
}

func (h hostileTester) TestTarget(context.Context, *nodev1.TestTargetRequest) (*nodev1.TestTargetResponse, error) {
	return h.answer, nil
}

// TestTargetTestTakesOnlyWords: whatever the node that leads sends, the one
// that asked takes a result and a class that are words, an ID that is a
// test's, a time in bounds and a wait in bounds.
func TestTargetTestTakesOnlyWords(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		answer *nodev1.TestTargetResponse
		want   ports.TargetTest
		wait   time.Duration
	}{
		"words that are none": {
			answer: &nodev1.TestTargetResponse{Result: testerMark, Class: testerMark, TestId: testerMark, TookMs: -5},
			want:   ports.TargetTest{Result: delivery.TestFailed, Class: delivery.ClassInternal},
		},
		"a class with ok": {
			answer: &nodev1.TestTargetResponse{Result: "ok", Class: "auth", TestId: "0123456789abcdef0123456789abcdef", TookMs: 1 << 62},
			want:   ports.TargetTest{Result: delivery.TestOK, TestID: "0123456789abcdef0123456789abcdef", Took: time.Hour},
		},
		"a wait beyond the bound": {
			answer: &nodev1.TestTargetResponse{Error: &nodev1.Error{Codes: []string{"too_many_requests"}}, RetryAfterSeconds: 1 << 62},
			wait:   time.Hour,
		},
		"no wait": {
			answer: &nodev1.TestTargetResponse{Error: &nodev1.Error{Codes: []string{"too_many_requests"}}},
			wait:   time.Second,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPKI(t)
			listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			server := grpc.NewServer(grpc.Creds(credentials.NewTLS(p.identity("meta-1").Server())))
			nodev1.RegisterNodeServiceServer(server, hostileTester{answer: tt.answer})
			go func() { _ = server.Serve(listener) }()
			t.Cleanup(server.Stop)
			client := clientFor(t, p.identity("gateway-1"), map[string]string{"meta-1": listener.Addr().String()})
			got, err := client.TestTarget(t.Context(), "meta-1", "hook", "user/alice")
			if tt.wait != 0 {
				var limited *ports.ThrottledError
				if !errors.As(err, &limited) || limited.RetryAfter != tt.wait {
					t.Fatalf("TestTarget = %v, want a wait of %s", err, tt.wait)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("TestTarget = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}
