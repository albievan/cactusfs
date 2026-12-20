package app

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/albievan/cactusfs/internal/domain/audit"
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

// Sweep sweeps once, on the leader: expiries until none is due or
// shareSweepRounds were made, then one purge. Below metadata level 16 there
// is nothing to sweep, and nothing is said.
func (s *ShareSweeper) Sweep(ctx context.Context) {
	if s.cfg.Active != nil && !s.cfg.Active() {
		return
	}
	var below *ports.BelowLevelError
	for range shareSweepRounds {
		// The entry carries no record: one is written for what it ended,
		// and none for a sweep that found nothing.
		ended, err := s.cfg.Shares.ExpireShares(ctx, ports.MaxSharesExpiredAtOnce, audit.Record{})
		if errors.As(err, &below) {
			return
		}
		if err != nil {
			s.cfg.Logger.WarnContext(ctx, "the shares due could not be expired", slog.String("error", errorKind(err)))
			return
		}
		for _, sh := range ended {
			s.cfg.Objects.DiscardPackage(ctx, sh.Extent)
			s.cfg.Auditor.Succeeded(ctx, s.cfg.Auditor.System(string(ActionSweepShares), "email-share/"+sh.ID,
				map[string]string{"step": "ended", "status": string(sh.Status)}))
		}
		if len(ended) < ports.MaxSharesExpiredAtOnce {
			break
		}
	}
	purged, err := s.cfg.Shares.PurgeShares(ctx, ports.MaxSharesPurgedAtOnce, audit.Record{})
	switch {
	case errors.As(err, &below):
	case err != nil:
		s.cfg.Logger.WarnContext(ctx, "the records of ended shares could not be purged", slog.String("error", errorKind(err)))
	case purged > 0:
		s.cfg.Auditor.Succeeded(ctx, s.cfg.Auditor.System(string(ActionSweepShares), "email-shares",
			map[string]string{"step": "records purged", "count": strconv.Itoa(purged)}))
	}
}
