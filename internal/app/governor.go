package app

import (
	"context"
	"io"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/domain/iam"
)

// LoadClass is the kind of foreground work a node serves: what its
// background work gives way to (PLAN Goal AG).
type LoadClass int

// The classes of foreground work, first the one that comes first.
const (
	// LoadUpload is an object, a part or a copy being written.
	LoadUpload LoadClass = iota
	// LoadDownload is an object being read, until its body is closed.
	LoadDownload
)

// The bounds of the background workers of a node, and the weights of the
// foreground work that takes them away.
const (
	// MinBackgroundWorkers and MaxBackgroundWorkers bound
	// --background-workers.
	MinBackgroundWorkers = 4
	MaxBackgroundWorkers = 256
	// uploadWeight and downloadWeight are how many background workers one
	// upload and one download in flight take away: uploads first, then
	// downloads ("QoS is always upload then download").
	uploadWeight   = 4
	downloadWeight = 2
)

// DefaultBackgroundWorkers is the most background workers a node allows
// when it serves nothing else and --background-workers is 0: four for each
// processor, within the bounds.
func DefaultBackgroundWorkers() int {
	return clampWorkers(4 * runtime.GOMAXPROCS(0))
}

func clampWorkers(n int) int {
	return max(MinBackgroundWorkers, min(n, MaxBackgroundWorkers))
}

// Governor shares out what a node can spare for background work (PLAN Goal
// AG, ADR-0040). It counts the uploads and downloads in flight - which it
// never slows - and gives the background a budget of workers that shrinks
// as they grow: Max less four for every upload and two for every download,
// never below one. Runners of background work ask it for their share and
// are woken when the budget changes. One per node; safe for concurrent use.
type Governor struct {
	max int

	uploads, downloads atomic.Int64
	// threads and connections are the background workers alive and their
	// operations in flight, over every activity.
	threads, connections atomic.Int64

	// changed is closed, and replaced, when the budget may have changed.
	mu      sync.Mutex
	changed chan struct{}
}

// NewGovernor returns a Governor that allows at most maxWorkers background
// workers: 0 is DefaultBackgroundWorkers, and anything else is held within
// MinBackgroundWorkers and MaxBackgroundWorkers.
func NewGovernor(maxWorkers int) *Governor {
	if maxWorkers == 0 {
		maxWorkers = DefaultBackgroundWorkers()
	}
	return &Governor{max: clampWorkers(maxWorkers), changed: make(chan struct{})}
}

// Foreground counts one piece of foreground work as begun and returns what
// counts it as ended; calling that more than once counts it once. Work of a
// service of the node (lifecycle, replication) is background and is not
// counted. A nil Governor counts nothing.
func (g *Governor) Foreground(principal iam.Principal, class LoadClass) (release func()) {
	if g == nil || principal.Service != "" {
		return func() {}
	}
	counter := &g.uploads
	if class == LoadDownload {
		counter = &g.downloads
	}
	counter.Add(1)
	g.notify()
	var once sync.Once
	return func() {
		once.Do(func() {
			counter.Add(-1)
			g.notify()
		})
	}
}

// Max is the most background workers the node allows.
func (g *Governor) Max() int {
	return g.max
}

// Budget is how many background workers the node allows now.
func (g *Governor) Budget() int {
	return budget(g.max, int(g.uploads.Load()), int(g.downloads.Load()))
}

// budget is the rule of the governor: max less the weight of the foreground
// work, never below one and never above max.
func budget(maxWorkers, uploads, downloads int) int {
	return max(1, min(maxWorkers, maxWorkers-uploadWeight*uploads-downloadWeight*downloads))
}

// Share is how many workers one of running activities may have now: the
// budget split evenly, at least one.
func (g *Governor) Share(running int) int {
	return budgetShare(g.Budget(), running)
}

// budgetShare is the share of a budget each of running activities gets.
func budgetShare(budget, running int) int {
	if running < 1 {
		running = 1
	}
	return max(1, budget/running)
}

// Changed is closed when the budget may have changed: a runner waits on it,
// then asks for its share again.
func (g *Governor) Changed() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.changed
}

// notify wakes whoever waits on Changed.
func (g *Governor) notify() {
	g.mu.Lock()
	close(g.changed)
	g.changed = make(chan struct{})
	g.mu.Unlock()
}

// Load is how busy the node is.
func (g *Governor) Load(node string) activity.Load {
	return activity.Load{
		Node: node, Uploads: int(g.uploads.Load()), Downloads: int(g.downloads.Load()),
		Budget: g.Budget(), Max: g.max, Threads: int(g.threads.Load()), Connections: int(g.connections.Load()),
	}
}

// Running reports the background workers alive and their operations in
// flight, for the metrics.
func (g *Governor) Running() (threads, connections int) {
	return int(g.threads.Load()), int(g.connections.Load())
}

// InFlight reports the uploads and downloads in flight, for the metrics.
func (g *Governor) InFlight() (uploads, downloads int) {
	return int(g.uploads.Load()), int(g.downloads.Load())
}

// releasedBody is a download's body that counts the download as ended when
// it is closed.
type releasedBody struct {
	io.ReadCloser
	release func()
}

// Close closes the body and counts the download as ended.
func (b *releasedBody) Close() error {
	defer b.release()
	return b.ReadCloser.Close()
}

// yieldUnit is the longest one item of the node's own background work waits
// for the foreground: when uploads and downloads take the whole budget.
const yieldUnit = 200 * time.Millisecond

// Yield gives way to the foreground before one item of the node's own
// background work - an object a scrub, a heal, the lifecycle worker or a
// resync deals with, or one the collector judges (PLAN Goal AG). While the
// node serves nothing it returns at once. Otherwise it waits in proportion to
// what uploads and downloads take of the budget, never longer than yieldUnit:
// the deadline is set when it is called and only ever brought forward, as the
// foreground ends; it returns at once when nothing is left of it. The error
// is ctx's. A nil Governor never waits.
func (g *Governor) Yield(ctx context.Context) error {
	if g == nil {
		return ctx.Err()
	}
	deadline := time.Now().Add(g.yieldFor())
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		wait := time.Until(deadline)
		if g.Budget() >= g.max || wait <= 0 {
			return nil
		}
		changed := g.Changed()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
			return nil
		case <-changed:
			timer.Stop()
			// Less load is a shorter wait; more is never a longer one.
			if sooner := time.Now().Add(g.yieldFor()); sooner.Before(deadline) {
				deadline = sooner
			}
		}
	}
}

// Background gives way to the foreground (Yield) before one operation of
// background work done on a caller's behalf - a copy a transformation makes
// (ADR-0044) - and counts it among the node's background operations in
// flight until release is called; calling that more than once counts it
// once. It is never counted as an upload or a download. The error is ctx's,
// and then nothing is counted. A nil Governor only checks ctx.
func (g *Governor) Background(ctx context.Context) (release func(), err error) {
	if err := g.Yield(ctx); err != nil {
		return func() {}, err
	}
	if g == nil {
		return func() {}, nil
	}
	g.connections.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() { g.connections.Add(-1) })
	}, nil
}

// yieldFor is how long an item waits for the load of the moment.
func (g *Governor) yieldFor() time.Duration {
	return time.Duration(int64(yieldUnit) * int64(g.max-g.Budget()) / int64(g.max))
}
