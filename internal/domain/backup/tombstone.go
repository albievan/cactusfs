package backup

import "time"

// MaxTombstonesCleared is how many tombstones of one destination one
// change clears at most.
const MaxTombstonesCleared = 64

// Tombstone is the manifest of a backup the metadata forgot, still to be
// removed from a repository (review of PLAN BQ.21, ADR-0058 item 9). When
// a backup is forgotten - pruned by its plan's retention, or deleted by
// hand - each destination it wrote to gets a tombstone in the same Raft
// entry: the manifest of that run (repo.ManifestName of Run) in the
// repository RepoID. Only a manifest a tombstone names is ever removed as
// forgotten: a manifest of a run this deployment never knew - another
// deployment's, in a repository both connected to - is never taken for
// one. The tombstone is cleared once its manifest is gone, or is found
// absent, or its destination is connected to another repository.
type Tombstone struct {
	// Destination names the destination, RepoID the repository the
	// manifest is in, Run the backup whose manifest it is.
	Destination string
	RepoID      string
	Run         string
	// Since is when the backup was forgotten.
	Since time.Time
}

// TombstonesOf returns the tombstones of a run forgotten at at: one for
// each destination it wrote to, in the order data, configuration.
func TombstonesOf(r Run, at time.Time) []Tombstone {
	var out []Tombstone
	for _, part := range []struct{ dest, repo string }{{r.DataDestination, r.DataRepo}, {r.ConfigDestination, r.ConfigRepo}} {
		if part.dest != "" && part.repo != "" {
			out = append(out, Tombstone{Destination: part.dest, RepoID: part.repo, Run: r.ID, Since: at})
		}
	}
	return out
}
