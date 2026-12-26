package backup

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// A backup and a restore are records of the replicated state, run by the
// node that holds them, as stored deletions are (ADR-0041): every change
// after the start names the holder and the epoch of its claim and is refused
// when they are no longer the record's; the holder checkpoints at least
// every CheckpointEvery, which renews its lease; once the lease has run out
// any node may claim the record and go on from its checkpoint; a holder
// whose last checkpoint was sent more than FenceAfter ago begins no new
// upload or write. Every decision is made where the entry is applied, on the
// leader's time, so every member decides alike.

// The timing of runs and restores.
const (
	// Lease is how long a record stays its holder's after its last
	// checkpoint.
	Lease = 60 * time.Second
	// CheckpointEvery and CheckpointVersions are how often a holder
	// checkpoints: whichever comes first.
	CheckpointEvery    = 5 * time.Second
	CheckpointVersions = 1000
	// FenceAfter is how long a holder goes on after sending its last
	// checkpoint that was taken: then it begins nothing new. What it began
	// ends within its own bound before Lease is over.
	FenceAfter = 30 * time.Second
	// MaxHold is how long the data hold of a run stays open: a run whose
	// cut is older is failed hold_expired, and the hold released.
	MaxHold = 24 * time.Hour
	// KeepUnsuccessful and MaxUnsuccessful bound the failed and cancelled
	// runs and the ended restores that are remembered.
	KeepUnsuccessful = 30 * 24 * time.Hour
	MaxUnsuccessful  = 200
	// MaxTextBytes bounds a principal's name, a node's name and a cursor's
	// parts.
	MaxTextBytes = 1024
	// IDBytes is the size of a run's or a restore's ID: 16 random bytes in
	// hex.
	IDBytes = 16
	// HashBytes is the size of a manifest hash: SHA-256.
	HashBytes = 32
)

// MayProceed reports whether a holder may begin a new upload or write: its
// last checkpoint that was taken was sent less than FenceAfter ago. It is
// counted from when the checkpoint was sent, never from its answer.
func MayProceed(lastSent, now time.Time) bool {
	return now.Sub(lastSent) < FenceAfter
}

// Claim is who holds a record: a node, the epoch of its claim (one more at
// each claim) and when another node may claim it.
type Claim struct {
	Holder     string
	Epoch      uint64
	LeaseUntil time.Time
}

// take gives the claim to a node: back to its holder, to anyone when no one
// holds it, or to another once the lease has run out. fromEpoch is the epoch
// the claimer saw, so that of two claims of one epoch at most one is taken.
func (c Claim) take(node string, fromEpoch uint64, at time.Time) (Claim, error) {
	switch {
	case node == "" || len(node) > MaxTextBytes:
		return Claim{}, invalid("a claim names its node")
	case fromEpoch != c.Epoch:
		return Claim{}, ErrNotHolder
	case c.Holder != "" && node != c.Holder && at.Before(c.LeaseUntil):
		return Claim{}, ErrNotHolder
	}
	return Claim{Holder: node, Epoch: c.Epoch + 1, LeaseUntil: at.Add(Lease)}, nil
}

// holds checks that a node holds the claim at an epoch.
func (c Claim) holds(node string, epoch uint64) error {
	if c.Holder == "" || c.Holder != node || c.Epoch != epoch {
		return ErrNotHolder
	}
	return nil
}

// live reports whether a holder may still be running the record.
func (c Claim) live(at time.Time) bool {
	return c.Holder != "" && at.Before(c.LeaseUntil)
}

// RunState is where a backup stands.
type RunState string

// The states of a run. Queued waits for the run under way; running is under
// way; the others are final.
const (
	RunQueued    RunState = "queued"
	RunRunning   RunState = "running"
	RunSucceeded RunState = "succeeded"
	RunFailed    RunState = "failed"
	RunCancelled RunState = "cancelled"
)

// Final reports whether nothing more happens to a run in this state.
func (s RunState) Final() bool {
	return s == RunSucceeded || s == RunFailed || s == RunCancelled
}

// Phase is how far a running backup has come.
type Phase string

// The phases of a run, in order.
const (
	// PhaseCatalogue writes the catalogue of what the cut holds, and the
	// configuration documents. A run claimed in this phase starts it again
	// at a new cut, reusing the pages already uploaded.
	PhaseCatalogue Phase = "catalogue"
	// PhaseData uploads the chunks of what an earlier backup does not hold.
	PhaseData Phase = "data"
	// PhaseSeal writes the manifest.
	PhaseSeal Phase = "seal"
)

func (p Phase) order() int {
	switch p {
	case PhaseCatalogue:
		return 1
	case PhaseData:
		return 2
	case PhaseSeal:
		return 3
	}
	return 0
}

// Trigger is what started a run.
type Trigger string

// The triggers of a run.
const (
	TriggerSchedule Trigger = "schedule"
	TriggerManual   Trigger = "manual"
	// TriggerImport marks a backup another deployment made, found in a
	// repository this one connected to and registered by hand (ImportRun):
	// it was never run here.
	TriggerImport Trigger = "import"
)

// Class is why a run or a restore failed, or what was skipped: a fixed word,
// never an error's text, which stays in the node's log.
type Class string

// The classes of failure and of what is skipped.
const (
	ClassDestinationUnreachable Class = "destination_unreachable"
	ClassAuth                   Class = "auth"
	ClassTLS                    Class = "tls"
	ClassQuota                  Class = "quota"
	ClassLocked                 Class = "locked"
	ClassHoldExpired            Class = "hold_expired"
	ClassKMS                    Class = "kms"
	ClassCorrupt                Class = "corrupt"
	ClassSSEC                   Class = "sse_c"
	ClassCancelled              Class = "cancelled"
	ClassRepository             Class = "repository"
	ClassForbidden              Class = "forbidden"
	ClassInternal               Class = "internal"
)

// Valid reports whether c is a class.
func (c Class) Valid() bool {
	switch c {
	case ClassDestinationUnreachable, ClassAuth, ClassTLS, ClassQuota, ClassLocked, ClassHoldExpired, ClassKMS,
		ClassCorrupt, ClassSSEC, ClassCancelled, ClassRepository, ClassForbidden, ClassInternal:
		return true
	}
	return false
}

// RunStats are the counts of a run. They only grow.
type RunStats struct {
	Buckets, Versions, DeleteMarkers, Skipped                int64
	ConfigDocuments                                          int64
	BytesRead, BytesUploaded, BytesReused                    int64
	ChunksUploaded, ChunksReused, PagesUploaded, PagesReused int64
}

func (s RunStats) grown(by RunStats) RunStats {
	return RunStats{
		Buckets: max(s.Buckets, by.Buckets), Versions: max(s.Versions, by.Versions),
		DeleteMarkers: max(s.DeleteMarkers, by.DeleteMarkers), Skipped: max(s.Skipped, by.Skipped),
		ConfigDocuments: max(s.ConfigDocuments, by.ConfigDocuments),
		BytesRead:       max(s.BytesRead, by.BytesRead), BytesUploaded: max(s.BytesUploaded, by.BytesUploaded),
		BytesReused: max(s.BytesReused, by.BytesReused), ChunksUploaded: max(s.ChunksUploaded, by.ChunksUploaded),
		ChunksReused: max(s.ChunksReused, by.ChunksReused), PagesUploaded: max(s.PagesUploaded, by.PagesUploaded),
		PagesReused: max(s.PagesReused, by.PagesReused),
	}
}

// Cursor is how far the data phase has come, over the versions of the
// catalogue in its order: every version up to and including this one is
// uploaded.
type Cursor struct {
	Bucket, Key, VersionID string
}

func (c Cursor) compare(d Cursor) int {
	if x := strings.Compare(c.Bucket, d.Bucket); x != 0 {
		return x
	}
	if x := strings.Compare(c.Key, d.Key); x != 0 {
		return x
	}
	return strings.Compare(c.VersionID, d.VersionID)
}

func (c Cursor) fits() bool {
	return len(c.Bucket) <= MaxTextBytes && len(c.Key) <= MaxTextBytes && len(c.VersionID) <= MaxTextBytes
}

// Run is one backup of a plan.
type Run struct {
	// ID names it, and its manifest.
	ID string
	// Plan names its plan; the destinations and repositories are the
	// plan's when it started, kept here as the plan may change.
	Plan                               string
	DataDestination, ConfigDestination string
	DataRepo, ConfigRepo               string
	// Trigger is what started it, and Slot the schedule's slot it is for
	// (zero for a manual start).
	Trigger Trigger
	Slot    time.Time
	// Initiator is the principal who started it, or "system".
	Initiator string
	// State and Phase are where it stands.
	State RunState
	Phase Phase
	// Cut is the applied Raft index the backup is of, and CutTime the
	// leader's time of that entry: its point in time.
	Cut     uint64
	CutTime time.Time
	// Claim is who runs it.
	Claim
	// Cursor is how far the data phase has come.
	Cursor Cursor
	// Stats are its counts.
	Stats RunStats
	// CancelRequested says that it was asked to stop, and CancelledBy by
	// whom.
	CancelRequested bool
	CancelledBy     string
	// Class is why it failed.
	Class Class
	// Previous is the hash of the manifest of the backup before it in the
	// data repository, and Manifest the hash of its own once sealed (hex).
	// ConfigManifest is that of its configuration manifest.
	Previous, Manifest, ConfigManifest string
	// CreatedAt, StartedAt and EndedAt are when it was asked for, when its
	// first cut was taken (its data hold opened) and when it ended.
	CreatedAt, StartedAt, EndedAt time.Time
	// VerifiedAt, VerifiedMode and VerifyClass are the last verification
	// of a successful backup: when it ended, how it was made, and why it
	// failed (empty when it passed). Zero until one is recorded.
	VerifiedAt   time.Time
	VerifiedMode VerifyMode
	VerifyClass  Class
}

// RunResource is the admin resource of a backup, as policies name it.
func RunResource(id string) string {
	return "backup/" + id
}

// ValidID reports whether s has the form of a run's or a restore's ID.
func ValidID(s string) bool {
	return validHex(s, IDBytes)
}

// ValidHash reports whether s has the form of a manifest hash.
func ValidHash(s string) bool {
	return validHex(s, HashBytes)
}

// Validate checks a run against its bounds.
func (r Run) Validate() error {
	switch {
	case !ValidID(r.ID):
		return invalid("a run's ID is 32 hex digits")
	case !ValidName(r.Plan):
		return invalid("a run names its plan")
	case r.DataDestination == "" && r.ConfigDestination == "":
		return invalid("a run writes to a destination")
	case r.DataDestination != "" && (!ValidName(r.DataDestination) || !ValidRepoID(r.DataRepo)):
		return invalid("the data destination and its repository")
	case r.ConfigDestination != "" && (!ValidName(r.ConfigDestination) || !ValidRepoID(r.ConfigRepo)):
		return invalid("the configuration destination and its repository")
	case r.Trigger != TriggerSchedule && r.Trigger != TriggerManual && r.Trigger != TriggerImport:
		return invalid("a run is started by the schedule or by hand, or imported")
	case r.Trigger == TriggerSchedule && r.Slot.IsZero():
		return invalid("a scheduled run names its slot")
	case r.Trigger == TriggerManual && !r.Slot.IsZero():
		return invalid("a run started by hand has no slot")
	case r.Trigger == TriggerImport && !r.Slot.IsZero():
		return invalid("an imported backup has no slot")
	case r.Initiator == "" || len(r.Initiator) > MaxTextBytes || len(r.CancelledBy) > MaxTextBytes:
		return invalid("a run names who started it")
	case r.Previous != "" && !ValidHash(r.Previous):
		return invalid("the previous manifest's hash")
	case !r.Cursor.fits():
		return invalid("a cursor is too long")
	}
	return nil
}

// StartRun admits a new run among those of the state, at the applied index
// and the leader's time of its entry. A scheduled run of a slot already
// started is refused (a new leader proposing it again). One backup runs at a
// time in a cluster: a run started while another is under way is queued, and
// takes its cut when it is promoted. A running run is held by no one until
// a node claims it.
func StartRun(stored []Run, r Run, index uint64, at time.Time) (Run, error) {
	if err := r.Validate(); err != nil {
		return Run{}, err
	}
	if r.Trigger == TriggerImport {
		return Run{}, invalid("an imported backup is registered, never started")
	}
	busy := false
	for _, other := range stored {
		switch {
		case other.ID == r.ID:
			return Run{}, invalid("the ID is taken")
		case r.Trigger == TriggerSchedule && other.Plan == r.Plan && other.Slot.Equal(r.Slot):
			return Run{}, ErrSlotTaken
		case other.State == RunRunning || other.State == RunQueued:
			busy = true
		}
	}
	r.Claim, r.Cursor, r.Stats, r.CancelRequested, r.CancelledBy, r.Class = Claim{}, Cursor{}, RunStats{}, false, "", ""
	r.Manifest, r.ConfigManifest, r.EndedAt = "", "", time.Time{}
	r.CreatedAt = at
	if busy {
		r.State, r.Phase, r.Cut, r.CutTime = RunQueued, "", 0, time.Time{}
		return r, nil
	}
	return cut(r, index, at), nil
}

// cut makes a run running at an index: its cut, and the catalogue to write.
func cut(r Run, index uint64, at time.Time) Run {
	r.State, r.Phase, r.Cut, r.CutTime, r.StartedAt = RunRunning, PhaseCatalogue, index, at, at
	r.Cursor, r.Stats = Cursor{}, RunStats{}
	return r
}

// NextQueued returns the ID of the run to promote when none is running: the
// queued run asked for first (by ID when two were asked for at once), or
// false.
func NextQueued(stored []Run) (string, bool) {
	var next *Run
	for i := range stored {
		r := &stored[i]
		if r.State == RunRunning {
			return "", false
		}
		if r.State != RunQueued {
			continue
		}
		if next == nil || r.CreatedAt.Before(next.CreatedAt) || (r.CreatedAt.Equal(next.CreatedAt) && r.ID < next.ID) {
			next = r
		}
	}
	if next == nil {
		return "", false
	}
	return next.ID, true
}

// Promote makes a queued run running, with its cut at the index and time of
// the entry that promotes it.
func Promote(r Run, index uint64, at time.Time) (Run, error) {
	if r.State != RunQueued {
		return Run{}, fmt.Errorf("%w: only a queued run is promoted", ErrEnded)
	}
	return cut(r, index, at), nil
}

// KeepsCut reports whether the holder of a run keeps a copy of the state at
// its cut: while the run is running in its catalogue phase, which writes
// the catalogue from it, or its data phase, which reads the records of the
// versions from it (PLAN BQ.15).
func (r Run) KeepsCut() bool {
	return r.State == RunRunning && (r.Phase == PhaseCatalogue || r.Phase == PhaseData)
}

// ClaimRun gives a running run to a node. A run another node takes over
// while its holder keeps a copy of its cut (KeepsCut) starts it again at a
// new cut - the index and time of the claim's entry - since the copy of the
// state at the old cut is on the node that lost it; a node taking its own
// run back keeps its cut, whose copy it still has. What the run uploaded
// before is in the repository, and is not uploaded again. The data hold
// stays open from the first cut, and MaxHold is counted from it
// (StartedAt), never from a re-cut.
func ClaimRun(r Run, node string, fromEpoch uint64, index uint64, at time.Time) (Run, error) {
	if r.State != RunRunning {
		if r.State.Final() {
			return Run{}, ErrEnded
		}
		return Run{}, fmt.Errorf("%w: a queued run is not claimed", ErrNotHolder)
	}
	c, err := r.take(node, fromEpoch, at)
	if err != nil {
		return Run{}, err
	}
	if r.KeepsCut() && r.Holder != "" && r.Holder != node {
		started := r.StartedAt
		r = cut(r, index, at)
		r.StartedAt = started
	}
	r.Claim = c
	return r, nil
}

// RunProgress is what a checkpoint of a run records.
type RunProgress struct {
	Phase  Phase
	Cursor Cursor
	Stats  RunStats
}

// CheckpointRun records how far the holder has come, and renews its lease.
// The phase and the cursor only go forward; the counts only grow.
func CheckpointRun(r Run, node string, epoch uint64, p RunProgress, at time.Time) (Run, error) {
	if err := heldRun(r, node, epoch); err != nil {
		return Run{}, err
	}
	if !p.Cursor.fits() {
		return Run{}, invalid("a cursor is too long")
	}
	switch {
	case p.Phase.order() == 0:
		return Run{}, invalid("a checkpoint names a phase")
	case p.Phase.order() > r.Phase.order():
		r.Phase, r.Cursor = p.Phase, p.Cursor
	case p.Phase == r.Phase && p.Cursor.compare(r.Cursor) > 0:
		r.Cursor = p.Cursor
	}
	r.Stats = r.Stats.grown(p.Stats)
	r.LeaseUntil = at.Add(Lease)
	return r, nil
}

// CompleteRun records a sealed backup: the hashes of its manifests. A run
// asked to stop after it reached the seal is still completed - its
// manifest is written, and recording it leaves nothing behind.
func CompleteRun(r Run, node string, epoch uint64, manifest, configManifest string, stats RunStats, at time.Time) (Run, error) {
	if err := heldRun(r, node, epoch); err != nil {
		return Run{}, err
	}
	switch {
	case r.Phase != PhaseSeal:
		return Run{}, invalid("a run is completed from its seal")
	case (r.DataDestination != "") != ValidHash(manifest):
		return Run{}, invalid("the hash of the data manifest")
	case (r.ConfigDestination != "") != ValidHash(configManifest):
		return Run{}, invalid("the hash of the configuration manifest")
	}
	r.Stats = r.Stats.grown(stats)
	r.Manifest, r.ConfigManifest = manifest, configManifest
	r.State, r.EndedAt, r.LeaseUntil = RunSucceeded, at, time.Time{}
	return r, nil
}

// FailRun ends a run failed, by its holder, for a class.
func FailRun(r Run, node string, epoch uint64, class Class, at time.Time) (Run, error) {
	if err := heldRun(r, node, epoch); err != nil {
		return Run{}, err
	}
	if !class.Valid() || class == ClassSSEC {
		return Run{}, invalid("a failure has a class")
	}
	if class == ClassCancelled || r.CancelRequested {
		r.State, r.Class = RunCancelled, ClassCancelled
	} else {
		r.State, r.Class = RunFailed, class
	}
	r.EndedAt, r.LeaseUntil = at, time.Time{}
	return r, nil
}

// CancelRun asks a run to stop. A queued run, or a running one that no live
// holder holds, ends now; the holder of another ends it at its next
// checkpoint. Asking a run that has ended changes nothing, nor does asking
// again while its holder lives; asked again once the holder's lease has
// lapsed, the run ends then (its data hold must not outlive every holder).
func CancelRun(r Run, by string, at time.Time) Run {
	if r.State.Final() || (r.CancelRequested && r.live(at)) {
		return r
	}
	if !r.CancelRequested {
		r.CancelRequested, r.CancelledBy = true, by
	}
	if r.State == RunQueued || !r.live(at) {
		r.State, r.Class, r.EndedAt = RunCancelled, ClassCancelled, at
	}
	return r
}

// ExpireRun fails a running run whose data hold has been open longer than
// MaxHold - counted from its first cut (StartedAt), which a re-cut does not
// move - at the time of any entry; it reports whether it did.
func ExpireRun(r Run, at time.Time) (Run, bool) {
	if r.State != RunRunning || at.Sub(r.StartedAt) <= MaxHold {
		return r, false
	}
	r.State, r.Class, r.EndedAt, r.LeaseUntil = RunFailed, ClassHoldExpired, at, time.Time{}
	return r, true
}

// HoldsData reports whether a run's data hold is open: from its cut until it
// ends.
func (r Run) HoldsData() bool {
	return r.State == RunRunning && r.DataDestination != ""
}

// PruneRuns returns the IDs of the unsuccessful runs to forget at a time:
// those that ended longer than KeepUnsuccessful ago, and the oldest beyond
// MaxUnsuccessful. A successful run is forgotten only when its backup is
// deleted.
func PruneRuns(stored []Run, at time.Time) []string {
	var forget []string
	var kept []Run
	for _, r := range stored {
		switch {
		case r.State != RunFailed && r.State != RunCancelled:
		case at.Sub(r.EndedAt) > KeepUnsuccessful:
			forget = append(forget, r.ID)
		default:
			kept = append(kept, r)
		}
	}
	if len(kept) > MaxUnsuccessful {
		slices.SortFunc(kept, func(x, y Run) int {
			if c := x.EndedAt.Compare(y.EndedAt); c != 0 {
				return c
			}
			return strings.Compare(x.ID, y.ID)
		})
		for _, r := range kept[:len(kept)-MaxUnsuccessful] {
			forget = append(forget, r.ID)
		}
	}
	slices.Sort(forget)
	return forget
}

func heldRun(r Run, node string, epoch uint64) error {
	switch {
	case r.State.Final():
		return ErrEnded
	case r.State != RunRunning:
		return ErrNotHolder
	}
	return r.holds(node, epoch)
}

// Freshness is how current the backups are, as an alert reads it. No plan
// is named.
type Freshness struct {
	// ScheduledPlans counts the plans whose schedule starts backups:
	// enabled, with a schedule.
	ScheduledPlans int
	// Stalest is the moment the stalest of them is current to: for each,
	// the cut time of its newest backup that succeeded, or its creation
	// when none has - since then a backup of it has been expected - and of
	// those the earliest. Zero when no plan has a schedule. One plan that
	// fails is not hidden by another that succeeds.
	Stalest time.Time
}

// FreshnessOf returns the freshness of the stored plans and runs. An
// imported backup counts for no plan: it was made by another deployment,
// whatever its plan's name (Run.Chained).
func FreshnessOf(plans []Plan, runs []Run) Freshness {
	newest := make(map[string]time.Time, len(plans))
	for _, r := range runs {
		if r.State == RunSucceeded && r.Chained() && r.CutTime.After(newest[r.Plan]) {
			newest[r.Plan] = r.CutTime
		}
	}
	var f Freshness
	for _, p := range plans {
		if !p.Enabled || p.Schedule == "" {
			continue
		}
		f.ScheduledPlans++
		current := p.CreatedAt
		if cut, ok := newest[p.Name]; ok && cut.After(current) {
			current = cut
		}
		if f.Stalest.IsZero() || current.Before(f.Stalest) {
			f.Stalest = current
		}
	}
	return f
}
