package app

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// DefaultShareSweepEvery is how often the leader sweeps the shares when
// ShareSweeperConfig.Every is 0.
const DefaultShareSweepEvery = time.Minute

// shareSweepRounds bounds how many expiries one sweep proposes: each ends
// at most ports.MaxSharesExpiredAtOnce shares.
const shareSweepRounds = 10

// ActionSweepShares is the action of the audit trail for the sweeper's
// entries: done by the node, asked of nobody.
const ActionSweepShares iam.Action = "share:Sweep"

// ShareSweeper ends the shares whose time is over and purges the records of
// those that ended a retention ago (ADR-0051 items 7 and 11), on the
// metadata leader only: links past their expiry that no download holds,
// and builds that never finished, expire, and their packages are
// discarded; records older than Settings › Sharing's retention go, with
// old code requests. A package the sweeper misses is the collector's, once
// no share names it. Every batch is bounded and is one entry.
type ShareSweeper struct {
	cfg ShareSweeperConfig
}

// ShareSweeperConfig lists what a ShareSweeper depends on.
type ShareSweeperConfig struct {
	Shares  ports.EmailShares
	Objects *ObjectService
	Auditor *Auditor
	// Active says whether this node leads the metadata group; only the
	// leader sweeps.
	Active func() bool
	// Clock is what is due is judged by, before an entry is proposed; the
	// entry judges again at its own time.
	Clock  ports.Clock
	Logger *slog.Logger
	// Every is how often it sweeps; 0 is DefaultShareSweepEvery.
	Every time.Duration
}

// NewShareSweeper returns a ShareSweeper.
func NewShareSweeper(cfg ShareSweeperConfig) *ShareSweeper {
	if cfg.Every <= 0 {
		cfg.Every = DefaultShareSweepEvery
	}
	return &ShareSweeper{cfg: cfg}
}

// Run sweeps every Every until ctx ends.
func (s *ShareSweeper) Run(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.Every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.Sweep(ctx)
		}
	}
}

// Sweep sweeps once, on the leader: it reads first whether anything is
// due, and proposes only what would change something - expiries until none
// is due or shareSweepRounds were made, then one purge. Each share ended and
// each purge is audited in its entry, as system. Below metadata level 16
// there is nothing to sweep, and nothing is said.
func (s *ShareSweeper) Sweep(ctx context.Context) {
	if s.cfg.Active != nil && !s.cfg.Active() {
		return
	}
	var below *ports.BelowLevelError
	expire, purge, err := s.cfg.Shares.SharesDue(ctx, s.cfg.Clock.Now())
	switch {
	case errors.As(err, &below):
		return
	case err != nil:
		s.cfg.Logger.WarnContext(ctx, "what is due of the shares could not be read", slog.String("error", errorKind(err)))
		return
	}
	record := s.cfg.Auditor.System(string(ActionSweepShares), "email-shares", nil)
	for round := 0; expire && round < shareSweepRounds; round++ {
		ended, err := s.cfg.Shares.ExpireShares(ctx, ports.MaxSharesExpiredAtOnce, record)
		if err != nil {
			s.cfg.Logger.WarnContext(ctx, "the shares due could not be expired", slog.String("error", errorKind(err)))
			return
		}
		for _, sh := range ended {
			s.cfg.Objects.DiscardPackage(ctx, sh.Extent)
		}
		expire = len(ended) == ports.MaxSharesExpiredAtOnce
	}
	if !purge {
		return
	}
	if _, err := s.cfg.Shares.PurgeShares(ctx, ports.MaxSharesPurgedAtOnce, record); err != nil {
		s.cfg.Logger.WarnContext(ctx, "the records of ended shares could not be purged", slog.String("error", errorKind(err)))
	}
}
