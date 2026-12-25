package app

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// BackupBrowseLimit is the most versions a page of a backup's contents
// holds, and how many it holds when no limit is asked.
const BackupBrowseLimit = 1000

// maxBrowsePrefix bounds the prefix a backup's contents are listed under,
// as a key is bounded.
const maxBrowsePrefix = 1024

// BackupBrowser lists what a backup holds (ADR-0058, admin:BrowseBackup):
// the buckets, or the versions of one bucket under a prefix, read from the
// backup's manifest at its destination - never its data, key material or
// user metadata. A filesystem destination this node does not declare is read
// by a node that does.
type BackupBrowser struct {
	store ports.BackupStore
	repos ports.BackupRepositories
	kms   ports.KMS
	authz ports.Authorizer
	peers ports.BackupReach
}

// BackupBrowserConfig lists what a BackupBrowser depends on.
type BackupBrowserConfig struct {
	Store        ports.BackupStore
	Repositories ports.BackupRepositories
	KMS          ports.KMS
	Authz        ports.Authorizer
	// Peers, when not nil, read a backup whose destination this node
	// cannot reach on a node that can.
	Peers ports.BackupReach
}

// NewBackupBrowser returns a BackupBrowser.
func NewBackupBrowser(cfg BackupBrowserConfig) *BackupBrowser {
	return &BackupBrowser{store: cfg.Store, repos: cfg.Repositories, kms: cfg.KMS, authz: cfg.Authz, peers: cfg.Peers}
}

// Browse lists a page of what a backup holds, on behalf of p.
func (b *BackupBrowser) Browse(ctx context.Context, p iam.Principal, q ports.BackupBrowseQuery) (ports.BackupPage, error) {
	r := iam.Resource{Admin: backup.RunResource(q.Backup)}
	if err := b.authz.Authorize(ctx, iam.Request{Principal: p, Action: iam.ActionBrowseBackup, Resource: r}); err != nil {
		return ports.BackupPage{}, fmt.Errorf("backup.Browse: %w", err)
	}
	page, err := b.BrowseHere(ctx, q)
	if errors.Is(err, domain.ErrNotSupported) {
		// A directory this node does not declare: a node that does reads
		// it. When none does, or none is reached, the backup cannot be
		// read now.
		err = fmt.Errorf("%w: no node that can reach the destination answers", domain.ErrUnavailable)
		if b.peers != nil {
			elsewhere, peerErr := b.peers.BrowseBackup(ctx, q)
			switch {
			case peerErr == nil:
				page, err = elsewhere, nil
			case !errors.Is(peerErr, domain.ErrNotSupported) && !errors.Is(peerErr, domain.ErrUnavailable):
				err = peerErr
			}
		}
	}
	if err != nil {
		return ports.BackupPage{}, fmt.Errorf("backup.Browse: %w", err)
	}
	return page, nil
}

// BrowseHere lists a page of what a backup holds from this node,
// authorizing nothing: it is Browse's own step, and what node RPC asks of a
// node that can reach the destination on behalf of one that cannot, which
// has authorized its caller. It wraps domain.ErrNotSupported when this node
// cannot reach the destination.
func (b *BackupBrowser) BrowseHere(ctx context.Context, q ports.BackupBrowseQuery) (ports.BackupPage, error) {
	if q.Limit == 0 {
		q.Limit = BackupBrowseLimit
	}
	if q.Limit < 0 || q.Limit > BackupBrowseLimit || len(q.Prefix) > maxBrowsePrefix || (q.Bucket == "" && (q.Prefix != "" || q.After != "")) {
		return ports.BackupPage{}, fmt.Errorf("backup.BrowseHere: %w: a page is 1 to %d versions of a bucket under a prefix of at most %d bytes",
			domain.ErrInvalidArgument, BackupBrowseLimit, maxBrowsePrefix)
	}
	after, err := decodeBrowseCursor(q.After)
	if err != nil {
		return ports.BackupPage{}, fmt.Errorf("backup.BrowseHere: %w", err)
	}
	run, err := b.store.GetBackup(ctx, q.Backup)
	if err != nil {
		return ports.BackupPage{}, fmt.Errorf("backup.BrowseHere: %w", err)
	}
	if run.State != backup.RunSucceeded {
		return ports.BackupPage{}, fmt.Errorf("backup.BrowseHere: %w: only a successful backup holds anything", backup.ErrInvalid)
	}
	o, m, err := openRunManifest(ctx, b.store, b.repos, b.kms, run, backup.RestoreData)
	if err != nil {
		return ports.BackupPage{}, fmt.Errorf("backup.BrowseHere: %w", err)
	}
	if q.Bucket == "" {
		page, err := browseBuckets(ctx, o, m)
		if err != nil {
			return ports.BackupPage{}, fmt.Errorf("backup.BrowseHere: %w", err)
		}
		return page, nil
	}
	page, err := browseVersions(ctx, o, m, q, after)
	if err != nil {
		return ports.BackupPage{}, fmt.Errorf("backup.BrowseHere: %w", err)
	}
	return page, nil
}

// browseBuckets counts the versions and bytes of every bucket a catalogue
// holds, the empty ones included.
func browseBuckets(ctx context.Context, o *openedRepo, m repo.Manifest) (ports.BackupPage, error) {
	page := ports.BackupPage{Buckets: []ports.BackedUpBucket{}}
	err := walkEntries(ctx, o, m, func(e repo.Entry) error {
		if e.Kind == repo.EntryBucket {
			page.Buckets = append(page.Buckets, ports.BackedUpBucket{Name: e.Bucket})
			return nil
		}
		if n := len(page.Buckets); n > 0 && page.Buckets[n-1].Name == e.Bucket {
			page.Buckets[n-1].Versions++
			page.Buckets[n-1].Bytes += e.Size
		}
		return nil
	})
	return page, err
}

// errBrowsePageFull ends the walk of a page that is full.
var errBrowsePageFull = errors.New("the page is full")

// browseVersions lists the versions of a bucket under a prefix, from a
// cursor on: the pages of the catalogue wholly before where it begins are
// not read.
func browseVersions(ctx context.Context, o *openedRepo, m repo.Manifest, q ports.BackupBrowseQuery, after browseCursor) (ports.BackupPage, error) {
	start := repo.Position{Bucket: q.Bucket, Kind: repo.EntryVersion, Key: max(q.Prefix, after.key)}
	first := 0
	for first+1 < len(m.Pages) && m.Pages[first+1].First.Compare(start) < 0 {
		first++
	}
	tail := m
	tail.Pages = m.Pages[first:]
	page := ports.BackupPage{Versions: []ports.BackedUpVersion{}}
	// passed says that the walk is past the version the cursor names.
	passed := !after.set
	var last repo.Entry
	err := walkEntries(ctx, o, tail, func(e repo.Entry) error {
		at := repo.PositionOf(e)
		if at.Compare(start) < 0 {
			return nil
		}
		if e.Bucket != q.Bucket || (!strings.HasPrefix(e.Key, q.Prefix) && e.Key > q.Prefix) {
			return errBrowsePageFull
		}
		if !strings.HasPrefix(e.Key, q.Prefix) {
			return nil
		}
		if !passed {
			if e.Key == after.key {
				passed = e.VersionID == after.version
				return nil
			}
			// The version the cursor names is not in the backup: the page
			// goes on with the next key.
			passed = true
		}
		if len(page.Versions) == q.Limit {
			page.Next = encodeBrowseCursor(last.Key, last.VersionID)
			return errBrowsePageFull
		}
		last = e
		v := ports.BackedUpVersion{
			Key: e.Key, VersionID: e.VersionID, Latest: e.Latest, DeleteMarker: e.DeleteMarker, ModifiedAt: e.ModifiedAt,
		}
		if !e.DeleteMarker {
			v.Size, v.ETag = e.Size, e.ETag
		}
		page.Versions = append(page.Versions, v)
		return nil
	})
	if err != nil && !errors.Is(err, errBrowsePageFull) {
		return ports.BackupPage{}, err
	}
	return page, nil
}

// browseCursor is where a page of a backup's contents begins: after the
// version of a key.
type browseCursor struct {
	key, version string
	set          bool
}

// encodeBrowseCursor returns the cursor that begins after a version.
func encodeBrowseCursor(key, version string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(key + "\x00" + version))
}

// decodeBrowseCursor reads a cursor encodeBrowseCursor made; empty is the
// beginning.
func decodeBrowseCursor(s string) (browseCursor, error) {
	if s == "" {
		return browseCursor{}, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return browseCursor{}, fmt.Errorf("%w: the cursor is not one a page gave", domain.ErrInvalidArgument)
	}
	// A version ID holds no NUL; a key might.
	cut := strings.LastIndexByte(string(raw), 0)
	if cut <= 0 || cut == len(raw)-1 {
		return browseCursor{}, fmt.Errorf("%w: the cursor is not one a page gave", domain.ErrInvalidArgument)
	}
	return browseCursor{key: string(raw[:cut]), version: string(raw[cut+1:]), set: true}, nil
}

// BackupHere is this node's reach of backup destinations, as node RPC
// serves it to a node that cannot reach one: TestHere and BrowseHere, which
// authorize nothing - the node that asks has authorized its caller, and
// audits.
type BackupHere struct {
	Destinations *BackupDestinationService
	Browser      *BackupBrowser
}

// TestBackupDestination implements ports.BackupReach.
func (h BackupHere) TestBackupDestination(ctx context.Context, destination, _ string) (ports.BackupProbe, error) {
	return h.Destinations.TestHere(ctx, destination)
}

// BrowseBackup implements ports.BackupReach.
func (h BackupHere) BrowseBackup(ctx context.Context, q ports.BackupBrowseQuery) (ports.BackupPage, error) {
	return h.Browser.BrowseHere(ctx, q)
}
