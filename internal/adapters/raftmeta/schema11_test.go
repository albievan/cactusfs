package raftmeta

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// Entry schema 11 (PLAN AJ.5, ADR-0043, ADR-0044): sub-buckets without a
// limit, name transformations and their rows of the outbox, and a put made
// only if its key holds no live object.

const schema11File = "schema11.golden.txt"

// transformDoc is the canonical document of the sample transformations,
// copying into the bucket target.
func transformDoc(t testing.TB, target string) []byte {
	t.Helper()
	document, err := porttest.SampleTransformations(target).Document()
	if err != nil {
		t.Fatal(err)
	}
	return document
}

// schema11Names are the entries the golden file pins, in its order.
var schema11Names = []string{
	"subbucket.put to create", "object.put if absent", "bucket.config.put of transformations",
	"bucket.config.put without transformations", "outbox.ack of transformations",
}

// schema11Entries are the entries the golden file pins, by name.
func schema11Entries(t testing.TB) map[string]entry {
	t.Helper()
	at := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	put := versionToRecord(porttest.SampleVersion("photos", "incoming/0231231.jpg", 1))
	put.IfAbsent = true
	return map[string]entry{
		"subbucket.put to create": {Type: cmdPutSubBucket, PutSubBucket: &subBucketCmd{
			Bucket: "items", Create: true, SubBucket: subBucketRecord{Name: "023123", CreatedAt: at},
		}},
		"object.put if absent":                      {Type: cmdPutObject, PutObject: put},
		"bucket.config.put of transformations":      configEntry("photos", bucket.ConfigTransformations, transformDoc(t, "items")),
		"bucket.config.put without transformations": configEntry("photos", bucket.ConfigTransformations, nil),
		"outbox.ack of transformations":             ackEntry("t:photos", delivery.Seq{Index: 12, Row: 1}),
	}
}

// newMachine11 is a state machine of this release that does not wait for
// the drive: for the tests that apply thousands of entries.
func newMachine11(t *testing.T) *machine {
	t.Helper()
	m := newMachine(t)
	m.f.db.NoSync = true
	m.at = time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	return m
}

// atLevel applies an entry as the leader of a cluster at level writes it.
func (m *machine) atLevel(level byte, e entry) applyResult {
	m.t.Helper()
	held, schema := written(e, level)
	return m.as(schema, held)
}

// ok11 applies an entry as a cluster at level 11 writes it, which must take
// effect.
func (m *machine) ok11(e entry) applyResult {
	m.t.Helper()
	r := m.atLevel(entrySchema11, e)
	if r.err != nil {
		m.t.Fatalf("%s: %v", e.Type, r.err)
	}
	return r
}

// transformScene is a state of schema 11 with the buckets "photos", which
// keeps versions and has transformations into "items", and "items".
func transformScene(t *testing.T) *machine {
	t.Helper()
	m := newMachine11(t)
	for _, name := range []string{"photos", "items"} {
		m.ok11(entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: name, CreatedAt: m.at, CreatedBy: "root"}})
	}
	m.ok11(entry{Type: cmdSetVersioning, SetVersioning: &versioningCmd{Bucket: "photos", Status: string(bucket.VersioningEnabled)}})
	m.ok11(configEntry("photos", bucket.ConfigTransformations, transformDoc(t, "items")))
	return m
}

// lastRowBytes returns the newest row of the outbox as it is stored.
func lastRowBytes(t *testing.T, f *fsm) string {
	t.Helper()
	var row string
	if err := f.view(func(tx *bbolt.Tx) error {
		rows := tx.Bucket(outboxBucket())
		if rows == nil {
			return errors.New("no outbox")
		}
		_, raw := rows.Cursor().Last()
		row = string(raw)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return row
}

// schema11Lines is what the golden file holds: each entry as it is written,
// then the row a put of schema 11 appends for the transformations of its
// bucket and the cursor they are read by, as they are stored.
func schema11Lines(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	entries := schema11Entries(t)
	for _, name := range schema11Names {
		data, err := encodeEntry(entries[name], entrySchema11)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "entry\t%s\t%s\n", name, data[1:])
	}
	m := transformScene(t)
	m.ok11(entry{Type: cmdPutObject, PutObject: versionToRecord(porttest.SampleVersion("photos", "incoming/0231231.jpg", 1))})
	fmt.Fprintf(&b, "row\tput for transformations\t%s\n", lastRowBytes(t, m.f))
	if err := m.f.view(func(tx *bbolt.Tx) error {
		fmt.Fprintf(&b, "cursor\tt:photos\t%s\n", tx.Bucket(outboxCursorBucket()).Get([]byte("t:photos")))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// TestTheEntriesOfSchema11ArePinned: the bytes of every entry schema 11
// added, and of the row and the cursor of the transformations, are those of
// the golden file; each entry is written as schema 11 at level 11; the
// release of schema 10 cannot read one; and this one refuses a put if absent
// that claims an older schema.
func TestTheEntriesOfSchema11ArePinned(t *testing.T) {
	t.Parallel()
	raw, err := fs.ReadFile(os.DirFS("testdata"), schema11File)
	if err != nil {
		t.Fatal(err)
	}
	if got := schema11Lines(t); got != string(raw) {
		t.Errorf("the entries of schema 11 are written as\n%s\nthe golden file says\n%s", got, raw)
	}
	for name, e := range schema11Entries(t) {
		if _, schema := written(e, entrySchema11); schema != entrySchema11 {
			t.Errorf("%s is written as schema %d at level 11", name, schema)
		}
		data, err := encodeEntry(e, entrySchema11)
		if err != nil {
			t.Fatal(err)
		}
		back, err := decodeEntry(data, entrySchema11)
		if err != nil || !reflect.DeepEqual(back, e) {
			t.Errorf("%s decodes as %+v, %v", name, back, err)
		}
		if _, err := decodeEntry(data, entrySchema10); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("the release of schema 10 reads %s: %v", name, err)
		}
	}
	entries := schema11Entries(t)
	for _, name := range []string{"object.put if absent", "bucket.config.put of transformations", "bucket.config.put without transformations", "outbox.ack of transformations"} {
		if got := versionOf(entries[name]); got != entrySchema11 {
			t.Errorf("versionOf(%s) = %d, want %d", name, got, entrySchema11)
		}
	}
	claimed, err := encodeEntry(entries["object.put if absent"], entrySchema10)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeEntry(claimed, entrySchema11); !errors.Is(err, domain.ErrUnsupportedFormat) {
		t.Errorf("this binary reads a put if absent that claims schema 10: %v", err)
	}
	// Below level 11 everything is written as before.
	for name, want := range map[string]byte{"subbucket.put to create": entrySchema8} {
		if _, schema := written(entries[name], entrySchema10); schema != want {
			t.Errorf("%s is written as schema %d at level 10, want %d", name, schema, want)
		}
	}
	plain := entry{Type: cmdPutObject, PutObject: versionToRecord(porttest.SampleVersion("photos", "a.jpg", 1))}
	if _, schema := written(plain, entrySchema10); schema != entrySchema4 {
		t.Errorf("a put is written as schema %d at level 10", schema)
	}
	if _, schema := written(plain, entrySchema11); schema != entrySchema11 {
		t.Errorf("a put is written as schema %d at level 11", schema)
	}
}

// TestTheGoldenFilesOfSchema8And10AreUnchanged: the entries of schemas 8 and
// 10 are written as they were.
func TestTheGoldenFilesOfSchema8And10AreUnchanged(t *testing.T) {
	t.Parallel()
	for file, lines := range map[string]func(*testing.T) string{schema8File: schema8Lines, schema10File: schema10Lines} {
		raw, err := fs.ReadFile(os.DirFS("testdata"), file)
		if err != nil {
			t.Fatal(err)
		}
		if got := lines(t); got != string(raw) {
			t.Errorf("testdata/%s is written as\n%s", file, got)
		}
	}
}

// TestTheEleventhSubBucketIsCountedBySchema: in a state below schema 11 the
// eleventh sub-bucket is refused, by an entry of any schema from 3 to 10;
// the first entry of schema 11 raises the state, and from then on nothing
// is counted - an entry encoded at schema 8 or 10 included, as a proposer
// or a leader behind the cluster may write it (ADR-0043).
func TestTheEleventhSubBucketIsCountedBySchema(t *testing.T) {
	t.Parallel()
	m := newMachine11(t)
	m.ok11(entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "b", CreatedAt: m.at}})
	sub := func(name string) entry {
		return entry{Type: cmdPutSubBucket, PutSubBucket: &subBucketCmd{Bucket: "b", Create: true, SubBucket: subBucketRecord{Name: name, CreatedAt: m.at}}}
	}
	for i := range bucket.MaxSubBuckets {
		if r := m.atLevel(entrySchema10, sub(fmt.Sprintf("s%02d", i))); r.err != nil {
			t.Fatalf("sub-bucket %d at level 10: %v", i+1, r.err)
		}
	}
	for _, schema := range []byte{entrySchema3, entrySchema8, entrySchema10} {
		e := sub("eleventh")
		if schema < entrySchema8 {
			e.PutSubBucket.Create = false
		}
		// (The state may rise to the schema of the entry: that is no
		// change of what it holds.)
		if r := m.as(schema, e); !errors.Is(r.err, domain.ErrTooManySubBuckets) {
			t.Errorf("the eleventh by an entry of schema %d = %v, want %v", schema, r.err, domain.ErrTooManySubBuckets)
		}
	}
	if r := m.as(entrySchema11, sub("eleventh")); r.err != nil {
		t.Fatalf("the eleventh by an entry of schema 11 = %v", r.err)
	}
	// In a state of schema 11 an entry of an older schema is not counted.
	for _, schema := range []byte{entrySchema8, entrySchema10} {
		if r := m.as(schema, sub(fmt.Sprintf("beyond-%d", schema))); r.err != nil {
			t.Errorf("a sub-bucket beyond ten by an entry of schema %d in a state of schema 11 = %v", schema, r.err)
		}
	}
	if r := m.as(entrySchema11, sub("eleventh")); !errors.Is(r.err, domain.ErrSubBucketExists) {
		t.Errorf("a second creation at schema 11 = %v, want %v", r.err, domain.ErrSubBucketExists)
	}
}

// TestThousandsOfSubBuckets: 20 000 sub-buckets in one bucket are applied,
// read one at a time and in pages of the most a page holds, and deleted when
// empty (ADR-0043).
func TestThousandsOfSubBuckets(t *testing.T) {
	t.Parallel()
	const many = 20000
	m := newMachine11(t)
	m.ok11(entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "catalogue", CreatedAt: m.at}})
	name := func(i int) string { return fmt.Sprintf("%06d", i) }
	for i := range many {
		r := m.ok11(entry{Type: cmdPutSubBucket, PutSubBucket: &subBucketCmd{
			Bucket: "catalogue", Create: true, SubBucket: subBucketRecord{Name: name(i), CreatedAt: m.at},
		}})
		if r.err != nil {
			t.Fatal(r.err)
		}
	}
	// A put under one of them: that one is not empty.
	m.ok11(entry{Type: cmdPutObject, PutObject: versionToRecord(porttest.SampleVersion("catalogue", name(15000)+"/a.jpg", 1))})
	read := func(fn func(tx *bbolt.Tx) error) {
		t.Helper()
		if err := m.f.view(fn); err != nil {
			t.Fatal(err)
		}
	}
	read(func(tx *bbolt.Tx) error {
		found, err := readSubBucket(tx, "catalogue", name(15000))
		if err != nil || found == nil || found.Name != name(15000) {
			t.Errorf("sub-bucket 15000 = %+v, %v", found, err)
		}
		after, pages, seen := "", 0, 0
		for {
			page, next, err := readSubBucketPage(tx, "catalogue", "", after, "", ports.MaxSubBucketPage)
			if err != nil {
				return err
			}
			for i, sub := range page {
				if sub.Name != name(seen+i) {
					t.Fatalf("page %d holds %s at %d", pages, sub.Name, i)
				}
			}
			seen += len(page)
			pages++
			if next == "" {
				break
			}
			after = next
		}
		if seen != many || pages != many/ports.MaxSubBucketPage {
			t.Errorf("the pages hold %d sub-buckets in %d pages", seen, pages)
		}
		page, next, err := readSubBucketPage(tx, "catalogue", "", "", "0150", ports.MaxSubBucketPage)
		if err != nil || len(page) != 100 || next != "" || page[0].Name != "015000" {
			t.Errorf("the page of the prefix 0150 holds %d from %v, next %q, %v", len(page), names(page), next, err)
		}
		return nil
	})
	m.refused("deleting a sub-bucket that holds an object", entrySchema11,
		entry{Type: cmdDeleteSubBucket, DeleteSubBucket: &subBucketRefCmd{Bucket: "catalogue", Name: name(15000)}}, domain.ErrSubBucketNotEmpty)
	for i := range many {
		if i == 15000 {
			continue
		}
		m.ok11(entry{Type: cmdDeleteSubBucket, DeleteSubBucket: &subBucketRefCmd{Bucket: "catalogue", Name: name(i), NoPolicy: true}})
	}
	read(func(tx *bbolt.Tx) error {
		page, next, err := readSubBucketPage(tx, "catalogue", "", "", "", ports.MaxSubBucketPage)
		if err != nil || len(page) != 1 || page[0].Name != name(15000) || next != "" {
			t.Errorf("after the deletions = %v, %q, %v", names(page), next, err)
		}
		return nil
	})
}

func names(subs []bucket.SubBucket) []string {
	out := make([]string, len(subs))
	for i, sub := range subs {
		out[i] = sub.Name
	}
	return out
}

// TestAPutIfAbsentIsDecidedWhereItIsApplied: a put if absent is made where
// its key holds nothing or a delete marker, and refused where it holds an
// object, with nothing changed; the condition is not kept.
func TestAPutIfAbsentIsDecidedWhereItIsApplied(t *testing.T) {
	t.Parallel()
	m := newMachine11(t)
	m.ok11(entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "items", CreatedAt: m.at}})
	m.ok11(entry{Type: cmdSetVersioning, SetVersioning: &versioningCmd{Bucket: "items", Status: string(bucket.VersioningEnabled)}})
	ifAbsent := func(fill byte) entry {
		v := versionToRecord(porttest.SampleVersion("items", "023123/copy.jpg", fill))
		v.IfAbsent = true
		return entry{Type: cmdPutObject, PutObject: v}
	}
	first := m.ok11(ifAbsent(1))
	if first.stored == nil || first.stored.IfAbsent {
		t.Fatalf("the first put answers %+v", first.stored)
	}
	m.refused("a put if absent over an object", entrySchema11, ifAbsent(2), domain.ErrPreconditionFailed)
	m.ok11(entry{Type: cmdDeleteVersion, DeleteVersion: &deleteVersionCmd{
		Bucket: "items", Key: "023123/copy.jpg", MarkerID: object.ID(bytes.Repeat([]byte{9}, object.IDSize)).String(), At: m.at,
	}})
	if r := m.ok11(ifAbsent(3)); r.stored == nil {
		t.Fatal("a put if absent under a delete marker stored nothing")
	}
	err := m.f.view(func(tx *bbolt.Tx) error {
		return tx.Bucket(versionsBucket()).Bucket([]byte("items")).ForEach(func(_, raw []byte) error {
			if bytes.Contains(raw, []byte("if_absent")) {
				t.Errorf("a stored version keeps the condition: %s", raw)
			}
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	// An entry that claims schema 10 and says it stops the state machine:
	// the release of schema 10 would have put without the condition.
	if r := m.raw(entrySchema10, ifAbsent(4)); !r.fatal || !errors.Is(r.err, domain.ErrUnsupportedFormat) {
		t.Errorf("a put if absent of schema 10 = %+v", r)
	}
}

// TestTransformationsAppendRowsFromSchema11: a bucket's transformations are
// set only by an entry of schema 11, in their canonical form, and make their
// cursor; from then on a put and a completion of a version that is no
// replica append a row for them - whatever their schema byte, an entry
// encoded at schema 4 included, since the state is of schema 11 - and
// nothing else does: a delete marker, a delete, a change of tags. The cursor
// is acknowledged as a target's is, and goes with the document and with
// the bucket.
func TestTransformationsAppendRowsFromSchema11(t *testing.T) {
	t.Parallel()
	m := newMachine11(t)
	for _, name := range []string{"photos", "items", "dst"} {
		m.ok11(entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: name, CreatedAt: m.at, CreatedBy: "root"}})
		m.ok11(entry{Type: cmdSetVersioning, SetVersioning: &versioningCmd{Bucket: name, Status: string(bucket.VersioningEnabled)}})
	}
	document := transformDoc(t, "items")
	for _, schema := range []byte{entrySchema5, entrySchema10} {
		if r := m.as(schema, configEntry("photos", bucket.ConfigTransformations, document)); !errors.Is(r.err, domain.ErrInvalidArgument) {
			t.Errorf("transformations by an entry of schema %d = %v, want %v", schema, r.err, domain.ErrInvalidArgument)
		}
	}
	set := m.ok11(configEntry("photos", bucket.ConfigTransformations, document))
	setAt := m.index
	if len(set.events) != 1 || set.events[0].Type != ports.EventBucketConfigChanged {
		t.Errorf("setting the transformations tells %+v", set.events)
	}
	m.refused("a document not in its canonical form", entrySchema11,
		configEntry("photos", bucket.ConfigTransformations, append([]byte(" "), document...)), domain.ErrInvalidArgument)
	m.refused("a document of a version not known", entrySchema11,
		configEntry("photos", bucket.ConfigTransformations, []byte(`{"version":2}`)), domain.ErrInvalidArgument)
	cursor, ok := storedCursors(t, m.f)["t:photos"]
	if !ok || cursor.From != (delivery.Seq{Index: setAt}) || cursor.Acked != cursor.From {
		t.Fatalf("the cursor of the transformations = %+v, %v", cursor, ok)
	}
	// A second document keeps the cursor where it is.
	m.ok11(configEntry("photos", bucket.ConfigTransformations, document))
	if again := storedCursors(t, m.f)["t:photos"]; again != cursor {
		t.Errorf("the cursor after a second document = %+v", again)
	}

	appended := func(what string, level byte, e entry) []delivery.Item {
		t.Helper()
		before := len(storedRows(t, m.f))
		if r := m.atLevel(level, e); r.err != nil {
			t.Fatalf("%s: %v", what, r.err)
		}
		return storedRows(t, m.f)[before:]
	}
	transformed := delivery.Consumer{Kind: delivery.ConsumerTransform, Target: "photos"}
	if _, schema := written(putEntry("photos", "x", 1, 1), entrySchema10); schema != entrySchema4 {
		t.Fatalf("a put at level 10 is written as schema %d", schema)
	}
	if rows := appended("a put encoded at schema 4", entrySchema10, putEntry("photos", "incoming/0231231.jpg", 10, 1)); len(rows) != 1 ||
		!rows[0].Transformed() || rows[0].Key != "incoming/0231231.jpg" {
		t.Errorf("a put encoded at schema 4, in a state of schema 11, appends %+v", rows)
	}
	rows := appended("a put at level 11", entrySchema11, putEntry("photos", "incoming/0231241.jpg", 10, 2))
	if len(rows) != 1 || rows[0].Event != delivery.EventPut || !reflect.DeepEqual(rows[0].To, []delivery.Consumer{transformed}) ||
		!rows[0].Transformed() || rows[0].Key != "incoming/0231241.jpg" {
		t.Fatalf("a put of schema 11 appends %+v", rows)
	}
	u, parts, uploads := uploadEntries("photos", "incoming/0231251.jpg", 3, 5)
	for _, e := range uploads {
		if r := m.atLevel(entrySchema11, e); r.err != nil {
			t.Fatal(r.err)
		}
	}
	rows = appended("a completion at level 11", entrySchema11, completeEntry(u, 4, parts...))
	if len(rows) != 1 || rows[0].Event != delivery.EventComplete || !rows[0].Transformed() {
		t.Errorf("a completion of schema 11 appends %+v", rows)
	}
	for what, e := range map[string]entry{
		"a delete marker": deleteEntry("photos", "incoming/0231241.jpg", "", 5),
		"a delete":        deleteEntry("photos", "incoming/0231231.jpg", sized("photos", "incoming/0231231.jpg", 10, 1).VersionID, 6),
		"a change of tags": {Type: cmdSetTags, SetTags: &tagsCmd{
			Bucket: "photos", Key: "incoming/0231251.jpg", VersionRef: serialID(4).String(), Tags: map[string]string{"a": "b"},
		}},
		"a put into a bucket without transformations": putEntry("items", "023123/x.jpg", 1, 7),
	} {
		if rows := appended(what, entrySchema11, e); len(rows) != 0 {
			t.Errorf("%s appends %+v", what, rows)
		}
	}
	// A copy of another deployment's version is no input.
	m.ok11(configEntry("dst", bucket.ConfigTransformations, transformDoc(t, "items")))
	if r := m.atLevel(entrySchema11, replicaModeEntry("dst", siteA)); r.err != nil {
		t.Fatal(r.err)
	}
	if rows := appended("a replica", entrySchema11, replicaPut("dst", "incoming/0231261.jpg", 1, 8, 5)); len(rows) != 0 {
		t.Errorf("a replica appends %+v", rows)
	}

	// The cursor is acknowledged by an entry of schema 11 only, without
	// results.
	last := storedRows(t, m.f)[len(storedRows(t, m.f))-1].Seq
	m.refused("an acknowledgement of schema 10", entrySchema10, ackEntry("t:photos", last), domain.ErrEntityNotFound)
	m.refused("an acknowledgement with results", entrySchema11,
		ackEntry("t:photos", last, delivery.Result{Seq: last, Status: object.ReplicationCompleted}), domain.ErrInvalidArgument)
	m.refused("an acknowledgement of no cursor", entrySchema11, ackEntry("t:items", last), domain.ErrEntityNotFound)
	m.ok11(ackEntry("t:photos", delivery.Seq{Index: last.Index + 100}))
	if acked := storedCursors(t, m.f)["t:photos"]; acked.Acked != last {
		t.Errorf("the cursor after the acknowledgement = %+v, want acked %v", acked, last)
	}
	// Every cursor has passed every row of photos: they are cut.
	m.ok11(ackEntry("t:dst", delivery.Seq{Index: last.Index + 100}))
	if left := storedRows(t, m.f); len(left) != 0 {
		t.Errorf("after every cursor passed them %d rows are left", len(left))
	}

	// Removed, the transformations take their cursor with them, and a put
	// appends nothing.
	m.ok11(configEntry("photos", bucket.ConfigTransformations, nil))
	if _, ok := storedCursors(t, m.f)["t:photos"]; ok {
		t.Error("the cursor outlives the transformations")
	}
	if rows := appended("a put after the removal", entrySchema11, putEntry("photos", "incoming/0231271.jpg", 1, 9)); len(rows) != 0 {
		t.Errorf("a put after the removal appends %+v", rows)
	}
	// So does a bucket that is deleted.
	m.ok11(configEntry("items", bucket.ConfigTransformations, transformDoc(t, "photos")))
	for _, key := range []string{"023123/x.jpg"} {
		m.ok11(deleteEntry("items", key, sized("items", key, 1, 7).VersionID, 10))
	}
	m.ok11(entry{Type: cmdDeleteBucket, DeleteBucket: &deleteBucketCmd{Name: "items"}})
	if _, ok := storedCursors(t, m.f)["t:items"]; ok {
		t.Error("the cursor outlives its bucket")
	}
	err := m.f.view(func(tx *bbolt.Tx) error {
		if schema := readStateSchema(tx); schema != stateSchema11 {
			t.Errorf("the state is of schema %d", schema)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestNothingOfSchema11BelowLevel11: a cluster below level 11 - every entry
// written as the leader of such a cluster writes it - never appends a row of
// transformations, never takes the kind, never puts if absent and never
// makes the eleventh sub-bucket; and the state stays below schema 11.
func TestNothingOfSchema11BelowLevel11(t *testing.T) {
	t.Parallel()
	m := newMachine11(t)
	m.atLevel(entrySchema10, entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "photos", CreatedAt: m.at, CreatedBy: "root"}})
	m.atLevel(entrySchema10, entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "items", CreatedAt: m.at, CreatedBy: "root"}})
	for _, e := range []entry{
		configEntry("photos", bucket.ConfigTransformations, transformDoc(t, "items")),
		ackEntry("t:photos", delivery.Seq{Index: 1}),
		{Type: cmdPutObject, PutObject: func() *versionRecord {
			v := versionToRecord(porttest.SampleVersion("photos", "a.jpg", 1))
			v.IfAbsent = true
			return v
		}()},
	} {
		if _, schema := written(e, entrySchema10); schema != entrySchema11 {
			t.Errorf("%s needs schema %d, and is refused below level 11 only when it needs 11", e.Type, schema)
		}
	}
	for i := range bucket.MaxSubBuckets {
		m.atLevel(entrySchema10, entry{Type: cmdPutSubBucket, PutSubBucket: &subBucketCmd{Bucket: "photos", Create: true, SubBucket: subBucketRecord{Name: fmt.Sprintf("s%02d", i)}}})
	}
	if r := m.atLevel(entrySchema10, entry{Type: cmdPutSubBucket, PutSubBucket: &subBucketCmd{Bucket: "photos", Create: true, SubBucket: subBucketRecord{Name: "eleventh"}}}); !errors.Is(r.err, domain.ErrTooManySubBuckets) {
		t.Errorf("the eleventh at level 10 = %v", r.err)
	}
	// A bucket.create of schema 10 that carries the kind stores it, as the
	// release of schema 10 does; nothing reads it, and the first entry of
	// schema 11 removes it.
	m.as(entrySchema5, entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{
		Name: "smuggled", CreatedAt: m.at, Config: map[string][]byte{bucket.ConfigTransformations: transformDoc(t, "items")},
	}})
	m.atLevel(entrySchema10, putEntry("smuggled", "incoming/0231231.jpg", 1, 1))
	if rows := storedRows(t, m.f); len(rows) != 0 {
		t.Errorf("below level 11 the outbox holds %+v", rows)
	}
	err := m.f.view(func(tx *bbolt.Tx) error {
		if schema := readStateSchema(tx); schema >= stateSchema11 {
			t.Errorf("below level 11 the state is of schema %d", schema)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	m.ok11(putEntry("smuggled", "incoming/0231241.jpg", 1, 2))
	if rows := storedRows(t, m.f); len(rows) != 0 {
		t.Errorf("a document no entry of schema 11 set appends %+v", rows)
	}
	err = m.f.view(func(tx *bbolt.Tx) error {
		b, err := readBucket(tx, "smuggled")
		if err != nil {
			return err
		}
		if _, there := b.Config[bucket.ConfigTransformations]; there {
			t.Error("the first entry of schema 11 left the smuggled document")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestARowDroppedAtTheBoundIsLostToTheTransformationsOnce: the cursor of a
// bucket's transformations counts a row pushed out at the bound once, even
// beside a target of the bucket's name.
func TestARowDroppedAtTheBoundIsLostToTheTransformationsOnce(t *testing.T) {
	t.Parallel()
	m := transformScene(t)
	m.f.outboxRows = 1
	m.ok11(targetEntry("photos", delivery.KindWebhook))
	m.ok11(configEntry("photos", bucket.ConfigNotification, notifyDoc(t, bucket.NotificationRule{ID: "all", Target: "photos"})))
	m.ok11(putEntry("photos", "incoming/0231231.jpg", 1, 1))
	m.ok11(putEntry("photos", "incoming/0231241.jpg", 1, 2))
	cursors := storedCursors(t, m.f)
	if cursors["t:photos"].Lost != 1 || cursors["photos"].Lost != 1 {
		t.Errorf("after one row was dropped the cursors are %+v", cursors)
	}
	if rows := storedRows(t, m.f); len(rows) != 1 || len(rows[0].To) != 2 {
		t.Errorf("the outbox holds %+v", rows)
	}
}

// TestAStateOfSchema11IsOpenedOnlyByABinaryOfSchema11.
func TestAStateOfSchema11IsOpenedOnlyByABinaryOfSchema11(t *testing.T) {
	t.Parallel()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	f, err := openFSMOf(root, entrySchema11)
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{t: t, f: f, at: time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)}
	m.ok11(entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "b", CreatedAt: m.at}})
	m.ok11(putEntry("b", "a.jpg", 1, 1))
	if err := f.close(); err != nil {
		t.Fatal(err)
	}
	if f, err := openFSMOf(root, entrySchema10); !errors.Is(err, domain.ErrUnsupportedFormat) {
		if f != nil {
			_ = f.close()
		}
		t.Fatalf("the release of schema 10 opens a state of schema 11: %v", err)
	}
	if f, err = openFSM(root); err != nil {
		t.Fatalf("this binary does not open its own state: %v", err)
	}
	_ = f.close()
}

func TestStoreSchema11Contract(t *testing.T) {
	t.Parallel()
	porttest.Schema11Contract(t, func(t *testing.T) porttest.Schema11 { return openStore(t, t.TempDir()) })
}

// TestRollingUpgradeToSchema11: while any member is of the release of schema
// 10, the eleventh sub-bucket is refused, and transformations and a put if
// absent are unavailable - definitely, nothing logged; once every member has
// registered schema 11 all three are made, through a node that does not
// lead. Each member is upgraded to the release of schema 11
// (asSchema11Release); the upgrade to 12 is TestRollingUpgradeToSchema12.
func TestRollingUpgradeToSchema11(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema10[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 10", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema10
		})
	}
	s := c.store("s4")
	for _, name := range []string{"photos", "items"} {
		if err := s.CreateBucket(ctx, bucket.Bucket{Name: name, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range bucket.MaxSubBuckets {
		if err := s.CreateSubBucket(ctx, "photos", bucket.SubBucket{Name: fmt.Sprintf("s%02d", i)}, audit.Record{}); err != nil {
			t.Fatal(err)
		}
	}
	ifAbsent := porttest.SampleVersion("items", "023123/a.jpg", 1)
	ifAbsent.IfAbsent = true
	refused := func(step string) {
		t.Helper()
		store := c.store("s4")
		if err := store.CreateSubBucket(ctx, "photos", bucket.SubBucket{Name: "eleventh"}, audit.Record{}); !errors.Is(err, domain.ErrTooManySubBuckets) {
			t.Fatalf("%s: the eleventh sub-bucket = %v", step, err)
		}
		if err := store.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, transformDoc(t, "items")); !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Fatalf("%s: transformations = %v, want a definite %v", step, err, domain.ErrUnavailable)
		}
		if _, err := store.PutVersion(ctx, ifAbsent); !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Fatalf("%s: a put if absent = %v, want a definite %v", step, err, domain.ErrUnavailable)
		}
	}
	refused("every node of schema 10")
	for i, id := range nodes {
		c.stop(id)
		c.mu.Lock()
		c.schema10[id], c.schema11[id] = false, true
		c.mu.Unlock()
		c.start(id, i < 3)
		c.ready(id)
		c.register(id)
		if i < len(nodes)-1 {
			refused(fmt.Sprintf("%d of %d nodes upgraded", i+1, len(nodes)))
		}
	}
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 11", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema11
		})
	}
	s = c.store("s4")
	if err := s.CreateSubBucket(ctx, "photos", bucket.SubBucket{Name: "eleventh"}, audit.Record{}); err != nil {
		t.Errorf("the eleventh sub-bucket at level 11 = %v", err)
	}
	if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, transformDoc(t, "items")); err != nil {
		t.Errorf("transformations at level 11 = %v", err)
	}
	if _, err := s.PutVersion(ctx, ifAbsent); err != nil {
		t.Errorf("a put if absent at level 11 = %v", err)
	}
	again := porttest.SampleVersion("items", "023123/a.jpg", 2)
	again.IfAbsent = true
	if _, err := s.PutVersion(ctx, again); !errors.Is(err, domain.ErrPreconditionFailed) {
		t.Errorf("a second put if absent = %v, want %v", err, domain.ErrPreconditionFailed)
	}
}

// TestEveryNodeBelowLevel11KeepsTheLimitOfTen: the limit of ten, asked of a
// node that neither leads nor votes, in a cluster of the release of schema
// 10.
func TestEveryNodeBelowLevel11KeepsTheLimitOfTen(t *testing.T) {
	t.Parallel()
	porttest.SubBucketLimitContract(t, func(t *testing.T) porttest.Schema3 {
		c := newTestCluster(t)
		nodes := []string{"m1", "m2", "m3", "s4"}
		for _, id := range nodes {
			c.schema10[id] = true
		}
		c.form(nodes[:3], nodes[3:])
		c.register(nodes...)
		eventually(t, "the node to see every member's version", func() bool {
			level, err := c.store("s4").entryVersion()
			return err == nil && level == entrySchema10
		})
		return c.store("s4")
	})
}

// TestAMemberThatHasNotRegisteredDoesNotTakeSchema11Back: once the state is
// of schema 11, a member that has not registered - one just added, before
// its record is set - runs this release or a newer one (the release of
// schema 10 cannot open the state), and the cluster goes on writing schema
// 11: the eleventh sub-bucket is made, and a put into a bucket with
// transformations appends their row. Every member runs the release of
// schema 11; for schema 12 see TestAMemberThatHasNotRegisteredDoesNotTakeSchema12Back.
func TestAMemberThatHasNotRegisteredDoesNotTakeSchema11Back(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema11[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	store := c.store("m1")
	eventually(t, "m1 to see every member on schema 11", func() bool {
		level, err := store.entryVersion()
		return err == nil && level == entrySchema11
	})
	for _, name := range []string{"photos", "items"} {
		if err := store.CreateBucket(ctx, bucket.Bucket{Name: name, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, transformDoc(t, "items")); err != nil {
		t.Fatal(err)
	}
	for i := range bucket.MaxSubBuckets {
		if err := store.CreateSubBucket(ctx, "items", bucket.SubBucket{Name: fmt.Sprintf("s%02d", i)}, audit.Record{}); err != nil {
			t.Fatal(err)
		}
	}
	// s4 is a member whose record is gone: as one just added is.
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
		if level, err := s.entryVersion(); err != nil || level != entrySchema11 {
			t.Fatalf("with an unregistered member %s writes schema %d, %v", id, level, err)
		}
		if err := s.CreateSubBucket(ctx, "items", bucket.SubBucket{Name: "through-" + id}, audit.Record{}); err != nil {
			t.Errorf("a sub-bucket beyond ten through %s with an unregistered member = %v", id, err)
		}
		key := "incoming/02312" + map[string]string{"m1": "31", "s4": "41"}[id] + ".jpg"
		if _, err := s.PutVersion(ctx, porttest.SampleVersion("photos", key, map[string]byte{"m1": 1, "s4": 2}[id])); err != nil {
			t.Fatal(err)
		}
		items, _, err := s.ReadOutbox(ctx, "t:photos", delivery.Seq{}, delivery.MaxOutboxRead)
		if err != nil || !slices.ContainsFunc(items, func(i delivery.Item) bool { return i.Key == key && i.Transformed() }) {
			t.Errorf("a put through %s with an unregistered member is not given to the transformations: %+v, %v", id, items, err)
		}
	}
}

// TestAnEntryOfAnOlderSchemaFollowsTheStateOfSchema11: a put and a
// subbucket.put that a proposer wrote in an older schema, because it saw the
// cluster a moment behind, do what the state of schema 11 says once they are
// applied to it: the put is given to the transformations, and the sub-bucket
// is not counted. (That the leader also writes them at 11 changes nothing
// they do.)
func TestAnEntryOfAnOlderSchemaFollowsTheStateOfSchema11(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openStore(t, t.TempDir())
	for _, name := range []string{"photos", "items"} {
		if err := s.CreateBucket(ctx, bucket.Bucket{Name: name, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, transformDoc(t, "items")); err != nil {
		t.Fatal(err)
	}
	for i := range bucket.MaxSubBuckets {
		if err := s.CreateSubBucket(ctx, "items", bucket.SubBucket{Name: fmt.Sprintf("s%02d", i)}, audit.Record{}); err != nil {
			t.Fatal(err)
		}
	}
	behind := func(e entry, schema byte) applyResult {
		t.Helper()
		data, err := encodeEntry(e, schema)
		if err != nil {
			t.Fatal(err)
		}
		r, err := s.apply(ctx, data)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	put := entry{Type: cmdPutObject, PutObject: versionToRecord(porttest.SampleVersion("photos", "incoming/0231231.jpg", 1))}
	if r := behind(put, entrySchema4); r.err != nil {
		t.Fatal(r.err)
	}
	items, _, err := s.ReadOutbox(ctx, "t:photos", delivery.Seq{}, 10)
	if err != nil || len(items) != 1 || items[0].Key != "incoming/0231231.jpg" {
		t.Errorf("a put written as schema 4 by a proposer behind = %+v, %v; want it given to the transformations", items, err)
	}
	sub := entry{Type: cmdPutSubBucket, PutSubBucket: &subBucketCmd{Bucket: "items", Create: true, SubBucket: subBucketRecord{Name: "eleventh"}}}
	if r := behind(sub, entrySchema8); r.err != nil {
		t.Errorf("the eleventh sub-bucket written as schema 8 by a proposer behind = %v", r.err)
	}
}

// schema11Frozen is the SHA-256 of testdata/schema11.golden.txt as it stood
// when schema 11 was announced (PLAN AJ.5).
const schema11Frozen = "e2f63fee49647644e613572b240f537a1493d195a398785d47788c51f7e96792"

// TestTheGoldenFileOfSchema11IsFrozen: the file that pins the entries, the
// row and the cursor of schema 11 is the bytes it was when schema 11 was
// announced. TestTheEntriesOfSchema11ArePinned holds the code to the file;
// this holds the file to itself, so that a change of the codec cannot pass
// by being written into it. A change is a change of what two releases
// write: it needs a schema 12, with its ADR, its migration and its upgrade
// test - not a new sum here.
func TestTheGoldenFileOfSchema11IsFrozen(t *testing.T) {
	t.Parallel()
	content, err := fs.ReadFile(os.DirFS("testdata"), schema11File)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(content); hex.EncodeToString(sum[:]) != schema11Frozen {
		t.Errorf("testdata/%s was changed (SHA-256 %x): the bytes of schema 11 are frozen since it was announced, and a change of them needs a schema 12", schema11File, sum)
	}
}
