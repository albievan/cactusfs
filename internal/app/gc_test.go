package app_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// TestHeldDataSurvivesDiscardAndCollection (PLAN BQ.7): data a backup's
// hold keeps is not removed when its last version goes (discardData asks
// the index) nor by a pass of the collector long after the grace period;
// once the hold ends, the collector removes it.
func TestHeldDataSurvivesDiscardAndCollection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := erasureFixture(t)
	for _, d := range f.drives {
		d.Now = func() time.Time { return testNow.Add(-48 * time.Hour) }
	}
	f.versioning(t, "b", bucket.VersioningEnabled)
	v := f.put(t, "b", "k", randomBytes(t, 30_000))
	f.meta.HoldData(v.DataID)
	ref := v.Ref()
	if _, err := f.objects.Delete(ctx, porttest.Root(), app.DeleteInput{Bucket: "b", Key: "k", Version: &ref}); err != nil {
		t.Fatal(err)
	}
	if f.shardCount() != sixDrives {
		t.Fatalf("%d shards after the version went, want the %d its hold keeps", f.shardCount(), sixDrives)
	}
	collector := app.NewCollector(app.CollectorConfig{
		Drives: asStores(f.drives), Index: f.meta, Clock: f.clock, Grace: 24 * time.Hour, Logger: slog.New(slog.DiscardHandler),
	})
	for _, tc := range []struct {
		name    string
		release bool
		want    int
	}{
		{"held", false, sixDrives},
		{"released", true, 0},
	} {
		if tc.release {
			f.meta.ReleaseData(v.DataID)
		}
		if _, err := collector.RunOnce(ctx); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := f.shardCount(); got != tc.want {
			t.Errorf("%s: %d shards after a pass, want %d", tc.name, got, tc.want)
		}
	}
}
