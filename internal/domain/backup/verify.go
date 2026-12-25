package backup

import "time"

// CheckHolder reports whether node holds a run at epoch, as every change by
// a holder asks: the error wraps ErrEnded when the run has ended and
// ErrNotHolder when the node, or the epoch, is no longer the run's. A write
// the holder makes outside the run's record - a version restored, a cut
// read - asks it too.
func (r Run) CheckHolder(node string, epoch uint64) error {
	return heldRun(r, node, epoch)
}

// CheckHolder reports whether node holds a restore at epoch, as
// Run.CheckHolder does for a run: a version a faithful restore writes is
// refused once its restore is another node's, or has ended.
func (r Restore) CheckHolder(node string, epoch uint64) error {
	return heldRestore(r, node, epoch)
}

// RecordVerification records the outcome of a verification of a successful
// backup at a time: passed when class is empty, failed for a class
// otherwise. Only a sealed backup is verified, by a mode that checks
// something; a newer outcome replaces an older one.
func RecordVerification(r Run, mode VerifyMode, class Class, at time.Time) (Run, error) {
	switch {
	case r.State != RunSucceeded:
		return Run{}, invalid("only a successful backup is verified")
	case mode != VerifyQuick && mode != VerifyFull:
		return Run{}, invalid("a verification is quick or full")
	case class != "" && (!class.Valid() || class == ClassSSEC):
		return Run{}, invalid("a failed verification has a class")
	}
	r.VerifiedAt, r.VerifiedMode, r.VerifyClass = at, mode, class
	return r, nil
}

// PreviousManifest returns the hash of the manifest a new backup into a
// data repository names as the one before it: that of the newest
// successful backup into the repository - by its cut, by ID when two cuts
// are at one time - or empty for the first. It is asked when a run takes
// its cut, so a run that waited in the queue names the backup that ended
// before it.
func PreviousManifest(stored []Run, dataRepo string) string {
	var best *Run
	for i := range stored {
		r := &stored[i]
		if r.State != RunSucceeded || r.DataRepo != dataRepo || dataRepo == "" || r.Manifest == "" {
			continue
		}
		if best == nil || r.CutTime.After(best.CutTime) || (r.CutTime.Equal(best.CutTime) && r.ID > best.ID) {
			best = r
		}
	}
	if best == nil {
		return ""
	}
	return best.Manifest
}
