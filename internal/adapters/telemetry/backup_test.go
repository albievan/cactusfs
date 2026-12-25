package telemetry_test

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/albievan/cactusfs/internal/adapters/backupcache"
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
