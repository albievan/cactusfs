package raftmeta

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"

	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// Object versions in the state (docs/adr/0008-object-versions.md).
//
// "objects/<bucket>/<key>" holds the current version of a key whenever the
// newest version is not a delete marker. "versions/<bucket>" holds every
// other version: those that are no longer current, and the delete markers.
// The invariant, kept by every function below:
//
//	objects[key] exists  <=>  the newest version of key is not a marker,
//	                          and objects[key] is that version.
//
// A key in "versions" is enc(object key) ‖ ^seq ‖ version ID: the versions of
// one object key are together, newest first.
//
// "versionids/<bucket>" finds a version in "versions" by its name without
// walking the versions of its key: enc(object key) ‖ version ID -> ^seq. It
// is derived from "versions" and rebuilt when it is missing. A key can have
// any number of versions; no request, and no entry being applied, may cost
// time in proportion to that number.

const (
	versionSuffixSize = 8 + object.IDSize
	// encTerminator ends an encoded object key. Inside the key a zero byte
	// is written as 0x00 0xFF, so the terminator 0x00 0x01 cannot occur
	// there, sorts before any continuation, and no encoded key is the
	// prefix of another.
	encEscape     = 0xFF
	encTerminator = 0x01
)

// encodeKey returns the order-preserving, prefix-free encoding of an object
// key. Object keys may contain any byte, a zero included.
func encodeKey(key string) []byte {
	out := make([]byte, 0, len(key)+2)
	for i := 0; i < len(key); i++ {
		out = append(out, key[i])
		if key[i] == 0 {
			out = append(out, encEscape)
		}
	}
	return append(out, 0, encTerminator)
}

// decodeKey splits a key of "versions" into the object key and what follows
// it. ok is false for bytes that encodeKey did not produce.
func decodeKey(stored []byte) (key string, rest []byte, ok bool) {
	var out []byte
	for i := 0; i < len(stored); i++ {
		if stored[i] != 0 {
			out = append(out, stored[i])
			continue
		}
		if i+1 >= len(stored) {
			return "", nil, false
		}
		switch stored[i+1] {
		case encEscape:
			out = append(out, 0)
			i++
		case encTerminator:
			return string(out), stored[i+2:], true
		default:
			return "", nil, false
		}
	}
	return "", nil, false
}

// versionKey returns the key of a version in "versions".
func versionKey(v versionRecord) ([]byte, error) {
	out := encodeKey(v.Key)
	out = binary.BigEndian.AppendUint64(out, ^v.Seq)
	if !v.Versioned {
		return append(out, make([]byte, object.IDSize)...), nil
	}
	id, err := object.ParseID(v.VersionID)
	if err != nil {
		return nil, fmt.Errorf("%w: stored version ID: %w", domain.ErrIntegrity, err)
	}
	return append(out, id[:]...), nil
}

func decodeVersion(raw []byte) (*versionRecord, error) {
	var v versionRecord
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("%w: stored object version: %w", domain.ErrIntegrity, err)
	}
	return &v, nil
}

// refOf names a stored version as clients do.
func refOf(v versionRecord) string {
	if !v.Versioned {
		return object.NullVersion
	}
	return v.VersionID
}

func versionIDsBucket() []byte { return []byte("versionids") }

// locator returns the key of a version in "versionids", for a version named
// as clients name it. ok is false for a name that is neither "null" nor an
// ID.
func locator(key, ref string) (out []byte, ok bool) {
	out = encodeKey(key)
	if ref == object.NullVersion {
		return append(out, make([]byte, object.IDSize)...), true
	}
	id, err := object.ParseID(ref)
	if err != nil {
		return nil, false
	}
	return append(out, id[:]...), true
}

// ensureVersionIndex creates "versionids" from "versions" when the state
// does not have it.
func ensureVersionIndex(tx *bbolt.Tx) error {
	if tx.Bucket(versionIDsBucket()) != nil {
		return nil
	}
	index, err := tx.CreateBucket(versionIDsBucket())
	if err != nil {
		return err
	}
	holder := tx.Bucket(versionsBucket())
	return holder.ForEachBucket(func(name []byte) error {
		ids, err := index.CreateBucketIfNotExists(name)
		if err != nil {
			return err
		}
		return holder.Bucket(name).ForEach(func(k, _ []byte) error {
			if len(k) < versionSuffixSize {
				return fmt.Errorf("%w: stored version key", domain.ErrIntegrity)
			}
			split := len(k) - versionSuffixSize
			at := append(bytes.Clone(k[:split]), k[split+8:]...)
			return ids.Put(at, bytes.Clone(k[split:split+8]))
		})
	})
}

// history is the versions of one bucket inside a transaction.
type history struct {
	current *bbolt.Bucket // objects/<bucket>
	older   *bbolt.Bucket // versions/<bucket>; nil when the bucket never kept any
	ids     *bbolt.Bucket // versionids/<bucket>; nil exactly when older is
}

func openHistory(tx *bbolt.Tx, bucketName string, write bool) (history, error) {
	h := history{current: tx.Bucket(objectsBucket()).Bucket([]byte(bucketName))}
	holder := tx.Bucket(versionsBucket())
	if holder == nil {
		return h, nil
	}
	index := tx.Bucket(versionIDsBucket())
	if write {
		older, err := holder.CreateBucketIfNotExists([]byte(bucketName))
		if err != nil {
			return history{}, err
		}
		ids, err := index.CreateBucketIfNotExists([]byte(bucketName))
		if err != nil {
			return history{}, err
		}
		h.older, h.ids = older, ids
		return h, nil
	}
	h.older = holder.Bucket([]byte(bucketName))
	if h.older != nil {
		if h.ids = index.Bucket([]byte(bucketName)); h.ids == nil {
			return history{}, fmt.Errorf("%w: bucket %s has versions and no index of them", domain.ErrIntegrity, bucketName)
		}
	}
	return h, nil
}

// each visits the versions of a key that are in "versions", newest first,
// until visit returns false.
func (h history) each(key string, visit func(storedKey []byte, v *versionRecord) (bool, error)) error {
	if h.older == nil {
		return nil
	}
	prefix := encodeKey(key)
	cursor := h.older.Cursor()
	for k, raw := cursor.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, raw = cursor.Next() {
		v, err := decodeVersion(raw)
		if err != nil {
			return err
		}
		more, err := visit(bytes.Clone(k), v)
		if err != nil || !more {
			return err
		}
	}
	return nil
}

// find returns the version of a key that ref names, and where it is:
// storedKey is nil when it is the current version in "objects".
func (h history) find(key, ref string) (found *versionRecord, storedKey []byte, err error) {
	current, err := readVersion(h.current, key)
	if err != nil {
		return nil, nil, err
	}
	if current != nil && refOf(*current) == ref {
		return current, nil, nil
	}
	at, ok := locator(key, ref)
	if !ok || h.older == nil {
		return nil, nil, nil
	}
	inverted := h.ids.Get(at)
	if inverted == nil {
		return nil, nil, nil
	}
	// The key in "versions": the object key, the sequence, the ID.
	split := len(at) - object.IDSize
	storedKey = append(append(bytes.Clone(at[:split]), inverted...), at[split:]...)
	raw := h.older.Get(storedKey)
	if raw == nil {
		return nil, nil, fmt.Errorf("%w: the index of versions names one that is not there", domain.ErrIntegrity)
	}
	if found, err = decodeVersion(raw); err != nil {
		return nil, nil, err
	}
	return found, storedKey, nil
}

// subject returns the version a delete is about: the one ref names, or,
// without a ref, the newest version of the key, delete marker or not.
func (h history) subject(key, ref string) (*versionRecord, error) {
	if ref != "" {
		found, _, err := h.find(key, ref)
		return found, err
	}
	current, err := readVersion(h.current, key)
	if err != nil || current != nil {
		return current, err
	}
	var newest *versionRecord
	err = h.each(key, func(_ []byte, v *versionRecord) (bool, error) {
		newest = v
		return false, nil
	})
	return newest, err
}

// retire moves the current version of a key, if there is one, to "versions".
func (h history) retire(key string) error {
	current, err := readVersion(h.current, key)
	if err != nil || current == nil {
		return err
	}
	if err := h.putOlder(*current); err != nil {
		return err
	}
	return h.current.Delete([]byte(key))
}

func (h history) putOlder(v versionRecord) error {
	k, err := versionKey(v)
	if err != nil {
		return err
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := h.older.Put(k, data); err != nil {
		return err
	}
	split := len(k) - versionSuffixSize
	return h.ids.Put(append(bytes.Clone(k[:split]), k[split+8:]...), bytes.Clone(k[split:split+8]))
}

// dropOlder takes a version out of "versions" and out of the index of it.
func (h history) dropOlder(storedKey []byte) error {
	if err := h.older.Delete(storedKey); err != nil {
		return err
	}
	split := len(storedKey) - versionSuffixSize
	return h.ids.Delete(append(bytes.Clone(storedKey[:split]), storedKey[split+8:]...))
}

// remove takes a version out of the state for good.
func (h history) remove(v versionRecord, storedKey []byte) error {
	if storedKey == nil {
		return h.current.Delete([]byte(v.Key))
	}
	return h.dropOlder(storedKey)
}

// promote restores the invariant after a version was removed: when the
// newest version left is not a delete marker, it is the current version.
func (h history) promote(key string) error {
	if h.current.Get([]byte(key)) != nil {
		return nil
	}
	var newest *versionRecord
	var newestKey []byte
	if err := h.each(key, func(k []byte, v *versionRecord) (bool, error) {
		newest, newestKey = v, k
		return false, nil
	}); err != nil || newest == nil || newest.DeleteMarker {
		return err
	}
	data, err := json.Marshal(*newest)
	if err != nil {
		return err
	}
	if err := h.current.Put([]byte(key), data); err != nil {
		return err
	}
	return h.dropOlder(newestKey)
}

func readBucket(tx *bbolt.Tx, name string) (*bucketRecord, error) {
	raw := tx.Bucket(bucketsBucket()).Get([]byte(name))
	if raw == nil {
		return nil, nil
	}
	var b bucketRecord
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, fmt.Errorf("%w: stored bucket: %w", domain.ErrIntegrity, err)
	}
	return &b, nil
}

func applySetVersioning(tx *bbolt.Tx, cmd versioningCmd) (applyResult, error) {
	b, err := readBucket(tx, cmd.Bucket)
	if err != nil {
		return applyResult{}, err
	}
	if b == nil {
		return refuse(domain.ErrBucketNotFound, "%s", cmd.Bucket)
	}
	// The rule is part of the format: it says only which of three words
	// may follow which, and does not change between releases.
	if err := bucket.ValidateVersioningChange(bucket.Versioning(cmd.Status), b.ObjectLock); err != nil {
		return applyResult{err: err}, nil
	}
	// A bucket that sends its versions to another deployment, or takes them
	// from one, keeps versions (ADR-0026). Neither exists in a state that
	// no entry of schema 5 was applied to.
	if cmd.Status != string(bucket.VersioningEnabled) && (b.ReplicaFrom != "" || delivered(tx, b, bucket.ConfigReplication) != nil) {
		return refuse(domain.ErrInvalidBucketState, "bucket %s is replicated, or is a replica, and keeps its versions", cmd.Bucket)
	}
	b.Versioning = cmd.Status
	data, err := json.Marshal(*b)
	if err != nil {
		return applyResult{}, err
	}
	if err := tx.Bucket(bucketsBucket()).Put([]byte(cmd.Bucket), data); err != nil {
		return applyResult{}, err
	}
	return applyResult{events: []ports.Event{
		{Type: ports.EventBucketVersioningChanged, Data: ports.BucketVersioningEvent{Bucket: cmd.Bucket, Status: cmd.Status}},
	}}, nil
}

// refusal is refuse, for a function that has more to return.
func refusal(err error, format string, args ...any) *applyResult {
	result, _ := refuse(err, format, args...)
	return &result
}

// removable reports, as a refusal, why a version may not be removed at the
// time of the entry: every path that takes a version out of the state for
// good asks here. bypass is the proposer's word that the caller may lift a
// governance retention. A version without a lock is always removable.
func removable(v *versionRecord, now applied, bypass bool) *applyResult {
	if v == nil {
		return nil
	}
	lock := v.Lock.toDomain()
	if lock.IsZero() {
		return nil
	}
	if now.at.IsZero() {
		result, _ := refuse(domain.ErrUnavailable, "an entry without a time cannot be judged against Object Lock")
		return &result
	}
	if err := lock.CheckDelete(now.at, bypass); err != nil {
		return &applyResult{err: err}
	}
	return nil
}

// dropData takes back the reference of a removed version to its stored data.
// For a version made of parts it removes the parts, and notes on v, which
// goes back to the proposer, the ones whose data is now to be removed.
//
// Every path that takes a version out of the state for good ends here, so
// this is also where the record of who read the version goes, in the same
// transaction (ADR-0016).
func dropData(tx *bbolt.Tx, v *versionRecord) error {
	if err := dropAccess(tx, *v); err != nil {
		return err
	}
	if v.DeleteMarker {
		return nil
	}
	if v.Parts > 0 {
		// Its data is that of its parts.
		id, err := object.ParseID(v.DataID)
		if err != nil {
			return fmt.Errorf("%w: stored data ID: %w", domain.ErrIntegrity, err)
		}
		if v.Dropped, err = dropExtents(tx, v.Bucket, id); err != nil {
			return err
		}
	}
	return addDataReference(tx.Bucket(dataBucket()), v.DataID, -1)
}

// applyPutObject commits a version. What becomes of the version that was
// current is decided here, from the state of the bucket as this entry finds
// it, and so identically on every replica.
func applyPutObject(tx *bbolt.Tx, v versionRecord, now applied) (applyResult, error) {
	b, err := readBucket(tx, v.Bucket)
	if err != nil {
		return applyResult{}, err
	}
	if b == nil || tx.Bucket(objectsBucket()).Bucket([]byte(v.Bucket)) == nil {
		return refuse(domain.ErrBucketNotFound, "%s", v.Bucket)
	}
	if v.DeleteMarker {
		return refuse(domain.ErrInvalidArgument, "a delete marker cannot be put")
	}
	// What the entry says is not taken on trust: an entry that cannot be
	// stored is refused, like any other that asks for what cannot be. It
	// must never stop the state machine - every replica would stop with
	// it, and stay stopped.
	if err := object.ValidateKey(v.Key); err != nil {
		return applyResult{err: err}, nil
	}
	versionID, errVersion := object.ParseID(v.VersionID)
	dataID, errData := object.ParseID(v.DataID)
	if errVersion != nil || errData != nil || versionID.IsZero() || dataID.IsZero() {
		return refuse(domain.ErrInvalidArgument, "version or data ID of the put")
	}
	// Stored data belongs to one version. A second version that named
	// the data of another could have it removed from under that one, by
	// being overwritten or deleted itself.
	if tx.Bucket(dataBucket()).Get(dataID[:]) != nil {
		return refuse(domain.ErrConflict, "data %s belongs to a version already", v.DataID)
	}
	// A put makes a version of one stream. One made of parts comes from
	// completing an upload, which is the only thing that may say so.
	if v.Parts != 0 || v.Encryption.KeyMode != "" {
		return refuse(domain.ErrInvalidArgument, "a put does not make a version of parts")
	}
	if err := object.ValidateTags(v.Tags, object.MaxObjectTags); err != nil {
		return applyResult{err: err}, nil
	}
	// What an answer names is never taken from an entry; nor is where the
	// version stands in replication, which the state decides. That the
	// version is the copy of one of another deployment is said by the entry
	// and is not kept: what is kept of it is its sequence and its status.
	replica := v.Replica.toDomain()
	v.Dropped, v.Replication, v.Replica = nil, "", nil
	// A put if absent (schema 11, ADR-0044) is made only where the key holds
	// no live object as this entry finds it: "objects" holds the current
	// version of a key exactly when its newest version is no delete marker.
	// The condition is not kept.
	if v.IfAbsent {
		if tx.Bucket(objectsBucket()).Bucket([]byte(v.Bucket)).Get([]byte(v.Key)) != nil {
			return refuse(domain.ErrPreconditionFailed, "%s/%s holds an object", v.Bucket, v.Key)
		}
		v.IfAbsent = false
	}
	// A put under the claim of a restore (schema 19, ADR-0058) is made
	// only while the node still holds it at that epoch. The fence is not
	// kept.
	if refused := checkFence(tx, v.Fence); refused != nil {
		return *refused, nil
	}
	v.Fence = nil
	usage, err := keepUsage(tx, v.Bucket)
	if err != nil {
		return applyResult{}, err
	}
	removed, delta, to, refused, err := commitVersion(tx, b, &v, now, usage, commit{admit: true, event: delivery.EventPut, replica: replica})
	if err != nil {
		return applyResult{}, err
	}
	if refused != nil {
		return *refused, nil
	}
	if err := addDataReference(tx.Bucket(dataBucket()), v.DataID, 1); err != nil {
		return applyResult{}, err
	}
	if removed != nil {
		if err := dropData(tx, removed); err != nil {
			return applyResult{}, err
		}
	}
	if err := usage.add(tx, delta, now); err != nil {
		return applyResult{}, err
	}
	if err := tell(tx, now, delivery.EventPut, v, v.CreatedBy, to); err != nil {
		return applyResult{}, err
	}
	if err := noteUpload(tx, v, now); err != nil {
		return applyResult{}, err
	}
	stored := v
	return applyResult{previous: removed, stored: &stored, events: []ports.Event{
		{Type: ports.EventObjectCreated, Time: v.ModifiedAt, Data: objectEvent(v)},
	}}, nil
}

// applyDeleteObject is the delete of schema 1: it removes the current
// version of a key. It stays for logs written before versions existed.
func applyDeleteObject(tx *bbolt.Tx, cmd deleteObjectCmd, now applied) (applyResult, error) {
	index := tx.Bucket(objectsBucket()).Bucket([]byte(cmd.Bucket))
	if index == nil {
		return refuse(domain.ErrBucketNotFound, "%s", cmd.Bucket)
	}
	b, err := readBucket(tx, cmd.Bucket)
	if err != nil {
		return applyResult{}, err
	}
	if b != nil && b.Versioning != "" {
		// A node of the previous release cannot be a member any more
		// once a bucket keeps versions; an entry like this one is a
		// mistake, and deleting history on it would be a worse one.
		return refuse(domain.ErrInvalidBucketState, "bucket %s keeps versions", cmd.Bucket)
	}
	previous, err := readVersion(index, cmd.Key)
	if err != nil || previous == nil {
		return applyResult{}, err
	}
	if refused := removable(previous, applied{}, false); refused != nil {
		return *refused, nil
	}
	usage, err := keepUsage(tx, cmd.Bucket)
	if err != nil {
		return applyResult{}, err
	}
	before, err := usage.current(index, cmd.Key)
	if err != nil {
		return applyResult{}, err
	}
	if err := index.Delete([]byte(cmd.Key)); err != nil {
		return applyResult{}, err
	}
	if err := dropData(tx, previous); err != nil {
		return applyResult{}, err
	}
	// The key had one version, which was current, and has none.
	delta := bucket.UsageDelta{Key: cmd.Key, Objects: -before.objects, CurrentBytes: -before.bytes}
	removes(&delta, previous)
	if err := usage.add(tx, delta, now); err != nil {
		return applyResult{}, err
	}
	// A version removed for good is told, by whatever entry it went
	// (outbox.go); this one says nothing of who removed it.
	if b != nil {
		if err := tellRemoved(tx, now, b, *previous, ""); err != nil {
			return applyResult{}, err
		}
	}
	return applyResult{previous: previous, events: []ports.Event{
		{Type: ports.EventObjectDeleted, Data: objectEvent(*previous)},
	}}, nil
}

// tellRemoved appends the row of a version that an entry removed for good.
// Its removal is told to who asked to be told; it is never sent on to another
// deployment (bucket.ReplicationConfig.Match).
func tellRemoved(tx *bbolt.Tx, now applied, b *bucketRecord, removed versionRecord, by string) error {
	to, err := consumersOf(tx, b, delivery.EventDelete, removed.Key, by, false, removed.Replication)
	if err != nil {
		return err
	}
	return tell(tx, now, delivery.EventDelete, removed, by, to)
}

// tellChanged appends the row of a later change of something that is kept
// with a version - its tags, its retention, its legal hold - for a version
// that is being, or was, sent to another deployment. Who made the change is
// not said by the entry.
func tellChanged(tx *bbolt.Tx, now applied, event delivery.Event, v versionRecord) error {
	b, err := readBucket(tx, v.Bucket)
	if err != nil || b == nil {
		return err
	}
	to, err := consumersOf(tx, b, event, v.Key, "", false, v.Replication)
	if err != nil {
		return err
	}
	return tell(tx, now, event, v, "", to)
}

// applyDeleteVersion deletes an object, or one version of it.
func applyDeleteVersion(tx *bbolt.Tx, cmd deleteVersionCmd, now applied) (applyResult, error) {
	b, err := readBucket(tx, cmd.Bucket)
	if err != nil {
		return applyResult{}, err
	}
	if b == nil || tx.Bucket(objectsBucket()).Bucket([]byte(cmd.Bucket)) == nil {
		return refuse(domain.ErrBucketNotFound, "%s", cmd.Bucket)
	}
	if err := object.ValidateKey(cmd.Key); err != nil {
		return applyResult{err: err}, nil
	}
	// What the state says of the bucket is decided before anything of the
	// key is looked at, and before anything is made: a delete that would
	// leave a delete marker is, in a replica bucket, the source's to make
	// and nobody else's, and no other bucket takes the marker of a source.
	// Removing one version for good is judged as everywhere - and is never
	// the copy of anything (ADR-0026).
	replica := cmd.Replica.toDomain()
	if cmd.VersionRef != "" && replica != nil {
		return refuse(domain.ErrInvalidArgument, "a replica of a delete marker names no version to remove")
	}
	if cmd.VersionRef == "" {
		if refused := replicaAllowed(b, replica); refused != nil {
			return *refused, nil
		}
	}
	state := bucket.Versioning(b.Versioning)
	// What the key counts for among the objects of the bucket before the
	// delete and after it is read from "objects"; what the delete removes
	// and makes is added by the branch that does it. One delta for the key.
	usage, err := keepUsage(tx, cmd.Bucket)
	if err != nil {
		return applyResult{}, err
	}
	// A bucket is given its place in "versions" by the first delete that
	// looks there, whether it is then refused or not: so the release of
	// schema 4 leaves it, and so it stays for a bucket without a usage
	// record, which is every bucket of a state below schema 5. A bucket with
	// one, and the copy of a marker - both of schema 5 altogether - are
	// decided on a history opened for reading, and forWriting is called
	// before the first write: what is refused, and what finds nothing to
	// delete, leaves nothing behind (as commitVersion has it).
	late := usage.kept || replica != nil
	h, err := openHistory(tx, cmd.Bucket, !late)
	if err != nil {
		return applyResult{}, err
	}
	forWriting := func() error {
		if !late {
			return nil
		}
		h, err = openHistory(tx, cmd.Bucket, true)
		return err
	}
	before, err := usage.current(h.current, cmd.Key)
	if err != nil {
		return applyResult{}, err
	}
	delta := bucket.UsageDelta{Key: cmd.Key}
	keep := func() error {
		after, err := usage.current(h.current, cmd.Key)
		if err != nil {
			return err
		}
		delta.Objects, delta.CurrentBytes = after.objects-before.objects, after.bytes-before.bytes
		return usage.add(tx, delta, now)
	}

	if cmd.Expect != "" {
		// The proposer decided on an earlier reading of the state. If
		// what it read is no longer what this delete would be about,
		// nothing is deleted.
		subject, err := h.subject(cmd.Key, cmd.VersionRef)
		if err != nil {
			return applyResult{}, err
		}
		if subject == nil || subject.VersionID != cmd.Expect {
			return refuse(domain.ErrConflict, "%s/%s is not the version the delete was decided for", cmd.Bucket, cmd.Key)
		}
	}
	if cmd.VersionRef != "" {
		// One version, for good.
		target, storedKey, err := h.find(cmd.Key, cmd.VersionRef)
		if err != nil || target == nil {
			return applyResult{}, err
		}
		// This is where a locked version is kept. Nothing in the entry
		// lifts a legal hold or a compliance retention that has not
		// ended; the proposer's word lifts governance and nothing else;
		// and what "ended" means is the time of this entry, the same on
		// every replica.
		if refused := removable(target, now, cmd.Bypass); refused != nil {
			return *refused, nil
		}
		if err := forWriting(); err != nil {
			return applyResult{}, err
		}
		if err := h.remove(*target, storedKey); err != nil {
			return applyResult{}, err
		}
		if err := dropData(tx, target); err != nil {
			return applyResult{}, err
		}
		if err := h.promote(cmd.Key); err != nil {
			return applyResult{}, err
		}
		// One version less; and another may be the current one now.
		removes(&delta, target)
		if err := keep(); err != nil {
			return applyResult{}, err
		}
		if err := tellRemoved(tx, now, b, *target, cmd.By); err != nil {
			return applyResult{}, err
		}
		return applyResult{previous: target, events: []ports.Event{
			{Type: ports.EventObjectDeleted, Time: cmd.At, Data: objectEvent(*target)},
		}}, nil
	}

	if state == bucket.Unversioned {
		previous, err := readVersion(h.current, cmd.Key)
		if err != nil || previous == nil {
			return applyResult{}, err
		}
		if refused := removable(previous, now, false); refused != nil {
			return *refused, nil
		}
		if err := forWriting(); err != nil {
			return applyResult{}, err
		}
		if err := h.current.Delete([]byte(cmd.Key)); err != nil {
			return applyResult{}, err
		}
		if err := dropData(tx, previous); err != nil {
			return applyResult{}, err
		}
		removes(&delta, previous)
		if err := keep(); err != nil {
			return applyResult{}, err
		}
		if err := tellRemoved(tx, now, b, *previous, cmd.By); err != nil {
			return applyResult{}, err
		}
		return applyResult{previous: previous, events: []ports.Event{
			{Type: ports.EventObjectDeleted, Time: cmd.At, Data: objectEvent(*previous)},
		}}, nil
	}

	// The bucket keeps versions: the delete is itself a version, a marker.
	// What the entry says of it is judged before anything is made.
	markerID, err := object.ParseID(cmd.MarkerID)
	if err != nil {
		return refuse(domain.ErrInvalidArgument, "delete marker ID")
	}
	// A marker whose ID is all zeros would share its place in "versions"
	// with the null version of its key - the key of that is the sequence and
	// sixteen zeros too - so that what a key holds would depend on which of
	// the two arrived first, and no row could tell of it. The copy of a
	// marker is refused for it always, and any marker an entry of schema 5
	// makes; below schema 5 the entry is applied as the release of that
	// schema applies it, and no proposer ever wrote one.
	if markerID.IsZero() && (replica != nil || now.schema >= entrySchema5) {
		return refuse(domain.ErrInvalidArgument, "a delete marker has an ID that is not all zeros")
	}
	marker := versionRecord{
		Bucket: cmd.Bucket, Key: cmd.Key, VersionID: cmd.MarkerID, ModifiedAt: cmd.At.UTC(),
		// A marker has no data; the ID of none is all zeros.
		DataID: object.ID{}.String(),
		Seq:    usage.seq(now), DeleteMarker: true, Versioned: state == bucket.VersioningEnabled,
	}
	if replica != nil {
		// The copy of a marker of the bucket's source: under the ID it has
		// there - or as the null version - and at the sequence it has there.
		marker.Versioned, marker.Seq, marker.Replication = !replica.Null, replica.Seq, string(object.ReplicationReplica)
	}
	if marker.Versioned || replica != nil {
		if taken, _, err := h.find(cmd.Key, refOf(marker)); err != nil {
			return applyResult{}, err
		} else if taken != nil {
			return refuse(domain.ErrConflict, "version %s of %s/%s exists", refOf(marker), cmd.Bucket, cmd.Key)
		}
	}
	var removed *versionRecord
	var removedKey []byte
	if state == bucket.VersioningSuspended && replica == nil {
		// The marker is the null version; the null version there was goes.
		old, storedKey, err := h.find(cmd.Key, object.NullVersion)
		if err != nil {
			return applyResult{}, err
		}
		if refused := removable(old, now, false); refused != nil {
			return *refused, nil
		}
		removed, removedKey = old, storedKey
	}
	// Who the marker is for is known before it is stored: a marker that is
	// sent on to another deployment is stored as one that is waiting to be.
	// And a marker waits exactly when the row that sends it on is appended:
	// one that cannot be told of - below schema 5, one whose ID is all zeros
	// in a bucket that keeps versions - is for nobody (tellable).
	to, err := consumersOf(tx, b, delivery.EventMarker, cmd.Key, cmd.By, replica != nil, "")
	if err != nil {
		return applyResult{}, err
	}
	if to, err = tellable(tx, now, delivery.EventMarker, marker, cmd.By, to); err != nil {
		return applyResult{}, err
	}
	if replicated(to) {
		marker.Replication = string(object.ReplicationPending)
		delta.ReplicationPending++
	}
	// Nothing was changed so far, and nothing refuses from here on.
	if err := forWriting(); err != nil {
		return applyResult{}, err
	}
	if removed != nil {
		if err := h.remove(*removed, removedKey); err != nil {
			return applyResult{}, err
		}
		if err := dropData(tx, removed); err != nil {
			return applyResult{}, err
		}
	}
	if replica != nil {
		// By its sequence, wherever that is among the versions of the key.
		if err := h.placeReplica(marker); err != nil {
			return applyResult{}, err
		}
	} else {
		if err := h.retire(cmd.Key); err != nil {
			return applyResult{}, err
		}
		if err := h.putOlder(marker); err != nil {
			return applyResult{}, err
		}
	}
	// A version of no bytes more, at its sequence; less the null version
	// it replaced. A delete that makes a marker frees or costs nothing
	// that counts against a quota, and is never refused by one.
	delta.Seq = marker.Seq
	delta.Versions++
	removes(&delta, removed)
	if err := keep(); err != nil {
		return applyResult{}, err
	}
	if err := tell(tx, now, delivery.EventMarker, marker, cmd.By, to); err != nil {
		return applyResult{}, err
	}
	events := []ports.Event{{Type: ports.EventObjectDeleteMarkerCreated, Time: cmd.At, Data: objectEvent(marker)}}
	if removed != nil {
		events = append(events, ports.Event{Type: ports.EventObjectDeleted, Time: cmd.At, Data: objectEvent(*removed)})
	}
	return applyResult{previous: removed, marker: &marker, events: events}, nil
}

func applySetBucketLock(tx *bbolt.Tx, cmd bucketLockCmd) (applyResult, error) {
	b, err := readBucket(tx, cmd.Bucket)
	if err != nil {
		return applyResult{}, err
	}
	switch {
	case b == nil:
		return refuse(domain.ErrBucketNotFound, "%s", cmd.Bucket)
	case !b.ObjectLock:
		return refuse(domain.ErrLockNotConfigured, "bucket %s was not created with Object Lock", cmd.Bucket)
	}
	if rule := cmd.Default; rule != nil {
		domainRule := bucket.DefaultRetention{Mode: object.RetentionMode(rule.Mode), Days: rule.Days, Years: rule.Years}
		if err := domainRule.Validate(); err != nil {
			return applyResult{err: err}, nil
		}
	}
	b.DefaultRetention = cmd.Default
	data, err := json.Marshal(*b)
	if err != nil {
		return applyResult{}, err
	}
	if err := tx.Bucket(bucketsBucket()).Put([]byte(cmd.Bucket), data); err != nil {
		return applyResult{}, err
	}
	return applyResult{events: []ports.Event{
		{Type: ports.EventBucketLockChanged, Data: ports.BucketEvent{Bucket: cmd.Bucket}},
	}}, nil
}

// lockTarget finds the version a lock command is about, in a bucket whose
// versions can be locked.
func lockTarget(tx *bbolt.Tx, bucketName, key, ref string) (history, *versionRecord, []byte, *applyResult, error) {
	return versionTarget(tx, bucketName, key, ref, true)
}

// versionTarget finds the version an entry is about, to change something
// that is kept with it. needLock refuses a bucket without Object Lock.
func versionTarget(tx *bbolt.Tx, bucketName, key, ref string, needLock bool) (history, *versionRecord, []byte, *applyResult, error) {
	refused := func(err error, format string, args ...any) (history, *versionRecord, []byte, *applyResult, error) {
		result, _ := refuse(err, format, args...)
		return history{}, nil, nil, &result, nil
	}
	b, err := readBucket(tx, bucketName)
	if err != nil {
		return history{}, nil, nil, nil, err
	}
	switch {
	case b == nil || tx.Bucket(objectsBucket()).Bucket([]byte(bucketName)) == nil:
		return refused(domain.ErrBucketNotFound, "%s", bucketName)
	case needLock && !b.ObjectLock:
		return refused(domain.ErrLockNotConfigured, "bucket %s was not created with Object Lock", bucketName)
	}
	h, err := openHistory(tx, bucketName, true)
	if err != nil {
		return history{}, nil, nil, nil, err
	}
	target, storedKey, err := h.find(key, ref)
	if err != nil {
		return history{}, nil, nil, nil, err
	}
	switch {
	case target == nil:
		return refused(domain.ErrVersionNotFound, "%s/%s version %s", bucketName, key, ref)
	case target.DeleteMarker:
		return refused(domain.ErrMethodNotAllowed, "a delete marker has nothing to change")
	}
	return h, target, storedKey, nil, nil
}

// replaceVersion writes a version back where it was found.
func (h history) replaceVersion(v versionRecord, storedKey []byte) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if storedKey == nil {
		return h.current.Put([]byte(v.Key), data)
	}
	return h.older.Put(storedKey, data)
}

// applySetRetention changes the retention of a version, when the rules of
// Object Lock allow it at the time of the entry.
func applySetRetention(tx *bbolt.Tx, cmd retentionCmd, now applied) (applyResult, error) {
	h, target, storedKey, refused, err := lockTarget(tx, cmd.Bucket, cmd.Key, cmd.VersionRef)
	if err != nil || refused != nil {
		if refused != nil {
			return *refused, nil
		}
		return applyResult{}, err
	}
	if now.at.IsZero() {
		return refuse(domain.ErrUnavailable, "an entry without a time cannot be judged against Object Lock")
	}
	var next *object.Retention
	if cmd.Mode != "" {
		next = &object.Retention{Mode: object.RetentionMode(cmd.Mode), Until: cmd.RetainUntil}
	}
	lock := target.Lock.toDomain()
	if err := lock.CheckRetention(next, now.at, cmd.Bypass); err != nil {
		return applyResult{err: err}, nil
	}
	lock.Retention = next
	target.Lock = lockToRecord(lock)
	if err := h.replaceVersion(*target, storedKey); err != nil {
		return applyResult{}, err
	}
	stored := *target
	if err := tellChanged(tx, now, delivery.EventRetention, stored); err != nil {
		return applyResult{}, err
	}
	return applyResult{stored: &stored, events: []ports.Event{
		{Type: ports.EventObjectRetentionChanged, Time: now.at, Data: objectEvent(stored)},
	}}, nil
}

// applySetLegalHold puts a version under legal hold or takes it off.
func applySetLegalHold(tx *bbolt.Tx, cmd legalHoldCmd, now applied) (applyResult, error) {
	h, target, storedKey, refused, err := lockTarget(tx, cmd.Bucket, cmd.Key, cmd.VersionRef)
	if err != nil || refused != nil {
		if refused != nil {
			return *refused, nil
		}
		return applyResult{}, err
	}
	lock := target.Lock.toDomain()
	lock.LegalHold = cmd.On
	target.Lock = lockToRecord(lock)
	if err := h.replaceVersion(*target, storedKey); err != nil {
		return applyResult{}, err
	}
	stored := *target
	if err := tellChanged(tx, now, delivery.EventLegalHold, stored); err != nil {
		return applyResult{}, err
	}
	return applyResult{stored: &stored, events: []ports.Event{
		{Type: ports.EventObjectLegalHoldChanged, Time: now.at, Data: objectEvent(stored)},
	}}, nil
}

// commit says how a version is committed: whether its bucket's quota is
// asked, by what kind of change it comes about, and whether it is the copy of
// a version of another deployment.
type commit struct {
	admit   bool
	event   delivery.Event
	replica *object.Replica
}

// commitVersion puts a new version of a key into the state, as the bucket
// keeps versions at the time of the entry, and returns the version it removed
// for good, if any. It fills in what the state decides: the sequence, what
// keeps the version, and where it stands in replication. When it refuses,
// nothing was changed. The references to stored data are the caller's to
// keep.
//
// It also returns what the change does to the usage of the bucket: the
// version it committed, less the one it removed, and what the key counts for
// among the objects of the bucket after less before. The caller adds it to
// the record (usageKeeper.add) - with the parts of the upload, when it is a
// completion. With how.admit, a change whose net would take the bucket past
// its quota is refused with domain.ErrQuotaExceeded before anything is
// changed (ADR-0024); a completion asks for none, since it moves bytes that
// were counted already and never adds any.
//
// And it returns who the change is for, by the documents of the bucket: the
// caller appends the row (tell) when everything else of the entry is done. A
// version that is sent on to another deployment is stored as waiting to be.
//
// With how.replica the version is the copy of one of the bucket's source
// (replica.go): it keeps the ID it was given, is stored at the sequence it
// has there, replaces nothing, and is the current version of its key only
// when no version of the key outranks it. A replica bucket takes nothing
// else, and no other bucket takes a replica (replicaAllowed).
func commitVersion(
	tx *bbolt.Tx, b *bucketRecord, v *versionRecord, now applied, usage usageKeeper, how commit,
) (*versionRecord, bucket.UsageDelta, []delivery.Consumer, *applyResult, error) {
	none := bucket.UsageDelta{}
	// What keeps the version: what the put asked for, or else what the
	// bucket gives every version. Decided here, on the time of this entry.
	lock := v.Lock.toDomain()
	switch {
	case !b.ObjectLock && !lock.IsZero():
		return nil, none, nil, refusal(domain.ErrLockNotConfigured, "bucket %s was not created with Object Lock", v.Bucket), nil
	case b.ObjectLock && now.at.IsZero():
		return nil, none, nil, refusal(domain.ErrUnavailable, "an entry without a time cannot be judged against Object Lock"), nil
	case b.ObjectLock && lock.Retention != nil:
		if err := lock.Retention.Validate(now.at); err != nil {
			return nil, none, nil, &applyResult{err: err}, nil
		}
	case b.ObjectLock && b.DefaultRetention != nil:
		rule := bucket.DefaultRetention{Mode: object.RetentionMode(b.DefaultRetention.Mode), Days: b.DefaultRetention.Days, Years: b.DefaultRetention.Years}
		lock.Retention = &object.Retention{Mode: rule.Mode, Until: rule.Until(now.at)}
	}
	v.Lock = lockToRecord(lock)
	// The state decides who writes the bucket, whoever asks.
	if refused := replicaAllowed(b, how.replica); refused != nil {
		return nil, none, nil, refused, nil
	}
	to, err := consumersOf(tx, b, how.event, v.Key, v.CreatedBy, how.replica != nil, "")
	if err != nil {
		return nil, none, nil, nil, err
	}
	// And the transformations of the bucket, for a version that is no
	// replica (ADR-0043, ADR-0044). Whether the bucket has them is the
	// state's to say, whatever the schema byte of the entry: a document
	// exists only in a state of schema 11 (transformationsOf), which every
	// member that applies this entry has alike - the release of schema 10
	// cannot open it - so a put a proposer or a new leader wrote in an
	// older schema is given to them all the same.
	if how.replica == nil && transformationsOf(tx, b) != nil {
		to = append(to, transformConsumer(b.Name))
	}
	state := bucket.Versioning(b.Versioning)
	// A bucket that keeps versions is given its place in "versions" by the
	// first put that looks there, whether it is then refused or not: so the
	// release of schema 4 leaves it, and so it stays - a bucket without a
	// usage record takes the path it always took. A bucket with one may
	// refuse by its quota, and a refusal by the quota leaves nothing behind:
	// it is decided on a history opened for reading, and forWriting is
	// called where the place was made already before - at the refusals that
	// were always there, and before anything is written. A replica is of
	// schema 5 altogether, and no refusal of one leaves anything.
	late := (usage.kept && state != bucket.Unversioned) || how.replica != nil
	h, err := openHistory(tx, v.Bucket, state != bucket.Unversioned && !late)
	if err != nil {
		return nil, none, nil, nil, err
	}
	forWriting := func() error {
		if !late {
			return nil
		}
		h, err = openHistory(tx, v.Bucket, true)
		return err
	}
	before, err := usage.current(h.current, v.Key)
	if err != nil {
		return nil, none, nil, nil, err
	}
	// The version it commits is the current one of its key from here on -
	// but for a replica, which is where its sequence puts it.
	delta := bucket.UsageDelta{
		Key: v.Key, Versions: 1, StoredBytes: countedSize(v.Size), Objects: 1 - before.objects, CurrentBytes: countedSize(v.Size) - before.bytes,
	}
	// A version waits to be sent on exactly when the row that sends it on is
	// appended (tellable); whether it is stored under its ID or as the null
	// version, which the row says, is decided by the bucket and the entry.
	told := *v
	told.Versioned = state == bucket.VersioningEnabled
	if how.replica != nil {
		told.Versioned = !how.replica.Null
	}
	if to, err = tellable(tx, now, how.event, told, v.CreatedBy, to); err != nil {
		return nil, none, nil, nil, err
	}
	if replicated(to) {
		v.Replication = string(object.ReplicationPending)
		delta.ReplicationPending = 1
	}
	// admitted reports, as a refusal, that the change would take the bucket
	// past its quota. It is asked when what the change removes is known and
	// before anything is changed.
	admitted := func(removed *versionRecord) *applyResult {
		removes(&delta, removed)
		if how.admit && !usage.admits(b.QuotaBytes, delta) {
			return refusedByQuota(v.Bucket)
		}
		return nil
	}
	var removed *versionRecord
	switch {
	case how.replica != nil:
		// The copy of a version of the bucket's source: with the ID and the
		// time it was given - or as the null version of its key - at the
		// sequence it has there, and never sent on.
		v.Versioned, v.Seq, v.Replication = !how.replica.Null, how.replica.Seq, string(object.ReplicationReplica)
		// A copy that arrives a second time is refused, and changes
		// nothing: its source reads the refusal as "it is there".
		if taken, _, err := h.find(v.Key, refOf(*v)); err != nil {
			return nil, none, nil, nil, err
		} else if taken != nil {
			return nil, none, nil, refusal(domain.ErrConflict, "version %s of %s/%s exists", refOf(*v), v.Bucket, v.Key), nil
		}
		// Whether the copy becomes the current version of its key does not
		// decide what it costs: its bytes are stored either way.
		if refused := admitted(nil); refused != nil {
			return nil, none, nil, refused, nil
		}
		if err := forWriting(); err != nil {
			return nil, none, nil, nil, err
		}
		if err := h.placeReplica(*v); err != nil {
			return nil, none, nil, nil, err
		}
		// What the key counts for among the objects of the bucket is read
		// from where the copy was put, not assumed: an older copy that
		// arrives late is not the current version.
		after, err := usage.current(h.current, v.Key)
		if err != nil {
			return nil, none, nil, nil, err
		}
		delta.Objects, delta.CurrentBytes, delta.Seq = after.objects-before.objects, after.bytes-before.bytes, v.Seq
		return nil, delta, to, nil, nil
	case state == bucket.VersioningEnabled:
		// The sequence is the index of the entry - or, in a bucket that
		// holds versions at the sequences of another deployment, one above
		// the greatest of them (bucket.Usage.NextSeq).
		v.Versioned, v.Seq = true, usage.seq(now)
		// IDs are random and do not repeat; an entry that names one the
		// key already has is a mistake, and two versions under one name
		// would make one of them unreachable.
		if taken, _, err := h.find(v.Key, v.VersionID); err != nil {
			return nil, none, nil, nil, err
		} else if taken != nil {
			return nil, none, nil, refusal(domain.ErrConflict, "version %s of %s/%s exists", v.VersionID, v.Bucket, v.Key), forWriting()
		}
		if refused := admitted(nil); refused != nil {
			return nil, none, nil, refused, nil
		}
		if err := forWriting(); err != nil {
			return nil, none, nil, nil, err
		}
		if err := h.retire(v.Key); err != nil {
			return nil, none, nil, nil, err
		}
	case state == bucket.VersioningSuspended:
		// The new version is the null version; the one there was goes.
		v.Versioned, v.Seq = false, usage.seq(now)
		old, storedKey, err := h.find(v.Key, object.NullVersion)
		if err != nil {
			return nil, none, nil, nil, err
		}
		if refused := removable(old, now, false); refused != nil {
			return nil, none, nil, refused, forWriting()
		}
		if refused := admitted(old); refused != nil {
			return nil, none, nil, refused, nil
		}
		if err := forWriting(); err != nil {
			return nil, none, nil, nil, err
		}
		if old != nil {
			if err := h.remove(*old, storedKey); err != nil {
				return nil, none, nil, nil, err
			}
			removed = old
		}
		if err := h.retire(v.Key); err != nil {
			return nil, none, nil, nil, err
		}
	default:
		v.Versioned, v.Seq = false, 0
		if removed, err = readVersion(h.current, v.Key); err != nil {
			return nil, none, nil, nil, err
		}
		if refused := removable(removed, now, false); refused != nil {
			return nil, none, nil, refused, nil
		}
		if refused := admitted(removed); refused != nil {
			return nil, none, nil, refused, nil
		}
	}
	delta.Seq = v.Seq
	data, err := json.Marshal(v)
	if err != nil {
		return nil, none, nil, nil, err
	}
	if err := h.current.Put([]byte(v.Key), data); err != nil {
		return nil, none, nil, nil, err
	}
	return removed, delta, to, nil, nil
}
