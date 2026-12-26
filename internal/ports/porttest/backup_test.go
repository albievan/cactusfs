package porttest_test

import (
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

func TestMemBackupRepositoryContract(t *testing.T) {
	t.Parallel()
	for name, lock := range map[string]bool{"with Object Lock": true, "without": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			porttest.BackupRepositoryContract(t, lock, func(*testing.T) (ports.BackupRepository, *porttest.Clock) {
				clock := porttest.NewClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
				return porttest.NewMemBackupRepository(lock, clock), clock
			})
		})
	}
}

func TestMemBackupStoreClockedContract(t *testing.T) {
	t.Parallel()
	porttest.BackupStoreClockedContract(t, func(*testing.T) (ports.BackupStore, string, *porttest.Clock) {
		clock := porttest.NewClock(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC))
		return porttest.NewMemBackupStore(nil, "node-a", clock.Now), "node-a", clock
	})
}
