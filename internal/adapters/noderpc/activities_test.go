package noderpc_test

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/noderpc"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
)

// activitySource is a node's activities, as a test sets them.
type activitySource struct {
	mu        sync.Mutex
	report    activity.NodeReport
	cancelled []string
}

func (s *activitySource) Report() activity.NodeReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.report
}

func (s *activitySource) CancelLocal(id, by string) (activity.Activity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelled = append(s.cancelled, id+" by "+by)
	for _, a := range s.report.Activities {
		if a.ID == id {
			a.State, a.CancelledBy = activity.StateCancelling, by
			return a, nil
		}
	}
	return activity.Activity{}, fmt.Errorf("%w: no such activity", domain.ErrEntityNotFound)
}

// TestActivitiesAcrossNodes (PLAN Goal AG): what a node says of its
// activities reaches another whole and bounded, and a stop asked of it is
// done there.
func TestActivitiesAcrossNodes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	running := activity.Activity{
		ID: "0123456789abcdef0123456789abcdef", Node: "storage-1", Kind: activity.KindDeleteAll, Bucket: "reports", Prefix: "daily/",
		Initiator: activity.Initiator{User: "alice", UserCreatedAt: at.Add(-time.Hour), AccessKeyID: "AKALICE", Via: activity.ViaAPIKey},
		State:     activity.StateRunning, CreatedAt: at, StartedAt: at.Add(time.Second), Total: -1, Listed: 2000, Deleted: 1500, Failed: 3,
		Refusals: []activity.Refusal{{Reason: "access denied", Count: 3}}, Threads: 7, Connections: 6,
		Bytes: 1 << 20, BytesTotal: -1,
	}
	ended := activity.Activity{
		ID: "fedcba9876543210fedcba9876543210", Node: "storage-1", Kind: activity.KindDeleteKeys, Bucket: "b",
		Initiator: activity.Initiator{AccessKeyID: "ROOTKEY", Via: activity.ViaRoot}, State: activity.StateCancelled,
		BytesTotal: 4096,
		CreatedAt:  at, StartedAt: at, EndedAt: at.Add(time.Minute), Total: 10, Listed: 10, Deleted: 4, Skipped: 6,
		StopReason: "stopped by root", CancelledBy: "root",
	}
	scrub := activity.Activity{
		ID: "00000000000000000000000000000001", Node: "storage-1", Kind: activity.KindScrub,
		Initiator: activity.Initiator{Via: activity.ViaService, Service: "scrub"}, State: activity.StateRunning,
		CreatedAt: at, StartedAt: at, Total: -1, Listed: 9, Deleted: 9, Threads: 1, Connections: 1, Bytes: 900, BytesTotal: -1,
	}
	// A run of name transformations carries what it copied and found
	// copied (PLAN AJ.10).
	transformRun := activity.Activity{
		ID: "00000000000000000000000000000002", Node: "storage-1", Kind: activity.KindTransformRun, Bucket: "photos",
		Initiator: activity.Initiator{User: "alice", UserCreatedAt: at.Add(-time.Hour), Via: activity.ViaConsole}, State: activity.StateDone,
		CreatedAt: at, StartedAt: at, EndedAt: at.Add(time.Minute), Total: 6, Listed: 6, Deleted: 6, Copied: 3, Already: 3,
		BytesTotal: -1,
	}
	source := &activitySource{report: activity.NodeReport{
		Load:       activity.Load{Node: "storage-1", Uploads: 2, Downloads: 1, Budget: 22, Max: 32, Threads: 7, Connections: 6},
		Activities: []activity.Activity{running, ended, scrub, transformRun},
	}}
	p := newPKI(t)
	node := serveWith(t, p, "storage-1", func(cfg *noderpc.ServerConfig) { cfg.Activities = source })
	bare := serve(t, p, "storage-2")
	old := serveOldRelease(t, p, "storage-3")
	client := clientFor(t, p.identity("gateway-1"), map[string]string{"storage-1": node.address, "storage-2": bare.address, "storage-3": old})

	report, err := client.NodeActivities(ctx, "storage-1")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(report, source.report) {
		t.Errorf("NodeActivities =\n%+v\nwant\n%+v", report, source.report)
	}
	stopped, err := client.CancelNodeActivity(ctx, "storage-1", running.ID, "user/alice")
	if err != nil || stopped.State != activity.StateCancelling || stopped.CancelledBy != "user/alice" || stopped.Node != "storage-1" {
		t.Errorf("CancelNodeActivity = %+v, %v", stopped, err)
	}
	if _, err := client.CancelNodeActivity(ctx, "storage-1", "ffffffffffffffffffffffffffffffff", "root"); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("a stop of nothing = %v", err)
	}
	if _, err := client.CancelNodeActivity(ctx, "storage-1", "../not-an-id", "root"); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("a stop of what is no ID = %v", err)
	}
	if len(source.cancelled) != 2 {
		t.Errorf("asked to stop: %v", source.cancelled)
	}
	// A node without activities, and one of a release from before them,
	// cannot be asked.
	for _, id := range []string{"storage-2", "storage-3"} {
		if _, err := client.NodeActivities(ctx, id); !errors.Is(err, domain.ErrNotSupported) {
			t.Errorf("%s: NodeActivities = %v", id, err)
		}
		if _, err := client.CancelNodeActivity(ctx, id, running.ID, "root"); !errors.Is(err, domain.ErrNotSupported) && id == "storage-2" {
			t.Errorf("%s: CancelNodeActivity = %v", id, err)
		}
	}

	// What a node sends is bounded, whatever it holds.
	source.mu.Lock()
	long := strings.Repeat("x", 5000)
	source.report.Activities = nil
	for i := range noderpc.MaxActivities + 20 {
		a := running
		a.ID, a.Bucket, a.StopReason = fmt.Sprintf("%032x", i), long, long
		a.Refusals = make([]activity.Refusal, activity.MaxRefusalReasons+5)
		source.report.Activities = append(source.report.Activities, a)
	}
	source.mu.Unlock()
	report, err = client.NodeActivities(ctx, "storage-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Activities) != noderpc.MaxActivities {
		t.Errorf("%d activities came", len(report.Activities))
	}
	if a := report.Activities[0]; len(a.Bucket) > 1024 || len(a.StopReason) > 1024 || len(a.Refusals) != activity.MaxRefusalReasons {
		t.Errorf("an activity came unbounded: bucket %d, reason %d, %d refusals", len(a.Bucket), len(a.StopReason), len(a.Refusals))
	}
}
