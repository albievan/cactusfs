package app

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// The bounds of one import (review of PLAN BQ.28b): it runs in one
// request and holds its destination's lock, and the repository's manifest
// names are anyone's who can write to the destination, key or not.
const (
	// MaxImportManifests is how many manifests one import reads, the
	// predecessors it reads to check a chain included.
	MaxImportManifests = 10000
	// MaxImportBytes is how many bytes of sealed manifests one import
	// reads, counted as read: the last read may pass it by one manifest.
	MaxImportBytes = 1 << 30
	// MaxImportListed is how many manifest names still to read one import
	// lists; names of backups known or tombstoned are not counted.
	MaxImportListed = 250000
	// MaxImportReported is how many IDs one import reports as known, as
	// tombstoned and as corrupt; the counts say how many there were.
	MaxImportReported = 1000
)

// maxSealedManifest is the size of the largest manifest readManifest
// reads, sealed.
const maxSealedManifest = repo.HeaderSize + repo.MaxManifestBytes + (repo.MaxManifestBytes/repo.SegmentSize+1)*16

// BackupImportResult is what an import of a repository's backups did, each
// backup named by its ID.
type BackupImportResult struct {
	// Imported are the backups registered now - or completed with the
	// part this repository holds of them - in the order of the
	// repository's sequences: at most MaxImportManifests.
	Imported []string
	// Known are the backups this deployment knows already: imported before,
	// or its own. Their manifests are not read again.
	Known []string
	// Tombstoned are the backups this deployment forgot and is still
	// removing from the repository: they are not taken back.
	Tombstoned []string
	// Corrupt are the manifests that do not open with the repository's
	// keys, whose chain does not verify, or that this deployment refuses
	// (a cut after now): nothing of them is registered.
	Corrupt []string
	// KnownCount, TombstonedCount and CorruptCount count each of those;
	// each list holds the first MaxImportReported.
	KnownCount, TombstonedCount, CorruptCount int
	// Truncated is whether the import stopped at one of its bounds: an
	// import repeated continues, as what it registered is known and not
	// read again.
	Truncated bool
}

// known notes a backup known already.
func (r *BackupImportResult) known(id string) { r.Known = noteCapped(r.Known, &r.KnownCount, id) }

// tombstoned notes a backup forgotten here and not taken back.
func (r *BackupImportResult) tombstoned(id string) {
	r.Tombstoned = noteCapped(r.Tombstoned, &r.TombstonedCount, id)
}

// corrupt notes a manifest that is not registered: unreadable, of a chain
// that does not verify, or refused.
func (r *BackupImportResult) corrupt(id string) {
	r.Corrupt = noteCapped(r.Corrupt, &r.CorruptCount, id)
}

// noteCapped counts id and keeps it while list holds fewer than
// MaxImportReported.
func noteCapped(list []string, count *int, id string) []string {
	*count++
	if len(list) < MaxImportReported {
		list = append(list, id)
	}
	return list
}

// Import registers the backups in the repository a destination is connected
// to - another deployment's, found after a connect with the recovery key -
// so that they can be listed, verified and restored here (ADR-0058 item 5,
// PLAN BQ.28b). Every manifest is read with the repository's keys, which
// checks its AEAD and its MAC, and the chain that leads to it is followed by
// the hash each manifest names and checked (repo.VerifyChain) - against a
// predecessor registered before as well, read again as soon as the manifest
// after it opens, and the manifest left for the next import when the bound
// leaves no read for it, so the link between two imports is always
// checked; one that fails
// is reported, never registered. Each backup is registered through its own
// entry (ports.BackupStore.ImportBackup), carrying its audit record: a
// repeated import reads nothing it registered before and registers it
// again never. A destination that is not connected wraps
// domain.ErrConflict.
//
// One import is bounded (MaxImportManifests, MaxImportBytes by the sealed
// lengths read, MaxImportListed names still to read - known and tombstoned
// ones are sorted out as listed and not kept): it reads the manifests in
// the order the destination wrote them, oldest first, so that predecessors
// come first, keeps of each only what a chain and a run need, and says
// when it stopped short (Truncated); an import repeated continues.
//
// An imported backup keeps its plan's name as its manifest says, but is no
// plan's: no retention prunes it and it makes no plan fresh
// (backup.Run.Chained). It is kept until it is deleted by hand.
func (s *BackupDestinationService) Import(ctx context.Context, p iam.Principal, name string) (BackupImportResult, error) {
	record, err := s.allow(ctx, p, iam.ActionImportBackups, backup.DestinationResource(name))
	if err != nil {
		return BackupImportResult{}, fmt.Errorf("backupdest.Import: %w", err)
	}
	unlock, err := s.names.lock(ctx, name)
	if err != nil {
		return BackupImportResult{}, fmt.Errorf("backupdest.Import: %w", err)
	}
	defer unlock()
	out, err := s.importBackups(ctx, name, actorOf(p), record)
	if err != nil {
		return BackupImportResult{}, fmt.Errorf("backupdest.Import: %w", err)
	}
	return out, nil
}

// importState is what one import knows: the destination and its opened
// repository, this deployment's records, what it read and what it may
// still read.
type importState struct {
	d            backup.Destination
	o            *openedRepo
	runs         []backup.Run
	destinations []backup.Destination
	tombstones   []backup.Tombstone
	// byID indexes runs by their IDs; buried holds the runs tombstoned at
	// the destination; registered the runs of the destination's
	// repository by the hashes of their manifests there.
	byID       map[string]int
	buried     map[string]bool
	registered map[repo.ID]string
	// maxReads is how many manifests the import reads
	// (MaxImportManifests); reads and bytes count what it read, bytes by
	// the sealed lengths read.
	maxReads int
	reads    int
	bytes    int64
}

// room reports whether n more manifests may be read: within the count,
// and with bytes left. The bytes are counted as read, so the last read may
// pass MaxImportBytes by at most one manifest.
func (st *importState) room(n int) bool {
	return st.reads+n <= st.maxReads && st.bytes < MaxImportBytes
}

// skip sorts a manifest without reading it, when this deployment's
// records decide it whatever it holds: tombstoned at the destination, or
// the backup of a run that cannot take it (backup.ImportRun) - a run of
// this deployment's, or an imported one that has its part already.
func (st *importState) skip(out *BackupImportResult, run string) bool {
	if st.buried[run] {
		out.tombstoned(run)
		return true
	}
	i, ok := st.byID[run]
	if !ok {
		return false
	}
	r := st.runs[i]
	has := r.DataDestination != ""
	if st.d.Purpose == backup.PurposeConfig {
		has = r.ConfigDestination != ""
	}
	if r.Chained() || has {
		out.known(run)
		return true
	}
	return false
}

func (s *BackupDestinationService) importBackups(ctx context.Context, name, initiator string, record audit.Record) (BackupImportResult, error) {
	st, err := s.importState(ctx, name)
	if err != nil {
		return BackupImportResult{}, err
	}
	var out BackupImportResult
	// Known and tombstoned names are sorted out as they are listed and not
	// kept: only the names still to read count toward the bound, so an
	// import repeated continues past what it registered.
	unread, truncated, err := listManifestObjects(ctx, st.o, MaxImportListed, func(run string) bool { return st.skip(&out, run) })
	if err != nil {
		return BackupImportResult{}, err
	}
	out.Truncated = truncated
	// Oldest first, as the destination wrote them, so that a chain's
	// predecessors are read before what follows them when one import stops
	// short.
	slices.SortFunc(unread, func(a, b ports.BackupObject) int {
		if c := a.ModTime.Compare(b.ModTime); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	links, known, err := s.readImport(ctx, st, &out, unread)
	if err != nil {
		return BackupImportResult{}, err
	}
	all := append(slices.Clone(links), known...)
	sortLinks(all)
	chains := checkChains(all)
	sortLinks(links)
	for _, l := range links {
		if err := s.importLink(ctx, st, &out, l, chains[l.Hash], initiator, record); err != nil {
			return out, err
		}
	}
	if len(out.Imported) == 0 {
		// Nothing changed, so no entry carried a record: the request is
		// audited all the same.
		s.auditor.Succeeded(ctx, withDetails(record, map[string]string{
			"imported": "0", "known": strconv.Itoa(out.KnownCount), "tombstoned": strconv.Itoa(out.TombstonedCount),
			"corrupt": strconv.Itoa(out.CorruptCount), "truncated": strconv.FormatBool(out.Truncated),
		}))
	}
	return out, nil
}

// importState reads the destination, opens its repository, and reads this
// deployment's runs, destinations and tombstones.
func (s *BackupDestinationService) importState(ctx context.Context, name string) (*importState, error) {
	d, err := s.store.GetBackupDestination(ctx, name)
	if err != nil {
		return nil, err
	}
	if d.RepoID == "" {
		return nil, fmt.Errorf("%w: the destination is not connected to a repository; connect it first", domain.ErrConflict)
	}
	o, err := openBackupRepository(ctx, s.repos, s.kms, d)
	if err != nil {
		return nil, err
	}
	st := &importState{d: d, o: o, maxReads: s.importReads}
	if st.maxReads <= 0 {
		st.maxReads = MaxImportManifests
	}
	if st.runs, err = s.store.ListBackups(ctx); err != nil {
		return nil, err
	}
	if st.destinations, err = s.store.ListBackupDestinations(ctx); err != nil {
		return nil, err
	}
	if st.tombstones, err = s.store.ListBackupTombstones(ctx); err != nil {
		return nil, err
	}
	st.byID = make(map[string]int, len(st.runs))
	for i, r := range st.runs {
		st.byID[r.ID] = i
	}
	st.buried = make(map[string]bool)
	for _, t := range st.tombstones {
		if t.Destination == d.Name {
			st.buried[t.Run] = true
		}
	}
	st.registered = make(map[repo.ID]string)
	for _, r := range st.runs {
		repoID, manifest := r.DataRepo, r.Manifest
		if d.Purpose == backup.PurposeConfig {
			repoID, manifest = r.ConfigRepo, r.ConfigManifest
		}
		if hash, err := repo.ParseID(manifest); repoID == d.RepoID && err == nil {
			st.registered[hash] = r.ID
		}
	}
	return st, nil
}

// readImport reads the manifests of unread, in that order, while the
// import's bounds allow: those that open, and the rest noted corrupt. One
// listed larger than any manifest is corrupt unread. As soon as a manifest
// opens, the manifest it names as its predecessor is read again when that
// is a backup registered here before - the newest of an earlier import, or
// of this deployment - so that the chain is checked across the two; a
// manifest whose predecessor the bounds leave unread is left for the next
// import, unread here. known are those predecessors. A predecessor
// neither read nor registered is a gap, as repo.VerifyChain allows.
func (s *BackupDestinationService) readImport(ctx context.Context, st *importState, out *BackupImportResult, unread []ports.BackupObject) ([]repo.Link, []repo.Link, error) {
	var links, known []repo.Link
	reread := map[repo.ID]bool{}
	for _, obj := range unread {
		_, _, run, err := repo.ParseName(obj.Name)
		if err != nil {
			continue
		}
		if obj.Size > maxSealedManifest {
			out.corrupt(run)
			continue
		}
		if !st.room(1) {
			out.Truncated = true
			break
		}
		l, ok, err := s.openImport(ctx, st, run)
		switch {
		case err != nil:
			return nil, nil, err
		case !ok:
			out.corrupt(run)
			continue
		}
		prev := l.Manifest.Previous
		before, registered := st.registered[prev]
		if prev.IsZero() || !registered || reread[prev] {
			links = append(links, l)
			continue
		}
		if !st.room(1) {
			// Read, but not to be registered unchecked: the next import
			// reads it again, with its predecessor.
			out.Truncated = true
			break
		}
		reread[prev] = true
		p, ok, err := s.openImport(ctx, st, before)
		switch {
		case err != nil:
			return nil, nil, err
		case ok && p.Hash == prev:
			known = append(known, p)
		}
		links = append(links, l)
	}
	return links, known, nil
}

// openImport reads a run's manifest, sealed, within the bound of one,
// counts the bytes read, and opens it with the repository's keys. Only
// what a chain is checked by and a run is made of is kept: the pages and
// documents it names are dropped. A manifest that does not open, or is of
// another repository or purpose, is not ok; an error is one that stopped
// the read itself.
func (s *BackupDestinationService) openImport(ctx context.Context, st *importState, run string) (repo.Link, bool, error) {
	name, err := repo.ManifestName(run)
	if err != nil {
		return repo.Link{}, false, nil
	}
	st.reads++
	sealed, err := readRepoObject(ctx, st.o.store, name, maxSealedManifest)
	st.bytes += int64(len(sealed))
	if err != nil {
		if errors.Is(err, domain.ErrIntegrity) || errors.Is(err, domain.ErrInvalidArgument) {
			return repo.Link{}, false, nil
		}
		return repo.Link{}, false, err
	}
	m, hash, err := st.o.keys.OpenManifest(run, sealed)
	switch {
	case err == nil && m.RepoID == st.o.header.RepoID && m.Purpose == st.o.header.Purpose:
		m.Pages, m.Configs = nil, nil
		return repo.Link{Manifest: m, Hash: hash}, true, nil
	case err == nil, errors.Is(err, domain.ErrIntegrity), errors.Is(err, domain.ErrInvalidArgument):
		return repo.Link{}, false, nil
	default:
		return repo.Link{}, false, err
	}
}

// importLink registers the backup one manifest read describes, when its
// chain verifies and this deployment takes it, and notes what became of it.
func (s *BackupDestinationService) importLink(ctx context.Context, st *importState, out *BackupImportResult, l repo.Link, chain chainCheck, initiator string, record audit.Record) error {
	if chain.err != nil {
		out.corrupt(l.Manifest.RunID)
		return nil
	}
	r := importedRun(st.d, l, initiator)
	// Judged here first, as the entry will be, so that a backup known,
	// tombstoned or refused costs no entry; the entry judges it again.
	if _, err := backup.ImportRun(st.runs, st.destinations, st.tombstones, r, s.clock.Now().UTC()); err != nil {
		return sortImport(out, r.ID, err)
	}
	details := map[string]string{"destination": st.d.Name, "plan": r.Plan, "part": string(st.d.Purpose)}
	runRecord := withDetails(record, details)
	runRecord.Resource = bound(backup.RunResource(r.ID))
	registered, err := s.store.ImportBackup(ctx, r, s.node, runRecord)
	if err != nil {
		return sortImport(out, r.ID, err)
	}
	out.Imported = append(out.Imported, r.ID)
	if i, ok := st.byID[registered.ID]; ok {
		st.runs[i] = registered
	} else {
		st.byID[registered.ID] = len(st.runs)
		st.runs = append(st.runs, registered)
	}
	return nil
}

// listManifestObjects lists the manifest names of a repository in the
// order of their names, but those skip sorts out, which are not kept: at
// most limit of the others, and reports whether there were more. The
// destination's listing itself is paged by the adapter (residual: an s3
// destination whose prefix holds many names that are not the repository's
// is paged through in full; ADR-0058 item 5).
func listManifestObjects(ctx context.Context, o *openedRepo, limit int, skip func(run string) bool) ([]ports.BackupObject, bool, error) {
	var out []ports.BackupObject
	after := ""
	for {
		page, more, err := o.store.List(ctx, repo.ManifestDir+"/", after, offlineListPage)
		if err != nil {
			return nil, false, err
		}
		for _, obj := range page {
			after = obj.Name
			class, _, run, err := repo.ParseName(obj.Name)
			if err != nil || class != repo.ClassManifest || skip(run) {
				continue
			}
			if len(out) == limit {
				return out, true, nil
			}
			out = append(out, obj)
		}
		if !more {
			return out, false, nil
		}
	}
}

// sortImport puts a backup refused among those known, tombstoned or
// corrupt - one refused as invalid, as a cut after now is - and returns any
// other refusal.
func sortImport(out *BackupImportResult, id string, err error) error {
	switch {
	case errors.Is(err, backup.ErrKnown):
		out.known(id)
	case errors.Is(err, backup.ErrTombstoned):
		out.tombstoned(id)
	case errors.Is(err, domain.ErrInvalidArgument):
		out.corrupt(id)
	default:
		return err
	}
	return nil
}

// importedRun is the part of a backup a manifest of a destination's
// repository describes, as it is imported.
func importedRun(d backup.Destination, l repo.Link, initiator string) backup.Run {
	m := l.Manifest
	r := backup.Run{
		ID: m.RunID, Plan: m.Plan, Trigger: backup.TriggerImport, Initiator: initiator, Cut: m.Cut, CutTime: m.CutTime,
		StartedAt: m.CutTime, EndedAt: m.CreatedAt, Stats: importedStats(m.Stats),
	}
	hash := hex.EncodeToString(l.Hash[:])
	if d.Purpose == backup.PurposeConfig {
		r.ConfigDestination, r.ConfigRepo, r.ConfigManifest = d.Name, d.RepoID, hash
		return r
	}
	r.DataDestination, r.DataRepo, r.Manifest = d.Name, d.RepoID, hash
	if !m.Previous.IsZero() {
		r.Previous = hex.EncodeToString(m.Previous[:])
	}
	return r
}

// importedStats are a manifest's counts as a run's: what it holds is in the
// repository already, so its bytes, chunks and pages count as reused.
func importedStats(s repo.ManifestStats) backup.RunStats {
	n := func(v uint64) int64 {
		if v > math.MaxInt64 {
			return math.MaxInt64
		}
		return int64(v)
	}
	return backup.RunStats{
		Buckets: n(s.Buckets), Versions: n(s.Versions), DeleteMarkers: n(s.DeleteMarkers), Skipped: n(s.Skipped),
		ConfigDocuments: n(s.Configs), BytesRead: n(s.Bytes), BytesReused: n(s.Bytes), ChunksReused: n(s.Chunks), PagesReused: n(s.Pages),
	}
}
