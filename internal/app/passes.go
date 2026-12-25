package app

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/iam"
)

// Tracker follows as activities what is not a bulk deletion (PLAN Goal AG):
// the node's own background work, a pass at a time, and each upload. What it
// begins is shown in Settings > Platform > Activities with its threads and
// connections, and can be stopped there.
type Tracker interface {
	// BeginService begins a pass of the node's own work. The context it
	// returns ends when the pass is stopped.
	BeginService(ctx context.Context, kind activity.Kind, bucket string) (context.Context, *Pass)
	// BeginUpload begins an upload of a caller. The context it returns is
	// the request's without its end - an upload whose bytes have all
	// arrived is committed when the client has gone - and ends when the
	// upload is stopped. abort, when not nil, ends a read of the body the
	// client has stopped sending: it is called when the upload is stopped.
	// The pass is nil for what is not a user's or the root key's: the
	// node's own services, a caller who is anonymous.
	BeginUpload(ctx context.Context, principal iam.Principal, bucket string, size int64, abort func()) (context.Context, *Pass)
}

// Pass is one activity a Tracker began. Its methods do nothing on a nil Pass.
type Pass struct {
	s       *ActivityService
	r       *run
	service bool
	ended   atomic.Bool
	// begun is when the pass began, and waited how long its items have
	// waited for the foreground, in nanoseconds: a pass waits at most half
	// its time, so that the node's own work goes on at half its speed or
	// more however busy the node is.
	begun  time.Time
	waited atomic.Int64
	// unhook ends the upload's abort hook, so that an upload that ends
	// does not abort its connection's next request.
	unhook func() bool
}

// Item begins one item of a pass of the node's own work: it first gives way
// to the foreground (Governor.Yield), then counts the item in flight until
// done is called with whether it failed. The error is the context's.
func (p *Pass) Item(ctx context.Context) (done func(failed bool), err error) {
	if p == nil {
		return func(bool) {}, ctx.Err()
	}
	if time.Duration(p.waited.Load()) <= time.Since(p.begun)/2 {
		start := time.Now()
		err := p.s.cfg.Governor.Yield(ctx)
		p.waited.Add(int64(time.Since(start)))
		if err != nil {
			return func(bool) {}, err
		}
	} else if err := ctx.Err(); err != nil {
		return func(bool) {}, err
	}
	p.r.conns.Add(1)
	p.s.cfg.Governor.connections.Add(1)
	var once atomic.Bool
	return func(failed bool) {
		if !once.CompareAndSwap(false, true) {
			return
		}
		p.s.cfg.Governor.connections.Add(-1)
		p.r.conns.Add(-1)
		p.r.mu.Lock()
		p.r.a.Listed++
		if failed {
			p.r.a.Refuse("failed")
		} else {
			p.r.a.Deleted++
		}
		p.r.mu.Unlock()
	}, nil
}

// track begins a pass of kind with tracker, when there is one.
func track(ctx context.Context, tracker Tracker, kind activity.Kind) (context.Context, *Pass) {
	if tracker == nil {
		return ctx, nil
	}
	return tracker.BeginService(ctx, kind, "")
}

// passError is how a pass of a backup or a restore ends: one another node
// took over, or that ended, is done here; one stopped ends with ctx's error.
func passError(ctx context.Context, err error) error {
	switch {
	case err == nil, errors.Is(err, backup.ErrNotHolder), errors.Is(err, backup.ErrEnded):
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	}
	return err
}

// Dealt counts one item dealt with outside Item: a version a backup or a
// restore took care of.
func (p *Pass) Dealt() {
	if p == nil {
		return
	}
	p.r.mu.Lock()
	p.r.a.Listed++
	p.r.a.Deleted++
	p.r.mu.Unlock()
}

// Bytes counts bytes moved.
func (p *Pass) Bytes(n int64) {
	if p == nil || n <= 0 {
		return
	}
	p.r.mu.Lock()
	p.r.a.Bytes += n
	p.r.mu.Unlock()
}

// End ends the pass: done when err is nil, otherwise failed with the kind
// of error - or as it was stopped, when it was. Only the first call counts.
func (p *Pass) End(ctx context.Context, err error) {
	if p == nil || !p.ended.CompareAndSwap(false, true) {
		return
	}
	if p.unhook != nil {
		p.unhook()
	}
	switch {
	case err == nil:
	case errors.Is(err, context.Canceled) && p.r.ctx.Err() != nil:
		// Stopped: the stop said how it ends.
		p.r.mu.Lock()
		p.r.keep = true
		p.r.mu.Unlock()
	default:
		p.r.mu.Lock()
		p.r.keep = serverSide(err)
		p.r.mu.Unlock()
		p.r.stop(activity.StateFailed, errorKind(err), "")
	}
	if p.service {
		p.r.threads.Add(-1)
		p.s.cfg.Governor.threads.Add(-1)
	} else {
		p.r.threads.Add(-1)
		p.r.conns.Add(-1)
	}
	p.s.finish(ctx, p.r)
}

// countedUpload counts the bytes of an upload as they are read.
type countedUpload struct {
	io.Reader
	pass *Pass
}

func (c *countedUpload) Read(b []byte) (int, error) {
	n, err := c.Reader.Read(b)
	c.pass.Bytes(int64(n))
	return n, err
}

// BeginService implements Tracker.
func (s *ActivityService) BeginService(ctx context.Context, kind activity.Kind, bucket string) (context.Context, *Pass) {
	pass, cancel := context.WithCancel(ctx)
	r := s.track(pass, cancel, kind, activity.Initiator{Via: activity.ViaService, Service: string(kind)}, bucket, -1)
	if r == nil {
		return ctx, nil
	}
	ctx = pass
	r.threads.Store(1)
	s.cfg.Governor.threads.Add(1)
	return ctx, &Pass{s: s, r: r, service: true, begun: time.Now()}
}

// BeginUpload implements Tracker.
func (s *ActivityService) BeginUpload(ctx context.Context, principal iam.Principal, bucket string, size int64, abort func()) (context.Context, *Pass) {
	var initiator activity.Initiator
	switch {
	case principal.Service != "" || principal.NodeID != "":
		return ctx, nil
	case principal.Root:
		initiator = activity.Initiator{AccessKeyID: principal.AccessKeyID, Via: activity.ViaRoot}
	case principal.User == "":
		return ctx, nil
	case principal.AccessKeyID != "":
		initiator = activity.Initiator{User: principal.User, UserCreatedAt: principal.UserCreatedAt, AccessKeyID: principal.AccessKeyID, Via: activity.ViaAPIKey}
	default:
		initiator = activity.Initiator{User: principal.User, UserCreatedAt: principal.UserCreatedAt, Via: activity.ViaConsole}
	}
	upload, cancel := context.WithCancel(context.WithoutCancel(ctx))
	if size < 0 {
		size = -1
	}
	r := s.track(upload, cancel, activity.KindUpload, initiator, bucket, size)
	if r == nil {
		return ctx, nil
	}
	r.threads.Store(1)
	r.conns.Store(1)
	pass := &Pass{s: s, r: r}
	if abort != nil {
		pass.unhook = context.AfterFunc(upload, abort)
	}
	return upload, pass
}

// track records an activity that runs from the moment it is made, outside
// the queue and the limits of deletions; nil when the node is stopping.
func (s *ActivityService) track(ctx context.Context, cancel context.CancelFunc, kind activity.Kind, initiator activity.Initiator, bucket string, bytesTotal int64) *run {
	id, err := activity.NewID(s.cfg.Entropy)
	if err != nil {
		cancel()
		return nil
	}
	now := s.cfg.Clock.Now().UTC()
	r := &run{
		a: activity.Activity{
			ID: id, Node: s.cfg.NodeID, Kind: kind, Bucket: bucket, Initiator: initiator, State: activity.StateRunning,
			CreatedAt: now, StartedAt: now, Total: -1, BytesTotal: bytesTotal,
		},
		turn: make(chan struct{}), done: make(chan struct{}), ctx: ctx, cancel: cancel,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		cancel()
		return nil
	}
	s.runs[id] = r
	return r
}

// trackerBox holds a Tracker for an atomic pointer.
type trackerBox struct{ Tracker }

// tracked is a Tracker set once the activities exist, read by what began
// before them.
type tracked struct {
	p atomic.Pointer[trackerBox]
}

// set gives the tracker.
func (t *tracked) set(tr Tracker) {
	if tr == nil {
		t.p.Store(nil)
		return
	}
	t.p.Store(&trackerBox{tr})
}

// beginService begins a pass, or returns ctx and no pass without a tracker.
func (t *tracked) beginService(ctx context.Context, kind activity.Kind, bucket string) (context.Context, *Pass) {
	if box := t.p.Load(); box != nil {
		return box.BeginService(ctx, kind, bucket)
	}
	return ctx, nil
}

// beginUpload begins an upload, or returns ctx and no pass without a tracker.
func (t *tracked) beginUpload(ctx context.Context, principal iam.Principal, bucket string, size int64, abort func()) (context.Context, *Pass) {
	if box := t.p.Load(); box != nil {
		return box.BeginUpload(ctx, principal, bucket, size, abort)
	}
	return ctx, nil
}

type passKey struct{}

// withPass carries a pass to the items of the work it is of.
func withPass(ctx context.Context, p *Pass) context.Context {
	if p == nil {
		return ctx
	}
	return context.WithValue(ctx, passKey{}, p)
}

// passOf is the pass ctx carries, or nil.
func passOf(ctx context.Context) *Pass {
	p, _ := ctx.Value(passKey{}).(*Pass)
	return p
}

// serverSide reports whether an upload failed for a reason of the server's -
// a store, a drive, a key or the node not there - rather than of its client:
// a refusal, a bad digest, a quota, a body that did not come. Only the first
// is kept to be seen among the activities.
func serverSide(err error) bool {
	for _, cause := range []error{
		domain.ErrUnavailable, domain.ErrIntegrity, domain.ErrInsufficientDrives, domain.ErrKeyUnavailable,
		domain.ErrOutcomeUnknown, domain.ErrNotLeader, domain.ErrShuttingDown, domain.ErrDriveOffline, context.DeadlineExceeded,
	} {
		if errors.Is(err, cause) {
			return true
		}
	}
	return false
}
