package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/ports"
)

// offlineListPage is how many manifests an offline read lists at a time.
const offlineListPage = 1000

// OfflineRepository reads a repository without the deployment that wrote
// it (ADR-0058 item 16): opened with its recovery key, from the place
// alone - no metadata, no KMS, no network service. It only reads: it never
// writes, connects or sweeps. Without the deployment's Raft record it
// cannot tell that a destination dropped its newest manifests (ADR-0058,
// residual risk); everything else a verification checks, it checks.
type OfflineRepository struct {
	o *openedRepo
}

// OfflineBackup is a backup as its manifest in the repository says it.
type OfflineBackup struct {
	// ID names the backup (its run); Plan its plan.
	ID, Plan string
	// Sequence counts the backups of the repository from 1; Hash is the
	// manifest's hash and Previous the hash it names as the one before it
	// (empty for the first), each in hex.
	Sequence       uint64
	Hash, Previous string
	// Cut and CutTime are the applied index and leader time it is of, and
	// CreatedAt when its manifest was written.
	Cut                uint64
	CutTime, CreatedAt time.Time
	// Buckets is its scope (none is all); Stats its counts.
	Buckets []string
	Stats   repo.ManifestStats
}

// OfflineInspection is what a repository holds.
type OfflineInspection struct {
	// RepoID, Purpose, Format, CreatedAt, ChunkSize and SegmentSize are the
	// header's.
	RepoID                 string
	Purpose                backup.Purpose
	Format                 int
	CreatedAt              time.Time
	ChunkSize, SegmentSize int
	// Backups are the manifests that open, in the order of their
	// sequences and cuts.
	Backups []OfflineBackup
	// Unreadable names the manifests that do not open, by their run ID:
	// damaged, or not of this repository.
	Unreadable []string
}

// OfflineVerification is the outcome of an offline verification of one
// backup.
type OfflineVerification struct {
	// ID names the backup; Mode is how it was verified.
	ID   string
	Mode backup.VerifyMode
	// Chain is how many manifests its chain held, its own included.
	Chain int
	// Class is why it failed, empty when it passed (ADR-0058 item 14).
	Class backup.Class
}

// OpenOfflineRepository opens the repository in store with a recovery key
// (repo.FormatRecoveryKey's text). A key that does not open it wraps
// domain.ErrInvalidArgument and says nothing more; a place without a
// repository wraps domain.ErrEntityNotFound.
func OpenOfflineRepository(ctx context.Context, store ports.BackupRepository, recoveryKey string) (*OfflineRepository, error) {
	h, keys, master, err := openWithRecovery(ctx, store, recoveryKey)
	if err != nil {
		return nil, fmt.Errorf("backup.OpenOffline: %w", err)
	}
	clear(master)
	return &OfflineRepository{o: &openedRepo{store: store, keys: keys, header: h}}, nil
}

// Inspect lists what the repository holds: its header and every manifest,
// each opened and its MAC checked.
func (r *OfflineRepository) Inspect(ctx context.Context) (OfflineInspection, error) {
	h := r.o.header
	out := OfflineInspection{
		RepoID: h.RepoID, Purpose: h.Purpose, Format: h.Format, CreatedAt: h.CreatedAt,
		ChunkSize: h.ChunkSize, SegmentSize: h.SegmentSize,
	}
	links, unreadable, err := r.manifests(ctx)
	if err != nil {
		return OfflineInspection{}, fmt.Errorf("backup.Inspect: %w", err)
	}
	for _, l := range links {
		out.Backups = append(out.Backups, offlineBackup(l))
	}
	out.Unreadable = unreadable
	return out, nil
}

// Verify verifies the backups of the repository - the one id names, or
// every one when id is empty - as a verification does (quick: every object
// a manifest names is there, of its size; full: read, decrypted and its
// hash checked) with the chain of manifests that leads to each, followed by
// the hashes each names. A backup that fails has a class; an error is one
// that stopped the verification itself: the repository cannot be listed,
// or the backup id names is not there.
func (r *OfflineRepository) Verify(ctx context.Context, id string, mode backup.VerifyMode) ([]OfflineVerification, error) {
	if !mode.Valid() {
		return nil, fmt.Errorf("backup.VerifyOffline: %w: a verification is quick or full", domain.ErrInvalidArgument)
	}
	if id != "" && !backup.ValidID(id) {
		return nil, fmt.Errorf("backup.VerifyOffline: %w: a backup's ID is 32 hex digits", domain.ErrInvalidArgument)
	}
	links, unreadable, err := r.manifests(ctx)
	if err != nil {
		return nil, fmt.Errorf("backup.VerifyOffline: %w", err)
	}
	chains := checkChains(links)
	var out []OfflineVerification
	for _, run := range unreadable {
		if id == "" || id == run {
			out = append(out, OfflineVerification{ID: run, Mode: mode, Class: backup.ClassCorrupt})
		}
	}
	for _, l := range links {
		if id != "" && l.Manifest.RunID != id {
			continue
		}
		out = append(out, r.verifyOne(ctx, l, chains[l.Hash], mode))
	}
	if id != "" && len(out) == 0 {
		return nil, fmt.Errorf("backup.VerifyOffline: %w: backup %s is not in the repository", domain.ErrEntityNotFound, id)
	}
	return out, nil
}

// verifyOne verifies one backup: its chain, as checkChains found it, then
// what it names.
func (r *OfflineRepository) verifyOne(ctx context.Context, l repo.Link, chain chainCheck, mode backup.VerifyMode) OfflineVerification {
	v := OfflineVerification{ID: l.Manifest.RunID, Mode: mode, Chain: chain.length}
	if chain.err != nil {
		v.Class = verifyClassOf(chain.err)
		return v
	}
	c := objectChecker{o: r.o, full: mode == backup.VerifyFull, seen: map[string]bool{}}
	for _, ref := range l.Manifest.Configs {
		if err := c.config(ctx, ref); err != nil {
			v.Class = verifyClassOf(err)
			return v
		}
	}
	for _, page := range l.Manifest.Pages {
		if err := c.page(ctx, page); err != nil {
			v.Class = verifyClassOf(err)
			return v
		}
	}
	return v
}

// chainTo returns the manifests that lead to l, oldest first, followed by
// the hash each names as the one before it, as far as they are there: a
// manifest pruned since ends the chain where it was, as VerifyChain allows
// a gap. A loop of hashes cannot be made (each hash covers the one it
// names), but the walk stops at one all the same.
func chainTo(l repo.Link, byHash map[repo.ID]repo.Link) []repo.Link {
	chain := []repo.Link{l}
	seen := map[repo.ID]bool{l.Hash: true}
	for cur := l; !cur.Manifest.Previous.IsZero(); {
		prev, ok := byHash[cur.Manifest.Previous]
		if !ok || seen[prev.Hash] {
			break
		}
		seen[prev.Hash] = true
		chain = append(chain, prev)
		cur = prev
	}
	slices.Reverse(chain)
	return chain
}

// chainCheck is what checkChains found of the chain that leads to one
// manifest: its length, the manifest included, and why it does not verify.
type chainCheck struct {
	length int
	err    error
}

// checkChains checks the chain that leads to each of links, given in the
// order of their sequences and cuts, as repo.VerifyChain checks it, in one
// pass: each manifest is checked with the one its Previous names - when that
// is among links; one pruned since leaves a gap, as VerifyChain allows -
// and inherits that one's result, found before it. One that names a
// manifest found after it is out of sequence. Each link costs one step, so
// a long chain is not followed again for every manifest of it (review of
// PLAN BQ.28b).
func checkChains(links []repo.Link) map[repo.ID]chainCheck {
	byHash := make(map[repo.ID]repo.Link, len(links))
	for _, l := range links {
		byHash[l.Hash] = l
	}
	out := make(map[repo.ID]chainCheck, len(links))
	for _, l := range links {
		prev, ok := byHash[l.Manifest.Previous]
		if l.Manifest.Previous.IsZero() || !ok {
			_, err := repo.VerifyChain([]repo.Link{l}, l.Hash)
			out[l.Hash] = chainCheck{length: 1, err: err}
			continue
		}
		before, found := out[prev.Hash]
		switch _, err := repo.VerifyChain([]repo.Link{prev, l}, l.Hash); {
		case !found:
			// The manifest it names comes after it: VerifyChain refuses
			// the pair as out of sequence.
			out[l.Hash] = chainCheck{length: 2, err: err}
		case err != nil:
			out[l.Hash] = chainCheck{length: before.length + 1, err: err}
		default:
			out[l.Hash] = chainCheck{length: before.length + 1, err: before.err}
		}
	}
	return out
}

// manifests reads every manifest of the repository (listManifests).
func (r *OfflineRepository) manifests(ctx context.Context) ([]repo.Link, []string, error) {
	return listManifests(ctx, r.o)
}

// listManifests reads every manifest of an opened repository, each opened
// with its keys - its AEAD and its MAC checked: those that open, of the
// repository and its purpose, in the order of their sequences and cuts, and
// the run IDs of those that do not.
func listManifests(ctx context.Context, o *openedRepo) ([]repo.Link, []string, error) {
	var links []repo.Link
	var unreadable []string
	after := ""
	for {
		page, more, err := o.store.List(ctx, repo.ManifestDir+"/", after, offlineListPage)
		if err != nil {
			return nil, nil, err
		}
		for _, obj := range page {
			after = obj.Name
			class, _, run, err := repo.ParseName(obj.Name)
			if err != nil || class != repo.ClassManifest {
				continue
			}
			l, ok, err := openLink(ctx, o, run)
			switch {
			case err != nil:
				return nil, nil, err
			case ok:
				links = append(links, l)
			default:
				unreadable = append(unreadable, run)
			}
		}
		if !more {
			break
		}
	}
	sortLinks(links)
	return links, unreadable, nil
}

// openLink reads the manifest of a run and opens it with the repository's
// keys. A manifest that does not open, or is of another repository or
// purpose, is not ok; an error is one that stopped the read itself.
func openLink(ctx context.Context, o *openedRepo, run string) (repo.Link, bool, error) {
	m, hash, err := readManifest(ctx, o, run)
	switch {
	case err == nil && m.RepoID == o.header.RepoID && m.Purpose == o.header.Purpose:
		return repo.Link{Manifest: m, Hash: hash}, true, nil
	case err == nil, errors.Is(err, domain.ErrIntegrity), errors.Is(err, domain.ErrInvalidArgument):
		return repo.Link{}, false, nil
	default:
		return repo.Link{}, false, err
	}
}

// sortLinks puts manifests in the order of their sequences, then their
// cuts, then their runs.
func sortLinks(links []repo.Link) {
	slices.SortFunc(links, func(a, b repo.Link) int {
		if c := cmp.Compare(a.Manifest.Sequence, b.Manifest.Sequence); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Manifest.Cut, b.Manifest.Cut); c != 0 {
			return c
		}
		return cmp.Compare(a.Manifest.RunID, b.Manifest.RunID)
	})
}

// offlineBackup is a manifest as an OfflineBackup.
func offlineBackup(l repo.Link) OfflineBackup {
	m := l.Manifest
	b := OfflineBackup{
		ID: m.RunID, Plan: m.Plan, Sequence: m.Sequence, Hash: l.Hash.String(), Cut: m.Cut,
		CutTime: m.CutTime, CreatedAt: m.CreatedAt, Buckets: slices.Clone(m.Buckets), Stats: m.Stats,
	}
	if !m.Previous.IsZero() {
		b.Previous = m.Previous.String()
	}
	return b
}
