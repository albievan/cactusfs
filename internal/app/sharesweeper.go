package app

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/share"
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
//
// Once every member is at metadata level 17 it also stores the defaults of
// sharing (share.DefaultSettings) - once, and only while no settings are
// stored (PLAN AY.3): settings an administrator stored are never replaced.
type ShareSweeper struct {
	cfg ShareSweeperConfig
	// defaulted is set once the settings are known to be stored, by the
	// sweeper or by an administrator: nothing more is asked of them.
	defaulted atomic.Bool
}

// ShareSweeperConfig lists what a ShareSweeper depends on.
type ShareSweeperConfig struct {
	Shares ports.EmailShares
	// Settings is where the defaults of sharing are stored once; nil
	// stores none.
	Settings ports.SharingSettingsStore
	Objects  *ObjectService
	Auditor  *Auditor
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
	s.storeDefaults(ctx)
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

// storeDefaults stores the defaults of sharing, share.DefaultSettings, when
// no settings are stored, in one entry that keeps them only while none are
// (ports.SharingSettingsStore.StoreSharingDefaults), audited as system. It
// reads first whether settings are stored, so that no entry is proposed that
// would change nothing; once they are known to be, it asks no more. Below
// metadata level 17 nothing is stored, and nothing is said: the next sweep
// asks again.
func (s *ShareSweeper) storeDefaults(ctx context.Context) {
	if s.cfg.Settings == nil || s.defaulted.Load() {
		return
	}
	var below *ports.BelowLevelError
	stored, err := s.cfg.Settings.SharingSettingsStored(ctx)
	switch {
	case errors.As(err, &below):
		return
	case err != nil:
		s.cfg.Logger.WarnContext(ctx, "whether the settings of sharing are stored could not be read", slog.String("error", errorKind(err)))
		return
	case stored:
		s.defaulted.Store(true)
		return
	}
	settings := share.DefaultSettings()
	details := sharingSettingsDetails(settings)
	details["reason"] = "the defaults of metadata level 17: no settings were stored"
	record := s.cfg.Auditor.System(string(iam.ActionPutSharingSettings), sharingSettingsResource().String(), details)
	kept, err := s.cfg.Settings.StoreSharingDefaults(ctx, settings, record)
	switch {
	case errors.As(err, &below):
		return
	case err != nil:
		s.cfg.Logger.WarnContext(ctx, "the defaults of sharing could not be stored", slog.String("error", errorKind(err)))
		return
	}
	s.defaulted.Store(true)
	if kept {
		s.cfg.Logger.InfoContext(ctx, "the defaults of sharing are stored", slog.Int("record_retention_days", int(settings.RecordRetention/(24*time.Hour))))
	}
}
