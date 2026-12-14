package app

import (
	"io"
	"runtime"
	"sync"
	"sync/atomic"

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
	return share(g.Budget(), running)
}

func share(budget, running int) int {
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
