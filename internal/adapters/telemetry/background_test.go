package telemetry_test

import (
	"testing"

	"github.com/albievan/cactusfs/internal/adapters/telemetry"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain/iam"
)

// backgroundSeries reads the gauges of background work, by name and class.
func backgroundSeries(t *testing.T, tel *telemetry.Telemetry) map[string]float64 {
	t.Helper()
	families, err := tel.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	series := map[string]float64{}
	for _, family := range families {
		switch family.GetName() {
		case "cactusfs_foreground_inflight", "cactusfs_background_budget", "cactusfs_background_max",
			"cactusfs_background_threads", "cactusfs_background_connections":
			for _, m := range family.GetMetric() {
				name := family.GetName()
				for _, label := range m.GetLabel() {
					name += "/" + label.GetValue()
				}
				series[name] = m.GetGauge().GetValue()
			}
		}
	}
	return series
}

// TestBackgroundGauges: the gauges of background work say what the governor
// counts, and are absent while no governor is attached.
func TestBackgroundGauges(t *testing.T) {
	t.Parallel()
	tel := newTelemetry(t, nil)
	if series := backgroundSeries(t, tel); len(series) != 0 {
		t.Fatalf("before a governor: %v", series)
	}
	g := app.NewGovernor(16)
	g.Foreground(iam.Principal{User: "alice"}, app.LoadUpload)
	g.Foreground(iam.Principal{User: "alice"}, app.LoadDownload)
	tel.ObserveBackground(g)
	want := map[string]float64{
		"cactusfs_foreground_inflight/upload": 1, "cactusfs_foreground_inflight/download": 1,
		"cactusfs_background_budget": 10, "cactusfs_background_max": 16,
		"cactusfs_background_threads": 0, "cactusfs_background_connections": 0,
	}
	got := backgroundSeries(t, tel)
	if len(got) != len(want) {
		t.Errorf("series = %v", got)
	}
	for name, value := range want {
		if got[name] != value {
			t.Errorf("%s = %v, want %v", name, got[name], value)
		}
	}
	tel.ObserveBackground(nil)
	if series := backgroundSeries(t, tel); len(series) != 0 {
		t.Errorf("after detaching: %v", series)
	}
}
