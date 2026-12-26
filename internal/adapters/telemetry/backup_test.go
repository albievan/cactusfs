package telemetry_test

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/albievan/cactusfs/internal/adapters/backupcache"
	"github.com/albievan/cactusfs/internal/adapters/telemetry"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// TestBackupRepositoryIsCountedAndTraced: a repository keeps its contract
// through the decorator, its calls are counted under the port
// "backup_repository", the bytes it moves and the objects it creates are
// counted, and no object's name is in a metric or a span.
func TestBackupRepositoryIsCountedAndTraced(t *testing.T) {
	t.Parallel()
	t.Run("contract", func(t *testing.T) {
		contractTel := newTelemetry(t, nil)
		porttest.BackupRepositoryContract(t, true, func(*testing.T) (ports.BackupRepository, *porttest.Clock) {
			clock := porttest.NewClock(time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC))
			return contractTel.InstrumentBackupRepository(porttest.NewMemBackupRepository(true, clock)), clock
		})
	})
	recorder := tracetest.NewSpanRecorder()
	tel := newTelemetry(t, recorder)

	ctx := context.Background()
	r := tel.InstrumentBackupRepository(porttest.NewMemBackupRepository(false, nil))
	const name = "manifests/0123456789abcdef0123456789abcdef"
	if created, err := r.Put(ctx, name, strings.NewReader("sealed"), 6); err != nil || !created {
		t.Fatalf("Put = %v, %v", created, err)
	}
	if created, err := r.Put(ctx, name, strings.NewReader("sealed"), 6); err != nil || created {
		t.Fatalf("Put again = %v, %v", created, err)
	}
	body, _, err := r.Get(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(body); err != nil {
		t.Fatal(err)
	}
	_ = body.Close()
	if _, _, err := r.Get(ctx, "../etc/passwd"); err == nil {
		t.Error("Get of a foreign name succeeded")
	}
	if r.Capabilities().ObjectLock {
		t.Error("Capabilities changed by the decorator")
	}

	cache, err := backupcache.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	c := tel.InstrumentChunkCache(cache)
	const repoID = "0123456789abcdef0123456789abcdef"
	if err := c.AddChunks(ctx, repoID, 1, [][32]byte{{1}}); err != nil {
		t.Fatal(err)
	}
	if known, err := c.HasChunks(ctx, repoID, 1, [][32]byte{{1}, {2}, {3}}); err != nil || !known[0] || known[1] {
		t.Fatalf("HasChunks = %v, %v", known, err)
	}
	if err := c.ForgetRepository(ctx, repoID); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, labels string
		want         float64
	}{
		{"cactusfs_backup_bytes_total", "direction=written", 6},
		{"cactusfs_backup_bytes_total", "direction=read", 6},
		{"cactusfs_backup_objects_total", "result=created", 1},
		{"cactusfs_backup_objects_total", "result=present", 1},
		{"cactusfs_backup_chunk_cache_lookups_total", "result=hit", 1},
		{"cactusfs_backup_chunk_cache_lookups_total", "result=miss", 2},
		{"cactusfs_port_calls_total", "method=Get port=backup_repository result=error", 1},
		{"cactusfs_port_calls_total", "method=HasChunks port=chunk_cache result=ok", 1},
		{"cactusfs_port_calls_total", "method=ForgetRepository port=chunk_cache result=ok", 1},
	} {
		if got := series(t, tel, tc.name)[tc.labels]; got != tc.want {
			t.Errorf("%s{%s} = %v, want %v", tc.name, tc.labels, got, tc.want)
		}
	}
	text := scrape(t, tel)
	for _, hidden := range []string{name, repoID, "manifests/"} {
		if strings.Contains(text, hidden) {
			t.Errorf("metrics name %q", hidden)
		}
		for _, span := range recorder.Ended() {
			if strings.Contains(span.Name(), hidden) {
				t.Errorf("span %s names %q", span.Name(), hidden)
			}
			for _, attr := range span.Attributes() {
				if strings.Contains(attr.Value.String(), hidden) {
					t.Errorf("span %s names %q", span.Name(), hidden)
				}
			}
		}
	}
}

// fixedFreshness says how current the backups are, or that it cannot say.
type fixedFreshness struct {
	f     backup.Freshness
	known bool
}

func (s fixedFreshness) BackupFreshness() (backup.Freshness, bool) { return s.f, s.known }

// TestBackupFreshnessGauges: the scheduled plans, and the moment the
// stalest is current to as Unix seconds - absent while it is zero; both
// absent with no source or one that cannot say, and after the source is
// detached. Whether the node could say is 1 or 0 while a source is attached
// - 0 is what CactusFSBackupFreshnessUnknown reads - and absent without one.
func TestBackupFreshnessGauges(t *testing.T) {
	t.Parallel()
	stalest := time.Date(2026, 12, 25, 3, 0, 0, 500_000_000, time.UTC)
	names := []string{"cactusfs_backup_plans_scheduled", "cactusfs_backup_stalest_plan_last_success_timestamp_seconds", "cactusfs_backup_freshness_known"}
	for name, tt := range map[string]struct {
		source telemetry.BackupFreshnessSource
		want   map[string]float64
	}{
		"no source":            {},
		"a source that cannot": {source: fixedFreshness{}, want: map[string]float64{"cactusfs_backup_freshness_known{}": 0}},
		"no plan": {source: fixedFreshness{known: true}, want: map[string]float64{
			"cactusfs_backup_plans_scheduled{}": 0, "cactusfs_backup_freshness_known{}": 1,
		}},
		"plans": {source: fixedFreshness{known: true, f: backup.Freshness{ScheduledPlans: 2, Stalest: stalest}}, want: map[string]float64{
			"cactusfs_backup_plans_scheduled{}": 2, "cactusfs_backup_stalest_plan_last_success_timestamp_seconds{}": 1798167600.5,
			"cactusfs_backup_freshness_known{}": 1,
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tel := newTelemetry(t, nil)
			if tt.source != nil {
				tel.ObserveBackupFreshness(tt.source)
			}
			got := freshnessSeries(t, tel, names)
			if len(got) != len(tt.want) {
				t.Errorf("exposed %v, want %v", got, tt.want)
			}
			for series, want := range tt.want {
				if value, ok := got[series]; !ok || value != want {
					t.Errorf("%s = %v, want %v", series, value, want)
				}
			}
			tel.ObserveBackupFreshness(nil)
			if got := freshnessSeries(t, tel, names); len(got) != 0 {
				t.Errorf("after the source was detached: %v", got)
			}
		})
	}
}

// freshnessSeries returns the series of the gauges named.
func freshnessSeries(t *testing.T, tel *telemetry.Telemetry, names []string) map[string]float64 {
	t.Helper()
	got := map[string]float64{}
	for series, value := range gauges(t, tel) {
		for _, name := range names {
			if strings.HasPrefix(series, name+"{") {
				got[series] = value
			}
		}
	}
	return got
}
