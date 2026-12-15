package noderpc_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/albievan/cactusfs/internal/adapters/noderpc"
	nodev1 "github.com/albievan/cactusfs/internal/adapters/noderpc/nodev1/cactusfs/node/v1"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/ports"
)

const transformStatusMethod = "/cactusfs.node.v1.NodeService/TransformStatus"

// transformMark stands for the words of an error, or a key, that must never
// cross the wire where a word belongs.
const transformMark = "MARK-Key 0231231.jpg"

// transformLeader is the transformations of the node that leads, as a test
// sets them: the status of one bucket, or an error.
type transformLeader struct {
	status ports.TransformStatus
	err    error
}

func (l transformLeader) TransformStatus(_ context.Context, bucketName string) (ports.TransformStatus, error) {
	if l.err != nil {
		return ports.TransformStatus{}, l.err
	}
	if bucketName != l.status.Bucket {
		return ports.TransformStatus{}, fmt.Errorf("%w: bucket %s has no transformations", domain.ErrEntityNotFound, bucketName)
	}
	return l.status, nil
}

// TestTransformStatusOverMutualTLS (PLAN AJ.10): the status of a bucket's
// transformations asked of the node that leads comes across whole, with
// its reasons, those of sub-buckets included; a bucket without rules is "not found"; a node that does not
// lead is unavailable and not leader, without the words of its error; a
// node without a source and one of a release before the call cannot be
// asked.
func TestTransformStatusOverMutualTLS(t *testing.T) {
	t.Parallel()
	if !slices.Contains(noderpc.Methods(), transformStatusMethod) {
		t.Fatalf("%s is not among the methods of node RPC: %v", transformStatusMethod, noderpc.Methods())
	}
	ctx := t.Context()
	at := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	want := ports.TransformStatus{
		Bucket: "photos", State: ports.DeliveryRetrying, Pending: 7, OldestPendingAt: at, LastSuccessAt: at.Add(time.Minute),
		Copied: 3, Already: 3, Failed: 2, Lost: 1, LastErrorClass: "unavailable",
		Skipped: map[string]uint64{
			"no_match": 4, "gave_up": 1, "sse_c": 2,
			// The reasons of a target sub-bucket (PLAN AK.5, ADR-0045)
			// are words, and cross the wire as themselves.
			string(app.ReasonNoTargetSubBucket): 5, string(app.ReasonSubBucketTooDeep): 6,
		},
	}
	p := newPKI(t)
	leader := serveWith(t, p, "meta-1", func(cfg *noderpc.ServerConfig) { cfg.Transforms = transformLeader{status: want} })
	stepped := serveWith(t, p, "meta-2", func(cfg *noderpc.ServerConfig) {
		cfg.Transforms = transformLeader{err: fmt.Errorf("%w: %s", domain.ErrNotLeader, transformMark)}
	})
	bare := serve(t, p, "meta-3")
	old := serveOldRelease(t, p, "meta-4")
	client := clientFor(t, p.identity("gateway-1"), map[string]string{
		"meta-1": leader.address, "meta-2": stepped.address, "meta-3": bare.address, "meta-4": old,
	})

	got, err := client.TransformStatus(ctx, "meta-1", "photos")
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("TransformStatus =\n%+v, %v\nwant\n%+v", got, err, want)
	}
	if _, err := client.TransformStatus(ctx, "meta-1", "other"); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("TransformStatus of a bucket without rules = %v, want not found", err)
	}
	if _, err := client.TransformStatus(ctx, "meta-1", "../Not A Bucket"); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("TransformStatus of what is no bucket's name = %v, want not found", err)
	}
	_, err = client.TransformStatus(ctx, "meta-2", "photos")
	if !errors.Is(err, domain.ErrUnavailable) || !errors.Is(err, domain.ErrNotLeader) {
		t.Errorf("TransformStatus of a node that does not lead = %v; want unavailable, not leader", err)
	}
	if strings.Contains(fmt.Sprint(err), "MARK") {
		t.Errorf("the words of the other node's error came across: %v", err)
	}
	for _, id := range []string{"meta-3", "meta-4"} {
		if _, err := client.TransformStatus(ctx, id, "photos"); !errors.Is(err, domain.ErrNotSupported) {
			t.Errorf("%s: TransformStatus = %v, want not supported", id, err)
		}
	}
}

// TestTransformStatusSendsOnlyWords: what crosses the wire where a word
// belongs - a state, a reason, the class of an error - is a word, from the
// node that answers and as the node that asked takes it.
func TestTransformStatusSendsOnlyWords(t *testing.T) {
	t.Parallel()
	p := newPKI(t)
	leaking := ports.TransformStatus{
		Bucket: "photos", State: transformMark, LastErrorClass: transformMark,
		Skipped: map[string]uint64{transformMark: 2, "quota": 1},
	}
	node := serveWith(t, p, "meta-1", func(cfg *noderpc.ServerConfig) { cfg.Transforms = transformLeader{status: leaking} })
	client := clientFor(t, p.identity("gateway-1"), map[string]string{"meta-1": node.address})
	got, err := client.TransformStatus(t.Context(), "meta-1", "photos")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != ports.DeliveryUnsupported || got.LastErrorClass != "internal" || got.Skipped["internal"] != 2 || got.Skipped["quota"] != 1 {
		t.Errorf("TransformStatus = %+v", got)
	}
	if strings.Contains(fmt.Sprintf("%+v", got), "MARK") {
		t.Errorf("what is no word came across: %+v", got)
	}
}

// hostileTransforms answers TransformStatus with whatever it is given.
type hostileTransforms struct {
	nodev1.UnimplementedNodeServiceServer
	answer *nodev1.TransformStatusResponse
}

func (h hostileTransforms) TransformStatus(context.Context, *nodev1.TransformStatusRequest) (*nodev1.TransformStatusResponse, error) {
	return h.answer, nil
}

// TestTransformStatusTakesOnlyWhatItAskedFor: an answer about another
// bucket is no answer, and one with more reasons than there can be is
// bounded and read as words.
func TestTransformStatusTakesOnlyWhatItAskedFor(t *testing.T) {
	t.Parallel()
	p := newPKI(t)
	many := []*nodev1.TransformSkipped{{Reason: transformMark, Count: 1}}
	for i := range 100 {
		many = append(many, &nodev1.TransformSkipped{Reason: fmt.Sprintf("reason_%c%c", 'a'+i/26, 'a'+i%26), Count: 1})
	}
	for _, c := range []struct {
		name   string
		answer *nodev1.TransformStatusResponse
		check  func(ports.TransformStatus, error) bool
	}{
		{
			"another bucket", &nodev1.TransformStatusResponse{Status: &nodev1.TransformDelivery{Bucket: "other", State: "ok"}},
			func(_ ports.TransformStatus, err error) bool { return errors.Is(err, domain.ErrInvalidArgument) },
		},
		{
			"no status", &nodev1.TransformStatusResponse{},
			func(_ ports.TransformStatus, err error) bool { return errors.Is(err, domain.ErrInvalidArgument) },
		},
		{
			"too many reasons", &nodev1.TransformStatusResponse{Status: &nodev1.TransformDelivery{Bucket: "photos", State: "ok", Skipped: many}},
			func(st ports.TransformStatus, err error) bool {
				return err == nil && len(st.Skipped) <= 32 && st.Skipped["internal"] == 1 && !strings.Contains(fmt.Sprint(st), "MARK")
			},
		},
	} {
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		server := grpc.NewServer(grpc.Creds(credentials.NewTLS(p.identity("meta-1").Server())))
		nodev1.RegisterNodeServiceServer(server, hostileTransforms{answer: c.answer})
		go func() { _ = server.Serve(listener) }()
		t.Cleanup(server.Stop)
		client := clientFor(t, p.identity("gateway-1"), map[string]string{"meta-1": listener.Addr().String()})
		if got, err := client.TransformStatus(t.Context(), "meta-1", "photos"); !c.check(got, err) {
			t.Errorf("%s: TransformStatus = %+v, %v", c.name, got, err)
		}
	}
}
