package porttest_test

import (
	"errors"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/share"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// sharesNow is the time the fakes of files sent by email begin at.
var sharesNow = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

func TestMemSchema16Contract(t *testing.T) {
	t.Parallel()
	porttest.Schema16Contract(t, func(*testing.T) (porttest.Schema16, *porttest.Clock) {
		clock := porttest.NewClock(sharesNow)
		return porttest.NewMemEmailShares(clock), clock
	})
}

func TestMemBelowLevel16Contract(t *testing.T) {
	t.Parallel()
	for _, level := range []int{ports.Level13, ports.Level14, ports.Level16 - 1} {
		porttest.BelowLevel16Contract(t, func(*testing.T) porttest.Schema16 {
			m := porttest.NewMemEmailShares(porttest.NewClock(sharesNow))
			m.Level = level
			return m
		})
	}
}

// TestMemEmailSharesFailWrites: a store that cannot write changes nothing
// and appends nothing.
func TestMemEmailSharesFailWrites(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	broken := errors.New("disk full")
	m := porttest.NewMemEmailShares(porttest.NewClock(sharesNow))
	m.FailWrites = broken
	if err := m.PutSharingSettings(ctx, share.DefaultSettings(), audit.Record{Time: sharesNow, Actor: "root", Action: "admin:PutSharingSettings", Resource: "sharing-settings", Outcome: audit.Succeeded}); !errors.Is(err, broken) {
		t.Errorf("PutSharingSettings = %v", err)
	}
	if n, err := m.LatestAuditSequence(ctx); err != nil || n != 0 {
		t.Errorf("the trail after a failed write = %d, %v", n, err)
	}
}
