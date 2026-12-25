package noderpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	nodev1 "github.com/albievan/cactusfs/internal/adapters/noderpc/nodev1/cactusfs/node/v1"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/ports"
)

// The test of a target (ADR-0056): only the node that leads the metadata
// group delivers, so any other node asks it to test, as it asks how delivery
// stands.

// maxTestCaller bounds the name of who asked for a test, either way.
const maxTestCaller = 256

// maxTestTook bounds how long a node that leads may say a test took.
const maxTestTook = time.Hour

// maxRetryAfter bounds how long a node that leads may say to wait before a
// test is asked again: a node that says more is not believed beyond it.
const maxRetryAfter = time.Hour

// errTargetTestFailed is the message of an answer of a node that could not
// test: why is in its codes and in its log.
var errTargetTestFailed = errors.New("this node could not test the target")

// shownTargetTest returns what came of a test as it may cross the wire or be
// handed on: a result and a class that are words, an ID that is a test's,
// and a time that is not below zero.
func shownTargetTest(t ports.TargetTest) ports.TargetTest {
	if t.Result != delivery.TestOK {
		t.Result = delivery.TestFailed
		if t.Class = delivery.ShownClass(string(t.Class)); t.Class == delivery.ClassNone {
			t.Class = delivery.ClassInternal
		}
	} else {
		t.Class = delivery.ClassNone
	}
	if !delivery.ValidTestID(t.TestID) {
		t.TestID = ""
	}
	t.Took = max(t.Took, 0)
	return t
}

// TestTarget implements nodev1.NodeServiceServer: this node - when it leads
// the metadata group - tests the target named (ServerConfig.Tester). A node
// that does not lead answers with the error "not_leader"; past its bounds
// with "too_many_requests" and how long to wait. Like every call it has
// passed the authorizer first: the node that asked authorized its caller.
//
// A node that was given no tester answers as a release without the call
// does - the RPC fails with UNIMPLEMENTED. What is sent is a word where a
// word belongs: never the endpoint or the text of an error.
func (s *Server) TestTarget(ctx context.Context, req *nodev1.TestTargetRequest) (*nodev1.TestTargetResponse, error) {
	if s.cfg.Tester == nil {
		return nil, status.Error(codes.Unimplemented, "the test of a target is not served by this node")
	}
	name, caller := req.GetTarget(), req.GetCaller()
	if err := delivery.ValidateTargetName(name); err != nil {
		// No target can have the name.
		return &nodev1.TestTargetResponse{Error: toWire(fmt.Errorf("%w: no target of that name", domain.ErrEntityNotFound))}, nil
	}
	if caller == "" || len(caller) > maxTestCaller {
		return &nodev1.TestTargetResponse{Error: toWire(fmt.Errorf("%w: who asked is 1 to %d bytes", domain.ErrInvalidArgument, maxTestCaller))}, nil
	}
	result, err := s.cfg.Tester.TestTarget(ctx, name, caller)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, status.FromContextError(ctxErr).Err()
		}
		quiet := errors.Is(err, domain.ErrNotLeader) || errors.Is(err, domain.ErrEntityNotFound) || errors.Is(err, domain.ErrTooManyRequests) ||
			errors.Is(err, domain.ErrInvalidArgument)
		if !quiet && s.cfg.Logger != nil {
			s.cfg.Logger.WarnContext(ctx, "a target could not be tested for another node", slog.Any("error", err))
		}
		out := &nodev1.TestTargetResponse{Error: &nodev1.Error{Codes: domain.Codes(err), Message: errTargetTestFailed.Error()}}
		var limited *ports.ThrottledError
		if errors.As(err, &limited) {
			out.RetryAfterSeconds = int64(min(max(limited.RetryAfter, time.Second), maxRetryAfter) / time.Second)
		}
		return out, nil
	}
	result = shownTargetTest(result)
	return &nodev1.TestTargetResponse{
		Result: string(result.Result), Class: string(result.Class), TestId: result.TestID, TookMs: result.Took.Milliseconds(),
	}, nil
}

// TestTarget asks the node that leads the metadata group, leaderID, to test
// the target named for caller. What it answers is taken as shownTargetTest
// has it, whatever the node sent.
//
// The error wraps domain.ErrNotSupported when the node's release has no such
// call, context.DeadlineExceeded when it was reached and did not answer in
// the time of ctx, domain.ErrUnavailable when it could not be reached or does
// not lead, domain.ErrTooManyRequests - a *ports.ThrottledError - past its
// bounds, and what the node said otherwise (domain.ErrEntityNotFound,
// domain.ErrInvalidArgument).
func (c *Client) TestTarget(ctx context.Context, leaderID, target, caller string) (ports.TargetTest, error) {
	conn, err := c.ready(ctx, leaderID)
	if err != nil {
		return ports.TargetTest{}, fmt.Errorf("noderpc.TestTarget: %w", err)
	}
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	resp, err := nodev1.NewNodeServiceClient(conn).TestTarget(ctx, &nodev1.TestTargetRequest{Target: target, Caller: caller})
	if err != nil {
		return ports.TargetTest{}, fmt.Errorf("noderpc.TestTarget: %w", settingsCallError(leaderID, err))
	}
	if err := fromWire(leaderID, resp.GetError()); err != nil {
		switch {
		case errors.Is(err, domain.ErrNotLeader):
			return ports.TargetTest{}, fmt.Errorf("noderpc.TestTarget: %w: %w", domain.ErrUnavailable, err)
		case errors.Is(err, domain.ErrTooManyRequests):
			seconds := min(max(resp.GetRetryAfterSeconds(), 1), int64(maxRetryAfter/time.Second))
			wait := time.Duration(seconds) * time.Second
			return ports.TargetTest{}, fmt.Errorf("noderpc.TestTarget: %w", &ports.ThrottledError{What: "tests on the node that leads", RetryAfter: wait})
		}
		return ports.TargetTest{}, fmt.Errorf("noderpc.TestTarget: %w", err)
	}
	return shownTargetTest(ports.TargetTest{
		Result: delivery.TestResult(resp.GetResult()), Class: delivery.Class(resp.GetClass()), TestID: resp.GetTestId(),
		Took: time.Duration(min(max(resp.GetTookMs(), 0), int64(maxTestTook/time.Millisecond))) * time.Millisecond,
	}), nil
}
