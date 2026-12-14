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

// InstrumentActivityStore returns next wrapped so that every call is traced
// and counted. Neither an activity's ID nor its bucket is a label.
func (t *Telemetry) InstrumentActivityStore(next ports.ActivityStore) ports.ActivityStore {
	return &activityStore{t: t, next: next}
}

type activityStore struct {
	t    *Telemetry
	next ports.ActivityStore
}

const portActivityStore = "activity_store"

func (*activityStore) instrumented() {}

// ActivitiesStored implements ports.ActivityStore.
func (s *activityStore) ActivitiesStored(ctx context.Context) (bool, error) {
	ctx, done := s.t.call(ctx, portActivityStore, "ActivitiesStored")
	stored, err := s.next.ActivitiesStored(ctx)
	done(err)
	return stored, err
}

// CreateActivity implements ports.ActivityStore.
func (s *activityStore) CreateActivity(ctx context.Context, r activity.Record, keys []string) (activity.Record, error) {
	ctx, done := s.t.call(ctx, portActivityStore, "CreateActivity")
	out, err := s.next.CreateActivity(ctx, r, keys)
	done(err)
	return out, err
}

// ClaimActivity implements ports.ActivityStore.
func (s *activityStore) ClaimActivity(ctx context.Context, id, node string, fromEpoch uint64) (activity.Record, error) {
	ctx, done := s.t.call(ctx, portActivityStore, "ClaimActivity")
	out, err := s.next.ClaimActivity(ctx, id, node, fromEpoch)
	done(err)
	return out, err
}

// CheckpointActivity implements ports.ActivityStore.
func (s *activityStore) CheckpointActivity(ctx context.Context, id, node string, epoch uint64, p activity.Progress) (activity.Record, error) {
	ctx, done := s.t.call(ctx, portActivityStore, "CheckpointActivity")
	out, err := s.next.CheckpointActivity(ctx, id, node, epoch, p)
	done(err)
	return out, err
}

// CancelActivity implements ports.ActivityStore.
func (s *activityStore) CancelActivity(ctx context.Context, id, by string) (activity.Record, error) {
	ctx, done := s.t.call(ctx, portActivityStore, "CancelActivity")
	out, err := s.next.CancelActivity(ctx, id, by)
	done(err)
	return out, err
}

// EndActivity implements ports.ActivityStore.
func (s *activityStore) EndActivity(
	ctx context.Context, id, node string, epoch uint64, final activity.State, reason string, p activity.Progress,
) (activity.Record, error) {
	ctx, done := s.t.call(ctx, portActivityStore, "EndActivity")
	out, err := s.next.EndActivity(ctx, id, node, epoch, final, reason, p)
	done(err)
	return out, err
}

// GetActivity implements ports.ActivityStore.
func (s *activityStore) GetActivity(ctx context.Context, id string) (activity.Record, error) {
	ctx, done := s.t.call(ctx, portActivityStore, "GetActivity")
	out, err := s.next.GetActivity(ctx, id)
	done(err)
	return out, err
}

// ListActivities implements ports.ActivityStore.
func (s *activityStore) ListActivities(ctx context.Context) ([]activity.Record, error) {
	ctx, done := s.t.call(ctx, portActivityStore, "ListActivities")
	out, err := s.next.ListActivities(ctx)
	done(err)
	return out, err
}

// ActivityKeys implements ports.ActivityStore.
func (s *activityStore) ActivityKeys(ctx context.Context, id string) ([]string, error) {
	ctx, done := s.t.call(ctx, portActivityStore, "ActivityKeys")
	out, err := s.next.ActivityKeys(ctx, id)
	done(err)
	return out, err
}
