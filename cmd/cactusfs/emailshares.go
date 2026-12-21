package main

import (
	"context"
	"crypto/rand"
	"log/slog"

	"github.com/albievan/cactusfs/internal/adapters/aeszip"
	"github.com/albievan/cactusfs/internal/adapters/mail/brand"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/buildinfo"
	"github.com/albievan/cactusfs/internal/domain/mail"
	"github.com/albievan/cactusfs/internal/ports"
)

// openEmailShares wires sending files by email (PLAN AT.11, ADR-0051): the
// replicated table of shares and Settings › Sharing of the metadata store,
// the AE-2 sealer, the mail of the node and its brand - the product, this
// release and the embedded mark - each port through its decorator. lifetime
// is what the work after an answer runs under - the mail of a code, the
// building and mailing of a package - until Close ends it and waits for
// it, before the store closes. The sweeper runs with the background and
// acts while this node leads; at metadata level 17 it stores the defaults of
// sharing once, when none are stored (PLAN AY.3).
func (n *node) openEmailShares(lifetime context.Context, identities ports.IAMStore, hasher ports.PasswordHasher, mailer ports.Mailer, logger *slog.Logger) error {
	shares := n.telemetry.InstrumentEmailShares(n.meta)
	settings := n.telemetry.InstrumentSharingSettings(n.meta)
	sealer := n.telemetry.InstrumentArchiveSealer(aeszip.New(rand.Reader))
	// Its own lifetime, which Close ends and waits for before the store
	// closes.
	lifetime, n.stopEmailShares = context.WithCancel(context.WithoutCancel(lifetime))
	var err error
	n.emailShares, err = app.NewEmailShareService(app.EmailShareServiceConfig{
		Shares: shares, Settings: settings, Objects: n.objects, Users: identities, Sessions: n.sessions, Hasher: hasher,
		Mail: n.mailSettings, Mailer: mailer, Sealer: sealer, Authz: n.authorizer, Auditor: n.auditor, Clock: n.clock,
		Entropy: rand.Reader, Logger: logger, Lifetime: lifetime,
		Brand: mail.Brand{Product: "CactusFS", Version: buildinfo.Get().Version, LogoPNG: brand.MarkPNG()},
	})
	if err != nil {
		return err
	}
	n.receive, err = app.NewReceiveService(app.ReceiveServiceConfig{
		Shares: shares, Objects: n.objects, Users: identities, Hasher: hasher, Authz: n.authorizer, Auditor: n.auditor,
		Clock: n.clock, Entropy: rand.Reader, Logger: logger,
	})
	if err != nil {
		return err
	}
	n.sharingSettings = app.NewSharingSettingsService(settings, n.authorizer, n.auditor)
	n.shareSweeper = app.NewShareSweeper(app.ShareSweeperConfig{
		Shares: shares, Settings: settings, Objects: n.objects, Auditor: n.auditor, Active: n.meta.IsLeader, Clock: n.clock, Logger: logger,
	})
	return nil
}
