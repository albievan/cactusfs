package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// ActivityObjects is what an activity does its work with: the object use
// cases, each called as the activity's initiator.
type ActivityObjects interface {
	Delete(ctx context.Context, principal iam.Principal, in DeleteInput) (DeleteOutput, error)
	List(ctx context.Context, principal iam.Principal, bucketName string, opts object.ListOptions) (object.ListPage, error)
	// Newest is how a resumed deletion tells a key it deleted before - its
	// newest version gone, or a delete marker - from one still there. It is
	// judged as the delete of the key is.
	Newest(ctx context.Context, principal iam.Principal, bucketName, key string) (object.Version, error)
}

// ActivityIdentities finds the initiator of an activity again, as it is now.
type ActivityIdentities interface {
	ResolveIdentity(ctx context.Context, accessKeyID string) (iam.Identity, error)
	ResolveUser(ctx context.Context, name string) (iam.Identity, error)
}

// ActivitySessions reads the mark a change of password or a revocation
// leaves among the sessions.
type ActivitySessions interface {
	GetSession(ctx context.Context, tokenHash string) (ports.Session, error)
}

// The timing of activities.
const (
	// DefaultActivityRefresh is how often a running activity finds its
	// initiator again.
	DefaultActivityRefresh = 5 * time.Second
	// activityItemTimeout bounds one delete: it is let finish when the
	// activity is stopped, so that none is left with an outcome nobody knows.
	// It is shorter than a node waits for its activities when it stops
	// (ActivityService.Close), so that none is left running then.
	activityItemTimeout = 20 * time.Second
	// activityNodeTimeout bounds the question to another node.
	activityNodeTimeout = 5 * time.Second
	// activityQueue is how many keys wait for a worker.
	activityQueue = 256
)

// ActivityServiceConfig is what an ActivityService needs.
type ActivityServiceConfig struct {
	// NodeID is this node.
	NodeID   string
	Objects  ActivityObjects
	Authz    ports.Authorizer
	IAM      ActivityIdentities
	Sessions ActivitySessions
	Governor *Governor
	// Auditor, when not nil, records the start, the stop and the end.
	Auditor *Auditor
	Clock   ports.Clock
	// Entropy must be a cryptographically secure random source.
	Entropy io.Reader
	Logger  *slog.Logger
	// Peers asks the other nodes and Nodes names them; either nil is a
	// node that knows only its own activities.
	Peers ports.ActivityPeers
	Nodes func(ctx context.Context) ([]string, error)
	// Refresh is how often a running activity finds its initiator again;
	// 0 is DefaultActivityRefresh.
	Refresh time.Duration
	// Store keeps the deletions that survive their node (ADR-0041); nil, or
	// a cluster below level 10, keeps them in memory only. RootKey gives
	// the access key ID of the root key, for a deletion of root's that is
	// resumed.
	Store   ports.ActivityStore
	RootKey func(ctx context.Context) (string, error)
	// Transforms applies the rules of a Run now, and TransformRules reads
	// them (transformrun.go); either nil is a node that runs none.
	Transforms     TransformApplier
	TransformRules TransformRules
}

// ActivityService runs the background work callers start - bulk deletions -
// and lists and stops it (PLAN Goal AG, ADR-0040). An activity is held in
// the memory of this node and goes on after the request that started it has
// been answered, whatever the caller does then. Each object is deleted as
// the initiator, so the authorizer judges every one, and the initiator is
// found again every Refresh: a revoked key or a disabled user stops it.
type ActivityService struct {
	cfg ActivityServiceConfig

	mu      sync.Mutex
	runs    map[string]*run
	running int
	queue   []*run
	closed  bool
	wg      sync.WaitGroup
}

// run is an activity and what running it needs.
type run struct {
	mu        sync.Mutex
	a         activity.Activity
	principal iam.Principal
	keys      []string
	// end is the final state asked for by a stop, or empty.
	end activity.State
	// started says that it was given its turn: it counts among the running.
	started bool
	// keep says that a finished upload is remembered: it was stopped, or
	// failed for a reason of the server's, not its client's.
	keep bool
	// turn is closed when it may run; done when it has ended.
	turn, done chan struct{}

	// ctx ends when it is stopped; it is derived from the context of the
	// request that started it, without that request's end.
	ctx    context.Context
	cancel context.CancelFunc

	threads, conns atomic.Int64

	// Of a stored deletion (ADR-0041): durable says it is one, resumed that
	// it was taken from the store, epoch the claim it holds; lost that
	// another node took it over, closing that the node stops and leaves it
	// to be resumed. mark follows the run of finished keys a checkpoint
	// stores, and checkpointed when the last was taken (Unix nanoseconds).
	// keysStart and listAfter are where a resumed run goes on from.
	durable, resumed, lost, closing bool
	epoch                           uint64
	mark                            *watermark
	checkpointed                    atomic.Int64
	keysStart                       int
	listAfter                       string
	// notAfter, for a resumed delete-all, is when it started: what was
	// written later is not its to delete.
	notAfter time.Time
	// transform is what a KindTransformRun applies (transformrun.go).
	transform *transformJob
}

// NewActivityService returns an ActivityService.
func NewActivityService(cfg ActivityServiceConfig) *ActivityService {
	if cfg.Refresh <= 0 {
		cfg.Refresh = DefaultActivityRefresh
	}
	return &ActivityService{cfg: cfg, runs: make(map[string]*run)}
}

// DeletionInput is a bulk deletion as a caller asks for it: Keys, or All
// with an optional Prefix.
type DeletionInput struct {
	Bucket string
	Keys   []string
	All    bool
	Prefix string
}

// StartDeletion starts deleting objects in the background and returns the
// activity as it stands. The caller must be allowed to delete the first key,
// or for All to list the bucket under the prefix, before anything is made.
func (s *ActivityService) StartDeletion(ctx context.Context, principal iam.Principal, in DeletionInput) (ActivityView, error) {
	a, err := s.startDeletion(ctx, principal, in)
	if err != nil {
		return ActivityView{}, fmt.Errorf("activity.StartDeletion: %w", err)
	}
	stop, err := s.cfg.Authz.Allowed(ctx, s.request(principal, iam.ActionCancelActivity, a))
	if err != nil {
		return ActivityView{}, fmt.Errorf("activity.StartDeletion: %w", err)
	}
	return ActivityView{Activity: a, MayCancel: stop}, nil
}

func (s *ActivityService) startDeletion(ctx context.Context, principal iam.Principal, in DeletionInput) (activity.Activity, error) {
	switch {
	case in.All == (len(in.Keys) > 0):
		return activity.Activity{}, fmt.Errorf("%w: name keys, or ask for all, not both and not neither", domain.ErrInvalidArgument)
	case len(in.Keys) > activity.MaxKeysPerRequest:
		return activity.Activity{}, fmt.Errorf("%w: at most %d keys in one request", domain.ErrInvalidArgument, activity.MaxKeysPerRequest)
	case !in.All && in.Prefix != "":
		return activity.Activity{}, fmt.Errorf("%w: a prefix goes with all", domain.ErrInvalidArgument)
	}
	kind := activity.KindDeleteKeys
	first := iam.Request{Principal: principal, Action: iam.ActionDeleteObject, Resource: iam.Resource{Bucket: in.Bucket}}
	if in.All {
		kind = activity.KindDeleteAll
		first.Action, first.ListPrefix = iam.ActionListBucket, in.Prefix
	} else {
		for _, key := range in.Keys {
			if err := object.ValidateKey(key); err != nil {
				return activity.Activity{}, err
			}
		}
		first.Resource.Key = in.Keys[0]
	}
	if err := s.cfg.Authz.Authorize(ctx, first); err != nil {
		return activity.Activity{}, err
	}
	initiator, err := s.initiatorOf(ctx, principal)
	if err != nil {
		return activity.Activity{}, err
	}
	id, err := activity.NewID(s.cfg.Entropy)
	if err != nil {
		return activity.Activity{}, err
	}
	now := s.cfg.Clock.Now().UTC()
	r := &run{
		a: activity.Activity{
			ID: id, Node: s.cfg.NodeID, Kind: kind, Bucket: in.Bucket, Prefix: in.Prefix, Initiator: initiator,
			State: activity.StateQueued, CreatedAt: now, Total: -1,
		},
		principal: principal, keys: slices.Clone(in.Keys), turn: make(chan struct{}), done: make(chan struct{}),
		mark: newWatermark(0, "", 0, 0, nil),
	}
	if !in.All {
		r.a.Total, r.a.Listed = int64(len(in.Keys)), int64(len(in.Keys))
	}
	// The activity is not the request's: it goes on when the request ends,
	// with the request's values (its ID, for the logs).
	base := context.WithoutCancel(ctx)
	r.ctx, r.cancel = context.WithCancel(base)

	// At level 10 it is stored, and resumes when this node stops (ADR-0041).
	durable := s.durableNow(ctx)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		r.cancel()
		return activity.Activity{}, fmt.Errorf("%w: the node is stopping", domain.ErrShuttingDown)
	}
	mine, all := 0, 0
	for _, other := range s.runs {
		if other.state().Final() {
			continue
		}
		all++
		if activity.SameInitiator(other.a.Initiator, initiator) {
			mine++
		}
	}
	if mine >= activity.MaxPerInitiator || all >= activity.MaxPerNode {
		s.mu.Unlock()
		r.cancel()
		return activity.Activity{}, fmt.Errorf("%w: as many deletions are under way as may be", domain.ErrTooManyRequests)
	}
	// Its place is taken now, so that starts at once keep to the limits;
	// it is given its turn once it is stored.
	s.runs[id] = r
	s.mu.Unlock()
	if durable {
		if err := s.store(ctx, r); err != nil {
			s.mu.Lock()
			delete(s.runs, id)
			s.mu.Unlock()
			r.cancel()
			// Its record may yet be applied, asked to stop: the attempt is
			// recorded either way.
			s.audit(ctx, principal, iam.ActionDeleteObject, iam.Resource{Bucket: in.Bucket}, audit.Failed,
				map[string]string{"operation": "StartDeletion", "activity": id, "reason": errorKind(err)})
			return activity.Activity{}, err
		}
	}
	s.mu.Lock()
	if s.closed {
		delete(s.runs, id)
		s.mu.Unlock()
		r.cancel()
		if !r.durable {
			return activity.Activity{}, fmt.Errorf("%w: the node is stopping", domain.ErrShuttingDown)
		}
		// Stored: this node resumes it when it starts again, or another
		// once its lease runs out. It was started.
		snapshot := r.snapshot()
		s.auditStart(ctx, principal, in, id)
		return snapshot, nil
	}
	s.prune(now)
	snapshot := r.snapshot()
	s.queue = append(s.queue, r)
	s.wg.Go(func() { s.execute(base, r) })
	s.startQueued()
	s.mu.Unlock()
	s.auditStart(ctx, principal, in, id)
	return snapshot, nil
}

// auditStart records the start of a deletion.
func (s *ActivityService) auditStart(ctx context.Context, principal iam.Principal, in DeletionInput, id string) {
	details := map[string]string{"operation": "StartDeletion", "activity": id}
	if in.All {
		details["all"], details["prefix"] = "true", in.Prefix
	} else {
		details["keys"] = strconv.Itoa(len(in.Keys))
	}
	s.audit(ctx, principal, iam.ActionDeleteObject, iam.Resource{Bucket: in.Bucket}, audit.Succeeded, details)
}

// initiatorOf names who starts an activity.
func (s *ActivityService) initiatorOf(ctx context.Context, p iam.Principal) (activity.Initiator, error) {
	return initiatorFor(ctx, s.cfg.IAM, p)
}

// initiatorFor names a principal as an initiator: a user by a console
// session or by an API key, or the root key. Anyone else - a node's
// service, an anonymous caller - is refused with domain.ErrAccessDenied:
// only a user or the root key starts an activity or owns transformations.
func initiatorFor(ctx context.Context, identities ActivityIdentities, p iam.Principal) (activity.Initiator, error) {
	switch {
	case p.Root:
		return activity.Initiator{AccessKeyID: p.AccessKeyID, Via: activity.ViaRoot}, nil
	case p.User == "" || p.Service != "" || p.NodeID != "":
		return activity.Initiator{}, fmt.Errorf("%w: only a user or the root key starts an activity", domain.ErrAccessDenied)
	case p.AccessKeyID != "":
		identity, err := identities.ResolveIdentity(ctx, p.AccessKeyID)
		if err != nil {
			return activity.Initiator{}, err
		}
		return activity.Initiator{User: p.User, UserCreatedAt: identity.User.CreatedAt, AccessKeyID: p.AccessKeyID, Via: activity.ViaAPIKey}, nil
	default:
		return activity.Initiator{User: p.User, UserCreatedAt: p.UserCreatedAt, Via: activity.ViaConsole}, nil
	}
}

// startQueued gives their turn to what waits while fewer than
// MaxRunningPerNode run; one stopped while it waited is passed over, and its
// runner ends it. s.mu is held.
func (s *ActivityService) startQueued() {
	for len(s.queue) > 0 && s.running < activity.MaxRunningPerNode {
		r := s.queue[0]
		s.queue = s.queue[1:]
		r.mu.Lock()
		waiting := r.end == "" && r.a.State == activity.StateQueued
		if waiting {
			r.started = true
		}
		r.mu.Unlock()
		if waiting {
			s.running++
			close(r.turn)
		}
	}
}

// share is how many workers each running activity may have now.
func (s *ActivityService) share() int {
	s.mu.Lock()
	running := s.running
	s.mu.Unlock()
	return s.cfg.Governor.Share(running)
}

// execute waits for the activity's turn and runs it to its end. ctx is the
// context of the request that started it, without that request's end.
func (s *ActivityService) execute(ctx context.Context, r *run) {
	select {
	case <-r.turn:
	case <-r.ctx.Done():
	}
	r.mu.Lock()
	if !r.started || r.end != "" {
		// Stopped before, or as, its turn came: it begins nothing.
		r.mu.Unlock()
		s.finish(ctx, r)
		return
	}
	r.a.State, r.a.StartedAt = activity.StateRunning, s.cfg.Clock.Now().UTC()
	r.mu.Unlock()

	items := make(chan item, activityQueue)
	produced := make(chan struct{})
	go func() {
		defer close(produced)
		defer close(items)
		s.produce(ctx, r, items)
	}()

	exited := make(chan struct{}, 1)
	var workers sync.WaitGroup
	tick := time.NewTicker(s.cfg.Refresh)
	defer tick.Stop()
	// A stored deletion checkpoints every CheckpointEvery, or sooner once
	// CheckpointObjects have finished; it is looked at every second.
	var checkpoints <-chan time.Time
	if r.durable {
		every := time.NewTicker(time.Second)
		defer every.Stop()
		checkpoints = every.C
	}
	done, finished := r.ctx.Done(), produced
	for {
		// What wakes the loop when the budget changes is taken before the
		// share is read, so that no change between the two is missed.
		changed := s.cfg.Governor.Changed()
		// Workers are made while there is work for them: keys to come, or
		// keys waiting.
		pending := finished != nil || len(items) > 0
		if r.ctx.Err() == nil && pending {
			for want := s.share(); int(r.threads.Load()) < want; {
				r.threads.Add(1)
				s.cfg.Governor.threads.Add(1)
				workers.Go(func() { s.work(ctx, r, items, exited) })
			}
		}
		if r.threads.Load() == 0 && (!pending || r.ctx.Err() != nil) {
			break
		}
		select {
		case <-changed:
		case <-exited:
		case <-tick.C:
			if err := s.refresh(ctx, r); err != nil {
				r.stop(activity.StateFailed, err.Error(), "")
			}
		case <-checkpoints:
			since := s.cfg.Clock.Now().Sub(time.Unix(0, r.checkpointed.Load()))
			if since >= activity.CheckpointEvery || r.mark.pending() >= activity.CheckpointObjects {
				s.checkpoint(ctx, r)
			}
		case <-done:
			done = nil
		case <-finished:
			finished = nil
		}
	}
	workers.Wait()
	<-produced
	s.finish(ctx, r)
}

// produce hands the activity's keys to its workers: those it was given, or
// those a listing walks, a page at a time as the initiator.
func (s *ActivityService) produce(ctx context.Context, r *run, items chan<- item) {
	seq := r.mark.next
	send := func(key string, numbers map[string]*TransformNumber) bool {
		it := item{seq: seq, key: key, numbers: numbers}
		r.mark.hand(it)
		select {
		case items <- it:
			seq++
			return true
		case <-r.ctx.Done():
			return false
		}
	}
	if r.a.Kind == activity.KindDeleteKeys {
		for i := r.keysStart; i < len(r.keys); i++ {
			seq = i
			if !send(r.keys[i], nil) {
				return
			}
		}
		return
	}
	// The listing is the request's context, ended as well when the activity
	// is stopped.
	listCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-r.ctx.Done():
			cancel()
		case <-listCtx.Done():
		}
	}()
	continuation := ""
	for {
		if err := s.refresh(ctx, r); err != nil {
			r.stop(activity.StateFailed, err.Error(), "")
			return
		}
		page, err := s.cfg.Objects.List(listCtx, r.current(), r.a.Bucket, object.ListOptions{
			Prefix: r.a.Prefix, Continuation: continuation, MaxKeys: activity.MaxKeysPerRequest,
			// A resumed walk goes on after the cursor.
			StartAfter: r.listAfter,
		})
		if err != nil {
			if r.ctx.Err() == nil {
				r.stop(activity.StateFailed, "the bucket could not be listed: "+reasonOf(err), "")
			}
			return
		}
		r.mu.Lock()
		r.a.Listed += int64(len(page.Objects))
		if !page.Truncated {
			r.a.Total = r.a.Listed
		}
		r.mu.Unlock()
		// A Run now numbers the copies of the page in the order of its
		// keys before any of them is made (ADR-0049 item 5).
		numbers, ok := s.transformNumbers(listCtx, r, page.Objects)
		if !ok {
			return
		}
		// A resumed walk deletes only what was there when the deletion
		// started (ADR-0041): never what was written after it.
		newer := int64(0)
		for i, v := range page.Objects {
			if !r.notAfter.IsZero() && v.ModifiedAt.After(r.notAfter) {
				newer++
				continue
			}
			if !send(v.Key, numbers[i]) {
				return
			}
		}
		if !r.notAfter.IsZero() {
			r.mu.Lock()
			r.a.Listed -= newer
			if !page.Truncated {
				r.a.Total = r.a.Listed
			}
			r.mu.Unlock()
		}
		if !page.Truncated {
			return
		}
		continuation = page.NextContinuation
		r.listAfter = ""
	}
}

// work deletes keys until there are none, the activity stops, or the
// governor wants fewer workers.
func (s *ActivityService) work(ctx context.Context, r *run, items <-chan item, exited chan<- struct{}) {
	defer func() {
		select {
		case exited <- struct{}{}:
		default:
		}
	}()
	leave := func() {
		r.threads.Add(-1)
		s.cfg.Governor.threads.Add(-1)
	}
	for {
		// More workers than the share: this one leaves, unless another
		// leaves first and the count is down to the share.
		for {
			n := r.threads.Load()
			if int(n) <= s.share() {
				break
			}
			if r.threads.CompareAndSwap(n, n-1) {
				s.cfg.Governor.threads.Add(-1)
				return
			}
		}
		var it item
		var ok bool
		select {
		case it, ok = <-items:
		case <-r.ctx.Done():
		}
		if !ok || r.ctx.Err() != nil {
			leave()
			return
		}
		key := it.key
		// A resumed delete-keys may meet a key it deleted before its node
		// stopped: one whose newest version is gone - a delete marker in a
		// bucket that keeps versions - is not deleted again.
		if r.resumed && r.a.Kind == activity.KindDeleteKeys {
			newestCtx, cancel := context.WithTimeout(ctx, activityNodeTimeout)
			v, err := s.cfg.Objects.Newest(newestCtx, r.current(), r.a.Bucket, key)
			cancel()
			if errors.Is(err, domain.ErrObjectNotFound) || (err == nil && v.DeleteMarker) {
				r.mu.Lock()
				r.a.Deleted++
				r.mu.Unlock()
				r.mark.finish(it.seq, "")
				continue
			}
		}
		// Without a checkpoint for a while another node may soon claim the
		// deletion: nothing new is begun until one is taken (ADR-0041). It
		// is asked right before the delete, after anything that took time.
		for s.fenced(r) && r.ctx.Err() == nil {
			wait := time.NewTimer(200 * time.Millisecond)
			select {
			case <-wait.C:
			case <-r.ctx.Done():
				wait.Stop()
			}
		}
		if r.ctx.Err() != nil {
			leave()
			return
		}
		switch {
		case r.a.Kind == activity.KindTransformRun:
			s.transformOne(ctx, r, it)
			continue
		case !r.a.Kind.Deletion():
			// Nothing but a deletion deletes.
			r.stop(activity.StateFailed, "the activity is not a deletion", "")
			leave()
			return
		}
		r.conns.Add(1)
		s.cfg.Governor.connections.Add(1)
		// A delete that has begun is let finish, even when the activity is
		// stopped meanwhile: its outcome is then known and counted.
		itemCtx, cancel := context.WithTimeout(ctx, activityItemTimeout)
		_, err := s.cfg.Objects.Delete(itemCtx, r.current(), DeleteInput{Bucket: r.a.Bucket, Key: key})
		cancel()
		s.cfg.Governor.connections.Add(-1)
		r.conns.Add(-1)
		r.mu.Lock()
		refused := ""
		if err != nil {
			refused = reasonOf(err)
			r.a.Refuse(refused)
		} else {
			r.a.Deleted++
		}
		r.mu.Unlock()
		r.mark.finish(it.seq, refused)
	}
}

// refresh finds the initiator again and makes the activity act as they are
// now. The error says why the activity must stop.
func (s *ActivityService) refresh(ctx context.Context, r *run) error {
	ctx, cancel := context.WithTimeout(ctx, activityNodeTimeout)
	defer cancel()
	r.mu.Lock()
	initiator, created, old := r.a.Initiator, r.a.CreatedAt, r.principal
	r.mu.Unlock()
	if initiator.Via == activity.ViaRoot {
		return nil
	}
	fresh, err := initiatorNow(ctx, s.cfg.IAM, s.cfg.Sessions, s.cfg.Clock.Now(), initiator, created, old.Session)
	switch {
	case errors.Is(err, domain.ErrUnavailable):
		return nil // the next refresh tries again; the old principal stands
	case err != nil:
		return err
	}
	r.mu.Lock()
	r.principal = fresh
	r.mu.Unlock()
	return nil
}

// initiatorNow rebuilds a user who started something - by a console
// session or by an API key - as they are now, with their policies and a
// key's bound, under the conditions of session: never from a secret. What
// they started was started at created; a change of password or a
// revocation after it ends what a console session started. It is the one
// way an activity (ADR-0040, ADR-0041) and a transformation (ADR-0044) find
// whom they act as. An error that wraps domain.ErrUnavailable says it
// cannot be told now; any other says, in fixed words, that the initiator is
// gone: a key revoked or expired, a user removed or disabled. The root key
// is not judged here.
func initiatorNow(
	ctx context.Context, identities ActivityIdentities, sessions ActivitySessions, now time.Time,
	initiator activity.Initiator, created time.Time, session iam.Session,
) (iam.Principal, error) {
	if initiator.Via == activity.ViaAPIKey {
		identity, err := identities.ResolveIdentity(ctx, initiator.AccessKeyID)
		switch {
		case errors.Is(err, domain.ErrCredentialNotFound), errors.Is(err, domain.ErrEntityNotFound):
			return iam.Principal{}, errors.New("the API key that started it was revoked")
		case err != nil:
			return iam.Principal{}, fmt.Errorf("%w: the API key cannot be read now", domain.ErrUnavailable)
		case identity.Key.Expired(now):
			return iam.Principal{}, errors.New("the API key that started it has expired")
		case identity.User.Disabled:
			return iam.Principal{}, errors.New("the user who started it is disabled")
		case !initiator.UserCreatedAt.IsZero() && !identity.User.CreatedAt.Equal(initiator.UserCreatedAt):
			return iam.Principal{}, errors.New("the user who started it was removed")
		}
		return iam.Principal{
			AccessKeyID: identity.Key.AccessKeyID, User: identity.User.Name, UserCreatedAt: identity.User.CreatedAt,
			Policies: identity.Policies, PolicyNames: identity.PolicyNames, Boundary: identity.Key.InlinePolicy, Session: session,
		}, nil
	}
	identity, err := identities.ResolveUser(ctx, initiator.User)
	switch {
	case errors.Is(err, domain.ErrEntityNotFound):
		return iam.Principal{}, errors.New("the user who started it was removed")
	case err != nil:
		return iam.Principal{}, fmt.Errorf("%w: the user cannot be read now", domain.ErrUnavailable)
	case identity.User.Disabled:
		return iam.Principal{}, errors.New("the user who started it is disabled")
	case !initiator.UserCreatedAt.IsZero() && !identity.User.CreatedAt.Equal(initiator.UserCreatedAt):
		return iam.Principal{}, errors.New("the user who started it was removed")
	}
	// A change of password, or a revocation, ends every session of the
	// user that was there: so it ends what they started with one before
	// it. A session made after the change is not ended by it, nor is
	// what it starts.
	// Only a mark that is not there is no mark: one that cannot be read
	// may be one that ends it, and stops it until it can be. What was
	// started at the very moment of the mark, or up to
	// PasswordChangeMargin after it, is ended as a session of then is
	// (stateOf): the two times may be of two clocks.
	mark, err := sessions.GetSession(ctx, passwordChangeKey(initiator.User))
	switch {
	case errors.Is(err, domain.ErrEntityNotFound):
	case err != nil:
		return iam.Principal{}, fmt.Errorf("%w: the mark of the user's ended sessions cannot be read now", domain.ErrUnavailable)
	case mark.User == initiator.User && !created.After(mark.CreatedAt.Add(PasswordChangeMargin)):
		return iam.Principal{}, errors.New("the sessions of the user who started it were ended")
	}
	return iam.Principal{
		User: identity.User.Name, UserCreatedAt: identity.User.CreatedAt,
		Policies: identity.Policies, PolicyNames: identity.PolicyNames, Session: session,
	}, nil
}

// reasonOf says in fixed words why an object was not deleted: never its key
// or the text of the error.
func reasonOf(err error) string {
	switch {
	case errors.Is(err, domain.ErrSessionLocked), errors.Is(err, domain.ErrAccessDenied):
		return "access denied"
	case errors.Is(err, domain.ErrObjectLocked):
		return "the object is locked"
	case errors.Is(err, domain.ErrBucketNotFound):
		return "the bucket does not exist"
	case errors.Is(err, domain.ErrInvalidObjectKey), errors.Is(err, domain.ErrObjectKeyTooLong), errors.Is(err, domain.ErrInvalidArgument):
		return "the key is not valid"
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	case errors.Is(err, domain.ErrUnavailable), errors.Is(err, domain.ErrNotLeader),
		errors.Is(err, domain.ErrOutcomeUnknown), errors.Is(err, domain.ErrShuttingDown):
		return "the store was unavailable"
	default:
		return "failed"
	}
}

// current is the principal the activity acts as now.
func (r *run) current() iam.Principal {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.principal
}

func (r *run) state() activity.State {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.a.State
}

// snapshot is the activity as it stands now.
func (r *run) snapshot() activity.Activity {
	r.mu.Lock()
	defer r.mu.Unlock()
	a := r.a
	a.Refusals = slices.Clone(r.a.Refusals)
	a.Threads, a.Connections = int(r.threads.Load()), int(r.conns.Load())
	return a
}

// stop asks the activity to end in a final state: nothing more is begun,
// and what is in flight finishes. The first stop asked for is the one kept.
func (r *run) stop(end activity.State, reason, by string) {
	r.mu.Lock()
	if r.end == "" && !r.a.State.Final() {
		r.end, r.a.StopReason, r.a.CancelledBy = end, reason, by
		if end == activity.StateCancelled && r.a.State == activity.StateRunning {
			r.a.State = activity.StateCancelling
		}
	}
	r.mu.Unlock()
	r.cancel()
}

// finish records the end of an activity and gives the next one queued its
// turn. Only its runner calls it, once.
func (s *ActivityService) finish(ctx context.Context, r *run) {
	defer close(r.done)
	r.mu.Lock()
	end := r.end
	if end == "" {
		end = activity.StateDone
	}
	if r.a.State == activity.StateQueued && end == activity.StateDone {
		end = activity.StateCancelled
	}
	// A stop of one that runs goes through cancelling, as the domain has it.
	if r.a.State == activity.StateRunning && end == activity.StateCancelled {
		r.a.State = activity.StateCancelling
	}
	if err := activity.Transition(r.a.State, end); err != nil && s.cfg.Logger != nil {
		s.cfg.Logger.ErrorContext(ctx, "an activity ended by a move the domain does not allow", slog.String("activity", r.a.ID), slog.Any("error", err))
	}
	r.a.State, r.a.EndedAt = end, s.cfg.Clock.Now().UTC()
	started := r.started
	r.a.Skipped = max(0, r.a.Listed-r.a.Deleted-r.a.Failed)
	a := r.a
	principal := r.principal
	r.mu.Unlock()
	r.cancel()

	s.mu.Lock()
	if started {
		s.running--
	}
	// An upload that went well is not kept: there are many, and the object
	// says it all. One that failed or was stopped is, for a while.
	if a.Kind == activity.KindUpload && (a.State == activity.StateDone || (a.State == activity.StateFailed && !r.keep)) {
		delete(s.runs, a.ID)
	}
	r.mu.Lock()
	lost := r.lost
	r.mu.Unlock()
	if lost {
		// Another node holds it now, and shows it.
		delete(s.runs, a.ID)
	}
	s.prune(a.EndedAt)
	s.startQueued()
	s.mu.Unlock()
	if a.Kind == activity.KindTransformRun {
		s.auditTransformRunEnd(ctx, principal, a)
		return
	}
	if !a.Kind.Deletion() {
		return
	}
	if r.durable {
		s.endStored(ctx, r, a)
		if lost {
			return
		}
	}

	details := map[string]string{
		"operation": "EndDeletion", "activity": a.ID, "state": string(a.State),
		"deleted": strconv.FormatInt(a.Deleted, 10), "failed": strconv.FormatInt(a.Failed, 10),
		"skipped": strconv.FormatInt(a.Skipped, 10),
	}
	if a.StopReason != "" {
		details["reason"] = a.StopReason
	}
	outcome := audit.Succeeded
	if a.State == activity.StateFailed || a.State == activity.StateInterrupted {
		outcome = audit.Failed
	}
	s.audit(ctx, principal, iam.ActionDeleteObject, iam.Resource{Bucket: a.Bucket}, outcome, details)
	if s.cfg.Logger != nil {
		s.cfg.Logger.InfoContext(ctx, "activity ended", slog.String("activity", a.ID), slog.String("state", string(a.State)),
			slog.Int64("deleted", a.Deleted), slog.Int64("failed", a.Failed), slog.Int64("skipped", a.Skipped))
	}
}

// prune forgets finished activities: those that ended longer than
// KeepFinished ago, and the oldest past MaxFinished deletions or
// MaxFinishedOther others. s.mu is held.
func (s *ActivityService) prune(now time.Time) {
	var deletions, others []*run
	for id, r := range s.runs {
		r.mu.Lock()
		final, ended, deletion := r.a.State.Final(), r.a.EndedAt, r.a.Kind.Deletion()
		r.mu.Unlock()
		switch {
		case !final:
		case now.Sub(ended) > activity.KeepFinished:
			delete(s.runs, id)
		case deletion:
			deletions = append(deletions, r)
		default:
			others = append(others, r)
		}
	}
	s.forgetOldest(deletions, activity.MaxFinished)
	s.forgetOldest(others, activity.MaxFinishedOther)
}

// forgetOldest forgets the runs that ended first, past keep. s.mu is held.
func (s *ActivityService) forgetOldest(finished []*run, keep int) {
	if len(finished) <= keep {
		return
	}
	endOf := func(r *run) time.Time {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.a.EndedAt
	}
	slices.SortFunc(finished, func(x, y *run) int { return endOf(x).Compare(endOf(y)) })
	for _, r := range finished[:len(finished)-keep] {
		delete(s.runs, r.a.ID)
	}
}

// Report is what this node says of its activities: its load and every
// activity it runs or remembers, newest first.
func (s *ActivityService) Report() activity.NodeReport {
	s.mu.Lock()
	s.prune(s.cfg.Clock.Now())
	list := make([]activity.Activity, 0, len(s.runs))
	for _, r := range s.runs {
		list = append(list, r.snapshot())
	}
	s.mu.Unlock()
	slices.SortFunc(list, func(x, y activity.Activity) int { return y.CreatedAt.Compare(x.CreatedAt) })
	return activity.NodeReport{Load: s.cfg.Governor.Load(s.cfg.NodeID), Activities: list}
}

// CancelLocal stops an activity of this node, for a caller authorized
// already - this node's, or another node's over node RPC. by names who.
func (s *ActivityService) CancelLocal(id, by string) (activity.Activity, error) {
	s.mu.Lock()
	r, ok := s.runs[id]
	s.mu.Unlock()
	if !ok {
		return activity.Activity{}, fmt.Errorf("activity.Cancel: %w: no such activity", domain.ErrEntityNotFound)
	}
	r.stop(activity.StateCancelled, "stopped by "+by, by)
	// One still waiting for its turn has begun nothing: its place is passed
	// over, and its runner ends it at once - which is waited for. One that
	// has been given its turn ends as its runner sees it stopped.
	s.mu.Lock()
	waiting := len(s.queue)
	s.queue = slices.DeleteFunc(s.queue, func(q *run) bool { return q == r })
	waiting -= len(s.queue)
	s.mu.Unlock()
	if waiting > 0 {
		<-r.done
	}
	return r.snapshot(), nil
}

// ActivityView is an activity as a caller may see it.
type ActivityView struct {
	activity.Activity
	// MayCancel says whether the caller may stop it.
	MayCancel bool
}

// ActivityList is what List answers.
type ActivityList struct {
	Nodes       []activity.Load
	Activities  []ActivityView
	Unreachable []string
}

// ActivityFilter chooses activities by how they stand.
type ActivityFilter string

// The filters of List.
const (
	ActivitiesAll      ActivityFilter = ""
	ActivitiesRunning  ActivityFilter = "running"
	ActivitiesFinished ActivityFilter = "finished"
)

// List returns the activities of every node the caller may see - those they
// started, and with admin:GetActivity every one - and each node's load.
func (s *ActivityService) List(ctx context.Context, principal iam.Principal, filter ActivityFilter) (ActivityList, error) {
	if err := s.gate(ctx, principal, iam.ActionGetActivity); err != nil {
		return ActivityList{}, fmt.Errorf("activity.List: %w", err)
	}
	reports, unreachable := s.gather(ctx)
	out := ActivityList{Unreachable: unreachable}
	// The stored deletions no node reported - their node is down, and they
	// wait to be resumed - are shown as the store has them (ADR-0041).
	reported := map[string]bool{}
	for _, report := range reports {
		for _, a := range report.Activities {
			reported[a.ID] = true
		}
	}
	reports = append(reports, activity.NodeReport{Activities: s.stored(ctx, reported)})
	for i, report := range reports {
		if i < len(reports)-1 {
			out.Nodes = append(out.Nodes, report.Load)
		}
		for _, a := range report.Activities {
			if (filter == ActivitiesRunning && a.State.Final()) || (filter == ActivitiesFinished && !a.State.Final()) {
				continue
			}
			see, err := s.cfg.Authz.Allowed(ctx, s.request(principal, iam.ActionGetActivity, a))
			if err != nil {
				return ActivityList{}, fmt.Errorf("activity.List: %w", err)
			}
			if !see {
				continue
			}
			stop, err := s.cfg.Authz.Allowed(ctx, s.request(principal, iam.ActionCancelActivity, a))
			if err != nil {
				return ActivityList{}, fmt.Errorf("activity.List: %w", err)
			}
			out.Activities = append(out.Activities, ActivityView{Activity: a, MayCancel: stop && !a.State.Final()})
		}
	}
	slices.SortFunc(out.Activities, func(x, y ActivityView) int { return y.CreatedAt.Compare(x.CreatedAt) })
	return out, nil
}

// Get returns one activity, from whichever node runs it.
func (s *ActivityService) Get(ctx context.Context, principal iam.Principal, id string) (ActivityView, error) {
	if err := s.gate(ctx, principal, iam.ActionGetActivity); err != nil {
		return ActivityView{}, fmt.Errorf("activity.Get: %w", err)
	}
	a, err := s.find(ctx, id)
	if err != nil {
		return ActivityView{}, fmt.Errorf("activity.Get: %w", err)
	}
	if err := s.cfg.Authz.Authorize(ctx, s.request(principal, iam.ActionGetActivity, a)); err != nil {
		return ActivityView{}, fmt.Errorf("activity.Get: %w", err)
	}
	stop, err := s.cfg.Authz.Allowed(ctx, s.request(principal, iam.ActionCancelActivity, a))
	if err != nil {
		return ActivityView{}, fmt.Errorf("activity.Get: %w", err)
	}
	return ActivityView{Activity: a, MayCancel: stop && !a.State.Final()}, nil
}

// Cancel stops an activity, on whichever node runs it: the kill switch.
// Stopping one that has ended changes nothing.
func (s *ActivityService) Cancel(ctx context.Context, principal iam.Principal, id string) (ActivityView, error) {
	if err := s.gate(ctx, principal, iam.ActionCancelActivity); err != nil {
		return ActivityView{}, fmt.Errorf("activity.Cancel: %w", err)
	}
	a, err := s.find(ctx, id)
	if err != nil {
		return ActivityView{}, fmt.Errorf("activity.Cancel: %w", err)
	}
	resource := iam.Resource{Admin: activity.Resource(id)}
	if err := s.cfg.Authz.Authorize(ctx, s.request(principal, iam.ActionCancelActivity, a)); err != nil {
		return ActivityView{}, fmt.Errorf("activity.Cancel: %w", err)
	}
	if a.State.Final() {
		return ActivityView{Activity: a}, nil
	}
	by := principal.Name()
	if principal.Root {
		by = "root"
	}
	// A stored deletion is asked to stop in the store first: whatever node
	// holds it learns at its next checkpoint, and one no node holds ends at
	// once (ADR-0041). The call to its node then stops it at once. Whether
	// it is stored is the store's to say, not what a node reported.
	if s.cfg.Store != nil {
		if _, err := s.cfg.Store.GetActivity(ctx, id); err == nil {
			a.Durable = true
		}
	}
	if a.Durable && s.cfg.Store != nil {
		rec, err := s.cfg.Store.CancelActivity(ctx, id, by)
		switch {
		case errors.Is(err, domain.ErrUnavailable), errors.Is(err, domain.ErrNotLeader):
			// The store does not answer now: the node that runs it is still
			// told, and stops it at once.
		case err != nil:
			return ActivityView{}, fmt.Errorf("activity.Cancel: %w", err)
		case rec.State.Final():
			s.audit(ctx, principal, iam.ActionCancelActivity, resource, audit.Succeeded, map[string]string{"node": rec.Owner, "bucket": rec.Bucket})
			stored := rec.Activity
			stored.Node, stored.Durable = rec.Owner, true
			return ActivityView{Activity: stored}, nil
		}
	}
	stored := a.Durable && s.cfg.Store != nil
	if a.Node == s.cfg.NodeID || s.cfg.Peers == nil {
		a, err = s.CancelLocal(id, by)
	} else {
		nodeCtx, cancel := context.WithTimeout(ctx, activityNodeTimeout)
		a, err = s.cfg.Peers.CancelNodeActivity(nodeCtx, a.Node, id, by)
		cancel()
	}
	if err != nil && stored {
		// The store has the request: its holder, or whoever claims it,
		// ends it.
		if rec, getErr := s.cfg.Store.GetActivity(ctx, id); getErr == nil {
			a, err = rec.Activity, nil
			a.Node, a.Durable = rec.Owner, true
		}
	}
	if err != nil {
		return ActivityView{}, fmt.Errorf("activity.Cancel: %w", err)
	}
	s.audit(ctx, principal, iam.ActionCancelActivity, resource, audit.Succeeded, map[string]string{"node": a.Node, "bucket": a.Bucket})
	return ActivityView{Activity: a}, nil
}

// gate refuses, before anything is looked up, a caller the authorizer
// refuses whatever the activity: a locked session, which only uploads. Its
// answer for other callers is not used - who may see an activity is decided
// for each one - and a refusal it does not end with is not recorded.
func (s *ActivityService) gate(ctx context.Context, p iam.Principal, action iam.Action) error {
	_, err := s.cfg.Authz.Allowed(ctx, iam.Request{
		Principal: p, Action: action, Resource: iam.Resource{Admin: "activities"}, Now: s.cfg.Clock.Now(),
	})
	return err
}

// request is the authorizer's question about an activity: its initiator
// owns it when the caller is the same user - by name and by when the user was
// made, so that a user made again under the name owns nothing of the one
// before. A time that is not known owns nothing.
func (s *ActivityService) request(p iam.Principal, action iam.Action, a activity.Activity) iam.Request {
	req := iam.Request{Principal: p, Action: action, Resource: iam.Resource{Admin: activity.Resource(a.ID)}, Now: s.cfg.Clock.Now()}
	same := !p.UserCreatedAt.IsZero() && p.UserCreatedAt.Equal(a.Initiator.UserCreatedAt)
	if p.User != "" && p.User == a.Initiator.User && same {
		req.Initiator = a.Initiator.Owner()
	}
	return req
}

// find returns an activity of this node or, failing that, of another.
func (s *ActivityService) find(ctx context.Context, id string) (activity.Activity, error) {
	if !activity.ValidID(id) {
		return activity.Activity{}, fmt.Errorf("%w: no such activity", domain.ErrEntityNotFound)
	}
	s.mu.Lock()
	r, ok := s.runs[id]
	s.mu.Unlock()
	if ok {
		return r.snapshot(), nil
	}
	reports, _ := s.gather(ctx)
	for _, report := range reports {
		for _, a := range report.Activities {
			if a.ID == id {
				return a, nil
			}
		}
	}
	if s.cfg.Store != nil {
		if rec, err := s.cfg.Store.GetActivity(ctx, id); err == nil {
			a := rec.Activity
			a.Node, a.Durable = rec.Owner, true
			return a, nil
		}
	}
	return activity.Activity{}, fmt.Errorf("%w: no such activity", domain.ErrEntityNotFound)
}

// gather asks every node for its report: this node's own, and the others'
// at once, each for no longer than activityNodeTimeout.
func (s *ActivityService) gather(ctx context.Context) ([]activity.NodeReport, []string) {
	reports := []activity.NodeReport{s.Report()}
	if s.cfg.Peers == nil || s.cfg.Nodes == nil {
		return reports, nil
	}
	ids, err := s.cfg.Nodes(ctx)
	if err != nil {
		if s.cfg.Logger != nil {
			s.cfg.Logger.WarnContext(ctx, "the nodes could not be listed for their activities", slog.Any("error", err))
		}
		return reports, nil
	}
	slices.Sort(ids)
	ids = slices.DeleteFunc(slices.Compact(ids), func(id string) bool { return id == s.cfg.NodeID })
	answers := make([]*activity.NodeReport, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() {
			nodeCtx, cancel := context.WithTimeout(ctx, activityNodeTimeout)
			defer cancel()
			report, err := s.cfg.Peers.NodeActivities(nodeCtx, id)
			if err != nil {
				if s.cfg.Logger != nil && ctx.Err() == nil {
					s.cfg.Logger.WarnContext(ctx, "a node did not report its activities", slog.String("node", id), slog.String("reason", errorKind(err)))
				}
				return
			}
			report.Load.Node = id
			for j := range report.Activities {
				report.Activities[j].Node = id
			}
			answers[i] = &report
		})
	}
	wg.Wait()
	var unreachable []string
	for i, answer := range answers {
		if answer == nil {
			unreachable = append(unreachable, ids[i])
			continue
		}
		reports = append(reports, *answer)
	}
	return reports, unreachable
}

// Close stops every activity of this node as interrupted - the node is
// stopping - and waits for them, their deletes in flight included, no longer
// than wait.
func (s *ActivityService) Close(wait time.Duration) error {
	s.mu.Lock()
	s.closed = true
	runs := make([]*run, 0, len(s.runs))
	for _, r := range s.runs {
		runs = append(runs, r)
	}
	s.queue = nil
	s.mu.Unlock()
	for _, r := range runs {
		// A stored deletion is left to be resumed: by this node when it
		// starts again, or by another once its lease runs out (ADR-0041).
		r.mu.Lock()
		r.closing = r.durable
		r.mu.Unlock()
		r.stop(activity.StateInterrupted, "the node was stopped", "")
	}
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		return fmt.Errorf("activity.Close: %w: activities were still ending after %s", domain.ErrShuttingDown, wait)
	}
}

// audit records something done with an activity.
func (s *ActivityService) audit(ctx context.Context, p iam.Principal, action iam.Action, resource iam.Resource, outcome audit.Outcome, details map[string]string) {
	if s.cfg.Auditor == nil {
		return
	}
	s.cfg.Auditor.Succeeded(ctx, s.cfg.Auditor.Record(p, action, resource, outcome, details))
}
