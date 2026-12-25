package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// Phase 2 of a backup (PLAN BQ.15): the data. See BackupEngine.

// sealedBound is the most bytes an object sealed from plain bytes of
// plaintext can take: the header, and a tag for each segment.
func sealedBound(plain int64) int64 {
	return repo.HeaderSize + plain + (plain/repo.SegmentSize+1)*16
}

// errCutGone is a run whose holder keeps no copy of its cut: a snapshot was
// installed on it, or it took the run over in its data phase. The run
// fails, class internal; the next one starts afresh and uploads only what
// the repository does not hold.
var errCutGone = errors.New("this node keeps no copy of the backup's cut")

// draftIndex reads the draft index of the run: the draft pages in order.
func (h *runHandle) draftIndex(ctx context.Context) ([]repo.Ref, error) {
	var refs []repo.Ref
	for n := 0; ; n++ {
		var list []repo.Ref
		err := h.getOwn(ctx, h.listID("draft", n), &list)
		// A catalogue of no bucket has no page, and its draft no index.
		if errors.Is(err, domain.ErrEntityNotFound) && (n > 0 || h.stats.Buckets == 0) {
			return refs, nil
		}
		if err != nil {
			return nil, fmt.Errorf("the draft index: %w", err)
		}
		refs = append(refs, list...)
		if len(list) < repo.MaxListRefs {
			return refs, nil
		}
	}
}

// openDraft opens a draft page.
func (h *runHandle) openDraft(ctx context.Context, ref repo.Ref) ([]repo.Entry, error) {
	sealed, err := h.data.getSealed(ctx, repo.ClassList, ref)
	if err != nil {
		return nil, err
	}
	plaintext, err := h.data.keys.Open(repo.ClassList, ref.ID, sealed)
	if err != nil {
		return nil, err
	}
	if h.data.keys.ListID(plaintext) != ref.ID {
		return nil, fmt.Errorf("%w: a draft page whose plaintext is not its ID's", repo.ErrCorrupt)
	}
	var entries []repo.Entry
	if err := json.Unmarshal(plaintext, &entries); err != nil {
		return nil, fmt.Errorf("%w: a draft page does not read", repo.ErrCorrupt)
	}
	return entries, nil
}

// donePage is the done object of a draft page: the final pages cut while
// its entries were added, and the entries added and not yet in a page, with
// their chunks, which a holder that goes on adds again first. Pages are
// cut by content across the whole catalogue, so a backup of an unchanged
// state names the same pages.
type donePage struct {
	Finals  []repo.PageRef `json:"finals"`
	Pending []repo.Entry   `json:"pending,omitempty"`
	// Stats are the run's counts once the draft page was done: a holder
	// that goes on counts from them, so that nothing is counted twice.
	Stats backup.RunStats `json:"stats"`
}

// dataStats returns the counts of phase 1 of s, with those of phase 2 as
// of done.
func dataStats(s, done backup.RunStats) backup.RunStats {
	s.BytesRead, s.BytesUploaded, s.BytesReused = done.BytesRead, done.BytesUploaded, done.BytesReused
	s.ChunksUploaded, s.ChunksReused, s.PagesUploaded, s.PagesReused = done.ChunksUploaded, done.ChunksReused, done.PagesUploaded, done.PagesReused
	return s
}

// dataPhase is phase 2.
func (h *runHandle) dataPhase(ctx context.Context) error {
	if h.data == nil {
		return h.checkpoint(ctx, backup.RunProgress{Phase: backup.PhaseSeal, Cursor: h.run.Cursor}, true)
	}
	cut, err := h.e.store.OpenBackupCut(ctx, h.run.ID)
	if errors.Is(err, domain.ErrEntityNotFound) {
		return errCutGone
	}
	if err != nil {
		return fmt.Errorf("the cut: %w", err)
	}
	defer func() { _ = cut.Close() }()
	drafts, err := h.draftIndex(ctx)
	if err != nil {
		return err
	}
	prev, err := h.previousCatalogue(ctx)
	if err != nil {
		return err
	}
	records := &cutRecords{cut: cut}
	// Phase 2 counts from nothing, or from the last draft page done.
	h.stats = dataStats(h.stats, backup.RunStats{})
	pager := h.data.keys.NewPager()
	// window is the entries added to the pager and not yet in a page.
	var window []repo.Entry
	readd := false
	for i, ref := range drafts {
		var done donePage
		err := h.getOwn(ctx, h.listID("done", i), &done)
		if err == nil {
			h.resumed, readd = true, true
			window = done.Pending
			h.stats = dataStats(h.stats, done.Stats)
			continue
		}
		if !errors.Is(err, domain.ErrEntityNotFound) {
			return err
		}
		if readd {
			// What the holder before left out of a page goes first.
			if _, err := addAll(pager, window); err != nil {
				return err
			}
			readd = false
		}
		entries, err := h.openDraft(ctx, ref)
		if err != nil {
			return fmt.Errorf("a draft page: %w", err)
		}
		done, err = h.dataPage(ctx, pager, window, entries, prev, records, i == len(drafts)-1)
		if err != nil {
			return err
		}
		window = done.Pending
		done.Stats = h.stats
		if err := h.putOwn(ctx, h.listID("done", i), done); err != nil {
			return err
		}
	}
	if err := h.checkpoint(ctx, backup.RunProgress{Phase: backup.PhaseSeal, Cursor: h.run.Cursor}, true); err != nil {
		return err
	}
	if err := h.e.store.ReleaseBackupCut(ctx, h.run.ID); err != nil {
		h.e.logger.Warn("the copy of a backup's cut was not released", "run", h.run.ID, "error", errorWords(err))
	}
	return nil
}

// addAll adds entries to a pager again, and returns the pages it cut: none,
// when they are the entries a done object left pending.
func addAll(pager *repo.Pager, entries []repo.Entry) ([]repo.Page, error) {
	var out []repo.Page
	for _, e := range entries {
		pages, err := pager.Add(e)
		if err != nil {
			return nil, err
		}
		out = append(out, pages...)
	}
	if len(out) > 0 {
		return nil, fmt.Errorf("%w: entries left pending cut a page", repo.ErrCorrupt)
	}
	return out, nil
}

// dataPage gives the entries of one draft page their chunks, adds them to
// the pager and uploads the final pages it cuts; the last draft page ends
// the last final page.
func (h *runHandle) dataPage(ctx context.Context, pager *repo.Pager, window, entries []repo.Entry, prev *previousCatalogue, records *cutRecords, last bool) (donePage, error) {
	var done donePage
	window = slices.Clone(window)
	add := func(pages []repo.Page) error {
		for _, page := range pages {
			ref, created, err := h.data.putContent(ctx, repo.ClassPage, page.Plaintext)
			if err != nil {
				return err
			}
			if created {
				h.stats.PagesUploaded++
			} else {
				h.stats.PagesReused++
				h.reused[pageName(page.ID)] = true
			}
			done.Finals = append(done.Finals, repo.PageRefOf(page, ref))
			if page.Entries > len(window) {
				return fmt.Errorf("%w: a page of more entries than were added", domain.ErrIntegrity)
			}
			window = window[page.Entries:]
		}
		return nil
	}
	for _, e := range entries {
		if e.Kind == repo.EntryVersion && !e.DeleteMarker {
			if err := h.chunks(ctx, &e, prev, records); err != nil {
				return donePage{}, err
			}
			h.since++
			if err := h.checkpoint(ctx, backup.RunProgress{Phase: backup.PhaseData, Cursor: h.forward(e)}, false); err != nil {
				return donePage{}, err
			}
		}
		window = append(window, e)
		pages, err := pager.Add(e)
		if err != nil {
			return donePage{}, err
		}
		if err := add(pages); err != nil {
			return donePage{}, err
		}
	}
	if last {
		if page, ok := pager.Finish(); ok {
			if err := add([]repo.Page{page}); err != nil {
				return donePage{}, err
			}
		}
	}
	done.Pending = window
	return done, nil
}

// forward returns the cursor of an entry, or the run's when that is
// further: a cursor only goes forward.
func (h *runHandle) forward(e repo.Entry) backup.Cursor {
	c := backup.Cursor{Bucket: e.Bucket, Key: e.Key, VersionID: e.VersionID}
	if compareCursors(c, h.run.Cursor) < 0 {
		return h.run.Cursor
	}
	return c
}

func compareCursors(a, b backup.Cursor) int {
	if c := strings.Compare(a.Bucket, b.Bucket); c != 0 {
		return c
	}
	if c := strings.Compare(a.Key, b.Key); c != 0 {
		return c
	}
	return strings.Compare(a.VersionID, b.VersionID)
}

func pageName(id repo.ID) string {
	name, _ := repo.ObjectName(repo.ClassPage, id)
	return name
}

// chunks gives a version's entry its chunks: the previous backup's, when it
// holds the same data, else its data read and uploaded.
func (h *runHandle) chunks(ctx context.Context, e *repo.Entry, prev *previousCatalogue, records *cutRecords) error {
	if old, ok, err := prev.find(ctx, *e); err != nil {
		return err
	} else if ok && old.DataID == e.DataID && old.Size == e.Size && old.ETag == e.ETag {
		e.Chunks, e.Lists = old.Chunks, old.Lists
		for _, c := range old.Chunks {
			h.reused[chunkName(c.ID)] = true
		}
		if err := h.reuseLists(ctx, old.Lists); err != nil {
			return err
		}
		h.stats.ChunksReused += chunkCount(e.Size)
		h.stats.BytesReused += e.Size
		return nil
	}
	if err := h.proceed(ctx); err != nil {
		return err
	}
	if h.e.governor != nil {
		if err := h.e.governor.Yield(ctx); err != nil {
			return err
		}
	}
	v, err := records.find(ctx, *e)
	if err != nil {
		return err
	}
	body, err := h.e.objects.openHeld(ctx, v, records.cut.Parts)
	if err != nil {
		return fmt.Errorf("the data of a version: %w", err)
	}
	defer func() { _ = body.Close() }()
	refs, err := h.upload(ctx, body, e.Size)
	if err != nil {
		return err
	}
	if len(refs) <= repo.MaxInlineChunks {
		e.Chunks = refs
		return repo.CheckChunks(e.Size, refs)
	}
	for start := 0; start < len(refs); start += repo.MaxListRefs {
		list := refs[start:min(len(refs), start+repo.MaxListRefs)]
		plaintext, err := repo.EncodeChunkList(list)
		if err != nil {
			return err
		}
		ref, _, err := h.data.putContent(ctx, repo.ClassList, plaintext)
		if err != nil {
			return err
		}
		e.Lists = append(e.Lists, ref)
	}
	return nil
}

// reuseLists marks the chunk lists a version reuses, and their chunks, as
// reused, where the destination keeps Object Lock: a seal retains them.
func (h *runHandle) reuseLists(ctx context.Context, lists []repo.Ref) error {
	if !h.data.store.Capabilities().ObjectLock {
		return nil
	}
	for _, l := range lists {
		name, err := repo.ObjectName(repo.ClassList, l.ID)
		if err != nil {
			return err
		}
		h.reused[name] = true
		sealed, err := h.data.getSealed(ctx, repo.ClassList, l)
		if err != nil {
			return err
		}
		refs, err := h.data.keys.OpenChunkList(l, sealed)
		if err != nil {
			return err
		}
		for _, c := range refs {
			h.reused[chunkName(c.ID)] = true
		}
	}
	return nil
}

func chunkName(id repo.ID) string {
	name, _ := repo.ObjectName(repo.ClassChunk, id)
	return name
}

// chunkCount is the chunks of size bytes: none for an empty version.
func chunkCount(size int64) int64 {
	return (size + repo.ChunkSize - 1) / repo.ChunkSize
}

// upload reads size bytes of data in chunks and uploads each chunk the
// repository does not hold, with up to the plan's concurrency in flight,
// and returns their refs in order.
func (h *runHandle) upload(ctx context.Context, body io.Reader, size int64) ([]repo.Ref, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	count := chunkCount(size)
	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
		refs     = make([]repo.Ref, count)
		created  = make([]bool, count)
	)
	fail := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
		mu.Unlock()
	}
	slots := make(chan struct{}, max(1, h.plan.Concurrency))
	started := h.e.clock.Now()
	var read int64
	for i := range count {
		chunk := make([]byte, min(repo.ChunkSize, size-read))
		if _, err := io.ReadFull(body, chunk); err != nil {
			fail(fmt.Errorf("%w: the data of a version is shorter than its size", domain.ErrIntegrity))
			break
		}
		read += int64(len(chunk))
		h.stats.BytesRead += int64(len(chunk))
		h.pass.Bytes(int64(len(chunk)))
		if err := h.pace(ctx, started, read); err != nil {
			fail(err)
			break
		}
		if err := h.proceed(ctx); err != nil {
			fail(err)
			break
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			fail(ctx.Err())
			break
		}
		wg.Add(1)
		go func(i int64, chunk []byte) {
			defer wg.Done()
			defer func() { <-slots }()
			ref, made, err := h.putChunk(ctx, chunk)
			if err != nil {
				fail(err)
				return
			}
			refs[i], created[i] = ref, made
		}(i, chunk)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if extra, _ := body.Read(make([]byte, 1)); extra > 0 {
		return nil, fmt.Errorf("%w: the data of a version is longer than its size", domain.ErrIntegrity)
	}
	for i, ref := range refs {
		if created[i] {
			h.stats.ChunksUploaded++
			h.stats.BytesUploaded += int64(ref.Size)
		} else {
			h.stats.ChunksReused++
			h.stats.BytesReused += int64(ref.Size)
			h.reused[chunkName(ref.ID)] = true
		}
	}
	return refs, nil
}

// putChunk uploads a chunk unless the cache knows the repository holds
// it. Its Ref is the same either way: content sealing is deterministic.
// The cache is asked as of the destination's sweep epoch: no sweep begins
// while a run writes to the repository (backup.BeginSweep), so the epoch
// read when the run opened it holds for the run, and what any node
// remembered before the last sweep is not believed.
func (h *runHandle) putChunk(ctx context.Context, chunk []byte) (repo.Ref, bool, error) {
	id := h.data.keys.ChunkID(chunk)
	repoID, epoch := h.data.header.RepoID, h.data.dest.Sweep.Epoch
	if h.e.cache != nil {
		known, err := h.e.cache.HasChunks(ctx, repoID, epoch, [][32]byte{id})
		if err == nil && len(known) == 1 && known[0] {
			_, ref, err := h.data.keys.SealContent(repo.ClassChunk, chunk)
			return ref, false, err
		}
	}
	ref, created, err := h.data.putContent(ctx, repo.ClassChunk, chunk)
	if err != nil {
		return repo.Ref{}, false, err
	}
	if h.e.cache != nil {
		// The cache is a hint: a chunk it forgets is asked of the
		// destination again.
		_ = h.e.cache.AddChunks(ctx, repoID, epoch, [][32]byte{id})
	}
	return ref, created, nil
}

// pace sleeps, when the plan limits the rate, until read bytes since
// started are within it.
func (h *runHandle) pace(ctx context.Context, started time.Time, read int64) error {
	if h.plan.RateMiB <= 0 {
		return nil
	}
	due := started.Add(time.Duration(float64(read) / float64(int64(h.plan.RateMiB)<<20) * float64(time.Second)))
	if wait := due.Sub(h.e.clock.Now()); wait > 0 {
		return h.e.sleep(ctx, wait)
	}
	return nil
}

// cutRecords finds the records of the versions of the draft in the cut,
// which gives them in the same order.
type cutRecords struct {
	cut      ports.BackupCut
	bucket   string
	buffered []object.Version
	after    backup.Cursor
	more     bool
}

// find returns the record of the version an entry names.
func (r *cutRecords) find(ctx context.Context, e repo.Entry) (object.Version, error) {
	if r.bucket != e.Bucket {
		r.bucket, r.buffered, r.after, r.more = e.Bucket, nil, backup.Cursor{Bucket: e.Bucket}, true
	}
	for {
		for len(r.buffered) > 0 {
			v := r.buffered[0]
			switch c := strings.Compare(v.Key, e.Key); {
			case c < 0:
				r.buffered = r.buffered[1:]
				continue
			case c > 0:
				return object.Version{}, fmt.Errorf("%w: a version of the draft is not in the cut", domain.ErrIntegrity)
			}
			r.buffered = r.buffered[1:]
			if v.Ref().String() == e.VersionID {
				return v, nil
			}
		}
		if !r.more {
			return object.Version{}, fmt.Errorf("%w: a version of the draft is not in the cut", domain.ErrIntegrity)
		}
		versions, more, err := r.cut.Versions(ctx, r.bucket, r.after, ports.MaxCutVersions)
		if err != nil {
			return object.Version{}, err
		}
		r.buffered, r.more = versions, more
		if len(versions) > 0 {
			last := versions[len(versions)-1]
			r.after = backup.Cursor{Bucket: r.bucket, Key: last.Key, VersionID: last.Ref().String()}
		}
	}
}

// previousCatalogue reads the catalogue of the previous backup into the
// repository, page by page, alongside the draft: both are in catalogue
// order.
type previousCatalogue struct {
	h     *runHandle
	pages []repo.PageRef
	next  int
	// entries are those of the page read, from the first not passed.
	entries []repo.Entry
}

// previousCatalogue returns the catalogue of the newest successful backup
// into the run's data repository; an empty one when there is none.
func (h *runHandle) previousCatalogue(ctx context.Context) (*previousCatalogue, error) {
	p := &previousCatalogue{h: h}
	runs, err := h.e.store.ListBackups(ctx)
	if err != nil {
		return nil, err
	}
	var best *backup.Run
	for i := range runs {
		r := &runs[i]
		if r.State != backup.RunSucceeded || r.DataRepo != h.run.DataRepo || r.Manifest == "" || r.ID == h.run.ID {
			continue
		}
		if best == nil || r.CutTime.After(best.CutTime) || (r.CutTime.Equal(best.CutTime) && r.ID > best.ID) {
			best = r
		}
	}
	if best == nil {
		return p, nil
	}
	m, _, err := readManifest(ctx, h.data, best.ID)
	if err != nil {
		return nil, fmt.Errorf("the previous manifest: %w", err)
	}
	p.pages = m.Pages
	return p, nil
}

// find returns the previous backup's entry of the version e names, if it
// has one. Entries are asked for in catalogue order.
func (p *previousCatalogue) find(ctx context.Context, e repo.Entry) (repo.Entry, bool, error) {
	at := repo.PositionOf(e)
	for {
		for len(p.entries) > 0 {
			old := p.entries[0]
			switch c := repo.PositionOf(old).Compare(at); {
			case c < 0:
				p.entries = p.entries[1:]
				continue
			case c > 0:
				return repo.Entry{}, false, nil
			}
			// The same key: its versions, newest first. One of them may
			// be the version asked for.
			for _, same := range p.entries {
				if repo.PositionOf(same).Compare(at) != 0 {
					break
				}
				if same.VersionID == e.VersionID {
					return same, true, nil
				}
			}
			if p.lastOfPage(at) {
				// The key goes on in the next page.
				break
			}
			return repo.Entry{}, false, nil
		}
		if p.next >= len(p.pages) {
			return repo.Entry{}, false, nil
		}
		if p.next+1 < len(p.pages) && p.pages[p.next+1].First.Compare(at) < 0 && len(p.entries) == 0 {
			// The whole page is before: it is not read.
			p.next++
			continue
		}
		ref := p.pages[p.next]
		p.next++
		sealed, err := p.h.data.getSealed(ctx, repo.ClassPage, ref.Ref)
		if err != nil {
			return repo.Entry{}, false, fmt.Errorf("a page of the previous backup: %w", err)
		}
		entries, err := p.h.data.keys.OpenPage(ref, sealed)
		if err != nil {
			return repo.Entry{}, false, fmt.Errorf("a page of the previous backup: %w", err)
		}
		// Entries of the key asked for still held stay ahead of the new
		// page's.
		p.entries = append(p.entries, entries...)
	}
}

// lastOfPage reports whether every entry held is at the position: the key
// may go on in the next page.
func (p *previousCatalogue) lastOfPage(at repo.Position) bool {
	return repo.PositionOf(p.entries[len(p.entries)-1]).Compare(at) == 0 && p.next < len(p.pages)
}

// finalPages returns the final pages of the run in order, from the done
// objects of its draft pages.
func (h *runHandle) finalPages(ctx context.Context) ([]repo.PageRef, error) {
	drafts, err := h.draftIndex(ctx)
	if err != nil {
		return nil, err
	}
	var out []repo.PageRef
	for i := range drafts {
		var done donePage
		if err := h.getOwn(ctx, h.listID("done", i), &done); err != nil {
			return nil, fmt.Errorf("the done object of a draft page: %w", err)
		}
		out = append(out, done.Finals...)
	}
	return out, nil
}

// retainReused extends, where the destination keeps Object Lock, the
// retention of what the backup names and did not write: the chunks, lists
// and pages it reused, so that every object a locked backup needs is
// locked as long as the backup (ADR-0058 item 8). After a takeover every
// object the backup names is retained again; Retain never shortens.
func (h *runHandle) retainReused(ctx context.Context, pages []repo.PageRef) error {
	if !h.data.store.Capabilities().ObjectLock || h.data.dest.LockDays <= 0 {
		return nil
	}
	until := h.e.clock.Now().Add(time.Duration(h.data.dest.LockDays) * 24 * time.Hour)
	names := h.reused
	if h.resumed {
		for _, page := range pages {
			names[pageName(page.ID)] = true
			sealed, err := h.data.getSealed(ctx, repo.ClassPage, page.Ref)
			if err != nil {
				return err
			}
			entries, err := h.data.keys.OpenPage(page, sealed)
			if err != nil {
				return err
			}
			for _, e := range entries {
				for _, c := range e.Chunks {
					names[chunkName(c.ID)] = true
				}
				if err := h.reuseLists(ctx, e.Lists); err != nil {
					return err
				}
			}
		}
	}
	for name := range names {
		if err := h.proceed(ctx); err != nil {
			return err
		}
		if err := h.data.store.Retain(ctx, name, until); err != nil {
			return fmt.Errorf("retain: %w", err)
		}
	}
	return nil
}
