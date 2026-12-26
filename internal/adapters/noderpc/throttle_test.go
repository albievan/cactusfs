package noderpc_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/noderpc"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/throttle"
)

// throttleSource is a node's throttle status, as a test sets it.
type throttleSource struct{ status throttle.NodeStatus }

func (s throttleSource) LocalStatus(top bool) throttle.NodeStatus {
	out := s.status
	if !top {
		out.Top = nil
	}
	return out
}

// TestThrottleStatusAcrossNodes (PLAN BR.12; ADR-0059 item 30): what a node
// says of its throttle reaches another whole - the busiest keys only when
// asked - and bounded; a node without the call cannot be asked.
func TestThrottleStatusAcrossNodes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	want := throttle.NodeStatus{
		Node: "gateway-2", Enforcing: true, Enabled: true, Revision: 7, Gateways: 3, Queued: 4, Capacity: 1024,
		QueuedByScope: map[throttle.Scope]int{throttle.ScopeUser: 3, throttle.ScopeSubBucket: 1},
		Counters: throttle.Counters{
			Admitted: 100, AdmittedAfterWait: 20, RefusedQueueOff: 3, RefusedWait: 2, RefusedFull: 1, Cancelled: 5,
		},
		WaitP50: 40 * time.Millisecond, WaitP95: 900 * time.Millisecond, WaitMax: 2 * time.Second,
		Limiters: 12, Overflow: true,
		Top: []throttle.TopKey{
			{Scope: throttle.ScopeUser, Key: "alice", Requests: 90, Queued: 3},
			{Scope: throttle.ScopeAccessKey, Key: "AKIAALICE0000000", Requests: 50},
		},
	}
	p := newPKI(t)
	node := serveWith(t, p, "gateway-2", func(cfg *noderpc.ServerConfig) { cfg.Throttle = throttleSource{status: want} })
	bare := serve(t, p, "gateway-3")
	old := serveOldRelease(t, p, "gateway-4")
	client := clientFor(t, p.identity("gateway-1"), map[string]string{"gateway-2": node.address, "gateway-3": bare.address, "gateway-4": old})

	got, err := client.NodeThrottleStatus(ctx, "gateway-2", true)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("NodeThrottleStatus =\n%+v\nwant\n%+v", got, want)
	}
	plain, err := client.NodeThrottleStatus(ctx, "gateway-2", false)
	if err != nil || plain.Top != nil || plain.Counters != want.Counters {
		t.Errorf("without the busiest keys = %+v, %v", plain, err)
	}
	for _, id := range []string{"gateway-3", "gateway-4"} {
		if _, err := client.NodeThrottleStatus(ctx, id, false); !errors.Is(err, domain.ErrNotSupported) {
			t.Errorf("%s: NodeThrottleStatus = %v", id, err)
		}
	}

	// What a node sends is bounded, whatever it holds.
	many := want
	many.Top = nil
	for range noderpc.MaxThrottleTopKeys + 10 {
		many.Top = append(many.Top, throttle.TopKey{Scope: throttle.ScopeBucket, Key: strings.Repeat("k", 5000), Requests: 1})
	}
	many.Counters.Admitted = -5
	big := serveWith(t, p, "gateway-5", func(cfg *noderpc.ServerConfig) { cfg.Throttle = throttleSource{status: many} })
	client = clientFor(t, p.identity("gateway-1"), map[string]string{"gateway-5": big.address})
	got, err = client.NodeThrottleStatus(ctx, "gateway-5", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Top) != noderpc.MaxThrottleTopKeys || len(got.Top[0].Key) > 1024 || got.Counters.Admitted != 0 {
		t.Errorf("a status past the bounds came as %d keys, the first of %d bytes, admitted %d", len(got.Top), len(got.Top[0].Key), got.Counters.Admitted)
	}
}
