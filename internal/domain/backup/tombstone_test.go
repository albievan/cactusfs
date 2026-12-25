package backup_test

import (
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain/backup"
)

func TestTombstonesOf(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		run  backup.Run
		want []backup.Tombstone
	}{
		{
			name: "data and configuration",
			run:  backup.Run{ID: "r", DataDestination: "d", DataRepo: "rd", ConfigDestination: "c", ConfigRepo: "rc"},
			want: []backup.Tombstone{{Destination: "d", RepoID: "rd", Run: "r", Since: at}, {Destination: "c", RepoID: "rc", Run: "r", Since: at}},
		},
		{
			name: "configuration only",
			run:  backup.Run{ID: "r", ConfigDestination: "c", ConfigRepo: "rc"},
			want: []backup.Tombstone{{Destination: "c", RepoID: "rc", Run: "r", Since: at}},
		},
		{name: "no repository", run: backup.Run{ID: "r", DataDestination: "d"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := backup.TombstonesOf(tc.run, at)
			if len(got) != len(tc.want) {
				t.Fatalf("TombstonesOf = %+v, want %+v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("tombstone %d = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}
