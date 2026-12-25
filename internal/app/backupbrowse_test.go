package app_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// fakeReach is another node that can reach a destination: it answers with
// probe and page, or fails with err, and records what it was asked.
type fakeReach struct {
	probe ports.BackupProbe
	page  ports.BackupPage
	err   error

	mu     sync.Mutex
	tests  []string
	browse []ports.BackupBrowseQuery
}

func (r *fakeReach) TestBackupDestination(_ context.Context, destination, caller string) (ports.BackupProbe, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tests = append(r.tests, destination+" for "+caller)
	return r.probe, r.err
}

func (r *fakeReach) BrowseBackup(_ context.Context, q ports.BackupBrowseQuery) (ports.BackupPage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.browse = append(r.browse, q)
	return r.page, r.err
}

// browser is the browser of the fixture's backups, asking reach when this
// node cannot reach a destination.
func (e *engineFixture) browser(reach ports.BackupReach) *app.BackupBrowser {
	return app.NewBackupBrowser(app.BackupBrowserConfig{Store: e.b.store, Repositories: e.b.repos, KMS: e.kms, Authz: e.b.authz, Peers: reach})
}

// shown is a page's versions as key@versions, in order, with * for a
// delete marker.
func shown(page ports.BackupPage) []string {
	var out []string
	for _, v := range page.Versions {
		s := v.Key
		if v.DeleteMarker {
			s += "*"
		}
		out = append(out, s)
	}
	return out
}

// TestBackupBrowse: the buckets a backup holds and the versions of one, a
// page at a time; refused to whoever may not browse, and what is not a page
// of a backup.
func TestBackupBrowse(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, r := backedUp(t)
	e.put(t, "photos", "b2", []byte("bravo two"))
	b := e.browser(nil)

	all, err := b.Browse(ctx, porttest.Root(), ports.BackupBrowseQuery{Backup: r.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Buckets) != 1 || all.Buckets[0] != (ports.BackedUpBucket{Name: "photos", Versions: 4, Bytes: 17}) || all.Next != "" || len(all.Versions) != 0 {
		t.Errorf("the buckets = %+v", all)
	}
	whole, err := b.Browse(ctx, porttest.Root(), ports.BackupBrowseQuery{Backup: r.ID, Bucket: "photos"})
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(shown(whole)); got != "[a b c* c]" || whole.Next != "" {
		t.Errorf("the versions = %s, next %q", got, whole.Next)
	}
	for _, v := range whole.Versions {
		// The fixture's objects have no ETag of their own.
		if v.DeleteMarker && (v.Size != 0 || v.ETag != "" || !v.Latest) || !v.DeleteMarker && (v.Size == 0 || v.VersionID == "") {
			t.Errorf("a version listed as %+v", v)
		}
	}
	// Page by page, it is the same list.
	var paged []string
	q := ports.BackupBrowseQuery{Backup: r.ID, Bucket: "photos", Limit: 1}
	for range 10 {
		page, err := b.Browse(ctx, porttest.Root(), q)
		if err != nil {
			t.Fatal(err)
		}
		paged = append(paged, shown(page)...)
		if page.Next == "" {
			break
		}
		q.After = page.Next
	}
	if fmt.Sprint(paged) != "[a b c* c]" {
		t.Errorf("page by page = %v", paged)
	}
	for _, tc := range []struct {
		name   string
		prefix string
		want   string
	}{
		{"under a prefix", "b", "[b]"},
		{"under a prefix of a deleted key", "c", "[c* c]"},
		{"under a prefix nothing has", "z", "[]"},
		{"under a prefix before everything", "0", "[]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page, err := b.Browse(ctx, porttest.Root(), ports.BackupBrowseQuery{Backup: r.ID, Bucket: "photos", Prefix: tc.prefix})
			if err != nil || fmt.Sprint(shown(page)) != tc.want {
				t.Errorf("Browse = %v, %v; want %s", shown(page), err, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		name string
		p    iam.Principal
		q    ports.BackupBrowseQuery
		want error
	}{
		{"an auditor", userWith("auditor"), ports.BackupBrowseQuery{Backup: r.ID}, domain.ErrAccessDenied},
		{"read-only", userWith("read-only"), ports.BackupBrowseQuery{Backup: r.ID}, domain.ErrAccessDenied},
		{"too many", porttest.Root(), ports.BackupBrowseQuery{Backup: r.ID, Bucket: "photos", Limit: app.BackupBrowseLimit + 1}, domain.ErrInvalidArgument},
		{"a cursor no page gave", porttest.Root(), ports.BackupBrowseQuery{Backup: r.ID, Bucket: "photos", After: "%%"}, domain.ErrInvalidArgument},
		{"a cursor of no version", porttest.Root(), ports.BackupBrowseQuery{Backup: r.ID, Bucket: "photos", After: "YQ"}, domain.ErrInvalidArgument},
		{"a prefix without a bucket", porttest.Root(), ports.BackupBrowseQuery{Backup: r.ID, Prefix: "a"}, domain.ErrInvalidArgument},
		{"no such backup", porttest.Root(), ports.BackupBrowseQuery{Backup: fmt.Sprintf("%032x", 99)}, domain.ErrEntityNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := b.Browse(ctx, tc.p, tc.q); !errors.Is(err, tc.want) {
				t.Errorf("Browse = %v, want %v", err, tc.want)
			}
		})
	}
	running := e.start(t)
	if _, err := b.Browse(ctx, porttest.Root(), ports.BackupBrowseQuery{Backup: running.ID}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("Browse of a running backup = %v", err)
	}
}

// TestBackupBrowseElsewhere: a backup at a directory this node does not
// declare is read by a node that does; when none answers it cannot be read
// now. A node asked through node RPC reads without asking further.
func TestBackupBrowseElsewhere(t *testing.T) {
	t.Parallel()
	page := ports.BackupPage{Buckets: []ports.BackedUpBucket{{Name: "photos", Versions: 4, Bytes: 17}}}
	for _, tc := range []struct {
		name  string
		reach *fakeReach
		want  error
	}{
		{"no other node", nil, domain.ErrUnavailable},
		{"another node reads", &fakeReach{page: page}, nil},
		{"no node declares it", &fakeReach{err: domain.ErrNotSupported}, domain.ErrUnavailable},
		{"no node answers", &fakeReach{err: domain.ErrUnavailable}, domain.ErrUnavailable},
		{"gone meanwhile", &fakeReach{err: domain.ErrEntityNotFound}, domain.ErrEntityNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, r := backedUp(t)
			e.b.repos.Missing = map[string]bool{"vault": true}
			ctx := context.Background()
			var reach ports.BackupReach
			if tc.reach != nil {
				reach = tc.reach
			}
			b := e.browser(reach)
			q := ports.BackupBrowseQuery{Backup: r.ID}
			got, err := b.Browse(ctx, porttest.Root(), q)
			if !errors.Is(err, tc.want) || (tc.want == nil) != (err == nil) {
				t.Fatalf("Browse = %v, want %v", err, tc.want)
			}
			if err == nil && fmt.Sprint(got) != fmt.Sprint(page) {
				t.Errorf("Browse = %+v, want the other node's %+v", got, page)
			}
			if tc.reach != nil && (len(tc.reach.browse) != 1 || tc.reach.browse[0] != q) {
				t.Errorf("the other node was asked %+v", tc.reach.browse)
			}
			if _, err := b.BrowseHere(ctx, q); !errors.Is(err, domain.ErrNotSupported) {
				t.Errorf("BrowseHere of a directory not declared = %v", err)
			}
		})
	}
}

// TestBackupHere: what node RPC serves of this node is TestHere and
// BrowseHere, which ask no authorizer.
func TestBackupHere(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, r := backedUp(t)
	here := app.BackupHere{Destinations: e.b.dests, Browser: e.browser(nil)}
	probe, err := here.TestBackupDestination(ctx, "vault", "user/alice")
	if err != nil || !probe.OK || probe.Node != "node-a" {
		t.Errorf("TestBackupDestination = %+v, %v", probe, err)
	}
	page, err := here.BrowseBackup(ctx, ports.BackupBrowseQuery{Backup: r.ID, Bucket: "photos", Prefix: "a"})
	if err != nil || fmt.Sprint(shown(page)) != "[a]" {
		t.Errorf("BrowseBackup = %v, %v", shown(page), err)
	}
	if _, err := here.TestBackupDestination(ctx, "missing", "user/alice"); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("TestBackupDestination of no destination = %v", err)
	}
}
