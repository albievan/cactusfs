package backup

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// RestoreKind is what a restore brings back.
type RestoreKind string

// The kinds of restore.
const (
	// RestoreData brings back objects, versions and their buckets'
	// configuration from a data repository.
	RestoreData RestoreKind = "data"
	// RestoreConfig brings back configuration from a configuration
	// repository (ADR-0058 item 12).
	RestoreConfig RestoreKind = "config"
)

// RestoreMode is how objects are brought back.
type RestoreMode string

// The modes of a data restore.
const (
	// ModeFaithful brings a bucket back as it was - versions, delete
	// markers, IDs, times, ETags and locks - into a new or empty bucket
	// held in state restoring: the path of disaster recovery.
	ModeFaithful RestoreMode = "faithful"
	// ModeCurrent writes the newest version of each key at the point in
	// time, that is not a delete marker, as a new version into a bucket
	// that may hold objects. It never deletes and never writes a marker.
	ModeCurrent RestoreMode = "current"
)

// ConflictPolicy is what a current-state restore does with a key the
// target holds.
type ConflictPolicy string

// The conflict policies.
const (
	// ConflictSkip leaves the key as it is: the default.
	ConflictSkip ConflictPolicy = "skip"
	// ConflictNewVersion writes the restored object as a new version.
	ConflictNewVersion ConflictPolicy = "new-version"
	// ConflictFail ends the restore failed at the first such key.
	ConflictFail ConflictPolicy = "fail"
)

// LockPolicy is what a restore does with Object Lock retention and legal
// holds of what it brings back.
type LockPolicy string

// The lock policies.
const (
	// LockKeep restores retention and legal holds as they were: the
	// default.
	LockKeep LockPolicy = "keep"
	// LockDrop restores without them; asked for explicitly, and audited.
	LockDrop LockPolicy = "drop"
)

// ConfigSection is a part of the configuration a configuration restore may
// bring back.
type ConfigSection string

// The sections of a configuration backup.
const (
	SectionBuckets  ConfigSection = "buckets"
	SectionIAM      ConfigSection = "iam"
	SectionTargets  ConfigSection = "targets"
	SectionSettings ConfigSection = "settings"
)

// Valid reports whether s is a section.
func (s ConfigSection) Valid() bool {
	return s == SectionBuckets || s == SectionIAM || s == SectionTargets || s == SectionSettings
}

// The bounds of restore requests.
const (
	// MaxSelections bounds the buckets of one request.
	MaxSelections = 1000
	// MaxPrefixes bounds the prefixes of one selection, and
	// MaxObjectPrefixBytes each prefix.
	MaxPrefixes          = 100
	MaxObjectPrefixBytes = 1024
)

// Selection is a bucket of a backup to restore, the prefixes of it (none is
// all) and the bucket to restore it into (empty is the same name).
type Selection struct {
	Bucket   string
	Prefixes []string
	Target   string
}

// TargetOf returns the bucket a selection restores into.
func (s Selection) TargetOf() string {
	if s.Target == "" {
		return s.Bucket
	}
	return s.Target
}

// Selects reports whether a key, restored into target, is among what the
// selections of a request choose: a selection into target with no prefix,
// or with one the key begins with.
func (q RestoreRequest) Selects(target, key string) bool {
	for _, s := range q.Selections {
		if s.TargetOf() != target {
			continue
		}
		if len(s.Prefixes) == 0 {
			return true
		}
		for _, p := range s.Prefixes {
			if strings.HasPrefix(key, p) {
				return true
			}
		}
	}
	return false
}

// RestoreRequest is what a caller asks to restore.
type RestoreRequest struct {
	// Kind is data or config.
	Kind RestoreKind
	// Backup names the backup (its run), or is empty and At gives the
	// point in time: the newest successful backup with its cut at or
	// before it (ResolveAt).
	Backup string
	At     time.Time
	// Selections are the buckets to restore, of a data restore, or - of a
	// configuration restore - the buckets whose configuration is brought
	// back (none is all, when Sections holds buckets).
	Selections []Selection
	// Mode, Conflict and ObjectLock say how objects are brought back.
	Mode       RestoreMode
	Conflict   ConflictPolicy
	ObjectLock LockPolicy
	// Sections are the parts of a configuration restore.
	Sections []ConfigSection
	// DryRun reports what would be done and does nothing.
	DryRun bool
}

// Normalized returns the request with its defaults: kind data, conflict
// skip for a current-state restore, locks kept.
func (q RestoreRequest) Normalized() RestoreRequest {
	if q.Kind == "" {
		q.Kind = RestoreData
	}
	if q.Kind == RestoreData && q.Mode == ModeCurrent && q.Conflict == "" {
		q.Conflict = ConflictSkip
	}
	if q.Kind == RestoreData && q.ObjectLock == "" {
		q.ObjectLock = LockKeep
	}
	return q
}

// SourceBucket is what a backup says of one of its buckets, for the
// validation of a request.
type SourceBucket struct {
	// LockEnabled says the bucket had Object Lock.
	LockEnabled bool
}

// TargetBucket is what the deployment says of a bucket a request restores
// into.
type TargetBucket struct {
	// Exists, Empty and Restoring say whether it exists, holds no version
	// and no delete marker, and is being restored into.
	Exists, Empty, Restoring bool
	// LockEnabled says it has Object Lock.
	LockEnabled bool
}

// Validate checks a normalized request against the backup's buckets and
// the deployment's. A faithful restore goes only into a new or empty bucket
// (ErrTargetNotEmpty); a bucket being restored into takes no other restore
// (ErrTargetState); locks are dropped only when asked; two selections never
// restore into one bucket. A configuration restore names sections and no
// mode. The errors wrap ErrInvalid unless they say otherwise.
func (q RestoreRequest) Validate(sources map[string]SourceBucket, targets map[string]TargetBucket) error {
	switch {
	case q.Backup != "" && !q.At.IsZero():
		return invalid("a restore names a backup or a point in time, not both")
	case q.Backup == "" && q.At.IsZero():
		return invalid("a restore names a backup or a point in time")
	case q.Backup != "" && !ValidID(q.Backup):
		return invalid("a backup's ID is 32 hex digits")
	case len(q.Selections) > MaxSelections:
		return invalid(fmt.Sprintf("a restore names at most %d buckets", MaxSelections))
	}
	switch q.Kind {
	case RestoreData:
		return q.validateData(sources, targets)
	case RestoreConfig:
		return q.validateConfig(sources)
	}
	return invalid("a restore is of data or of config")
}

func (q RestoreRequest) validateData(sources map[string]SourceBucket, targets map[string]TargetBucket) error {
	switch {
	case len(q.Sections) > 0:
		return invalid("a data restore names no configuration section")
	case len(q.Selections) == 0:
		return invalid("a data restore names its buckets")
	case q.ObjectLock != LockKeep && q.ObjectLock != LockDrop:
		return invalid("object_lock is keep or drop")
	}
	switch q.Mode {
	case ModeFaithful:
		if q.Conflict != "" {
			return invalid("a faithful restore has no conflict policy: its bucket is empty")
		}
	case ModeCurrent:
		if q.Conflict != ConflictSkip && q.Conflict != ConflictNewVersion && q.Conflict != ConflictFail {
			return invalid("a conflict policy is skip, new-version or fail")
		}
	default:
		return invalid("a restore's mode is faithful or current")
	}
	sourcesSeen, targetsSeen := map[string]bool{}, map[string]bool{}
	for _, s := range q.Selections {
		target := s.TargetOf()
		switch {
		case !ValidBucketName(s.Bucket) || !ValidBucketName(target):
			return invalid("a bucket is not a valid bucket name")
		case sourcesSeen[s.Bucket]:
			return invalid("a bucket of the backup is named twice")
		case targetsSeen[target]:
			return invalid("two buckets are restored into one")
		case len(s.Prefixes) > MaxPrefixes:
			return invalid(fmt.Sprintf("a selection names at most %d prefixes", MaxPrefixes))
		}
		sourcesSeen[s.Bucket], targetsSeen[target] = true, true
		if err := validPrefixes(s.Prefixes); err != nil {
			return err
		}
		source, ok := sources[s.Bucket]
		if !ok {
			return fmt.Errorf("%w: the backup holds no such bucket", ErrNotFound)
		}
		t := targets[target]
		switch {
		case t.Restoring:
			return fmt.Errorf("%w: the bucket is being restored into", ErrTargetState)
		case q.Mode == ModeFaithful && t.Exists && !t.Empty:
			return ErrTargetNotEmpty
		case source.LockEnabled && q.ObjectLock == LockKeep && t.Exists && !t.LockEnabled:
			return fmt.Errorf("%w: the bucket has no Object Lock to keep the locks in; restore with object_lock drop", ErrTargetState)
		}
	}
	return nil
}

func (q RestoreRequest) validateConfig(sources map[string]SourceBucket) error {
	switch {
	case q.Mode != "" || q.Conflict != "" || q.ObjectLock != "":
		return invalid("a configuration restore has no mode, conflict policy or lock policy")
	case len(q.Sections) == 0:
		return invalid("a configuration restore names its sections")
	}
	seen := map[ConfigSection]bool{}
	for _, s := range q.Sections {
		if !s.Valid() || seen[s] {
			return invalid("a section is buckets, iam, targets or settings, each once")
		}
		seen[s] = true
	}
	if len(q.Selections) > 0 && !seen[SectionBuckets] {
		return invalid("buckets are named only with the section buckets")
	}
	names := map[string]bool{}
	for _, s := range q.Selections {
		switch {
		case len(s.Prefixes) > 0 || s.Target != "":
			return invalid("a configuration restore brings a bucket's configuration back to the same bucket")
		case !ValidBucketName(s.Bucket) || names[s.Bucket]:
			return invalid("a bucket is not a valid bucket name, or is named twice")
		}
		names[s.Bucket] = true
		if _, ok := sources[s.Bucket]; !ok {
			return fmt.Errorf("%w: the backup holds no such bucket", ErrNotFound)
		}
	}
	return nil
}

func validPrefixes(prefixes []string) error {
	seen := map[string]bool{}
	for _, p := range prefixes {
		if p == "" || len(p) > MaxObjectPrefixBytes || !utf8.ValidString(p) || seen[p] {
			return invalid("a prefix is 1 to 1024 bytes of UTF-8, each named once")
		}
		seen[p] = true
	}
	return nil
}

// ResolveAt returns the backup a point in time restores: the newest
// successful run of a kind's repository with its cut at or before the time,
// by ID when two cuts are at one time. The API says which it chose.
func ResolveAt(runs []Run, kind RestoreKind, at time.Time) (Run, error) {
	var best *Run
	for i := range runs {
		r := &runs[i]
		has := (kind == RestoreData && r.Manifest != "") || (kind == RestoreConfig && r.ConfigManifest != "")
		if r.State != RunSucceeded || !has || r.CutTime.After(at) {
			continue
		}
		if best == nil || r.CutTime.After(best.CutTime) || (r.CutTime.Equal(best.CutTime) && r.ID > best.ID) {
			best = r
		}
	}
	if best == nil {
		return Run{}, fmt.Errorf("%w: no successful backup at or before that time", ErrNotFound)
	}
	return *best, nil
}

// RestoreState is where a restore stands.
type RestoreState string

// The states of a restore. Running is under way; the others are final.
// Partial ended with objects that failed verification or were refused,
// none of which was written.
const (
	RestoreRunning   RestoreState = "running"
	RestoreDone      RestoreState = "done"
	RestorePartial   RestoreState = "partial"
	RestoreFailed    RestoreState = "failed"
	RestoreCancelled RestoreState = "cancelled"
)

// Final reports whether nothing more happens to a restore in this state.
func (s RestoreState) Final() bool {
	return s == RestoreDone || s == RestorePartial || s == RestoreFailed || s == RestoreCancelled
}

// RestoreStats are the counts of a restore. They only grow.
type RestoreStats struct {
	Versions, DeleteMarkers, Bytes      int64
	Skipped, Conflicts, Corrupt, Failed int64
	Entities                            int64
	// Denied counts the keys the initiator may not write, or read, as
	// their rights on each key say: they are not written.
	Denied int64
}

func (s RestoreStats) grown(by RestoreStats) RestoreStats {
	return RestoreStats{
		Versions: max(s.Versions, by.Versions), DeleteMarkers: max(s.DeleteMarkers, by.DeleteMarkers),
		Bytes: max(s.Bytes, by.Bytes), Skipped: max(s.Skipped, by.Skipped), Conflicts: max(s.Conflicts, by.Conflicts),
		Corrupt: max(s.Corrupt, by.Corrupt), Failed: max(s.Failed, by.Failed), Entities: max(s.Entities, by.Entities),
		Denied: max(s.Denied, by.Denied),
	}
}

// Restore is one restore under way or ended.
type Restore struct {
	// ID names it.
	ID string
	// Backup is the run restored from - resolved from the request's point
	// in time when it named one.
	Backup string
	// Request is what was asked.
	Request RestoreRequest
	// Initiator is the principal who asked: their own s3 rights on each
	// target are checked again as it runs.
	Initiator string
	// InitiatorKey is the API key the initiator asked with, when they did:
	// it is resolved each time the rights are checked, so a key revoked
	// or expired stops the restore, and its inline policy bounds it.
	InitiatorKey string
	// State is where it stands; Claim who runs it.
	State RestoreState
	Claim
	// Cursor is how far it has come.
	Cursor Cursor
	// Stats are its counts.
	Stats RestoreStats
	// CancelRequested and CancelledBy as for a run; Class why it failed.
	CancelRequested bool
	CancelledBy     string
	Class           Class
	// CreatedAt and EndedAt are when it was asked for and ended.
	CreatedAt, EndedAt time.Time
}

// RestoreResource is the admin resource of a restore, as policies name it.
func RestoreResource(id string) string {
	return "restore/" + id
}

// StartRestore admits a new restore at the leader's time: running, held by
// no one until a node claims it. A bucket being restored into takes no
// second restore.
func StartRestore(stored []Restore, r Restore, at time.Time) (Restore, error) {
	switch {
	case !ValidID(r.ID):
		return Restore{}, invalid("a restore's ID is 32 hex digits")
	case !ValidID(r.Backup):
		return Restore{}, invalid("a restore names its backup")
	case r.Initiator == "" || len(r.Initiator) > MaxTextBytes:
		return Restore{}, invalid("a restore names who asked for it")
	case len(r.InitiatorKey) > MaxTextBytes:
		return Restore{}, invalid("the key of who asked is too long")
	case r.Request.DryRun:
		return Restore{}, invalid("a dry run is answered, not stored")
	}
	mine := map[string]bool{}
	if r.Request.Kind == RestoreData {
		for _, s := range r.Request.Selections {
			mine[s.TargetOf()] = true
		}
	}
	for _, other := range stored {
		if other.ID == r.ID {
			return Restore{}, invalid("the ID is taken")
		}
		if other.State.Final() || other.Request.Kind != r.Request.Kind {
			continue
		}
		if r.Request.Kind == RestoreConfig {
			return Restore{}, fmt.Errorf("%w: a configuration restore is under way", ErrTargetState)
		}
		for _, s := range other.Request.Selections {
			if mine[s.TargetOf()] {
				return Restore{}, fmt.Errorf("%w: the bucket is being restored into", ErrTargetState)
			}
		}
	}
	r.State, r.Claim, r.Cursor, r.Stats = RestoreRunning, Claim{}, Cursor{}, RestoreStats{}
	r.CancelRequested, r.CancelledBy, r.Class, r.CreatedAt, r.EndedAt = false, "", "", at, time.Time{}
	return r, nil
}

// ClaimRestore gives a running restore to a node, as ClaimRun does.
func ClaimRestore(r Restore, node string, fromEpoch uint64, at time.Time) (Restore, error) {
	if r.State.Final() {
		return Restore{}, ErrEnded
	}
	c, err := r.take(node, fromEpoch, at)
	if err != nil {
		return Restore{}, err
	}
	r.Claim = c
	return r, nil
}

// CheckpointRestore records how far the holder has come, and renews its
// lease; the cursor goes forward and the counts grow.
func CheckpointRestore(r Restore, node string, epoch uint64, cursor Cursor, stats RestoreStats, at time.Time) (Restore, error) {
	if err := heldRestore(r, node, epoch); err != nil {
		return Restore{}, err
	}
	if !cursor.fits() {
		return Restore{}, invalid("a cursor is too long")
	}
	if cursor.compare(r.Cursor) > 0 {
		r.Cursor = cursor
	}
	r.Stats = r.Stats.grown(stats)
	r.LeaseUntil = at.Add(Lease)
	return r, nil
}

// EndRestore ends a restore by its holder. Done becomes partial when
// objects failed, were corrupt or were denied, and cancelled when it was asked to stop;
// failed needs a class.
func EndRestore(r Restore, node string, epoch uint64, final RestoreState, class Class, stats RestoreStats, at time.Time) (Restore, error) {
	if err := heldRestore(r, node, epoch); err != nil {
		return Restore{}, err
	}
	r.Stats = r.Stats.grown(stats)
	switch final {
	case RestoreDone, RestorePartial:
		if r.Stats.Corrupt > 0 || r.Stats.Failed > 0 || r.Stats.Denied > 0 {
			final = RestorePartial
		}
		if r.CancelRequested {
			final, class = RestoreCancelled, ClassCancelled
		}
	case RestoreFailed:
		if !class.Valid() || class == ClassSSEC {
			return Restore{}, invalid("a failure has a class")
		}
	case RestoreCancelled:
		class = ClassCancelled
	default:
		return Restore{}, invalid("a restore ends done, partial, failed or cancelled")
	}
	if final == RestoreDone || final == RestorePartial {
		class = ""
	}
	r.State, r.Class, r.EndedAt, r.LeaseUntil = final, class, at, time.Time{}
	return r, nil
}

// CancelRestore asks a restore to stop, as CancelRun does: asked again
// once its holder's lease has lapsed, it ends then, so that its target
// buckets are not kept restoring with no one to restore them.
func CancelRestore(r Restore, by string, at time.Time) Restore {
	if r.State.Final() || (r.CancelRequested && r.live(at)) {
		return r
	}
	if !r.CancelRequested {
		r.CancelRequested, r.CancelledBy = true, by
	}
	if !r.live(at) {
		r.State, r.Class, r.EndedAt = RestoreCancelled, ClassCancelled, at
	}
	return r
}

// PruneRestores returns the IDs of the ended restores to forget at a time:
// those that ended longer than KeepUnsuccessful ago, and the oldest beyond
// MaxUnsuccessful.
func PruneRestores(stored []Restore, at time.Time) []string {
	var forget []string
	var kept []Restore
	for _, r := range stored {
		switch {
		case !r.State.Final():
		case at.Sub(r.EndedAt) > KeepUnsuccessful:
			forget = append(forget, r.ID)
		default:
			kept = append(kept, r)
		}
	}
	if len(kept) > MaxUnsuccessful {
		slices.SortFunc(kept, func(x, y Restore) int {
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

func heldRestore(r Restore, node string, epoch uint64) error {
	if r.State.Final() {
		return ErrEnded
	}
	return r.holds(node, epoch)
}
