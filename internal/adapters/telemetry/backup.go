package telemetry

import (
	"context"
	"io"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/ports"
)

// The telemetry of backups (ADR-0058, PLAN BQ.12): calls across the
// repository and chunk cache ports, under cactusfs_port_calls_total, and
// what moved. No label names a destination, a plan, a repository, a bucket,
// a key or an object's name: what is known of one destination is read from
// the admin API. The words of a label are a set this file fixes.

// The ports of backups, as cactusfs_port_calls_total names them.
const (
	portBackupRepository = "backup_repository"
	portChunkCache       = "chunk_cache"
)

// The values of the labels of the backup metrics.
const (
	backupWritten = "written"
	backupRead    = "read"
	backupCreated = "created"
	backupPresent = "present"
	cacheHit      = "hit"
	cacheMiss     = "miss"
)

// backupMetrics are the counters of backups, every series there from the
// start, and the gauges of their freshness.
type backupMetrics struct {
	bytes   *prometheus.CounterVec
	objects *prometheus.CounterVec
	lookups *prometheus.CounterVec
	gauges  *backupGauges
}

func newBackupMetrics() *backupMetrics {
	m := &backupMetrics{
		bytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cactusfs_backup_bytes_total",
			Help: "Sealed bytes this node wrote to backup destinations (written: objects it created) and read from them (read: as bodies were read), by direction.",
		}, []string{"direction"}),
		objects: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cactusfs_backup_objects_total",
			Help: "Objects this node put to backup destinations, by result: created, or present (there already, left as it was).",
		}, []string{"result"}),
		lookups: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cactusfs_backup_chunk_cache_lookups_total",
			Help: "Chunk IDs looked up in this node's chunk cache, by result: hit (known to be at the destination) or miss.",
		}, []string{"result"}),
		gauges: newBackupGauges(stateTimeout),
	}
	for _, direction := range []string{backupWritten, backupRead} {
		m.bytes.WithLabelValues(direction)
	}
	for _, result := range []string{backupCreated, backupPresent} {
		m.objects.WithLabelValues(result)
	}
	for _, result := range []string{cacheHit, cacheMiss} {
		m.lookups.WithLabelValues(result)
	}
	return m
}

func (m *backupMetrics) collectors() []prometheus.Collector {
	return []prometheus.Collector{m.bytes, m.objects, m.lookups, m.gauges}
}

// BackupFreshnessSource says how current the backups are
// (app.BackupScheduler.Freshness). It reports false when it cannot say.
type BackupFreshnessSource interface {
	BackupFreshness() (backup.Freshness, bool)
}

// freshnessAnswer is what a freshness source said, and whether it could.
type freshnessAnswer struct {
	f     backup.Freshness
	known bool
}

// backupGauges is the collector of the gauges of the freshness of backups,
// read at scrape time from the source the composition root attaches,
// through a probe: a scrape waits for it at most its timeout, and the
// series are absent when it does not answer or cannot say. Every node
// shows the same, from its copy of the metadata (aggregate with max).
type backupGauges struct {
	timeout time.Duration
	source  atomic.Pointer[BackupFreshnessSource]
	probe   probe[freshnessAnswer]

	plans, stalest, known *prometheus.Desc
}

func newBackupGauges(timeout time.Duration) *backupGauges {
	return &backupGauges{
		timeout: timeout,
		plans: prometheus.NewDesc("cactusfs_backup_plans_scheduled",
			"Backup plans whose schedule starts backups - enabled, with a schedule - none named (ADR-0058); absent when the node cannot say.",
			nil, nil),
		stalest: prometheus.NewDesc("cactusfs_backup_stalest_plan_last_success_timestamp_seconds",
			"Unix time the stalest backup plan with a schedule is current to: of each, the cut of its newest backup that succeeded, or its creation when none has; the earliest of those. Absent without such a plan, or when the node cannot say. What the alert CactusFSBackupStale reads.",
			nil, nil),
		known: prometheus.NewDesc("cactusfs_backup_freshness_known",
			"1 when the node could say how current the backups are, 0 when it could not - its metadata could not be read in time - and the gauges of freshness are absent. What the alert CactusFSBackupFreshnessUnknown reads, so that CactusFSBackupStale cannot go quiet unseen. Absent before backups are opened.",
			nil, nil),
	}
}

// Describe implements prometheus.Collector.
func (g *backupGauges) Describe(ch chan<- *prometheus.Desc) {
	ch <- g.plans
	ch <- g.stalest
	ch <- g.known
}

// Collect implements prometheus.Collector.
func (g *backupGauges) Collect(ch chan<- prometheus.Metric) {
	source := g.source.Load()
	if source == nil {
		return
	}
	asked := g.probe.ask(source, func() freshnessAnswer {
		f, known := (*source).BackupFreshness()
		return freshnessAnswer{f: f, known: known}
	})
	expired, cancel := context.WithTimeout(context.Background(), g.timeout)
	defer cancel()
	answer, ok := asked.wait(expired, source)
	if !ok || !answer.known {
		ch <- prometheus.MustNewConstMetric(g.known, prometheus.GaugeValue, 0)
		return
	}
	ch <- prometheus.MustNewConstMetric(g.known, prometheus.GaugeValue, 1)
	f := answer.f
	ch <- prometheus.MustNewConstMetric(g.plans, prometheus.GaugeValue, float64(f.ScheduledPlans))
	if !f.Stalest.IsZero() {
		ch <- prometheus.MustNewConstMetric(g.stalest, prometheus.GaugeValue, unixSeconds(f.Stalest))
	}
}

// unixSeconds is t as Unix seconds, to the millisecond.
func unixSeconds(t time.Time) float64 {
	return float64(t.UnixMilli()) / 1000
}

// ObserveBackupFreshness attaches the source of the gauges of the
// freshness of backups; nil detaches it.
func (t *Telemetry) ObserveBackupFreshness(source BackupFreshnessSource) {
	if source == nil {
		t.backup.gauges.source.Store(nil)
		return
	}
	t.backup.gauges.source.Store(&source)
}

// InstrumentBackupRepository returns next wrapped so that every call is
// traced and counted under the port "backup_repository", and the bytes it
// moves are counted.
func (t *Telemetry) InstrumentBackupRepository(next ports.BackupRepository) ports.BackupRepository {
	return &backupRepository{t: t, next: next}
}

type backupRepository struct {
	t    *Telemetry
	next ports.BackupRepository
}

func (*backupRepository) instrumented() {}

// Put implements ports.BackupRepository.
func (r *backupRepository) Put(ctx context.Context, name string, body io.Reader, size int64) (bool, error) {
	ctx, done := r.t.call(ctx, portBackupRepository, "Put")
	created, err := r.next.Put(ctx, name, body, size)
	done(err)
	if err == nil {
		if created {
			r.t.backup.objects.WithLabelValues(backupCreated).Inc()
			r.t.backup.bytes.WithLabelValues(backupWritten).Add(float64(size))
		} else {
			r.t.backup.objects.WithLabelValues(backupPresent).Inc()
		}
	}
	return created, err
}

// Get implements ports.BackupRepository. The call ends when the body is
// opened; its bytes are counted as they are read.
func (r *backupRepository) Get(ctx context.Context, name string) (io.ReadCloser, int64, error) {
	ctx, done := r.t.call(ctx, portBackupRepository, "Get")
	body, size, err := r.next.Get(ctx, name)
	done(err)
	if err != nil {
		return nil, 0, err
	}
	return &countedBody{ReadCloser: body, counter: r.t.backup.bytes.WithLabelValues(backupRead)}, size, nil
}

// countedBody counts the bytes read of a body.
type countedBody struct {
	io.ReadCloser
	counter prometheus.Counter
}

// Read implements io.Reader.
func (b *countedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.counter.Add(float64(n))
	return n, err
}

// Stat implements ports.BackupRepository.
func (r *backupRepository) Stat(ctx context.Context, name string) (ports.BackupObject, error) {
	ctx, done := r.t.call(ctx, portBackupRepository, "Stat")
	o, err := r.next.Stat(ctx, name)
	done(err)
	return o, err
}

// List implements ports.BackupRepository.
func (r *backupRepository) List(ctx context.Context, prefix, after string, limit int) ([]ports.BackupObject, bool, error) {
	ctx, done := r.t.call(ctx, portBackupRepository, "List")
	page, more, err := r.next.List(ctx, prefix, after, limit)
	done(err)
	return page, more, err
}

// Delete implements ports.BackupRepository.
func (r *backupRepository) Delete(ctx context.Context, name string) error {
	ctx, done := r.t.call(ctx, portBackupRepository, "Delete")
	err := r.next.Delete(ctx, name)
	done(err)
	return err
}

// Retain implements ports.BackupRepository.
func (r *backupRepository) Retain(ctx context.Context, name string, until time.Time) error {
	ctx, done := r.t.call(ctx, portBackupRepository, "Retain")
	err := r.next.Retain(ctx, name, until)
	done(err)
	return err
}

// Capabilities implements ports.BackupRepository; it does no I/O and is not
// counted.
func (r *backupRepository) Capabilities() ports.BackupCapabilities {
	return r.next.Capabilities()
}

// Probe implements ports.BackupRepository.
func (r *backupRepository) Probe(ctx context.Context) (ports.BackupCapabilities, error) {
	ctx, done := r.t.call(ctx, portBackupRepository, "Probe")
	caps, err := r.next.Probe(ctx)
	done(err)
	return caps, err
}

// ReplaceHeader implements ports.BackupRepository.
func (r *backupRepository) ReplaceHeader(ctx context.Context, data []byte) error {
	ctx, done := r.t.call(ctx, portBackupRepository, "ReplaceHeader")
	err := r.next.ReplaceHeader(ctx, data)
	done(err)
	return err
}

// InstrumentChunkCache returns next wrapped so that every call is traced
// and counted under the port "chunk_cache", and its lookups by result.
func (t *Telemetry) InstrumentChunkCache(next ports.ChunkCache) ports.ChunkCache {
	return &chunkCache{t: t, next: next}
}

type chunkCache struct {
	t    *Telemetry
	next ports.ChunkCache
}

func (*chunkCache) instrumented() {}

// HasChunks implements ports.ChunkCache.
func (c *chunkCache) HasChunks(ctx context.Context, repoID string, epoch uint64, ids [][32]byte) ([]bool, error) {
	ctx, done := c.t.call(ctx, portChunkCache, "HasChunks")
	known, err := c.next.HasChunks(ctx, repoID, epoch, ids)
	done(err)
	if err == nil {
		hits := 0
		for _, k := range known {
			if k {
				hits++
			}
		}
		c.t.backup.lookups.WithLabelValues(cacheHit).Add(float64(hits))
		c.t.backup.lookups.WithLabelValues(cacheMiss).Add(float64(len(known) - hits))
	}
	return known, err
}

// AddChunks implements ports.ChunkCache.
func (c *chunkCache) AddChunks(ctx context.Context, repoID string, epoch uint64, ids [][32]byte) error {
	ctx, done := c.t.call(ctx, portChunkCache, "AddChunks")
	err := c.next.AddChunks(ctx, repoID, epoch, ids)
	done(err)
	return err
}

// ForgetRepository implements ports.ChunkCache.
func (c *chunkCache) ForgetRepository(ctx context.Context, repoID string) error {
	ctx, done := c.t.call(ctx, portChunkCache, "ForgetRepository")
	err := c.next.ForgetRepository(ctx, repoID)
	done(err)
	return err
}
