package backup

import (
	"fmt"
	"slices"
	"time"
)

// Chained reports whether a run is of this deployment's chain of manifests
// in a repository: one it ran. An imported backup is not: its cut's index is
// that of the deployment that made it, which orders nothing here, so no
// backup of this deployment names it as the one before it and no check of
// this deployment's chain counts it. Its own chain is followed by the
// hashes its manifests name (ADR-0058 item 5).
func (r Run) Chained() bool {
	return r.Trigger != TriggerImport
}

// ImportRun admits a backup another deployment made, found in a repository
// this deployment connected to with the recovery key and verified there (its
// manifest opened and its chain checked): a disaster recovery restores from
// it (ADR-0058 item 5). It is applied where the entry is, from the entry's
// values alone, at the leader's time of the entry.
//
// The run names one part - the data or the configuration - with the
// destination it is at, that destination's repository and its manifest's
// hash; the destination must be connected to that repository. It is
// registered as succeeded, held by no one, with its plan's name as the
// manifest says - which this deployment need not have - and CreatedAt the
// time of the entry. A run whose ID is known is refused (ErrKnown), except
// the other part of a backup imported before: an imported run of the same
// plan and cut that has no such part takes it. A run whose ID is
// tombstoned at the destination is refused (ErrTombstoned): it is being
// removed.
func ImportRun(stored []Run, destinations []Destination, tombstones []Tombstone, r Run, at time.Time) (Run, error) {
	if err := r.Validate(); err != nil {
		return Run{}, err
	}
	data := r.DataDestination != ""
	dest, repoID, hash := r.DataDestination, r.DataRepo, r.Manifest
	purpose := PurposeData
	if !data {
		dest, repoID, hash, purpose = r.ConfigDestination, r.ConfigRepo, r.ConfigManifest, PurposeConfig
	}
	switch {
	case r.Trigger != TriggerImport:
		return Run{}, invalid("an imported backup is of the trigger import")
	case data == (r.ConfigDestination != ""):
		return Run{}, invalid("an imported backup names one part: its data or its configuration")
	case !ValidHash(hash) || (data && r.ConfigManifest != "") || (!data && r.Manifest != ""):
		return Run{}, invalid("an imported backup has the hash of its part's manifest")
	case r.CutTime.IsZero():
		return Run{}, invalid("an imported backup has its cut's time")
	case r.CutTime.After(at):
		return Run{}, invalid("an imported backup's cut is not after the time it is imported")
	case !r.EndedAt.IsZero() && r.EndedAt.Before(r.CutTime):
		return Run{}, invalid("an imported backup did not end before its cut")
	case !r.StartedAt.IsZero() && r.StartedAt.Before(r.CutTime):
		return Run{}, invalid("an imported backup did not start before its cut")
	}
	i := slices.IndexFunc(destinations, func(d Destination) bool { return d.Name == dest })
	switch {
	case i < 0:
		return Run{}, fmt.Errorf("%w: destination %s", ErrNotFound, dest)
	case destinations[i].Purpose != purpose:
		return Run{}, invalid("an imported part is of its destination's purpose")
	case destinations[i].RepoID == "" || destinations[i].RepoID != repoID:
		return Run{}, invalid("the destination is not connected to the repository the backup is in")
	}
	for _, t := range tombstones {
		if t.Destination == dest && t.Run == r.ID {
			return Run{}, fmt.Errorf("%w: backup %s at %s", ErrTombstoned, r.ID, dest)
		}
	}
	r.State, r.Phase, r.Slot = RunSucceeded, "", time.Time{}
	r.Claim, r.Cursor, r.CancelRequested, r.CancelledBy, r.Class = Claim{}, Cursor{}, false, "", ""
	r.VerifiedAt, r.VerifiedMode, r.VerifyClass = time.Time{}, "", ""
	r.CreatedAt = at
	if r.StartedAt.IsZero() {
		r.StartedAt = r.CutTime
	}
	if r.EndedAt.IsZero() {
		r.EndedAt = r.CutTime
	}
	j := slices.IndexFunc(stored, func(o Run) bool { return o.ID == r.ID })
	if j < 0 {
		return r, nil
	}
	return completeImport(stored[j], r)
}

// completeImport gives an imported run the part of it imported now from
// the other repository, when it lacks that part and both are of one backup:
// the same plan and cut.
func completeImport(known, r Run) (Run, error) {
	data := r.DataDestination != ""
	lacks := (data && known.DataDestination == "") || (!data && known.ConfigDestination == "")
	if known.Chained() || !lacks || known.Plan != r.Plan || known.Cut != r.Cut || !known.CutTime.Equal(r.CutTime) {
		return Run{}, fmt.Errorf("%w: backup %s", ErrKnown, r.ID)
	}
	if data {
		known.DataDestination, known.DataRepo, known.Manifest, known.Previous = r.DataDestination, r.DataRepo, r.Manifest, r.Previous
	} else {
		known.ConfigDestination, known.ConfigRepo, known.ConfigManifest = r.ConfigDestination, r.ConfigRepo, r.ConfigManifest
	}
	known.Stats = known.Stats.plus(r.Stats)
	known.EndedAt = later(known.EndedAt, r.EndedAt)
	return known, nil
}

// plus is the counts of two parts of one backup, each of which counts what
// the other does not.
func (s RunStats) plus(o RunStats) RunStats {
	return RunStats{
		Buckets: s.Buckets + o.Buckets, Versions: s.Versions + o.Versions, DeleteMarkers: s.DeleteMarkers + o.DeleteMarkers,
		Skipped: s.Skipped + o.Skipped, ConfigDocuments: s.ConfigDocuments + o.ConfigDocuments, BytesRead: s.BytesRead + o.BytesRead,
		BytesUploaded: s.BytesUploaded + o.BytesUploaded, BytesReused: s.BytesReused + o.BytesReused,
		ChunksUploaded: s.ChunksUploaded + o.ChunksUploaded, ChunksReused: s.ChunksReused + o.ChunksReused,
		PagesUploaded: s.PagesUploaded + o.PagesUploaded, PagesReused: s.PagesReused + o.PagesReused,
	}
}

// later is the later of two times.
func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
