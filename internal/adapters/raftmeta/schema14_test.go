package raftmeta

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// Entry schema 14 (PLAN AP.3, ADR-0047): the last sign-in of a user, and
// sub-buckets without a limit of depth; and (PLAN Goal AQ) transformations
// with sub-buckets around their item, a document of version 3.

const schema14File = "schema14.golden.txt"

// schema14Names are the entries the golden file pins, in its order.
var schema14Names = []string{
	"session.put of a sign-in", "subbucket.settings.put without a limit", "subbucket.put of 16 levels",
	"bucket.config.put of transformations of version 3",
}

// schema14At is the time of the golden file's entries.
var schema14At = time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

// pathOf is the path of n levels made of one-byte segments.
func pathOf(n int) string { return strings.TrimSuffix(strings.Repeat("a/", n), "/") }

// sixteenLevels is the sub-bucket of the golden file: 16 segments.
const sixteenLevels = "catalogue/2026/q4/north/east/shop-1/aisle-2/shelf-3/bin-4/box-5/tray-6/row-7/slot-8/lot-9/item-10/photos"

// signInPut is the session.put of a sign-in of user at.
func signInPut(user, hash string, at time.Time) entry {
	return entry{Type: cmdPutSession, IAM: &iamCmd{
		Session:    &sessionRecord{TokenHash: hash, User: user, CSRFHash: "csrf-" + hash, CreatedAt: at, ExpiresAt: at.Add(time.Hour)},
		SignedInAt: at,
	}}
}

// subPutIn is a creation of the sub-bucket path of bucketName.
func subPutIn(bucketName, path string) entry {
	return entry{Type: cmdPutSubBucket, PutSubBucket: &subBucketCmd{Bucket: bucketName, Create: true, SubBucket: subBucketRecord{Name: path, CreatedAt: schema14At}}}
}

// transformDocAround is the canonical document of the sample
// transformations, copying into target with a target prefix and a target
// suffix around the item: a document of version 3 (PLAN Goal AQ).
func transformDocAround(t testing.TB, target, prefix, suffix string) []byte {
	t.Helper()
	around := porttest.SampleTransformations(target)
	around.Version, around.Rules[0].TargetPrefix, around.Rules[0].TargetSuffix = bucket.TransformationsVersion3, prefix, suffix
	document, err := around.Document()
	if err != nil {
		t.Fatal(err)
	}
	return document
}

// schema14Entries are the entries the golden file pins, by name.
func schema14Entries(t testing.TB) map[string]entry {
	t.Helper()
	return map[string]entry{
		"session.put of a sign-in":               signInPut("alice", "token-hash", schema14At),
		"subbucket.settings.put without a limit": settingsPut(bucket.UnlimitedSubBucketDepth),
		"subbucket.put of 16 levels":             subPutIn("items", sixteenLevels),
		"bucket.config.put of transformations of version 3": configEntry("items", bucket.ConfigTransformations,
			transformDocAround(t, "items", "north/aisle-2", "photos")),
	}
}

// schema14Lines is what the golden file holds: each entry as it is written,
// then the sign-in, the settings and the transformations they made, as they
// are stored.
func schema14Lines(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	entries := schema14Entries(t)
	for _, name := range schema14Names {
		data, err := encodeEntry(entries[name], entrySchema14)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "entry\t%s\t%s\n", name, data[1:])
	}
	m := newMachine11(t)
	m.ok11(userPut(iam.User{Name: "alice", CreatedAt: schema14At.Add(-time.Hour)}, true))
	m.ok11(entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "items", CreatedAt: schema14At}})
	segments := strings.Split(sixteenLevels, "/")
	for i := 1; i < len(segments); i++ {
		if r := m.as(entrySchema12, subPutIn("items", strings.Join(segments[:i], "/"))); r.err != nil {
			t.Fatalf("level %d: %v", i, r.err)
		}
	}
	// The entries of schema 14 are stamped from schema14At on: the time of
	// the sign-in is held to the time of its entry.
	m.at = schema14At.Add(-time.Second)
	for _, name := range schema14Names {
		if r := m.as(entrySchema14, entries[name]); r.err != nil {
			t.Fatalf("%s: %v", name, r.err)
		}
	}
	if err := m.f.view(func(tx *bbolt.Tx) error {
		fmt.Fprintf(&b, "record\tsign-in\t%s\n", tx.Bucket(userSignInsBucket()).Get([]byte("alice")))
		fmt.Fprintf(&b, "record\tsub-bucket settings\t%s\n", tx.Bucket(subBucketSettingsBucket()).Get(subBucketSettingsKey()))
		items, err := readBucket(tx, "items")
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "record\ttransformations of version 3\t%s\n", items.Config[bucket.ConfigTransformations])
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// TestTheEntriesOfSchema14ArePinned: the bytes of every entry schema 14
// added, and of the stored sign-in and settings, are those of the golden
// file; each entry needs schema 14 and is written as 14 at 14; at level 13
// the settings and the deep path are written as 14 - and refused there - and
// the sign-in as its session alone; the release of schema 13 cannot read
// one, and this binary reads no time of a sign-in in an entry that claims an
// older schema; and what schema 13 said is written as before.
func TestTheEntriesOfSchema14ArePinned(t *testing.T) {
	t.Parallel()
	raw, err := fs.ReadFile(os.DirFS("testdata"), schema14File)
	if err != nil {
		t.Fatal(err)
	}
	if got := schema14Lines(t); got != string(raw) {
		t.Errorf("the entries of schema 14 are written as\n%s\nthe golden file says\n%s", got, raw)
	}
	for name, e := range schema14Entries(t) {
		if got := versionOf(e); got != entrySchema14 {
			t.Errorf("versionOf(%s) = %d, want %d", name, got, entrySchema14)
		}
		for _, level := range []byte{entrySchema13, entrySchema14} {
			held, schema := written(e, level)
			if e.IAM != nil && level < entrySchema14 {
				// The sign-in is written as its session alone (heldTo).
				if !held.IAM.SignedInAt.IsZero() || schema >= entrySchema14 || !reflect.DeepEqual(held.IAM.Session, e.IAM.Session) {
					t.Errorf("%s is written at level %d as schema %d with %+v", name, level, schema, *held.IAM)
				}
				continue
			}
			if schema != entrySchema14 {
				t.Errorf("%s is written as schema %d at level %d", name, schema, level)
			}
		}
		data, err := encodeEntry(e, entrySchema14)
		if err != nil {
			t.Fatal(err)
		}
		back, err := decodeEntry(data, entrySchema14)
		if err != nil || !reflect.DeepEqual(back, e) {
			t.Errorf("%s decodes as %+v, %v", name, back, err)
		}
		if _, err := decodeEntry(data, entrySchema13); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("the release of schema 13 reads %s: %v", name, err)
		}
	}
	// The time of a sign-in in an entry that claims schema 13 stops this
	// binary: a binary of 13 would drop it. Settings of 0 and a deep path
	// are read, and refused where they are applied.
	for _, claimed := range []byte{entrySchema7, entrySchema13} {
		data, err := encodeEntry(signInPut("alice", "h", schema14At), claimed)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := decodeEntry(data, entrySchema14); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("this binary reads the time of a sign-in in an entry of schema %d: %v", claimed, err)
		}
	}
	// Only a session.put carries the time of a sign-in.
	touched := entry{Type: cmdTouchKey, IAM: &iamCmd{Name: "AKIA", At: schema14At, SignedInAt: schema14At}}
	if data, err := encodeEntry(touched, entrySchema14); err != nil {
		t.Fatal(err)
	} else if _, err := decodeEntry(data, entrySchema14); !errors.Is(err, domain.ErrUnsupportedFormat) {
		t.Errorf("a touch with the time of a sign-in is read: %v", err)
	}
	// What schema 13 and before said is written as it was.
	plain := entry{Type: cmdPutSession, IAM: &iamCmd{Session: &sessionRecord{TokenHash: "h", User: "alice", CreatedAt: schema14At, ExpiresAt: schema14At}}}
	for name, test := range map[string]struct {
		e    entry
		want byte
	}{
		"a session.put without a sign-in": {plain, entrySchemaVersion},
		"settings of 15":                  {settingsPut(15), entrySchema12},
		"a path of 15 levels":             {subPut(pathOf(15)), entrySchema12},
		"a path of 16 levels":             {subPut(pathOf(16)), entrySchema14},
	} {
		if got := versionOf(test.e); got != test.want {
			t.Errorf("versionOf(%s) = %d, want %d", name, got, test.want)
		}
	}
	// A put, a completion and a sub-bucket of the first level are written
	// in the cluster's schema, as at 11 to 13: the first of them makes the
	// state schema 14 (writtenAt).
	put := entry{Type: cmdPutObject, PutObject: versionToRecord(porttest.SampleVersion("photos", "a.jpg", 1))}
	for level, want := range map[byte]byte{entrySchema12: entrySchema12, entrySchema13: entrySchema13, entrySchema14: entrySchema14} {
		for _, e := range []entry{put, subPut("a")} {
			if _, schema := written(e, level); schema != want {
				t.Errorf("%s is written as schema %d at level %d, want %d", e.Type, schema, level, want)
			}
		}
	}
}

// TestTheGoldenFilesOfSchema13AndBeforeAreUnchanged: the entries of
// schemas 7 to 13 are written as they were.
func TestTheGoldenFilesOfSchema13AndBeforeAreUnchanged(t *testing.T) {
	t.Parallel()
	for file, lines := range map[string]func(*testing.T) string{
		schema7File: schema7Lines, schema8File: schema8Lines, schema10File: schema10Lines, schema11File: schema11Lines,
		schema12File: schema12Lines, schema13File: schema13Lines,
	} {
		raw, err := fs.ReadFile(os.DirFS("testdata"), file)
		if err != nil {
			t.Fatal(err)
		}
		if got := lines(t); got != string(raw) {
			t.Errorf("testdata/%s is written as\n%s", file, got)
		}
	}
}

// schema14Frozen is the SHA-256 of testdata/schema14.golden.txt as it stood
// when schema 14 was announced (PLAN AP.3), with the document of version 3
// that PLAN Goal AQ added to schema 14 before any release of it (regenerated
// by TestWriteSchema14Golden; the sum of AP.3 was a6284986…29cc4).
const schema14Frozen = "b78c76a364966e5a284d2d7df845babd9138d728ad742b03914b612df44f63ba"

// TestTheGoldenFileOfSchema14IsFrozen: the file that pins the entries and
// the stored records of schema 14 is the bytes it was when schema 14 was
// announced. A change is a change of what two releases write: it needs a
// schema 15, with its ADR, its migration and its upgrade test - not a new
// sum here.
func TestTheGoldenFileOfSchema14IsFrozen(t *testing.T) {
	t.Parallel()
	content, err := fs.ReadFile(os.DirFS("testdata"), schema14File)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(content); hex.EncodeToString(sum[:]) != schema14Frozen {
		t.Errorf("testdata/%s was changed (SHA-256 %x): the bytes of schema 14 are frozen since it was announced, and a change of them needs a schema 15", schema14File, sum)
	}
}

// storedSubBucket reports whether bucket b of a state has the sub-bucket
// path, and when it was made.
func storedSubBucket(t *testing.T, f *fsm, path string) (bool, time.Time) {
	t.Helper()
	var found *bucket.SubBucket
	if err := f.view(func(tx *bbolt.Tx) (err error) {
		found, err = readSubBucket(tx, "b", path)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if found == nil {
		return false, time.Time{}
	}
	return true, found.CreatedAt
}

// TestDepthIsDecidedWhereItIsApplied: in an entry of schema 14 a setting of
// 0 is kept and sub-buckets go deeper than 15 levels, bounded by 959 bytes;
// lowered, the setting refuses new ones and keeps those there, a re-put
// keeping its place; in an entry below 14 a setting of 0 and a path deeper
// than 15 levels are refused, as the release of schema 13 refuses them, and
// change nothing.
func TestDepthIsDecidedWhereItIsApplied(t *testing.T) {
	t.Parallel()
	m := newMachine11(t)
	m.ok11(entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "b", CreatedAt: m.at}})
	for i := 1; i <= 15; i++ {
		if r := m.as(entrySchema12, subPut(pathOf(i))); r.err != nil {
			t.Fatalf("level %d: %v", i, r.err)
		}
	}
	// Below 14: refused where applied, nothing changed.
	if r := m.as(entrySchema13, settingsPut(bucket.UnlimitedSubBucketDepth)); !errors.Is(r.err, domain.ErrInvalidArgument) {
		t.Errorf("a setting of 0 in an entry of 13 = %v, want %v", r.err, domain.ErrInvalidArgument)
	}
	if r := m.as(entrySchema13, subPut(pathOf(16))); !errors.Is(r.err, domain.ErrSubBucketTooDeep) {
		t.Errorf("16 levels in an entry of 13 = %v, want %v", r.err, domain.ErrSubBucketTooDeep)
	}
	if schema := stateSchemaOf(t, m.f); schema >= stateSchema14 {
		t.Fatalf("after entries of 13 the state is of schema %d", schema)
	}
	// 16 levels in an entry of 14 at the default of 15: too deep.
	if r := m.as(entrySchema14, subPut(pathOf(16))); !errors.Is(r.err, domain.ErrSubBucketTooDeep) {
		t.Errorf("16 levels at the default = %v, want %v", r.err, domain.ErrSubBucketTooDeep)
	}
	if schema := stateSchemaOf(t, m.f); schema != stateSchema14 {
		t.Errorf("after an entry of 14 the state is of schema %d", schema)
	}
	if r := m.as(entrySchema14, settingsPut(bucket.UnlimitedSubBucketDepth)); r.err != nil {
		t.Fatalf("a setting of 0 in an entry of 14 = %v", r.err)
	}
	for i := 16; i <= 40; i++ {
		if r := m.as(entrySchema14, subPut(pathOf(i))); r.err != nil {
			t.Fatalf("level %d without a limit: %v", i, r.err)
		}
	}
	steps := []struct {
		name string
		e    entry
		want error
	}{
		{"480 levels without their parent", subPut(pathOf(bucket.MaxUnlimitedSubBucketDepth)), domain.ErrNoSuchParentSubBucket},
		{"481 levels", subPut(pathOf(bucket.MaxUnlimitedSubBucketDepth + 1)), domain.ErrSubBucketTooDeep},
		{"960 bytes", subPut(pathOf(bucket.MaxUnlimitedSubBucketDepth) + "b"), domain.ErrSubBucketTooDeep},
		{"a bad segment at level 41", subPut(pathOf(40) + "/B"), domain.ErrInvalidArgument},
		{"settings of 16", settingsPut(16), domain.ErrInvalidArgument},
		{"settings below 0", settingsPut(-1), domain.ErrInvalidArgument},
		{"lowered to 5", settingsPut(5), nil},
		{"level 41 at 5", subPut(pathOf(41)), domain.ErrSubBucketTooDeep},
		{"level 6 at 5", subPut(pathOf(5) + "/b"), domain.ErrSubBucketTooDeep},
	}
	for _, step := range steps {
		r := m.as(entrySchema14, step.e)
		if step.want == nil && r.err != nil || step.want != nil && !errors.Is(r.err, step.want) {
			t.Errorf("%s: %v, want %v", step.name, r.err, step.want)
		}
	}
	// What is there stays, and a re-put keeps its place.
	_, made := storedSubBucket(t, m.f, pathOf(40))
	again := subPut(pathOf(40))
	again.PutSubBucket.Create, again.PutSubBucket.SubBucket.Policy, again.PutSubBucket.SubBucket.CreatedAt = false, []byte("{}"), made.Add(time.Hour)
	if r := m.as(entrySchema14, again); r.err != nil {
		t.Errorf("a re-put of level 40 at 5 = %v", r.err)
	}
	if found, at := storedSubBucket(t, m.f, pathOf(40)); !found || !at.Equal(made) {
		t.Errorf("level 40 after its re-put: %v, made at %v, want %v", found, at, made)
	}
	// A delete of the deepest is decided as ever.
	if r := m.as(entrySchema14, subDelete(pathOf(39))); !errors.Is(r.err, domain.ErrSubBucketNotEmpty) {
		t.Errorf("the delete of level 39 with 40 in it = %v, want %v", r.err, domain.ErrSubBucketNotEmpty)
	}
	if r := m.as(entrySchema14, subDelete(pathOf(40))); r.err != nil {
		t.Errorf("the delete of level 40 = %v", r.err)
	}
}

// lastSignInOf returns the last sign-in of a user as a state holds it.
func lastSignInOf(t *testing.T, f *fsm, user string) time.Time {
	t.Helper()
	var at time.Time
	if err := f.view(func(tx *bbolt.Tx) error {
		var stored userRecord
		found, err := getJSON(tx, usersBucket(), user, &stored)
		if err != nil || !found {
			return err
		}
		at, err = lastSignIn(tx, user, stored.CreatedAt)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return at
}

// TestASignInIsRecordedWhereItIsApplied: a session.put of schema 14 with
// the time of a sign-in records it with the session; a user's put does not
// take it away, an older one does not overwrite it, a delete of the user
// removes it and a user made again has none; and a session.put without it,
// at any schema, records nothing.
func TestASignInIsRecordedWhereItIsApplied(t *testing.T) {
	t.Parallel()
	m := newMachine11(t)
	// The leader's time is a day after every sign-in of this test, which
	// is held to it only in TestASignInIsHeldToTheTimeOfItsEntry.
	m.at = schema14At.Add(24 * time.Hour)
	alice := iam.User{Name: "alice", CreatedAt: schema14At.Add(-time.Hour)}
	m.ok11(userPut(alice, true))
	plain := entry{Type: cmdPutSession, IAM: &iamCmd{Session: &sessionRecord{TokenHash: "lease", User: "alice", ExpiresAt: schema14At}}}
	for _, schema := range []byte{entrySchemaVersion, entrySchema13, entrySchema14} {
		if r := m.as(schema, plain); r.err != nil {
			t.Fatal(r.err)
		}
	}
	if at := lastSignInOf(t, m.f, "alice"); !at.IsZero() {
		t.Fatalf("a session.put without a sign-in recorded one at %v", at)
	}
	if r := m.as(entrySchema14, signInPut("alice", "first", schema14At)); r.err != nil {
		t.Fatal(r.err)
	}
	if at := lastSignInOf(t, m.f, "alice"); !at.Equal(schema14At) {
		t.Errorf("after a sign-in alice signed in at %v", at)
	}
	var sessions int
	_ = m.f.view(func(tx *bbolt.Tx) error {
		if tx.Bucket(sessionsBucket()).Get([]byte("first")) != nil {
			sessions++
		}
		return nil
	})
	if sessions != 1 {
		t.Error("the session of the sign-in was not stored with it")
	}
	// A change of the user made at the same time keeps it, and is not
	// refused for it.
	changed := alice
	changed.Roles = []string{iam.RoleReadOnly}
	keep := entry{Type: cmdPutUser, IAM: &iamCmd{User: userToRecord(changed), Known: known(changed.Roles), IfMatch: alice.Version(), KeepPassword: true}}
	if r := m.as(entrySchema14, keep); r.err != nil {
		t.Errorf("a change of the user after a sign-in = %v", r.err)
	}
	if at := lastSignInOf(t, m.f, "alice"); !at.Equal(schema14At) {
		t.Errorf("after a change of the user alice signed in at %v", at)
	}
	if r := m.as(entrySchema14, signInPut("alice", "older", schema14At.Add(-time.Minute))); r.err != nil {
		t.Fatal(r.err)
	}
	if at := lastSignInOf(t, m.f, "alice"); !at.Equal(schema14At) {
		t.Errorf("an older sign-in moved it to %v", at)
	}
	later := schema14At.Add(time.Hour)
	if r := m.as(entrySchema14, signInPut("alice", "later", later)); r.err != nil {
		t.Fatal(r.err)
	}
	if at := lastSignInOf(t, m.f, "alice"); !at.Equal(later) {
		t.Errorf("a later sign-in is not kept: %v", at)
	}
	// A sign-in of a user who is not there is refused, and records nothing.
	if r := m.as(entrySchema14, signInPut("bob", "bob", later)); !errors.Is(r.err, domain.ErrEntityNotFound) {
		t.Errorf("a sign-in of nobody = %v", r.err)
	}
	_ = m.f.view(func(tx *bbolt.Tx) error {
		if tx.Bucket(userSignInsBucket()).Get([]byte("bob")) != nil {
			t.Error("a refused sign-in was recorded")
		}
		return nil
	})
	// Deleted with the user; a user made again has none.
	if r := m.as(entrySchema13, entry{Type: cmdDeleteUser, IAM: &iamCmd{Name: "alice"}}); r.err != nil {
		t.Fatal(r.err)
	}
	_ = m.f.view(func(tx *bbolt.Tx) error {
		if tx.Bucket(userSignInsBucket()).Get([]byte("alice")) != nil {
			t.Error("the sign-in of a deleted user is kept")
		}
		return nil
	})
	m.ok11(userPut(iam.User{Name: "alice", CreatedAt: later.Add(time.Hour)}, true))
	if at := lastSignInOf(t, m.f, "alice"); !at.IsZero() {
		t.Errorf("alice made again signed in at %v", at)
	}
	// A sign-in older than the user, applied after, is not hers.
	if r := m.as(entrySchema14, signInPut("alice", "stale", later)); r.err != nil {
		t.Fatal(r.err)
	}
	if at := lastSignInOf(t, m.f, "alice"); !at.IsZero() {
		t.Errorf("a sign-in before alice was made counts: %v", at)
	}
}

// TestASignInIsHeldToTheTimeOfItsEntry: the time of a sign-in is the
// gateway's clock, held to the leader's time of its entry - which never goes
// back - so that a gateway whose clock runs ahead cannot keep it in the
// future, where later sign-ins would not move it. A clock behind the
// leader's is kept as it is; an entry without a time keeps the time it says.
func TestASignInIsHeldToTheTimeOfItsEntry(t *testing.T) {
	t.Parallel()
	m := newMachine11(t)
	m.ok11(userPut(iam.User{Name: "alice", CreatedAt: schema14At.Add(-time.Hour)}, true))
	tests := []struct {
		name    string
		leader  time.Time // the stamp the leader gives the entry
		gateway time.Time // the gateway's clock: SignedInAt
		want    time.Time
	}{
		{"a gateway behind the leader", schema14At.Add(time.Minute), schema14At, schema14At},
		{"a gateway a year ahead", schema14At.Add(time.Hour), schema14At.Add(365 * 24 * time.Hour), schema14At.Add(time.Hour)},
		{"a later sign-in after the one ahead", schema14At.Add(2 * time.Hour), schema14At.Add(2*time.Hour - time.Second), schema14At.Add(2*time.Hour - time.Second)},
		// The leader's clock jumps back: the state's time does not, and
		// the gateway ahead is held to that.
		{"a leader whose clock went back", schema14At, schema14At.Add(365 * 24 * time.Hour), schema14At.Add(2 * time.Hour)},
	}
	for i, tt := range tests {
		m.at = tt.leader.Add(-time.Second)
		if r := m.as(entrySchema14, signInPut("alice", fmt.Sprintf("h%d", i), tt.gateway)); r.err != nil {
			t.Fatalf("%s: %v", tt.name, r.err)
		}
		if at := lastSignInOf(t, m.f, "alice"); !at.Equal(tt.want) {
			t.Errorf("%s: alice signed in at %v, want %v", tt.name, at, tt.want)
		}
	}
	// An entry of schema 14 without a time: the time it says.
	m.ok11(userPut(iam.User{Name: "bob", CreatedAt: schema14At}, true))
	data, err := encodeEntry(signInPut("bob", "bob", schema14At.Add(365*24*time.Hour)), entrySchema14)
	if err != nil {
		t.Fatal(err)
	}
	m.index++
	if r := result(t, m.f.Apply(&raft.Log{Index: m.index, Type: raft.LogCommand, Data: data})); r.err != nil || r.fatal {
		t.Fatalf("a sign-in without a time = %v", r.err)
	}
	if at := lastSignInOf(t, m.f, "bob"); !at.Equal(schema14At.Add(365 * 24 * time.Hour)) {
		t.Errorf("a sign-in without a time recorded %v", at)
	}
}

// TestASignInIsHeldToItsSessionBelowLevel14: below level 14 a sign-in is
// written as its session alone, whichever level PutSignIn saw - also on the
// attempt propose makes after the leader refused schema 14 - and the
// caller's entry is not changed; at 14 it is written whole, in schema 14.
func TestASignInIsHeldToItsSessionBelowLevel14(t *testing.T) {
	t.Parallel()
	e := signInPut("alice", "h", schema14At)
	before := fmt.Sprintf("%+v", *e.IAM)
	for level := byte(entrySchemaVersion); level <= entrySchema14; level++ {
		held := heldTo(e, level)
		schema := writtenAt(held, versionOf(held), level)
		if level < entrySchema14 {
			if !held.IAM.SignedInAt.IsZero() || schema > level || !reflect.DeepEqual(held.IAM.Session, e.IAM.Session) {
				t.Errorf("at level %d the sign-in is written as schema %d with %+v", level, schema, *held.IAM)
			}
		} else if !held.IAM.SignedInAt.Equal(schema14At) || schema != entrySchema14 {
			t.Errorf("at level 14 the sign-in is written as schema %d with %+v", schema, *held.IAM)
		}
		if after := fmt.Sprintf("%+v", *e.IAM); after != before {
			t.Fatalf("heldTo changed the caller's entry:\n%s\n%s", before, after)
		}
	}
	// What propose does after a refusal of schema 14: the next attempt is
	// below it, and a session without a time is of no newer schema.
	held := heldTo(e, entrySchema13)
	if version := writtenAt(held, versionOf(held), entrySchema13); version > entrySchema13 {
		t.Errorf("after a refusal of 14 the sign-in needs schema %d", version)
	}
}

// TestSnapshotCarriesTheSignIns: a snapshot holds the last sign-ins and the
// settings without a limit, and a state restored from it reads them alike.
func TestSnapshotCarriesTheSignIns(t *testing.T) {
	t.Parallel()
	source := newMachine11(t)
	source.ok11(userPut(iam.User{Name: "alice", CreatedAt: schema14At.Add(-time.Hour)}, true))
	source.at = schema14At.Add(-time.Second) // the sign-in's entry is stamped schema14At
	if r := source.as(entrySchema14, signInPut("alice", "h", schema14At)); r.err != nil {
		t.Fatal(r.err)
	}
	if r := source.as(entrySchema14, settingsPut(bucket.UnlimitedSubBucketDepth)); r.err != nil {
		t.Fatal(r.err)
	}
	snap, err := source.f.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	sink := &memorySink{}
	if err := snap.Persist(sink); err != nil {
		t.Fatal(err)
	}
	snap.Release()
	target := newMachine11(t)
	if err := target.f.Restore(io.NopCloser(bytes.NewReader(sink.Bytes()))); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if at := lastSignInOf(t, target.f, "alice"); !at.Equal(schema14At) {
		t.Errorf("the restored state says alice signed in at %v", at)
	}
	var settings bucket.SubBucketSettings
	if err := target.f.view(func(tx *bbolt.Tx) (err error) {
		settings, err = readSubBucketSettings(tx)
		return err
	}); err != nil || !settings.Unlimited() {
		t.Errorf("the restored settings = %+v, %v", settings, err)
	}
	if schema := stateSchemaOf(t, target.f); schema != stateSchema14 {
		t.Errorf("the restored state is of schema %d", schema)
	}
}

// TestAStateOfSchema14IsOpenedOnlyByABinaryOfSchema14.
func TestAStateOfSchema14IsOpenedOnlyByABinaryOfSchema14(t *testing.T) {
	t.Parallel()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	f, err := openFSMOf(root, entrySchema14)
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{t: t, f: f, at: schema14At}
	m.as(entrySchema14, settingsPut(bucket.UnlimitedSubBucketDepth))
	if err := f.close(); err != nil {
		t.Fatal(err)
	}
	if f, err := openFSMOf(root, entrySchema13); !errors.Is(err, domain.ErrUnsupportedFormat) {
		if f != nil {
			_ = f.close()
		}
		t.Fatalf("the release of schema 13 opens a state of schema 14: %v", err)
	}
	if f, err = openFSM(root); err != nil {
		t.Fatalf("this binary does not open its own state: %v", err)
	}
	_ = f.close()
}

// TestTheChainIsReadInOneConsistentRead: GetSubBucketChainAccess reads the
// policy of the bucket and every registered level of a chain together -
// one read transaction, after one barrier - and stops at the first level
// that is missing; through a node that neither leads nor votes it sees what
// was committed through another just before. Every member runs the release
// of schema 14.
func TestTheChainIsReadInOneConsistentRead(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	for _, id := range []string{"m1", "m2", "m3", "s4"} {
		c.schema14[id] = true
	}
	c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
	c.register("m1", "m2", "m3", "s4")
	for _, id := range []string{"m1", "s4"} {
		eventually(t, id+" to see every member on schema 14", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema14
		})
	}
	writer, reader := c.store("m1"), c.store("s4")
	if err := writer.CreateBucket(ctx, bucket.Bucket{Name: "b", CreatedAt: schema14At}); err != nil {
		t.Fatal(err)
	}
	if err := writer.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: bucket.UnlimitedSubBucketDepth}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	var chain []string
	for i := 1; i <= 24; i++ {
		chain = append(chain, pathOf(i))
	}
	for _, path := range chain[:20] {
		if err := writer.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: path, CreatedAt: schema14At}, audit.Record{}); err != nil {
			t.Fatal(err)
		}
	}
	// The deepest, with a policy, committed through the leader's side and
	// read at once through s4.
	if err := writer.PutSubBucket(ctx, "b", bucket.SubBucket{Name: pathOf(20), Policy: []byte("deny"), CreatedAt: schema14At}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	access, err := reader.GetSubBucketChainAccess(ctx, "b", chain)
	if err != nil || len(access.SubBuckets) != 20 || string(access.SubBuckets[19].Policy) != "deny" {
		t.Fatalf("the chain through s4 = %d sub-buckets, %v", len(access.SubBuckets), err)
	}
	got := make([]string, len(access.SubBuckets))
	for i, sub := range access.SubBuckets {
		got[i] = sub.Name
	}
	if !slices.Equal(got, chain[:20]) {
		t.Errorf("the chain read is %q", got)
	}
}

func TestStoreSchema14Contract(t *testing.T) {
	t.Parallel()
	porttest.Schema14Contract(t,
		func(t *testing.T) porttest.Schema12 { return openStore(t, t.TempDir()) },
		func(t *testing.T) porttest.SignIns { return openStore(t, t.TempDir()) })
}

// TestEveryNodeOfAClusterHonoursTheContractOfSchema14: what schema 14
// added, asked of a node that neither leads nor votes, in a cluster whose
// members have all said that they apply it - and nothing newer: they run the
// release of schema 14.
func TestEveryNodeOfAClusterHonoursTheContractOfSchema14(t *testing.T) {
	t.Parallel()
	open := func(t *testing.T) *Store {
		c := newTestCluster(t)
		for _, id := range []string{"m1", "m2", "m3", "s4"} {
			c.schema14[id] = true
		}
		c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
		c.register("m1", "m2", "m3", "s4")
		eventually(t, "the node to see every member's version", func() bool {
			level, err := c.store("s4").entryVersion()
			return err == nil && level == entrySchema14
		})
		return c.store("s4")
	}
	porttest.Schema14Contract(t,
		func(t *testing.T) porttest.Schema12 { return open(t) },
		func(t *testing.T) porttest.SignIns { return open(t) })
}

// TestEveryNodeBelowLevel14RefusesWhatOnlySchema14Says: through a node of
// this release, in a cluster one member of which runs the release of schema
// 13.
func TestEveryNodeBelowLevel14RefusesWhatOnlySchema14Says(t *testing.T) {
	t.Parallel()
	open := func(t *testing.T) *Store {
		c := newTestCluster(t)
		c.schema13["s4"] = true
		c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
		c.register("m1", "m2", "m3", "s4")
		eventually(t, "the node to see every member's version", func() bool {
			level, err := c.store("m2").entryVersion()
			return err == nil && level == entrySchema13
		})
		return c.store("m2")
	}
	porttest.BelowLevel14Contract(t,
		func(t *testing.T) porttest.Schema12 { return open(t) },
		func(t *testing.T) porttest.SignIns { return open(t) })
}

// nothingOfSchema14 fails the test when a node's log holds an entry of
// schema 14 or its state is of schema 14.
func nothingOfSchema14(t *testing.T, step, id string, s *Store) {
	t.Helper()
	err := s.use(func() error {
		first, err := s.logs.FirstIndex()
		if err != nil {
			return err
		}
		last, err := s.logs.LastIndex()
		if err != nil {
			return err
		}
		for i := first; i <= last && i > 0; i++ {
			var log raft.Log
			if err := s.logs.GetLog(i, &log); err != nil {
				if errors.Is(err, raft.ErrLogNotFound) {
					continue
				}
				return err
			}
			if log.Type == raft.LogCommand && len(log.Data) > 0 && log.Data[0] >= entrySchema14 {
				return fmt.Errorf("entry %d is of schema %d", i, log.Data[0])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("%s: the log of %s: %v", step, id, err)
	}
	if schema := stateSchemaOf(t, s.fsm); schema >= stateSchema14 {
		t.Fatalf("%s: the state of %s is of schema %d", step, id, schema)
	}
}

// TestRollingUpgradeToSchema14: while any member is of the release of schema
// 13, settings without a limit are unavailable - definitely, and nothing is
// changed; a sub-bucket deeper than 15 levels is too deep; a sign-in opens
// its session and records no time; and nothing of schema 14 is in the log of
// any node. Once every member has registered schema 14 all three are
// written, through a node that does not lead, and the state of every node
// is of schema 14. Each member is upgraded to the release of schema 14
// (asSchema14Release); the upgrade to 15 is TestRollingUpgradeToSchema15.
func TestRollingUpgradeToSchema14(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema13[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 13", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema13
		})
	}
	s := c.store("s4")
	if err := s.PutUser(ctx, iam.User{Name: "alice", CreatedAt: schema14At.Add(-time.Hour)}, true, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateBucket(ctx, bucket.Bucket{Name: "b", CreatedAt: schema14At}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 15; i++ {
		if err := s.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: pathOf(i), CreatedAt: schema14At}, audit.Record{}); err != nil {
			t.Fatal(err)
		}
	}
	signIns := 0
	refused := func(step, through string) {
		t.Helper()
		store := c.store(through)
		err := store.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: bucket.UnlimitedSubBucketDepth}, audit.Record{})
		if !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Fatalf("%s: settings without a limit through %s = %v, want a definite %v", step, through, err, domain.ErrUnavailable)
		}
		if err := store.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: pathOf(16), CreatedAt: schema14At}, audit.Record{}); !errors.Is(err, domain.ErrSubBucketTooDeep) {
			t.Fatalf("%s: 16 levels through %s = %v, want %v", step, through, err, domain.ErrSubBucketTooDeep)
		}
		signIns++
		hash := fmt.Sprintf("sign-in-%d", signIns)
		if err := store.PutSignIn(ctx, ports.Session{TokenHash: hash, User: "alice", ExpiresAt: schema14At.Add(time.Hour)}, schema14At, audit.Record{}); err != nil {
			t.Fatalf("%s: a sign-in through %s = %v", step, through, err)
		}
		if _, err := store.GetSession(ctx, hash); err != nil {
			t.Fatalf("%s: the session of the sign-in through %s: %v", step, through, err)
		}
		if got, err := store.GetUser(ctx, "alice"); err != nil || !got.LastSignInAt.IsZero() {
			t.Fatalf("%s: alice through %s = %+v, %v", step, through, got, err)
		}
		if got, err := store.GetSubBucketSettings(ctx); err != nil || got != bucket.DefaultSubBucketSettings() {
			t.Fatalf("%s: the settings through %s = %+v, %v", step, through, got, err)
		}
		for _, id := range nodes {
			nothingOfSchema14(t, step, id, c.store(id))
		}
	}
	refused("every node of schema 13", "s4")
	for i, id := range nodes {
		c.stop(id)
		c.mu.Lock()
		c.schema13[id], c.schema14[id] = false, true
		c.mu.Unlock()
		c.start(id, i < 3)
		c.ready(id)
		c.register(id)
		if i < len(nodes)-1 {
			refused(fmt.Sprintf("%d of %d nodes upgraded", i+1, len(nodes)), id)
		}
	}
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 14", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema14
		})
	}
	s = c.store("s4")
	if err := s.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: bucket.UnlimitedSubBucketDepth}, audit.Record{}); err != nil {
		t.Errorf("settings without a limit at level 14 = %v", err)
	}
	if err := s.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: pathOf(16), CreatedAt: schema14At}, audit.Record{}); err != nil {
		t.Errorf("16 levels at level 14 = %v", err)
	}
	at := schema14At.Add(time.Minute)
	if err := s.PutSignIn(ctx, ports.Session{TokenHash: "at-14", User: "alice", ExpiresAt: at.Add(time.Hour)}, at, audit.Record{}); err != nil {
		t.Errorf("a sign-in at level 14 = %v", err)
	}
	for _, id := range nodes {
		store := c.store(id)
		eventually(t, "the state of "+id+" to be of schema 14", func() bool {
			return stateSchemaOf(t, store.fsm) == stateSchema14
		})
		if level, err := store.MetadataLevel(); err != nil || level != ports.Level14 {
			t.Errorf("node %s says level %d, %v", id, level, err)
		}
		if got, err := store.GetUser(ctx, "alice"); err != nil || !got.LastSignInAt.Equal(at) {
			t.Errorf("through %s alice signed in at %v, %v; want %v", id, got.LastSignInAt, err, at)
		}
		if _, err := store.GetSubBucket(ctx, "b", pathOf(16)); err != nil {
			t.Errorf("through %s the sub-bucket of 16 levels: %v", id, err)
		}
	}
}

// TestAMemberThatHasNotRegisteredDoesNotTakeSchema14Back: once the state is
// of schema 14, a member that has not registered runs this release or a
// newer one (the release of schema 13 cannot open the state), and the
// cluster goes on writing schema 14. Every member runs the release of schema
// 14; for schema 15 see TestAMemberThatHasNotRegisteredDoesNotTakeSchema15Back.
func TestAMemberThatHasNotRegisteredDoesNotTakeSchema14Back(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema14[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	store := c.store("m1")
	eventually(t, "m1 to see every member on schema 14", func() bool {
		level, err := store.entryVersion()
		return err == nil && level == entrySchema14
	})
	if err := store.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: bucket.UnlimitedSubBucketDepth}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveNode(ctx, "s4"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"m1", "s4"} {
		s := c.store(id)
		eventually(t, id+" to see that s4 has no record", func() bool {
			var gone bool
			_ = s.peek(func(tx *bbolt.Tx) error {
				nodes, err := readNodes(tx)
				gone = err == nil && !slices.ContainsFunc(nodes, func(n cluster.Node) bool { return n.ID == "s4" })
				return nil
			})
			return gone
		})
		if level, err := s.entryVersion(); err != nil || level != entrySchema14 {
			t.Fatalf("with an unregistered member %s writes schema %d, %v", id, level, err)
		}
		if got, err := s.GetSubBucketSettings(ctx); err != nil || !got.Unlimited() {
			t.Errorf("the settings through %s with an unregistered member = %+v, %v", id, got, err)
		}
	}
}
