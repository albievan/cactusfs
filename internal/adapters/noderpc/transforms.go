package noderpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	nodev1 "github.com/albievan/cactusfs/internal/adapters/noderpc/nodev1/cactusfs/node/v1"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/ports"
)

// The status of the name transformations of a bucket (ADR-0044, PLAN
// AJ.10): only the node that leads the metadata group applies them, so any
// other node asks it, as it asks how delivery to targets stands.

// maxTransformReasons bounds the reasons of a status that cross the wire,
// either way: the reasons are a short list of fixed words, and a node that
// sends more is not believed beyond them.
const maxTransformReasons = 32

// shownTransform returns the status of a bucket's transformations as it may
// cross the wire or be handed on: a word where a word belongs - a state, a
// reason, the class of an error - and nothing else. A reason that is no word
// is counted as "internal"; at most maxTransformReasons are kept.
func shownTransform(st ports.TransformStatus) ports.TransformStatus {
	st.State = shownState(st.State)
	if st.LastErrorClass != "" {
		st.LastErrorClass = string(delivery.ShownClass(st.LastErrorClass))
	}
	skipped := make(map[string]uint64, len(st.Skipped))
	for _, reason := range slices.Sorted(maps.Keys(st.Skipped)) {
		word := string(delivery.ShownClass(reason))
		if _, kept := skipped[word]; !kept && len(skipped) == maxTransformReasons {
			continue
		}
		skipped[word] += st.Skipped[reason]
	}
	st.Skipped = skipped
	return st
}

// transformToWire returns the answer of TransformStatus, as it may be shown.
func transformToWire(st ports.TransformStatus) *nodev1.TransformStatusResponse {
	st = shownTransform(st)
	out := &nodev1.TransformDelivery{
		Bucket: st.Bucket, State: st.State, Pending: st.Pending, OldestPendingUnix: unixOf(st.OldestPendingAt),
		LastSuccessUnix: unixOf(st.LastSuccessAt), Copied: st.Copied, Already: st.Already, Failed: st.Failed, Lost: st.Lost,
		LastErrorClass: st.LastErrorClass,
	}
	for _, reason := range slices.Sorted(maps.Keys(st.Skipped)) {
		out.Skipped = append(out.Skipped, &nodev1.TransformSkipped{Reason: reason, Count: st.Skipped[reason]})
	}
	return &nodev1.TransformStatusResponse{Status: out}
}

// transformFromWire reads the answer of TransformStatus, whatever the node
// that sent it put in it: the status of the bucket asked about, with a word
// where a word belongs and at most maxTransformReasons reasons. An answer
// about another bucket, or none, is no answer.
func transformFromWire(leaderID, asked string, resp *nodev1.TransformStatusResponse) (ports.TransformStatus, error) {
	t := resp.GetStatus()
	if t == nil || t.GetBucket() != asked {
		return ports.TransformStatus{}, fmt.Errorf("%w: node %s answered about another bucket", domain.ErrInvalidArgument, leaderID)
	}
	st := ports.TransformStatus{
		Bucket: asked, State: t.GetState(), Pending: t.GetPending(), OldestPendingAt: timeOf(t.GetOldestPendingUnix()),
		LastSuccessAt: timeOf(t.GetLastSuccessUnix()), Copied: t.GetCopied(), Already: t.GetAlready(), Failed: t.GetFailed(),
		Lost: t.GetLost(), LastErrorClass: t.GetLastErrorClass(), Skipped: map[string]uint64{},
	}
	for i, s := range t.GetSkipped() {
		if i == maxTransformReasons {
			break
		}
		st.Skipped[s.GetReason()] += s.GetCount()
	}
	return shownTransform(st), nil
}

// errTransformStatusFailed is the message of an answer of a node that could
// not say how the transformations of a bucket stand: why is in its codes and
// in its log.
var errTransformStatusFailed = errors.New("this node could not say how the transformations stand")

// TransformStatus implements nodev1.NodeServiceServer: how the name
// transformations of a bucket stand, as this node - when it leads the
// metadata group - has them (ServerConfig.Transforms). A node that does not
// lead answers with the error "not_leader", one that knows of no rules of
// the bucket with "entity_not_found". Like every call it has passed the
// authorizer first.
//
// A node that was given no source answers as a release without the call
// does - the RPC fails with UNIMPLEMENTED - so that a node that asks reads
// "cannot be asked". What is sent is a word where a word belongs, never the
// text of an error or a key.
func (s *Server) TransformStatus(ctx context.Context, req *nodev1.TransformStatusRequest) (*nodev1.TransformStatusResponse, error) {
	if s.cfg.Transforms == nil {
		return nil, status.Error(codes.Unimplemented, "the status of transformations is not served by this node")
	}
	name := req.GetBucket()
	if err := bucket.ValidateName(name); err != nil {
		// No bucket can have the name: none has transformations.
		err = fmt.Errorf("%w: no bucket of that name has transformations", domain.ErrEntityNotFound)
		return &nodev1.TransformStatusResponse{Error: toWire(err)}, nil
	}
	st, err := s.cfg.Transforms.TransformStatus(ctx, name)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, status.FromContextError(ctxErr).Err()
		}
		if !errors.Is(err, domain.ErrNotLeader) && !errors.Is(err, domain.ErrEntityNotFound) && s.cfg.Logger != nil {
			s.cfg.Logger.WarnContext(ctx, "the status of transformations could not be read for another node", slog.Any("error", err))
		}
		return &nodev1.TransformStatusResponse{Error: &nodev1.Error{Codes: domain.Codes(err), Message: errTransformStatusFailed.Error()}}, nil
	}
	st.Bucket = name
	return transformToWire(st), nil
}

// TransformStatus asks the node that leads the metadata group, leaderID, how
// the name transformations of a bucket stand. What it answers is taken as
// transformFromWire takes it.
//
// The error wraps domain.ErrEntityNotFound when the bucket has no
// transformations, domain.ErrNotSupported when the node's release has no
// such call, context.DeadlineExceeded when it was reached and did not answer
// in the time of ctx, domain.ErrUnavailable when it could not be reached or
// does not lead, and none of them when it was reached and could not say.
func (c *Client) TransformStatus(ctx context.Context, leaderID, bucketName string) (ports.TransformStatus, error) {
	conn, err := c.ready(ctx, leaderID)
	if err != nil {
		return ports.TransformStatus{}, fmt.Errorf("noderpc.TransformStatus: %w", err)
	}
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	resp, err := nodev1.NewNodeServiceClient(conn).TransformStatus(ctx, &nodev1.TransformStatusRequest{Bucket: bucketName})
	if err != nil {
		return ports.TransformStatus{}, fmt.Errorf("noderpc.TransformStatus: %w", settingsCallError(leaderID, err))
	}
	if err := fromWire(leaderID, resp.GetError()); err != nil {
		if errors.Is(err, domain.ErrNotLeader) {
			// The leader that was asked has stepped down: there is no
			// answer until the next one is found.
			return ports.TransformStatus{}, fmt.Errorf("noderpc.TransformStatus: %w: %w", domain.ErrUnavailable, err)
		}
		return ports.TransformStatus{}, fmt.Errorf("noderpc.TransformStatus: %w", err)
	}
	st, err := transformFromWire(leaderID, bucketName, resp)
	if err != nil {
		return ports.TransformStatus{}, fmt.Errorf("noderpc.TransformStatus: %w", err)
	}
	return st, nil
}
