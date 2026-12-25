package main

import (
	"errors"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/share"
	"github.com/albievan/cactusfs/internal/ports"
)

// TestANodeWiresEmailShares holds the composition root to sending files by
// email (PLAN AT.11, ADR-0051): a standalone node, with nothing outside it,
// has the use cases over its replicated store at level 17; Settings ›
// Sharing reads the defaults of schema 16 until stored, is kept and read
// back through Raft; without mail the feature says so and refuses a code;
// the sweeper runs on the leader and keeps the settings an administrator
// stored (PLAN AY.3); and the metrics of sharing and of its ports are
// exposed from the start.
func TestANodeWiresEmailShares(t *testing.T) {
	t.Parallel()
	n := mustStart(t, nodeConfig(t.TempDir())).node
	ctx := t.Context()
	root := iam.Principal{AccessKeyID: "ROOT", Root: true}
	if n.emailShares == nil || n.receive == nil || n.sharingSettings == nil || n.shareSweeper == nil {
		t.Fatal("a use case of sharing by email is not wired")
	}
	if level, err := n.meta.MetadataLevel(); err != nil || level != ports.Level18 {
		t.Fatalf("a standalone node is at level %d, %v", level, err)
	}
	if got, err := n.sharingSettings.Get(ctx, root); err != nil || got != share.Schema16Settings() {
		t.Fatalf("the settings of a new deployment = %+v, %v", got, err)
	}
	changed := share.DefaultSettings()
	changed.LinkTTL = 2 * time.Hour
	if _, err := n.sharingSettings.Put(ctx, root, changed); err != nil {
		t.Fatal(err)
	}
	if got, err := n.sharingSettings.Get(ctx, root); err != nil || got != changed {
		t.Errorf("the settings kept = %+v, %v", got, err)
	}
	available, err := n.emailShares.Availability(ctx, root)
	if err != nil || available.Enabled || available.Reason != app.AvailabilityNoMail || available.Settings != changed {
		t.Errorf("Availability without mail = %+v, %v", available, err)
	}
	if err := n.buckets.Create(ctx, root, "photos"); err != nil {
		t.Fatal(err)
	}
	if _, err := n.emailShares.RequestCode(ctx, root, "", app.ShareCodeInput{Bucket: "photos", Key: "a"}); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("a code for root = %v", err)
	}
	n.shareSweeper.Sweep(ctx)
	if got, err := n.sharingSettings.Get(ctx, root); err != nil || got != changed {
		t.Errorf("the settings after a sweep = %+v, %v; want those kept", got, err)
	}
	metrics := samples(t, n.telemetry)
	for _, name := range []string{
		`cactusfs_email_shares_total{outcome=sent}`, `cactusfs_email_share_downloads_total{outcome=completed}`,
		`cactusfs_email_share_attempts_total{kind=claim,outcome=refused}`, `cactusfs_share_archive_bytes_total{}`,
		`cactusfs_port_calls_total{method=GetSharingSettings,port=sharing_settings,result=ok}`,
		// The sweep read that nothing is due, and proposed nothing.
		`cactusfs_port_calls_total{method=SharesDue,port=email_shares,result=ok}`,
		// It read that settings are stored, and stored no defaults.
		`cactusfs_port_calls_total{method=SharingSettingsStored,port=sharing_settings,result=ok}`,
	} {
		if _, ok := metrics[name]; !ok {
			t.Errorf("%s is not exposed", name)
		}
	}
	if _, ok := metrics[`cactusfs_port_calls_total{method=ExpireShares,port=email_shares,result=ok}`]; ok {
		t.Error("a sweep with nothing due proposed an expiry")
	}
	if _, ok := metrics[`cactusfs_port_calls_total{method=StoreSharingDefaults,port=sharing_settings,result=ok}`]; ok {
		t.Error("a sweep stored the defaults over the settings kept")
	}
}
