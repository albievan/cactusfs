package noderpc_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/albievan/cactusfs/internal/adapters/noderpc"
	nodev1 "github.com/albievan/cactusfs/internal/adapters/noderpc/nodev1/cactusfs/node/v1"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/ports"
)

// reachMark stands for the words of a failure and a path, which never cross
// the wire.
const reachMark = "/srv/MARK-reach-5c0e/backups"

// backupID is the ID of a backup the tests browse.
const backupID = "0123456789abcdef0123456789abcdef"

// scriptedReach answers as it is told, and records what it was asked.
type scriptedReach struct {
	mu     sync.Mutex
	probe  ports.BackupProbe
	page   ports.BackupPage
	err    error
	tests  []string
	browse []ports.BackupBrowseQuery
}

func (s *scriptedReach) TestBackupDestination(_ context.Context, destination, caller string) (ports.BackupProbe, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tests = append(s.tests, destination+" by "+caller)
	return s.probe, s.err
}

func (s *scriptedReach) BrowseBackup(_ context.Context, q ports.BackupBrowseQuery) (ports.BackupPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.browse = append(s.browse, q)
	return s.page, s.err
}

// TestBackupReachOverMutualTLS: a node that declares the directory tests the
// destination and reads a backup for the node that asks; one that cannot
// reach it is unavailable, one of an older release cannot be asked; the
// words of an error never cross.
func TestBackupReachOverMutualTLS(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	page := ports.BackupPage{
		Buckets: []ports.BackedUpBucket{{Name: "photos", Versions: 3, Bytes: 12}},
		Versions: []ports.BackedUpVersion{
			{Key: "a", VersionID: "v1", Latest: true, Size: 5, ETag: `"e"`, ModifiedAt: at},
			{Key: "c", VersionID: "v2", Latest: true, DeleteMarker: true, ModifiedAt: at},
		},
		Next: "Yw",
	}
	probe := ports.BackupProbe{OK: true, Capabilities: ports.BackupCapabilities{ReadOnlyFiles: true}, Node: "storage-2"}
	for name, tt := range map[string]struct {
		err error
		old bool
		is  error
	}{
		"answered":          {},
		"not declared here": {err: fmt.Errorf("%w: %s", domain.ErrNotSupported, reachMark), is: domain.ErrUnavailable},
		"not there":         {err: fmt.Errorf("%w: %s", domain.ErrEntityNotFound, reachMark), is: domain.ErrEntityNotFound},
		"an older release":  {old: true, is: domain.ErrNotSupported},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPKI(t)
			reach := &scriptedReach{probe: probe, page: page, err: tt.err}
			var node *served
			if tt.old {
				node = serve(t, p, "storage-2")
			} else {
				node = serveWith(t, p, "storage-2", func(cfg *noderpc.ServerConfig) { cfg.Backups = reach })
			}
			client := clientFor(t, p.identity("gateway-1"), map[string]string{"storage-2": node.address})
			gotProbe, testErr := client.TestBackupDestination(t.Context(), "storage-2", "vault", "user/alice")
			q := ports.BackupBrowseQuery{Backup: backupID, Bucket: "photos", Prefix: "a", After: "YQ", Limit: 2}
			gotPage, browseErr := client.BrowseBackup(t.Context(), "storage-2", q)
			if tt.is != nil {
				for _, err := range []error{testErr, browseErr} {
					if !errors.Is(err, tt.is) {
						t.Errorf("= %v; want %v", err, tt.is)
					}
					if strings.Contains(fmt.Sprint(err), "MARK-reach") {
						t.Errorf("the words of the other node's error came across: %v", err)
					}
				}
				return
			}
			if testErr != nil || gotProbe != probe {
				t.Errorf("TestBackupDestination = %+v, %v; want %+v", gotProbe, testErr, probe)
			}
			if browseErr != nil || fmt.Sprint(gotPage) != fmt.Sprint(page) {
				t.Errorf("BrowseBackup = %+v, %v; want %+v", gotPage, browseErr, page)
			}
			if len(reach.tests) != 1 || reach.tests[0] != "vault by user/alice" || len(reach.browse) != 1 || reach.browse[0] != q {
				t.Errorf("the node was asked %v and %+v", reach.tests, reach.browse)
			}
		})
	}
}

// TestBackupReachRefusesWhatIsNone: a name no destination has, an ID no
// backup has and a page out of bounds are refused before the node's reach
// is asked.
func TestBackupReachRefusesWhatIsNone(t *testing.T) {
	t.Parallel()
	p := newPKI(t)
	reach := &scriptedReach{}
	node := serveWith(t, p, "storage-2", func(cfg *noderpc.ServerConfig) { cfg.Backups = reach })
	client := clientFor(t, p.identity("gateway-1"), map[string]string{"storage-2": node.address})
	ctx := t.Context()
	for _, tc := range []struct {
		name string
		call func() error
		want error
	}{
		{"a name no destination has", func() error {
			_, err := client.TestBackupDestination(ctx, "storage-2", "Not A Name", "user/alice")
			return err
		}, domain.ErrEntityNotFound},
		{"no caller", func() error { _, err := client.TestBackupDestination(ctx, "storage-2", "vault", ""); return err }, domain.ErrInvalidArgument},
		{"an ID no backup has", func() error {
			_, err := client.BrowseBackup(ctx, "storage-2", ports.BackupBrowseQuery{Backup: "nope"})
			return err
		}, domain.ErrEntityNotFound},
		{"a bucket no bucket has", func() error {
			_, err := client.BrowseBackup(ctx, "storage-2", ports.BackupBrowseQuery{Backup: backupID, Bucket: "No_Bucket"})
			return err
		}, domain.ErrInvalidArgument},
		{"a prefix too long", func() error {
			_, err := client.BrowseBackup(ctx, "storage-2", ports.BackupBrowseQuery{Backup: backupID, Bucket: "photos", Prefix: strings.Repeat("k", 1025)})
			return err
		}, domain.ErrInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(); !errors.Is(err, tc.want) {
				t.Errorf("= %v, want %v", err, tc.want)
			}
		})
	}
	if len(reach.tests) != 0 || len(reach.browse) != 0 {
		t.Errorf("the node's reach was asked %v and %+v", reach.tests, reach.browse)
	}
}

// hostileReach answers the calls of backups with whatever it is given.
type hostileReach struct {
	nodev1.UnimplementedNodeServiceServer
	probe *nodev1.TestBackupDestinationResponse
	page  *nodev1.BrowseBackupResponse
}

func (h hostileReach) TestBackupDestination(context.Context, *nodev1.TestBackupDestinationRequest) (*nodev1.TestBackupDestinationResponse, error) {
	return h.probe, nil
}

func (h hostileReach) BrowseBackup(context.Context, *nodev1.BrowseBackupRequest) (*nodev1.BrowseBackupResponse, error) {
	return h.page, nil
}

// TestBackupReachTakesOnlyWhatABackupHolds: whatever the other node sends,
// the one that asked takes a class that is a word only of a failure, a node
// that is a node's ID, and a page in bounds of what a backup can hold.
func TestBackupReachTakesOnlyWhatABackupHolds(t *testing.T) {
	t.Parallel()
	p := newPKI(t)
	versions := []*nodev1.BackupVersionEntry{
		{Key: "a", VersionId: "v1", Size: -4, Etag: strings.Repeat("e", 300)},
		{Key: "", VersionId: "v2"},
		{Key: "b", VersionId: ""},
		{Key: "c", VersionId: strings.Repeat("v", 200)},
	}
	for range 1200 {
		versions = append(versions, &nodev1.BackupVersionEntry{Key: "d", VersionId: "v4"})
	}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(p.identity("storage-2").Server())))
	nodev1.RegisterNodeServiceServer(server, hostileReach{
		probe: &nodev1.TestBackupDestinationResponse{Ok: false, Class: reachMark, Node: reachMark},
		page: &nodev1.BrowseBackupResponse{
			Buckets:  []*nodev1.BackupBucket{{Name: "photos", Versions: -1, Bytes: -2}, {Name: reachMark}},
			Versions: versions, Next: strings.Repeat("n", 3000),
		},
	})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	client := clientFor(t, p.identity("gateway-1"), map[string]string{"storage-2": listener.Addr().String()})
	probe, err := client.TestBackupDestination(t.Context(), "storage-2", "vault", "user/alice")
	if err != nil || probe != (ports.BackupProbe{Class: backup.ClassInternal}) {
		t.Errorf("TestBackupDestination = %+v, %v", probe, err)
	}
	page, err := client.BrowseBackup(t.Context(), "storage-2", ports.BackupBrowseQuery{Backup: backupID, Bucket: "photos"})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Buckets) != 1 || page.Buckets[0] != (ports.BackedUpBucket{Name: "photos"}) || page.Next != "" {
		t.Errorf("the buckets %+v, next %q", page.Buckets, page.Next)
	}
	if len(page.Versions) != 1000 || page.Versions[0].Key != "a" || page.Versions[0].Size != 0 || page.Versions[0].ETag != "" || page.Versions[1].Key != "d" {
		t.Errorf("%d versions, the first %+v", len(page.Versions), page.Versions[0])
	}
}
