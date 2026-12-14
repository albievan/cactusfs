package telemetry

import (
	"context"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/ports"
)

// BackgroundSource says how the node shares itself out between what it
// serves and its background work (PLAN Goal AG). Its answers are counts held
// in memory, read at once.
type BackgroundSource interface {
	// InFlight is the uploads and downloads being served.
	InFlight() (uploads, downloads int)
	// Running is the background workers alive and their operations in flight.
	Running() (threads, connections int)
	// Budget is how many background workers the node allows now, and Max how
	// many while it serves nothing else.
	Budget() int
	Max() int
}

// backgroundGauges is the collector of the gauges of background work. The
// series are absent until a source is attached.
type backgroundGauges struct {
	source atomic.Pointer[BackgroundSource]

	foreground, budget, max, threads, connections *prometheus.Desc
}

func newBackgroundGauges() *backgroundGauges {
	return &backgroundGauges{
		foreground: prometheus.NewDesc("cactusfs_foreground_inflight",
			"Objects being uploaded (class upload: puts, parts, copies) and downloaded (class download, until the body is closed) on the node now.",
			[]string{"class"}, nil),
		budget: prometheus.NewDesc("cactusfs_background_budget",
			"Background workers the node allows now: its most, less 4 for each upload and 2 for each download in flight, at least one.", nil, nil),
		max: prometheus.NewDesc("cactusfs_background_max",
			"Background workers the node allows while it serves nothing else (--background-workers).", nil, nil),
		threads: prometheus.NewDesc("cactusfs_background_threads",
			"Background workers alive now, over every activity.", nil, nil),
		connections: prometheus.NewDesc("cactusfs_background_connections",
			"Operations the background workers have in flight now - deletes, each a commit through Raft and the removal of its shards.", nil, nil),
	}
}

// Describe implements prometheus.Collector.
func (g *backgroundGauges) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{g.foreground, g.budget, g.max, g.threads, g.connections} {
		ch <- d
	}
}

// Collect implements prometheus.Collector.
func (g *backgroundGauges) Collect(ch chan<- prometheus.Metric) {
	source := g.source.Load()
	if source == nil {
		return
	}
	s := *source
	uploads, downloads := s.InFlight()
	threads, connections := s.Running()
	ch <- prometheus.MustNewConstMetric(g.foreground, prometheus.GaugeValue, float64(uploads), "upload")
	ch <- prometheus.MustNewConstMetric(g.foreground, prometheus.GaugeValue, float64(downloads), "download")
	ch <- prometheus.MustNewConstMetric(g.budget, prometheus.GaugeValue, float64(s.Budget()))
	ch <- prometheus.MustNewConstMetric(g.max, prometheus.GaugeValue, float64(s.Max()))
	ch <- prometheus.MustNewConstMetric(g.threads, prometheus.GaugeValue, float64(threads))
	ch <- prometheus.MustNewConstMetric(g.connections, prometheus.GaugeValue, float64(connections))
}

// ObserveBackground attaches the source of the gauges of background work;
// nil detaches it.
func (t *Telemetry) ObserveBackground(source BackgroundSource) {
	if source == nil {
		t.background.source.Store(nil)
		return
	}
	t.background.source.Store(&source)
}

// InstrumentActivityPeers returns next wrapped so that every question to
// another node about its activities is traced and counted. The node asked is
// neither a label nor an attribute, and nothing of the answer is.
func (t *Telemetry) InstrumentActivityPeers(next ports.ActivityPeers) ports.ActivityPeers {
	return &activityPeers{t: t, next: next}
}

type activityPeers struct {
	t    *Telemetry
	next ports.ActivityPeers
}

const portActivityPeers = "activity_peers"

func (*activityPeers) instrumented() {}

// NodeActivities implements ports.ActivityPeers.
func (p *activityPeers) NodeActivities(ctx context.Context, nodeID string) (activity.NodeReport, error) {
	ctx, done := p.t.call(ctx, portActivityPeers, "NodeActivities")
	report, err := p.next.NodeActivities(ctx, nodeID)
	done(err)
	return report, err
}

// CancelNodeActivity implements ports.ActivityPeers.
func (p *activityPeers) CancelNodeActivity(ctx context.Context, nodeID, id, by string) (activity.Activity, error) {
	ctx, done := p.t.call(ctx, portActivityPeers, "CancelNodeActivity")
	a, err := p.next.CancelNodeActivity(ctx, nodeID, id, by)
	done(err)
	return a, err
}
