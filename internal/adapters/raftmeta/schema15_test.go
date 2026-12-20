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
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// Entry schema 15 (PLAN AS.5, ADR-0049): transformations of version 4 and
// the numbers of numbered copies.

const schema15File = "schema15.golden.txt"

// schema15Names are the entries the golden file pins, in its order.
var schema15Names = []string{
	"bucket.config.put of transformations of version 4", "transform.numbers.claim", "transform.numbers.sweep",
}

// schema15At is the time of the golden file's entries.
var schema15At = time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)

// The rules of the golden file's claims.
const (
	numberedRule = "0123456789abcdef0123456789abcdef"
	removedRule  = "fedcba9876543210fedcba9876543210"
)

// transformDocV4 is the canonical document of the sample transformations
// of version 4, copying into target.
func transformDocV4(t testing.TB, target string) []byte {
	t.Helper()
	document, err := porttest.SampleTransformationsV4(target).Document()
	if err != nil {
		t.Fatal(err)
	}
	return document
}

// claimEntry is a transform.numbers.claim of a bucket.
func claimEntry(bucketName string, claims ...transformClaimRecord) entry {
	return entry{Type: cmdClaimTransformNumbers, ClaimTransformNumbers: &transformClaimsCmd{Bucket: bucketName, Claims: claims}}
}

// sweepEntry is a transform.numbers.sweep of a bucket.
func sweepEntry(bucketName string, limit int, keep ...string) entry {
	return entry{Type: cmdSweepTransformNumbers, SweepTransformNumbers: &transformSweepCmd{Bucket: bucketName, Keep: keep, Limit: limit}}
}

// claimRecord is the claim of rule for the write dataN of key in item.
func claimRecord(rule, item, key string, dataN int) transformClaimRecord {
	return transformClaimRecord{RuleID: rule, Item: item, Key: key, DataID: fmt.Sprintf("%032x", dataN)}
}

// schema15Entries are the entries the golden file pins, by name.
func schema15Entries(t testing.TB) map[string]entry {
	t.Helper()
	return map[string]entry{
		"bucket.config.put of transformations of version 4": configEntry("photos", bucket.ConfigTransformations, transformDocV4(t, "items")),
		"transform.numbers.claim": claimEntry("photos",
			claimRecord(numberedRule, "box-7", "incoming/box-7/IMG_0001.JPG", 1),
			claimRecord(numberedRule, "box-7", "incoming/box-7/IMG_0002.JPG", 2),
			claimRecord(removedRule, "box-7", "incoming/box-7/IMG_0001.JPG", 1)),
		"transform.numbers.sweep": sweepEntry("photos", 1, numberedRule),
	}
}

// transformRows returns the rows of a bbolt bucket of the numbers, in key
// order, as "<key %q>\t<value>" lines.
func transformRows(t *testing.T, f *fsm, name []byte) []string {
	t.Helper()
	var rows []string
	if err := f.view(func(tx *bbolt.Tx) error {
		holder := tx.Bucket(name)
		if holder == nil {
			return nil
		}
		return holder.ForEach(func(k, v []byte) error {
			value := string(v)
			if bytes.Equal(name, transformCountersBucket()) {
				value = hex.EncodeToString(v)
			}
			rows = append(rows, fmt.Sprintf("%q\t%s", k, value))
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	return rows
}

// schema15Lines is what the golden file holds: each entry as it is written,
// then the document and the rows of numbers they made, as they are stored.
func schema15Lines(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	entries := schema15Entries(t)
	for _, name := range schema15Names {
		data, err := encodeEntry(entries[name], entrySchema15)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "entry\t%s\t%s\n", name, data[1:])
	}
	m := newMachine11(t)
	for _, name := range []string{"photos", "items"} {
		m.ok11(entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: name, CreatedAt: schema15At}})
	}
	m.at = schema15At.Add(-time.Second)
	for _, name := range schema15Names {
		if r := m.as(entrySchema15, entries[name]); r.err != nil {
			t.Fatalf("%s: %v", name, r.err)
		}
	}
	if err := m.f.view(func(tx *bbolt.Tx) error {
		photos, err := readBucket(tx, "photos")
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "record\ttransformations of version 4\t%s\n", photos.Config[bucket.ConfigTransformations])
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, row := range transformRows(t, m.f, transformCountersBucket()) {
		fmt.Fprintf(&b, "record\ttransform counter\t%s\n", row)
	}
	for _, row := range transformRows(t, m.f, transformNumbersBucket()) {
		fmt.Fprintf(&b, "record\ttransform number\t%s\n", row)
	}
	return b.String()
}

// TestTheEntriesOfSchema15ArePinned: the bytes of every entry schema 15
// added, and of the stored document and rows, are those of the golden file;
// each entry needs schema 15 and is written as 15 at 15, and as 15 - which
// propose refuses - at 14; the release of schema 14 cannot read one; and
// what schema 14 said is written as before.
func TestTheEntriesOfSchema15ArePinned(t *testing.T) {
	t.Parallel()
	raw, err := fs.ReadFile(os.DirFS("testdata"), schema15File)
	if err != nil {
		t.Fatal(err)
	}
	if got := schema15Lines(t); got != string(raw) {
		t.Errorf("the entries of schema 15 are written as\n%s\nthe golden file says\n%s", got, raw)
	}
	for name, e := range schema15Entries(t) {
		if got := versionOf(e); got != entrySchema15 {
			t.Errorf("versionOf(%s) = %d, want %d", name, got, entrySchema15)
		}
		for _, level := range []byte{entrySchema14, entrySchema15} {
			if _, schema := written(e, level); schema != entrySchema15 {
				t.Errorf("%s is written as schema %d at level %d", name, schema, level)
			}
		}
		data, err := encodeEntry(e, entrySchema15)
		if err != nil {
			t.Fatal(err)
		}
		back, err := decodeEntry(data, entrySchema15)
		if err != nil || !reflect.DeepEqual(back, e) {
			t.Errorf("%s decodes as %+v, %v", name, back, err)
		}
		if _, err := decodeEntry(data, entrySchema14); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("the release of schema 14 reads %s: %v", name, err)
		}
	}
	// A claim or a sweep in an entry that claims schema 14 stops this
	// binary, as the release of 14 stops at a command it does not know.
	for _, e := range []entry{claimEntry("photos", claimRecord(numberedRule, "a", "k", 1)), sweepEntry("photos", 1)} {
		data, err := encodeEntry(e, entrySchema14)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := decodeEntry(data, entrySchema15); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("this binary reads %s in an entry of schema 14: %v", e.Type, err)
		}
	}
	// What schema 14 and before said is written as before; a put, a
	// completion and a sub-bucket of the first level are written in the
	// cluster's schema.
	for name, test := range map[string]struct {
		e    entry
		want byte
	}{
		"a document of version 3": {configEntry("photos", bucket.ConfigTransformations, transformDocAround(t, "items", "north", "photos")), entrySchema14},
		"a document of version 1": {configEntry("photos", bucket.ConfigTransformations, transformDoc(t, "items")), entrySchema11},
	} {
		if got := versionOf(test.e); got != test.want {
			t.Errorf("versionOf(%s) = %d, want %d", name, got, test.want)
		}
	}
	put := entry{Type: cmdPutObject, PutObject: versionToRecord(porttest.SampleVersion("photos", "a.jpg", 1))}
	for level, want := range map[byte]byte{entrySchema13: entrySchema13, entrySchema14: entrySchema14, entrySchema15: entrySchema15} {
		for _, e := range []entry{put, subPut("a")} {
			if _, schema := written(e, level); schema != want {
				t.Errorf("%s is written as schema %d at level %d, want %d", e.Type, schema, level, want)
			}
		}
	}
}

// TestTheGoldenFilesOfSchema14AndBeforeAreUnchanged: the entries of
// schemas 7 to 14 are written as they were.
func TestTheGoldenFilesOfSchema14AndBeforeAreUnchanged(t *testing.T) {
	t.Parallel()
	for file, lines := range map[string]func(*testing.T) string{
		schema7File: schema7Lines, schema8File: schema8Lines, schema10File: schema10Lines, schema11File: schema11Lines,
		schema12File: schema12Lines, schema13File: schema13Lines, schema14File: schema14Lines,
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

// schema15Frozen is the SHA-256 of testdata/schema15.golden.txt as it stood
// when schema 15 was announced (PLAN AS.5).
const schema15Frozen = "401d537f059da7aae5086791b613c42ce6b9ecf522864ce733e80a8f6b1d9b04"

// TestTheGoldenFileOfSchema15IsFrozen: the file that pins the entries and
// the stored records of schema 15 is the bytes it was when schema 15 was
// announced. A change is a change of what two releases write: it needs a
// schema 16, with its ADR, its migration and its upgrade test - not a new
// sum here.
func TestTheGoldenFileOfSchema15IsFrozen(t *testing.T) {
	t.Parallel()
	content, err := fs.ReadFile(os.DirFS("testdata"), schema15File)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(content); hex.EncodeToString(sum[:]) != schema15Frozen {
		t.Errorf("testdata/%s was changed (SHA-256 %x): the bytes of schema 15 are frozen since it was announced, and a change of them needs a schema 16", schema15File, sum)
	}
}

// TestADocumentOfVersion4NeedsSchema15: a transformations document of
// version 4 is refused in an entry below schema 15, as the release of
// schema 14 refuses a version it does not read, and the state stays below
// 15; it is kept by an entry of 15; and refused again by an entry of 14,
// though the state is of 15. A document of version 3 is kept by an entry of
// 14 as before.
func TestADocumentOfVersion4NeedsSchema15(t *testing.T) {
	t.Parallel()
	m := newMachine11(t)
	for _, name := range []string{"photos", "items"} {
		m.ok11(entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: name, CreatedAt: m.at}})
	}
	v1, v3, v4 := transformDoc(t, "items"), transformDocAround(t, "items", "north", "photos"), transformDocV4(t, "items")
	stored := func() string {
		t.Helper()
		var document string
		if err := m.f.view(func(tx *bbolt.Tx) error {
			b, err := readBucket(tx, "photos")
			document = string(b.Config[bucket.ConfigTransformations])
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return document
	}
	m.ok11(configEntry("photos", bucket.ConfigTransformations, v1))
	for _, schema := range []byte{entrySchema11, entrySchema12, entrySchema13, entrySchema14} {
		if r := m.as(schema, configEntry("photos", bucket.ConfigTransformations, v4)); !errors.Is(r.err, domain.ErrInvalidArgument) {
			t.Errorf("a document of version 4 in an entry of schema %d = %v, want %v", schema, r.err, domain.ErrInvalidArgument)
		}
		if got := stored(); got != string(v1) || stateSchemaOf(t, m.f) >= stateSchema15 {
			t.Errorf("after the refusal at %d: %s, state of schema %d", schema, got, stateSchemaOf(t, m.f))
		}
	}
	if r := m.as(entrySchema14, configEntry("photos", bucket.ConfigTransformations, v3)); r.err != nil {
		t.Errorf("a document of version 3 in an entry of schema 14 = %v", r.err)
	}
	if r := m.as(entrySchema15, configEntry("photos", bucket.ConfigTransformations, v4)); r.err != nil {
		t.Fatalf("a document of version 4 in an entry of schema 15 = %v", r.err)
	}
	if got := stored(); got != string(v4) || stateSchemaOf(t, m.f) != stateSchema15 {
		t.Errorf("after an entry of schema 15: %s, state of schema %d", got, stateSchemaOf(t, m.f))
	}
	if r := m.as(entrySchema14, configEntry("photos", bucket.ConfigTransformations, v4)); !errors.Is(r.err, domain.ErrInvalidArgument) {
		t.Errorf("a document of version 4 in an entry of schema 14, in a state of 15 = %v, want %v", r.err, domain.ErrInvalidArgument)
	}
	if got := versionOf(configEntry("photos", bucket.ConfigTransformations, v4)); got != entrySchema15 {
		t.Errorf("versionOf(a document of version 4) = %d, want %d", got, entrySchema15)
	}
}

// TestClaimsWhereTheyAreApplied: a claim and a sweep judged where they are
// applied - refusals change nothing - and the rows they leave.
func TestClaimsWhereTheyAreApplied(t *testing.T) {
	t.Parallel()
	m := newMachine11(t)
	m.ok11(entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "photos", CreatedAt: m.at}})
	for name, e := range map[string]entry{
		"no claims":            claimEntry("photos"),
		"a bad item":           claimEntry("photos", claimRecord(numberedRule, "Box", "k", 1)),
		"a zero data ID":       claimEntry("photos", claimRecord(numberedRule, "box", "k", 0)),
		"a sweep of no rows":   sweepEntry("photos", 0),
		"a sweep of too many":  sweepEntry("photos", bucket.MaxTransformSweep+1),
		"a sweep of no bucket": sweepEntry("", 1),
	} {
		if r := m.as(entrySchema15, e); !errors.Is(r.err, domain.ErrInvalidArgument) && !errors.Is(r.err, domain.ErrInvalidBucketName) {
			t.Errorf("%s = %v", name, r.err)
		}
	}
	if r := m.as(entrySchema15, claimEntry("missing", claimRecord(numberedRule, "box", "k", 1))); !errors.Is(r.err, domain.ErrBucketNotFound) {
		t.Errorf("a claim in a missing bucket = %v", r.err)
	}
	if rows := transformRows(t, m.f, transformNumbersBucket()); len(rows) != 0 {
		t.Errorf("the refusals left rows %v", rows)
	}
	r := m.as(entrySchema15, claimEntry("photos",
		claimRecord(numberedRule, "box", "a", 1), claimRecord(numberedRule, "box", "b", 2),
		claimRecord(numberedRule, "box", "a", 1), claimRecord(numberedRule, "box", "a", 3)))
	if r.err != nil || !slices.Equal(r.numbers, []uint64{1, 2, 1, 3}) {
		t.Errorf("a claim = %v, %v", r.numbers, r.err)
	}
	// The answer crosses from the leader to the proposer.
	data, err := encodeResult(r)
	if err != nil {
		t.Fatal(err)
	}
	if back, err := decodeResult(data); err != nil || !slices.Equal(back.numbers, r.numbers) {
		t.Errorf("the answer decodes as %v, %v", back.numbers, err)
	}
	// A counter that is not 8 bytes stops the state machine: the state is
	// not what any entry made.
	if err := m.f.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(transformCountersBucket()).Put(transformRow("photos", numberedRule, "bad"), []byte{1})
	}); err != nil {
		t.Fatal(err)
	}
	if r := m.raw(entrySchema15, claimEntry("photos", claimRecord(numberedRule, "bad", "c", 4))); !r.fatal || !errors.Is(r.err, domain.ErrIntegrity) {
		t.Errorf("a claim against a broken counter = %v, fatal %v", r.err, r.fatal)
	}
}

// TestASweepReadsNoMoreThanItRemoves: a sweep removes the rows of the rules
// not kept, in key order, counters first, and says whether more are left;
// the rows of a kept rule, between the rows swept, are left alone.
func TestASweepReadsNoMoreThanItRemoves(t *testing.T) {
	t.Parallel()
	m := newMachine11(t)
	for _, name := range []string{"photos", "photos2"} {
		m.ok11(entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: name, CreatedAt: m.at}})
	}
	rules := []string{"11111111111111111111111111111111", "22222222222222222222222222222222", "33333333333333333333333333333333"}
	for _, bucketName := range []string{"photos", "photos2"} {
		for _, rule := range rules {
			if r := m.as(entrySchema15, claimEntry(bucketName, claimRecord(rule, "box", "a", 1), claimRecord(rule, "box", "b", 2))); r.err != nil {
				t.Fatal(r.err)
			}
		}
	}
	// Rules 1 and 3 of photos go: 2 counters and 4 numbers.
	sweeps := 0
	for {
		sweeps++
		r := m.as(entrySchema15, sweepEntry("photos", 4, rules[1]))
		if r.err != nil {
			t.Fatal(r.err)
		}
		if !r.more {
			break
		}
		if sweeps > 2 {
			t.Fatal("the sweep does not end")
		}
	}
	if sweeps != 2 {
		t.Errorf("6 rows were swept 4 at a time in %d sweeps", sweeps)
	}
	for _, name := range [][]byte{transformCountersBucket(), transformNumbersBucket()} {
		for _, row := range transformRows(t, m.f, name) {
			if strings.HasPrefix(row, `"photos\x00`) && !strings.HasPrefix(row, `"photos\x00`+rules[1]) {
				t.Errorf("a row of a removed rule is left: %s", row)
			}
		}
		if got := len(transformRows(t, m.f, name)); got != map[bool]int{true: 4, false: 8}[bytes.Equal(name, transformCountersBucket())] {
			t.Errorf("%s holds %d rows", name, got)
		}
	}
}

// TestClaimsAreTheSameOnEveryReplica: one log of claims, sweeps and a
// document of version 4, applied by three state machines, leaves the same
// bytes in each, and the same answers.
func TestClaimsAreTheSameOnEveryReplica(t *testing.T) {
	t.Parallel()
	log := []entry{
		{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "photos", CreatedAt: schema15At}},
		configEntry("photos", bucket.ConfigTransformations, transformDocV4(t, "photos")),
	}
	for i := range 30 {
		log = append(log, claimEntry("photos",
			claimRecord(numberedRule, fmt.Sprintf("box-%d", i%4), fmt.Sprintf("k/%d", i%11), i+1),
			claimRecord(removedRule, fmt.Sprintf("box-%d", i%3), fmt.Sprintf("k/%d", i%7), i+1)))
		if i%9 == 8 {
			log = append(log, sweepEntry("photos", 3, numberedRule))
		}
	}
	var states [][]string
	var answers [][]uint64
	for range 3 {
		m := newMachine11(t)
		m.at = schema15At.Add(-time.Second)
		var given []uint64
		for _, e := range log {
			r := m.as(entrySchema15, e)
			if r.err != nil {
				t.Fatalf("%s: %v", e.Type, r.err)
			}
			given = append(given, r.numbers...)
		}
		answers = append(answers, given)
		states = append(states, append(transformRows(t, m.f, transformCountersBucket()), transformRows(t, m.f, transformNumbersBucket())...))
	}
	for i := 1; i < len(states); i++ {
		if !slices.Equal(states[i], states[0]) || !slices.Equal(answers[i], answers[0]) {
			t.Errorf("replica %d parts from replica 0", i)
		}
	}
	if len(states[0]) == 0 {
		t.Error("the log left no rows")
	}
}

// TestClaimsSurviveASnapshot: a snapshot holds the counters and the numbers,
// and a state restored from it answers the same claims alike.
func TestClaimsSurviveASnapshot(t *testing.T) {
	t.Parallel()
	source := newMachine11(t)
	source.ok11(entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "photos", CreatedAt: schema15At}})
	if r := source.as(entrySchema15, claimEntry("photos", claimRecord(numberedRule, "box", "a", 1), claimRecord(numberedRule, "box", "b", 2))); r.err != nil {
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
	if schema := stateSchemaOf(t, target.f); schema != stateSchema15 {
		t.Errorf("the restored state is of schema %d", schema)
	}
	target.index = source.index
	next := claimEntry("photos", claimRecord(numberedRule, "box", "a", 1), claimRecord(numberedRule, "box", "c", 3))
	for name, m := range map[string]*machine{"source": source, "target": target} {
		if r := m.as(entrySchema15, next); r.err != nil || !slices.Equal(r.numbers, []uint64{1, 3}) {
			t.Errorf("%s answers %v, %v", name, r.numbers, r.err)
		}
	}
}

// TestAStateOfSchema15IsOpenedOnlyByABinaryOfSchema15.
func TestAStateOfSchema15IsOpenedOnlyByABinaryOfSchema15(t *testing.T) {
	t.Parallel()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	f, err := openFSMOf(root, entrySchema15)
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{t: t, f: f, at: schema15At}
	m.as(entrySchema15, sweepEntry("photos", 1))
	if err := f.close(); err != nil {
		t.Fatal(err)
	}
	if f, err := openFSMOf(root, entrySchema14); !errors.Is(err, domain.ErrUnsupportedFormat) {
		if f != nil {
			_ = f.close()
		}
		t.Fatalf("the release of schema 14 opens a state of schema 15: %v", err)
	}
	if f, err = openFSM(root); err != nil {
		t.Fatalf("this binary does not open its own state: %v", err)
	}
	_ = f.close()
}

func TestStoreSchema15Contract(t *testing.T) {
	t.Parallel()
	porttest.Schema15Contract(t, func(t *testing.T) porttest.Schema15 { return openStore(t, t.TempDir()) })
}

// TestEveryNodeOfAClusterHonoursTheContractOfSchema15: what schema 15
// added, asked of a node that neither leads nor votes, in a cluster whose
// members have all said that they apply it - and nothing newer: they run the
// release of schema 15.
func TestEveryNodeOfAClusterHonoursTheContractOfSchema15(t *testing.T) {
	t.Parallel()
	porttest.Schema15Contract(t, func(t *testing.T) porttest.Schema15 {
		c := newTestCluster(t)
		for _, id := range []string{"m1", "m2", "m3", "s4"} {
			c.schema15[id] = true
		}
		c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
		c.register("m1", "m2", "m3", "s4")
		eventually(t, "the node to see every member's version", func() bool {
			level, err := c.store("s4").entryVersion()
			return err == nil && level == entrySchema15
		})
		return c.store("s4")
	})
}

// TestEveryNodeBelowLevel15RefusesWhatOnlySchema15Says: through a node of
// this release, in a cluster one member of which runs the release of schema
// 14.
func TestEveryNodeBelowLevel15RefusesWhatOnlySchema15Says(t *testing.T) {
	t.Parallel()
	porttest.BelowLevel15Contract(t, func(t *testing.T) porttest.Schema15 {
		c := newTestCluster(t)
		c.schema14["s4"] = true
		c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
		c.register("m1", "m2", "m3", "s4")
		eventually(t, "the node to see every member's version", func() bool {
			level, err := c.store("m2").entryVersion()
			return err == nil && level == entrySchema14
		})
		return c.store("m2")
	})
}

// nothingOfSchema15 fails the test when a node's log holds an entry of
// schema 15 or its state is of schema 15.
func nothingOfSchema15(t *testing.T, step, id string, s *Store) {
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
			if log.Type == raft.LogCommand && len(log.Data) > 0 && log.Data[0] >= entrySchema15 {
				return fmt.Errorf("entry %d is of schema %d", i, log.Data[0])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("%s: the log of %s: %v", step, id, err)
	}
	if schema := stateSchemaOf(t, s.fsm); schema >= stateSchema15 {
		t.Fatalf("%s: the state of %s is of schema %d", step, id, schema)
	}
}

// TestRollingUpgradeToSchema15: while any member is of the release of schema
// 14, a document of version 4, a claim and a sweep are unavailable -
// definitely, and nothing is changed - a document of version 3 is kept, and
// nothing of schema 15 is in the log of any node. Once every member has
// registered schema 15 all three are accepted through a node that does not
// lead, and the state of every node is of schema 15. Each member is upgraded
// to the release of schema 15 (asSchema15Release); the upgrade to 16 is
// TestRollingUpgradeToSchema16.
func TestRollingUpgradeToSchema15(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema14[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 14", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema14
		})
	}
	s := c.store("s4")
	for _, name := range []string{"photos", "items"} {
		if err := s.CreateBucket(ctx, bucket.Bucket{Name: name, CreatedAt: schema15At}); err != nil {
			t.Fatal(err)
		}
	}
	v3, v4 := transformDocAround(t, "items", "north", "photos"), transformDocV4(t, "items")
	claims := []bucket.TransformClaim{{RuleID: numberedRule, Item: "box", Key: "incoming/box/a", DataID: fmt.Sprintf("%032x", 1)}}
	refused := func(step, through string) {
		t.Helper()
		store := c.store(through)
		for what, err := range map[string]error{
			"a document of version 4": store.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, v4),
			"a claim": func() error {
				_, err := store.ClaimTransformNumbers(ctx, "photos", claims)
				return err
			}(),
			"a sweep": func() error {
				_, err := store.SweepTransformNumbers(ctx, "photos", nil, 1)
				return err
			}(),
		} {
			var below *ports.BelowLevelError
			if !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown) || !errors.As(err, &below) || below.Needs != ports.Level15 {
				t.Fatalf("%s: %s through %s = %v, want a definite %v", step, what, through, err, domain.ErrUnavailable)
			}
		}
		if err := store.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, v3); err != nil {
			t.Fatalf("%s: a document of version 3 through %s = %v", step, through, err)
		}
		for _, id := range nodes {
			nothingOfSchema15(t, step, id, c.store(id))
		}
	}
	refused("every node of schema 14", "s4")
	for i, id := range nodes {
		c.stop(id)
		c.mu.Lock()
		c.schema14[id], c.schema15[id] = false, true
		c.mu.Unlock()
		c.start(id, i < 3)
		c.ready(id)
		c.register(id)
		if i < len(nodes)-1 {
			refused(fmt.Sprintf("%d of %d nodes upgraded", i+1, len(nodes)), id)
		}
	}
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 15", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema15
		})
	}
	s = c.store("s4")
	if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, v4); err != nil {
		t.Errorf("a document of version 4 at level 15 = %v", err)
	}
	if got, err := s.ClaimTransformNumbers(ctx, "photos", claims); err != nil || !slices.Equal(got, []uint64{1}) {
		t.Errorf("a claim at level 15 = %v, %v", got, err)
	}
	for _, id := range nodes {
		store := c.store(id)
		eventually(t, "the state of "+id+" to be of schema 15", func() bool {
			return stateSchemaOf(t, store.fsm) == stateSchema15
		})
		if level, err := store.MetadataLevel(); err != nil || level != ports.Level15 {
			t.Errorf("node %s says level %d, %v", id, level, err)
		}
		if got, err := store.GetBucketConfig(ctx, "photos", bucket.ConfigTransformations); err != nil || !bytes.Equal(got, v4) {
			t.Errorf("through %s the document is %s, %v", id, got, err)
		}
		if got, err := store.ClaimTransformNumbers(ctx, "photos", claims); err != nil || !slices.Equal(got, []uint64{1}) {
			t.Errorf("the same claim through %s = %v, %v", id, got, err)
		}
	}
}

// TestAMemberThatHasNotRegisteredDoesNotTakeSchema15Back: once the state is
// of schema 15, a member that has not registered runs this release or a
// newer one (the release of schema 14 cannot open the state), and the
// cluster goes on writing schema 15. Every member runs the release of schema
// 15; for schema 16 see TestAMemberThatHasNotRegisteredDoesNotTakeSchema16Back.
func TestAMemberThatHasNotRegisteredDoesNotTakeSchema15Back(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema15[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	store := c.store("m1")
	eventually(t, "m1 to see every member on schema 15", func() bool {
		level, err := store.entryVersion()
		return err == nil && level == entrySchema15
	})
	if _, err := store.SweepTransformNumbers(ctx, "photos", nil, 1); err != nil {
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
		if level, err := s.entryVersion(); err != nil || level != entrySchema15 {
			t.Fatalf("with an unregistered member %s writes schema %d, %v", id, level, err)
		}
	}
}

// countingCursor counts what a sweep reads.
type countingCursor struct {
	c           *bbolt.Cursor
	seeks, next int
}

func (c *countingCursor) Seek(seek []byte) ([]byte, []byte) {
	c.seeks++
	return c.c.Seek(seek)
}

func (c *countingCursor) Next() ([]byte, []byte) {
	c.next++
	return c.c.Next()
}

// TestSweptRowsSkipsKeptRulesBySeek: many rows of kept rules between the
// rows of removed ones are passed by one seek for each kept rule, never
// read one by one: a sweep reads what it removes, one row more, and a seek
// for each rule kept.
func TestSweptRowsSkipsKeptRulesBySeek(t *testing.T) {
	t.Parallel()
	f := newMachine11(t).f
	kept := []string{"22222222222222222222222222222222", "44444444444444444444444444444444"}
	doomed := []string{"11111111111111111111111111111111", "33333333333333333333333333333333", "55555555555555555555555555555555"}
	const keptRows, doomedRows = 500, 3
	if err := f.db.Update(func(tx *bbolt.Tx) error {
		holder, err := tx.CreateBucketIfNotExists(transformNumbersBucket())
		if err != nil {
			return err
		}
		for _, rule := range kept {
			for i := range keptRows {
				if err := holder.Put(transformRow("photos", rule, fmt.Sprintf("k/%04d", i)), []byte("{}")); err != nil {
					return err
				}
			}
		}
		for _, rule := range doomed {
			for i := range doomedRows {
				if err := holder.Put(transformRow("photos", rule, fmt.Sprintf("k/%04d", i)), []byte("{}")); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	keep := map[string]bool{kept[0]: true, kept[1]: true}
	for _, tt := range []struct {
		limit    int
		want     int
		more     bool
		maxReads int
	}{
		// Everything: 9 rows removed, every kept rule passed by a seek.
		{limit: 100, want: 9, more: false, maxReads: 9 + 1 + len(kept) + 1},
		// Four: the first rule's three, the kept rule passed, one of the
		// next, and a row more to say there are more.
		{limit: 4, want: 4, more: true, maxReads: 4 + 1 + 1 + 1},
	} {
		var got [][]byte
		var more bool
		var c *countingCursor
		if err := f.db.View(func(tx *bbolt.Tx) error {
			c = &countingCursor{c: tx.Bucket(transformNumbersBucket()).Cursor()}
			got, more = sweptRows(c, transformRowPrefix("photos"), keep, tt.limit)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if len(got) != tt.want || more != tt.more {
			t.Errorf("limit %d: %d rows, more %v; want %d, %v", tt.limit, len(got), more, tt.want, tt.more)
		}
		if reads := c.seeks + c.next; reads > tt.maxReads {
			t.Errorf("limit %d: %d seeks and %d steps for %d rows among %d kept: more than %d", tt.limit, c.seeks, c.next, len(got), keptRows*len(kept), tt.maxReads)
		}
		for _, row := range got {
			rule, _, _ := bytes.Cut(row[len("photos")+1:], []byte{0})
			if keep[string(rule)] {
				t.Errorf("limit %d: a row of a kept rule %s", tt.limit, row)
			}
		}
	}
}
