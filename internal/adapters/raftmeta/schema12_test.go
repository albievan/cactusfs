package raftmeta

import (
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

	"github.com/hashicorp/raft"
	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// Entry schema 12 (PLAN AC.4, AK.3, ADR-0039, ADR-0045): sub-buckets that
// nest, the deployment's settings of sub-buckets, and transformations that
// copy into a sub-bucket of their target.

const schema12File = "schema12.golden.txt"

// transformDocInto is the canonical document of the sample transformations,
// copying into the sub-bucket path of target: a document of version 2.
func transformDocInto(t testing.TB, target, path string) []byte {
	t.Helper()
	into := porttest.SampleTransformations(target)
	into.Version, into.Rules[0].TargetSubBucket = bucket.TransformationsVersion2, path
	document, err := into.Document()
	if err != nil {
		t.Fatal(err)
	}
	return document
}

// schema12Names are the entries the golden file pins, in its order.
var schema12Names = []string{
	"subbucket.put of a path", "subbucket.settings.put", "bucket.config.put of transformations of version 2",
}

// schema12Entries are the entries the golden file pins, by name.
func schema12Entries(t testing.TB) map[string]entry {
	t.Helper()
	at := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	return map[string]entry{
		"subbucket.put of a path": {Type: cmdPutSubBucket, PutSubBucket: &subBucketCmd{
			Bucket: "items", Create: true, SubBucket: subBucketRecord{Name: "catalogue/2026", CreatedAt: at},
		}},
		"subbucket.settings.put": {Type: cmdPutSubBucketSettings, PutSubBucketSettings: &subBucketSettingsCmd{
			Settings: subBucketSettingsRecord{MaxDepth: 4},
		}},
		"bucket.config.put of transformations of version 2": configEntry("photos", bucket.ConfigTransformations, transformDocInto(t, "items", "catalogue/2026")),
	}
}

// subPut is a creation of the sub-bucket path of bucket b.
func subPut(path string) entry {
	return entry{Type: cmdPutSubBucket, PutSubBucket: &subBucketCmd{Bucket: "b", Create: true, SubBucket: subBucketRecord{Name: path}}}
}

// subDelete is the deletion of the sub-bucket path of bucket b.
func subDelete(path string) entry {
	return entry{Type: cmdDeleteSubBucket, DeleteSubBucket: &subBucketRefCmd{Bucket: "b", Name: path}}
}

// settingsPut keeps the settings of sub-buckets.
func settingsPut(depth int) entry {
	return entry{Type: cmdPutSubBucketSettings, PutSubBucketSettings: &subBucketSettingsCmd{Settings: subBucketSettingsRecord{MaxDepth: depth}}}
}

// stateSchemaOf returns the schema of a state machine's state.
func stateSchemaOf(t *testing.T, f *fsm) uint64 {
	t.Helper()
	var schema uint64
	if err := f.view(func(tx *bbolt.Tx) error {
		schema = readStateSchema(tx)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return schema
}

// schema12Lines is what the golden file holds: each entry as it is written,
// then the settings of sub-buckets as they are stored.
func schema12Lines(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	entries := schema12Entries(t)
	for _, name := range schema12Names {
		data, err := encodeEntry(entries[name], entrySchema12)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "entry\t%s\t%s\n", name, data[1:])
	}
	m := newMachine11(t)
	if r := m.as(entrySchema12, entries["subbucket.settings.put"]); r.err != nil {
		t.Fatal(r.err)
	}
	if err := m.f.view(func(tx *bbolt.Tx) error {
		fmt.Fprintf(&b, "record\tsub-bucket settings\t%s\n", tx.Bucket(subBucketSettingsBucket()).Get(subBucketSettingsKey()))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// TestTheEntriesOfSchema12ArePinned: the bytes of every entry schema 12
// added, and of the stored settings, are those of the golden file; each
// entry needs schema 12 and is written as 12 at level 12, and as 12 at
// level 11 - where it is refused; the release of schema 11 cannot read one;
// and what schema 11 said is written as before.
func TestTheEntriesOfSchema12ArePinned(t *testing.T) {
	t.Parallel()
	raw, err := fs.ReadFile(os.DirFS("testdata"), schema12File)
	if err != nil {
		t.Fatal(err)
	}
	if got := schema12Lines(t); got != string(raw) {
		t.Errorf("the entries of schema 12 are written as\n%s\nthe golden file says\n%s", got, raw)
	}
	for name, e := range schema12Entries(t) {
		if got := versionOf(e); got != entrySchema12 {
			t.Errorf("versionOf(%s) = %d, want %d", name, got, entrySchema12)
		}
		for _, level := range []byte{entrySchema11, entrySchema12} {
			if _, schema := written(e, level); schema != entrySchema12 {
				t.Errorf("%s is written as schema %d at level %d", name, schema, level)
			}
		}
		data, err := encodeEntry(e, entrySchema12)
		if err != nil {
			t.Fatal(err)
		}
		back, err := decodeEntry(data, entrySchema12)
		if err != nil || !reflect.DeepEqual(back, e) {
			t.Errorf("%s decodes as %+v, %v", name, back, err)
		}
		if _, err := decodeEntry(data, entrySchema11); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("the release of schema 11 reads %s: %v", name, err)
		}
	}
	// The command of the settings claims no older schema.
	claimed, err := encodeEntry(schema12Entries(t)["subbucket.settings.put"], entrySchema11)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeEntry(claimed, entrySchema12); !errors.Is(err, domain.ErrUnsupportedFormat) {
		t.Errorf("this binary reads the settings in an entry that claims schema 11: %v", err)
	}
	// What an older schema says needs it still.
	for name, test := range map[string]struct {
		e    entry
		want byte
	}{
		"a first-level creation":               {subPut("a"), entrySchema8},
		"transformations of version 1":         {configEntry("photos", bucket.ConfigTransformations, transformDoc(t, "items")), entrySchema11},
		"transformations removed":              {configEntry("photos", bucket.ConfigTransformations, nil), entrySchema11},
		"transformations that are not read":    {configEntry("photos", bucket.ConfigTransformations, []byte(`{"version":2}`)), entrySchema11},
		"a first-level sub-bucket's deletion":  {subDelete("a"), entrySchema3},
		"a nested sub-bucket's deletion":       {subDelete("a/b"), entrySchema3},
		"the policy of a nested one, replaced": {entry{Type: cmdPutSubBucket, PutSubBucket: &subBucketCmd{Bucket: "b", SubBucket: subBucketRecord{Name: "a/b"}}}, entrySchema12},
	} {
		if got := versionOf(test.e); got != test.want {
			t.Errorf("versionOf(%s) = %d, want %d", name, got, test.want)
		}
	}
	// A put, a completion and a sub-bucket of the first level are written
	// in the cluster's schema from 11 on, as at 11: the first of them makes
	// the state schema 12 (writtenAt).
	plain := entry{Type: cmdPutObject, PutObject: versionToRecord(porttest.SampleVersion("photos", "a.jpg", 1))}
	for level, want := range map[byte]byte{entrySchema10: entrySchema4, entrySchema11: entrySchema11, entrySchema12: entrySchema12} {
		for _, e := range []entry{plain, subPut("a")} {
			if e.Type == cmdPutSubBucket && level == entrySchema10 {
				want = entrySchema8
			}
			if _, schema := written(e, level); schema != want {
				t.Errorf("%s is written as schema %d at level %d, want %d", e.Type, schema, level, want)
			}
		}
	}
}

// TestTheGoldenFilesOfSchema8To11AreUnchanged: the entries of schemas 8, 10
// and 11 are written as they were.
func TestTheGoldenFilesOfSchema8To11AreUnchanged(t *testing.T) {
	t.Parallel()
	for file, lines := range map[string]func(*testing.T) string{schema8File: schema8Lines, schema10File: schema10Lines, schema11File: schema11Lines} {
		raw, err := fs.ReadFile(os.DirFS("testdata"), file)
		if err != nil {
			t.Fatal(err)
		}
		if got := lines(t); got != string(raw) {
			t.Errorf("testdata/%s is written as\n%s", file, got)
		}
	}
}

// schema12Frozen is the SHA-256 of testdata/schema12.golden.txt as it stood
// when schema 12 was announced (PLAN AC.4, AK.3).
const schema12Frozen = "3499c8cec43599707b621187c3b9ff45fa79f5bd8f88dfa987339f13e387dc0a"

// TestTheGoldenFileOfSchema12IsFrozen: the file that pins the entries and
// the stored settings of schema 12 is the bytes it was when schema 12 was
// announced. TestTheEntriesOfSchema12ArePinned holds the code to the file;
// this holds the file to itself. A change is a change of what two releases
// write: it needs a schema 13, with its ADR, its migration and its upgrade
// test - not a new sum here.
func TestTheGoldenFileOfSchema12IsFrozen(t *testing.T) {
	t.Parallel()
	content, err := fs.ReadFile(os.DirFS("testdata"), schema12File)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(content); hex.EncodeToString(sum[:]) != schema12Frozen {
		t.Errorf("testdata/%s was changed (SHA-256 %x): the bytes of schema 12 are frozen since it was announced, and a change of them needs a schema 13", schema12File, sum)
	}
}

// TestNestedSubBucketsAreDecidedWhereTheyAreApplied: in an entry below
// schema 12 a path is refused as the release of schema 11 refuses it, and
// the state stays below 12; in an entry of 12 a creation needs its parent
// and is judged by the settings in the state at that point of the log -
// the depth before the parent; a sub-bucket with one inside it is not
// deleted, by an entry of any schema.
func TestNestedSubBucketsAreDecidedWhereTheyAreApplied(t *testing.T) {
	t.Parallel()
	m := newMachine11(t)
	m.ok11(entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "b", CreatedAt: m.at}})
	m.ok11(subPut("a"))
	for _, schema := range []byte{entrySchema8, entrySchema11} {
		if r := m.as(schema, subPut("a/b")); !errors.Is(r.err, domain.ErrInvalidArgument) {
			t.Errorf("a path in an entry of schema %d = %v, want %v", schema, r.err, domain.ErrInvalidArgument)
		}
	}
	// The settings claim no older schema: a binary that reads one stops, as
	// the release of schema 11 stops at the command.
	if r := m.raw(entrySchema11, settingsPut(2)); !r.fatal || !errors.Is(r.err, domain.ErrUnsupportedFormat) {
		t.Errorf("the settings in an entry of schema 11 = %+v, want the state machine to stop", r)
	}
	m = newMachine11(t)
	m.ok11(entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "b", CreatedAt: m.at}})
	m.ok11(subPut("a"))
	if schema := stateSchemaOf(t, m.f); schema >= stateSchema12 {
		t.Fatalf("after entries of schema 11 the state is of schema %d", schema)
	}
	steps := []struct {
		name string
		e    entry
		want error
	}{
		{"inside a", subPut("a/b"), nil},
		{"a parent that is not there", subPut("x/y"), domain.ErrNoSuchParentSubBucket},
		{"the settings lowered", settingsPut(2), nil},
		{"deeper than the settings", subPut("a/b/c"), domain.ErrSubBucketTooDeep},
		{"too deep before its missing parent", subPut("x/y/z"), domain.ErrSubBucketTooDeep},
		{"settings that cannot be", settingsPut(0), domain.ErrInvalidArgument},
		{"settings deeper than there can be", settingsPut(bucket.MaxSubBucketDepth + 1), domain.ErrInvalidArgument},
		{"the settings raised", settingsPut(3), nil},
		{"now deep enough", subPut("a/b/c"), nil},
		{"again", subPut("a/b/c"), domain.ErrSubBucketExists},
		{"a segment no sub-bucket can have", subPut("a/B"), domain.ErrInvalidArgument},
		{"an empty segment", subPut("a//b"), domain.ErrInvalidArgument},
		{"a/b holds a/b/c", subDelete("a/b"), domain.ErrSubBucketNotEmpty},
		{"a holds a/b", subDelete("a"), domain.ErrSubBucketNotEmpty},
		{"the leaf", subDelete("a/b/c"), nil},
		{"then its parent", subDelete("a/b"), nil},
	}
	for _, step := range steps {
		r := m.as(entrySchema12, step.e)
		if step.want == nil && r.err != nil || step.want != nil && !errors.Is(r.err, step.want) {
			t.Errorf("%s: %v, want %v", step.name, r.err, step.want)
		}
	}
	if schema := stateSchemaOf(t, m.f); schema != stateSchema12 {
		t.Errorf("after entries of schema 12 the state is of schema %d", schema)
	}
	// Lowering the depth removes nothing, and a sub-bucket deeper than it
	// keeps its place when its policy is replaced.
	m.as(entrySchema12, subPut("a/b"))
	m.as(entrySchema12, subPut("a/b/c"))
	m.as(entrySchema12, settingsPut(1))
	replace := entry{Type: cmdPutSubBucket, PutSubBucket: &subBucketCmd{Bucket: "b", SubBucket: subBucketRecord{Name: "a/b/c", Policy: []byte("{}")}}}
	if r := m.as(entrySchema12, replace); r.err != nil {
		t.Errorf("replacing the policy of a sub-bucket deeper than the settings = %v", r.err)
	}
	// A delete of an older schema is refused alike: the child is there.
	if r := m.as(entrySchema3, subDelete("a/b")); !errors.Is(r.err, domain.ErrSubBucketNotEmpty) {
		t.Errorf("a delete of schema 3 of a parent = %v, want %v", r.err, domain.ErrSubBucketNotEmpty)
	}
	// A key under a nested sub-bucket keeps it.
	m.as(entrySchema12, putEntry("b", "a/b/c/k.txt", 1, 1))
	if r := m.as(entrySchema12, subDelete("a/b/c")); !errors.Is(r.err, domain.ErrSubBucketNotEmpty) {
		t.Errorf("deleting a/b/c that holds a key = %v, want %v", r.err, domain.ErrSubBucketNotEmpty)
	}
}

// TestADocumentOfVersion2NeedsSchema12: a transformations document of
// version 2 is refused in an entry below schema 12, and the state stays
// below 12; it is kept by an entry of 12; and refused again by an entry of
// 11, though the state is of 12.
func TestADocumentOfVersion2NeedsSchema12(t *testing.T) {
	t.Parallel()
	m := newMachine11(t)
	for _, name := range []string{"photos", "items"} {
		m.ok11(entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: name, CreatedAt: m.at}})
	}
	v1, v2 := transformDoc(t, "items"), transformDocInto(t, "items", "catalogue")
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
	if r := m.as(entrySchema11, configEntry("photos", bucket.ConfigTransformations, v2)); !errors.Is(r.err, domain.ErrInvalidArgument) {
		t.Errorf("a document of version 2 in an entry of schema 11 = %v, want %v", r.err, domain.ErrInvalidArgument)
	}
	if got := stored(); got != string(v1) || stateSchemaOf(t, m.f) >= stateSchema12 {
		t.Errorf("after the refusal: %s, state of schema %d", got, stateSchemaOf(t, m.f))
	}
	if r := m.as(entrySchema12, configEntry("photos", bucket.ConfigTransformations, v2)); r.err != nil {
		t.Fatalf("a document of version 2 in an entry of schema 12 = %v", r.err)
	}
	if got := stored(); got != string(v2) {
		t.Errorf("after an entry of schema 12: %s", got)
	}
	if r := m.as(entrySchema11, configEntry("photos", bucket.ConfigTransformations, v1)); r.err != nil {
		t.Errorf("a document of version 1 in an entry of schema 11 = %v", r.err)
	}
	if r := m.as(entrySchema11, configEntry("photos", bucket.ConfigTransformations, v2)); !errors.Is(r.err, domain.ErrInvalidArgument) {
		t.Errorf("a document of version 2 in an entry of schema 11, in a state of 12 = %v, want %v", r.err, domain.ErrInvalidArgument)
	}
}

// TestAPageIsOneLevelOfAnyTree: every page of every level of a tree whose
// names sort around the slash ('-' before it, '0' after) is the one a plain
// filter of all paths gives.
func TestAPageIsOneLevelOfAnyTree(t *testing.T) {
	t.Parallel()
	m := newMachine11(t)
	m.ok11(entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "b", CreatedAt: m.at}})
	segments := []string{"a", "a-x", "a0", "b"}
	paths := []string{""}
	var all []string
	for range 3 {
		var deeper []string
		for _, parent := range paths {
			for _, segment := range segments {
				path := segment
				if parent != "" {
					path = parent + "/" + segment
				}
				if r := m.as(entrySchema12, subPut(path)); r.err != nil {
					t.Fatalf("%s: %v", path, r.err)
				}
				deeper = append(deeper, path)
			}
		}
		all = append(all, deeper...)
		paths = deeper
	}
	slices.Sort(all)
	for _, parent := range append([]string{""}, all...) {
		for _, prefix := range []string{"", "a", "a-", "z"} {
			var want []string
			for _, path := range all {
				if bucket.Parent(path) == parent && strings.HasPrefix(path[len(parent)+min(len(parent), 1):], prefix) {
					want = append(want, path)
				}
			}
			for limit := 1; limit <= 3; limit++ {
				var got []string
				after := ""
				err := m.f.view(func(tx *bbolt.Tx) error {
					for {
						page, next, err := readSubBucketPage(tx, "b", parent, after, prefix, limit)
						if err != nil {
							return err
						}
						for _, sub := range page {
							got = append(got, sub.Name)
						}
						if next == "" {
							return nil
						}
						if len(page) != limit {
							return fmt.Errorf("a page of %d before the last, limit %d", len(page), limit)
						}
						after = next
					}
				})
				if err != nil || !slices.Equal(got, want) {
					t.Errorf("inside %q by %q, %d a page: %q, %v; want %q", parent, prefix, limit, got, err, want)
				}
			}
		}
	}
}

// TestAStateOfSchema12IsOpenedOnlyByABinaryOfSchema12.
func TestAStateOfSchema12IsOpenedOnlyByABinaryOfSchema12(t *testing.T) {
	t.Parallel()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	f, err := openFSMOf(root, entrySchema12)
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{t: t, f: f, at: time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)}
	m.as(entrySchema12, settingsPut(5))
	if err := f.close(); err != nil {
		t.Fatal(err)
	}
	if f, err := openFSMOf(root, entrySchema11); !errors.Is(err, domain.ErrUnsupportedFormat) {
		if f != nil {
			_ = f.close()
		}
		t.Fatalf("the release of schema 11 opens a state of schema 12: %v", err)
	}
	if f, err = openFSM(root); err != nil {
		t.Fatalf("this binary does not open its own state: %v", err)
	}
	_ = f.close()
}

func TestStoreSchema12Contract(t *testing.T) {
	t.Parallel()
	porttest.Schema12Contract(t, func(t *testing.T) porttest.Schema12 { return openStore(t, t.TempDir()) })
}

// TestEveryNodeOfAClusterHonoursTheContractOfSchema12: what schema 12
// added, asked of a node that neither leads nor votes, in a cluster whose
// members have all said that they apply it - and nothing newer: they run the
// release of schema 12.
func TestEveryNodeOfAClusterHonoursTheContractOfSchema12(t *testing.T) {
	t.Parallel()
	porttest.Schema12Contract(t, func(t *testing.T) porttest.Schema12 {
		c := newTestCluster(t)
		for _, id := range []string{"m1", "m2", "m3", "s4"} {
			c.schema12[id] = true
		}
		c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
		c.register("m1", "m2", "m3", "s4")
		eventually(t, "the node to see every member's version", func() bool {
			level, err := c.store("s4").entryVersion()
			return err == nil && level == entrySchema12
		})
		return c.store("s4")
	})
}

// TestEveryNodeBelowLevel12RefusesWhatOnlySchema12Says: through a node of
// this release, in a cluster one member of which runs the release of schema
// 11.
func TestEveryNodeBelowLevel12RefusesWhatOnlySchema12Says(t *testing.T) {
	t.Parallel()
	porttest.SubBucketsBelowLevel12Contract(t, func(t *testing.T) porttest.Schema12 {
		c := newTestCluster(t)
		c.schema11["s4"] = true
		c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
		c.register("m1", "m2", "m3", "s4")
		eventually(t, "the node to see every member's version", func() bool {
			level, err := c.store("m2").entryVersion()
			return err == nil && level == entrySchema11
		})
		return c.store("m2")
	})
}

// nothingOfSchema12 fails the test when a node's log holds an entry of
// schema 12 or its state is of schema 12.
func nothingOfSchema12(t *testing.T, step, id string, s *Store) {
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
			if log.Type == raft.LogCommand && len(log.Data) > 0 && log.Data[0] >= entrySchema12 {
				return fmt.Errorf("entry %d is of schema %d", i, log.Data[0])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("%s: the log of %s: %v", step, id, err)
	}
	if schema := stateSchemaOf(t, s.fsm); schema >= stateSchema12 {
		t.Fatalf("%s: the state of %s is of schema %d", step, id, schema)
	}
}

// TestRollingUpgradeToSchema12: while any member is of the release of schema
// 11, a nested sub-bucket, the settings of sub-buckets and a rule into a
// sub-bucket are unavailable - definitely, and nothing of schema 12 is in the
// log of any node; once every member has registered schema 12 all three are
// made, through a node that does not lead, and the state of every node is of
// schema 12. Each member is upgraded to the release of schema 12
// (asSchema12Release); the upgrade to 13 is TestRollingUpgradeToSchema13.
func TestRollingUpgradeToSchema12(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema11[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 11", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema11
		})
	}
	s := c.store("s4")
	for _, name := range []string{"photos", "items"} {
		if err := s.CreateBucket(ctx, bucket.Bucket{Name: name, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CreateSubBucket(ctx, "items", bucket.SubBucket{Name: "catalogue"}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, transformDoc(t, "items")); err != nil {
		t.Fatal(err)
	}
	v2 := transformDocInto(t, "items", "catalogue")
	refused := func(step, through string) {
		t.Helper()
		store := c.store(through)
		if err := store.CreateSubBucket(ctx, "items", bucket.SubBucket{Name: "catalogue/2026"}, audit.Record{}); !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Fatalf("%s: a nested sub-bucket through %s = %v, want a definite %v", step, through, err, domain.ErrUnavailable)
		}
		if err := store.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: 4}, audit.Record{}); !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Fatalf("%s: the settings through %s = %v, want a definite %v", step, through, err, domain.ErrUnavailable)
		}
		if err := store.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, v2); !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Fatalf("%s: a rule into a sub-bucket through %s = %v, want a definite %v", step, through, err, domain.ErrUnavailable)
		}
		for _, id := range nodes {
			nothingOfSchema12(t, step, id, c.store(id))
		}
	}
	refused("every node of schema 11", "s4")
	for i, id := range nodes {
		c.stop(id)
		c.mu.Lock()
		c.schema11[id], c.schema12[id] = false, true
		c.mu.Unlock()
		c.start(id, i < 3)
		c.ready(id)
		c.register(id)
		if i < len(nodes)-1 {
			// Through a node already upgraded: it is the one that could
			// write schema 12.
			refused(fmt.Sprintf("%d of %d nodes upgraded", i+1, len(nodes)), id)
		}
	}
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 12", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema12
		})
	}
	s = c.store("s4")
	if err := s.CreateSubBucket(ctx, "items", bucket.SubBucket{Name: "catalogue/2026"}, audit.Record{}); err != nil {
		t.Errorf("a nested sub-bucket at level 12 = %v", err)
	}
	if err := s.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: 2}, audit.Record{}); err != nil {
		t.Errorf("the settings at level 12 = %v", err)
	}
	if err := s.CreateSubBucket(ctx, "items", bucket.SubBucket{Name: "catalogue/2026/q1"}, audit.Record{}); !errors.Is(err, domain.ErrSubBucketTooDeep) {
		t.Errorf("deeper than the settings at level 12 = %v, want %v", err, domain.ErrSubBucketTooDeep)
	}
	if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, v2); err != nil {
		t.Errorf("a rule into a sub-bucket at level 12 = %v", err)
	}
	for _, id := range nodes {
		store := c.store(id)
		eventually(t, "the state of "+id+" to be of schema 12", func() bool {
			return stateSchemaOf(t, store.fsm) == stateSchema12
		})
		if level, err := store.MetadataLevel(); err != nil || level != ports.Level12 {
			t.Errorf("node %s says level %d, %v", id, level, err)
		}
	}
}

// TestAMemberThatHasNotRegisteredDoesNotTakeSchema12Back: once the state is
// of schema 12, a member that has not registered runs this release or a
// newer one (the release of schema 11 cannot open the state), and the
// cluster goes on writing schema 12. Every member runs the release of schema
// 12; for schema 13 see TestAMemberThatHasNotRegisteredDoesNotTakeSchema13Back.
func TestAMemberThatHasNotRegisteredDoesNotTakeSchema12Back(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema12[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	store := c.store("m1")
	eventually(t, "m1 to see every member on schema 12", func() bool {
		level, err := store.entryVersion()
		return err == nil && level == entrySchema12
	})
	if err := store.CreateBucket(ctx, bucket.Bucket{Name: "items", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSubBucket(ctx, "items", bucket.SubBucket{Name: "a"}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := store.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: 5}, audit.Record{}); err != nil {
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
		if level, err := s.entryVersion(); err != nil || level != entrySchema12 {
			t.Fatalf("with an unregistered member %s writes schema %d, %v", id, level, err)
		}
		if err := s.CreateSubBucket(ctx, "items", bucket.SubBucket{Name: "a/through-" + id}, audit.Record{}); err != nil {
			t.Errorf("a nested sub-bucket through %s with an unregistered member = %v", id, err)
		}
		if got, err := s.GetSubBucketSettings(ctx); err != nil || got.MaxDepth != 5 {
			t.Errorf("the settings through %s with an unregistered member = %+v, %v", id, got, err)
		}
	}
}
