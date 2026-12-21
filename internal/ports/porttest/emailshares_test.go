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

// memSchema17 is the fake of shares reading its senders from a fake of
// identities, both at level.
func memSchema17(level int) (porttest.Schema17, *porttest.Clock) {
	clock := porttest.NewClock(sharesNow)
	users := porttest.NewMemIAM()
	users.IAMLevel = level
	shares := porttest.NewMemEmailShares(clock)
	shares.Level, shares.Users = level, users
	return porttest.Schema17{Schema16: shares, Users: users}, clock
}

func TestMemSchema17Contract(t *testing.T) {
	t.Parallel()
	porttest.Schema17Contract(t, func(*testing.T) (porttest.Schema17, *porttest.Clock) { return memSchema17(ports.Level17) })
}

func TestMemBelowLevel17Contract(t *testing.T) {
	t.Parallel()
	porttest.BelowLevel17Contract(t, func(*testing.T) porttest.Schema17 {
		s, _ := memSchema17(ports.Level16)
		return s
	})
}
