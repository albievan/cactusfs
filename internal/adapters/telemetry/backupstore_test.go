package telemetry_test

import (
	"context"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/telemetry"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// scriptedReach is another node that answers as it is told.
type scriptedReach struct{ err error }

func (r scriptedReach) TestBackupDestination(context.Context, string, string) (ports.BackupProbe, error) {
	return ports.BackupProbe{OK: true, Node: "node-b"}, r.err
}

func (r scriptedReach) BrowseBackup(context.Context, ports.BackupBrowseQuery) (ports.BackupPage, error) {
	return ports.BackupPage{Next: "n"}, r.err
}

// TestBackupStoreAndReachAreCountedAndTraced: the store of backups, the
// opener of repositories and the other nodes that reach a destination keep
// what they answer through their decorators, and every call is counted
// under its port; a repository opened is one the decorator of repositories
// wraps.
func TestBackupStoreAndReachAreCountedAndTraced(t *testing.T) {
	t.Parallel()
	tel := newTelemetry(t, nil)
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	store := tel.InstrumentBackupStore(porttest.NewMemBackupStore(porttest.NewMemMetadata(), "node-a", func() time.Time { return now }))
	d := porttest.SampleDestination("vault", "vault", backup.PurposeData, 1)
	if _, err := store.PutBackupDestination(ctx, d, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetBackupDestination(ctx, "vault"); err != nil || got.Name != "vault" {
		t.Fatalf("GetBackupDestination = %+v, %v", got, err)
	}
	if _, err := store.GetBackup(ctx, porttest.SampleBackupID(9)); err == nil {
		t.Error("GetBackup of no backup succeeded")
	}
	repos := tel.InstrumentBackupRepositories(porttest.NewMemBackupRepositories(false, nil))
	opened, err := repos.Open(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := opened.(telemetry.Instrumented); !ok {
		t.Errorf("an opened repository is a %T, not one the decorator wraps", opened)
	}
	reach := tel.InstrumentBackupReach(scriptedReach{})
	if probe, err := reach.TestBackupDestination(ctx, "vault", "user/alice"); err != nil || probe.Node != "node-b" {
		t.Errorf("TestBackupDestination = %+v, %v", probe, err)
	}
	if page, err := reach.BrowseBackup(ctx, ports.BackupBrowseQuery{Backup: porttest.SampleBackupID(1)}); err != nil || page.Next != "n" {
		t.Errorf("BrowseBackup = %+v, %v", page, err)
	}
	for _, labels := range []string{
		"method=PutBackupDestination port=backup_store result=ok",
		"method=GetBackupDestination port=backup_store result=ok",
		"method=GetBackup port=backup_store result=error",
		"method=Open port=backup_repositories result=ok",
		"method=TestBackupDestination port=backup_reach result=ok",
		"method=BrowseBackup port=backup_reach result=ok",
	} {
		if got := series(t, tel, "cactusfs_port_calls_total")[labels]; got != 1 {
			t.Errorf("cactusfs_port_calls_total{%s} = %v, want 1", labels, got)
		}
	}
}
