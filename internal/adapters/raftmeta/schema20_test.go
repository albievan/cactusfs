package raftmeta

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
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
	"github.com/albievan/cactusfs/internal/domain/throttle"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// Entry schema 20 (PLAN BR.6; ADR-0059): the deployment's request throttling
// settings.

const schema20File = "schema20.golden.txt"

// schema20At is when the scene of the golden file begins.
var schema20At = time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

// throttleEntry is a throttle.settings.put of a document based on base,
// with the record of its change when actor is not empty.
func throttleEntry(base uint64, s throttle.Settings, actor string) entry {
	doc := throttleSettingsToRecord(s)
	doc.Revision = 0
	cmd := &throttleSettingsCmd{Base: base, Settings: doc}
	if actor != "" {
		cmd.Audit = auditToRecord(audit.Record{
			Time: schema20At, Actor: actor, Action: "admin:PutThrottleSettings", Resource: "throttling", Outcome: audit.Succeeded,
			Details: map[string]string{"entries": fmt.Sprint(len(s.Entries))},
		})
	}
	return entry{Type: cmdPutThrottleSettings, PutThrottleSettings: cmd}
}

// schema20Scene is a state of schema 19 with the bucket "photos".
func schema20Scene(t *testing.T) *machine {
	t.Helper()
	m := newMachine11(t)
	m.at = schema20At
	if r := m.atLevel(entrySchema19, entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "photos", CreatedAt: m.at, CreatedBy: "root"}}); r.err != nil {
		t.Fatal(r.err)
	}
	return m
}

// schema20Step is an entry of the golden file.
type schema20Step struct {
	name string
	e    entry
}

// schema20Steps are the entries of the golden file in their order: a
// document with a limit of every scope and the queues on, audited, then a
// second one based on it - the queues off, one entry, no record.
func schema20Steps() []schema20Step {
	second := porttest.SampleThrottleSettings(1)
	second.Queue.Enabled = false
	second.Mode = throttle.ModePerNode
	second.Entries = second.Entries[:1]
	return []schema20Step{
		{"throttle.settings.put of a first document, audited", throttleEntry(0, porttest.SampleThrottleSettings(0), "root")},
		{"throttle.settings.put based on revision 1, not audited", throttleEntry(1, second, "")},
	}
}

// schema20Lines is what the golden file holds: each entry as it is written,
// what each answered, then the document and the audit records as they are
// stored.
func schema20Lines(t *testing.T) string {
	t.Helper()
	var entries, answers strings.Builder
	m := schema20Scene(t)
	for _, step := range schema20Steps() {
		m.at = m.at.Add(time.Second)
		step.e.At = m.at
		data, err := encodeEntry(step.e, entrySchema20)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&entries, "entry\t%s\t%s\n", step.name, data[1:])
		m.index++
		r := result(t, m.f.Apply(&raft.Log{Index: m.index, Type: raft.LogCommand, Data: data}))
		if r.fatal || r.err != nil {
			t.Fatalf("%s: %v", step.name, r.err)
		}
		answer, err := encodeResult(r)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&answers, "answer\t%s\t%s\n", step.name, answer)
	}
	var b strings.Builder
	b.WriteString(entries.String())
	b.WriteString(answers.String())
	if err := m.f.view(func(tx *bbolt.Tx) error {
		fmt.Fprintf(&b, "record\tthrottle settings\t%s\n", tx.Bucket(throttleBucket()).Get(throttleSettingsKey()))
		return tx.Bucket(auditBucket()).ForEach(func(key, raw []byte) error {
			fmt.Fprintf(&b, "record\taudit %d\t%s\n", binary.BigEndian.Uint64(key), raw)
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// TestTheEntriesOfSchema20ArePinned: the bytes of the entry schema 20 added,
// of what it answered and of the stored document and audit record are those
// of the golden file; the entry needs schema 20 and is written as 20 at
// every level; the release of schema 19 cannot read it, and one that claims
// an older schema stops this binary. A put, a completed upload and a
// sub-bucket are written in the schema of the cluster's level.
func TestTheEntriesOfSchema20ArePinned(t *testing.T) {
	t.Parallel()
	raw, err := fs.ReadFile(os.DirFS("testdata"), schema20File)
	if err != nil {
		t.Fatal(err)
	}
	if got := schema20Lines(t); got != string(raw) {
		t.Errorf("the entries of schema 20 are written as\n%s\nthe golden file says\n%s", got, raw)
	}
	for _, step := range schema20Steps() {
		e := step.e
		if got := versionOf(e); got != entrySchema20 {
			t.Errorf("versionOf(%s) = %d, want %d", step.name, got, entrySchema20)
		}
		for _, level := range []byte{entrySchema18, entrySchema19, entrySchema20} {
			if _, schema := written(e, level); schema != entrySchema20 {
				t.Errorf("%s is written as schema %d at level %d", step.name, schema, level)
			}
		}
		data, err := encodeEntry(e, entrySchema20)
		if err != nil {
			t.Fatal(err)
		}
		back, err := decodeEntry(data, entrySchema20)
		if err != nil || !reflect.DeepEqual(back, e) {
			t.Errorf("%s decodes as %+v, %v", step.name, back, err)
		}
		if _, err := decodeEntry(data, entrySchema19); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("the release of schema 19 reads %s: %v", step.name, err)
		}
		for _, claimed := range []byte{entrySchema5, entrySchema13, entrySchema19} {
			old, err := encodeEntry(e, claimed)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := decodeEntry(old, entrySchema20); !errors.Is(err, domain.ErrUnsupportedFormat) {
				t.Errorf("this binary reads %s in an entry that claims schema %d: %v", step.name, claimed, err)
			}
		}
	}
	// A command without its payload stops this binary.
	for name, e := range map[string]entry{
		"a command of no payload":         {Type: cmdPutThrottleSettings},
		"a put with a throttling payload": {Type: cmdPutObject, PutThrottleSettings: &throttleSettingsCmd{}},
	} {
		data, err := encodeEntry(e, entrySchema20)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := decodeEntry(data, entrySchema20); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("this binary reads %s: %v", name, err)
		}
	}
	// A put, a completed upload and a sub-bucket are written in the
	// cluster's schema: the first of them at level 20 makes the state
	// schema 20, whether or not throttling is ever set (ADR-0059, the
	// upgrade is one-way).
	for what, e := range map[string]entry{
		"a put":               {Type: cmdPutObject, PutObject: versionToRecord(porttest.SampleVersion("photos", "a.jpg", 1))},
		"an upload completed": {Type: cmdCompleteUpload, CompleteUpload: &completeUploadCmd{Bucket: "photos", Key: "b.jpg"}},
		"a sub-bucket":        {Type: cmdPutSubBucket, PutSubBucket: &subBucketCmd{Bucket: "photos"}},
	} {
		for level, want := range map[byte]byte{entrySchema18: entrySchema18, entrySchema19: entrySchema19, entrySchema20: entrySchema20} {
			if _, schema := written(e, level); schema != want {
				t.Errorf("%s is written as schema %d at level %d, want %d", what, schema, level, want)
			}
		}
	}
}

// TestTheApplyOfThrottleSettingsDecidesTheRevision: a put based on a
// revision that is not the one stored, and a document the domain refuses,
// are refusals where they are applied - on every replica alike - and change
// nothing, not even the trail.
func TestTheApplyOfThrottleSettingsDecidesTheRevision(t *testing.T) {
	t.Parallel()
	m := schema20Scene(t)
	if r := m.as(entrySchema20, throttleEntry(0, porttest.SampleThrottleSettings(0), "root")); r.err != nil {
		t.Fatal(r.err)
	}
	before := settled(t, m.f)
	invalid := porttest.SampleThrottleSettings(1)
	invalid.Queue.NodeCapacity = 1
	unnamed := throttleEntry(1, porttest.SampleThrottleSettings(1), "root")
	unnamed.PutThrottleSettings.Settings.Entries[0].Scope = "tenant"
	for name, test := range map[string]struct {
		e    entry
		want error
	}{
		"based on revision 0 again": {throttleEntry(0, porttest.SampleThrottleSettings(0), "root"), domain.ErrConflict},
		"based on a later revision": {throttleEntry(2, porttest.SampleThrottleSettings(2), "root"), domain.ErrConflict},
		"a node capacity of 1":      {throttleEntry(1, invalid, "root"), throttle.ErrInvalidSettings},
		"a scope with no name":      {unnamed, throttle.ErrInvalidSettings},
	} {
		if r := m.as(entrySchema20, test.e); !errors.Is(r.err, test.want) {
			t.Errorf("%s = %v, want %v", name, r.err, test.want)
		}
		after := settled(t, m.f)
		delete(after, fmt.Sprintf("meta/%x", schemaKey()))
		want := maps.Clone(before)
		delete(want, fmt.Sprintf("meta/%x", schemaKey()))
		if !maps.Equal(want, after) {
			t.Errorf("%s changed the state", name)
		}
	}
	var stored throttle.Settings
	if err := m.f.view(func(tx *bbolt.Tx) (err error) {
		stored, err = readThrottleSettings(tx)
		return err
	}); err != nil || !reflect.DeepEqual(stored, porttest.SampleThrottleSettings(1)) {
		t.Errorf("the document after the refusals = %+v, %v", stored, err)
	}
}

// TestTheGoldenFilesOfSchema19AndBeforeAreUnchanged: the entries of schemas
// 7 to 19 are written, answered and stored as they were.
func TestTheGoldenFilesOfSchema19AndBeforeAreUnchanged(t *testing.T) {
	t.Parallel()
	for file, lines := range map[string]func(*testing.T) string{
		schema7File: schema7Lines, schema8File: schema8Lines, schema10File: schema10Lines, schema11File: schema11Lines,
		schema12File: schema12Lines, schema13File: schema13Lines, schema14File: schema14Lines, schema15File: schema15Lines,
		schema16File: schema16Lines, schema17File: schema17Lines, schema18File: schema18Lines, schema19File: schema19Lines,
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

// schema20Frozen is the SHA-256 of testdata/schema20.golden.txt as it stood
// when schema 20 was announced (PLAN BR.6).
const schema20Frozen = "6c65f96f7b96e85a112b147f9c4cdd481f32490086062b28a500550803f3510c"

// TestTheGoldenFileOfSchema20IsFrozen: the file that pins the entry, the
// answers and the stored records of schema 20 is the bytes it was when
// schema 20 was announced. A change is a change of what two releases write:
// it needs a schema 21, with its ADR, its migration and its upgrade test -
// not a new sum here.
func TestTheGoldenFileOfSchema20IsFrozen(t *testing.T) {
	t.Parallel()
	content, err := fs.ReadFile(os.DirFS("testdata"), schema20File)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(content); hex.EncodeToString(sum[:]) != schema20Frozen {
		t.Errorf("testdata/%s was changed (SHA-256 %x): the bytes of schema 20 are frozen since it was announced, and a change of them needs a schema 21", schema20File, sum)
	}
}

// TestAStateOfSchema20IsOpenedOnlyByABinaryOfSchema20: the release of
// schema 19 refuses to open a state an entry of 20 was applied to.
func TestAStateOfSchema20IsOpenedOnlyByABinaryOfSchema20(t *testing.T) {
	t.Parallel()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	f, err := openFSMOf(root, entrySchema20)
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{t: t, f: f, at: schema20At}
	if r := m.as(entrySchema20, throttleEntry(0, porttest.SampleThrottleSettings(0), "")); r.err != nil {
		t.Fatal(r.err)
	}
	if schema := stateSchemaOf(t, f); schema != stateSchema20 {
		t.Fatalf("the state after an entry of 20 is of schema %d", schema)
	}
	if err := f.close(); err != nil {
		t.Fatal(err)
	}
	if f, err := openFSMOf(root, entrySchema19); !errors.Is(err, domain.ErrUnsupportedFormat) {
		if f != nil {
			_ = f.close()
		}
		t.Fatalf("the release of schema 19 opens a state of schema 20: %v", err)
	}
	if f, err = openFSM(root); err != nil {
		t.Fatalf("this binary does not open its own state: %v", err)
	}
	_ = f.close()
}

// TestAnEntryOfSchema20StopsTheReleaseOf19: the release of schema 19, given
// an entry of 20 in its log, stops its state machine and changes nothing.
func TestAnEntryOfSchema20StopsTheReleaseOf19(t *testing.T) {
	t.Parallel()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	f, err := openFSMOf(root, entrySchema19)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.close() }()
	m := &machine{t: t, f: f, at: schema20At}
	before := settled(t, f)
	if r := m.raw(entrySchema20, throttleEntry(0, porttest.SampleThrottleSettings(0), "root")); !r.fatal || !errors.Is(r.err, domain.ErrUnsupportedFormat) {
		t.Fatalf("the release of 19 applied an entry of 20: %+v", r)
	}
	if after := settled(t, f); !maps.Equal(before, after) {
		t.Error("an entry the release of 19 stopped at changed its state")
	}
}

func TestStoreSchema20Contract(t *testing.T) {
	t.Parallel()
	porttest.Schema20Contract(t, func(t *testing.T) porttest.Schema20 { return openStore(t, t.TempDir()) })
}

// schema20Store is a node of a test cluster that has caught up before each
// read.
type schema20Store struct{ caughtUp }

// LocalThrottleSettings implements ports.ThrottleSettingsStore once the
// node has applied what the leader committed: the contract reads a node's
// own copy right after a change through it.
func (s schema20Store) LocalThrottleSettings(ctx context.Context) (throttle.Settings, error) {
	if err := s.WaitReady(ctx); err != nil {
		return throttle.Settings{}, err
	}
	return s.Store.LocalThrottleSettings(ctx)
}

// TestEveryNodeOfAClusterHonoursTheContractOfSchema20: what schema 20 added,
// asked of a node that neither leads nor votes, in a cluster whose members
// have all said that they apply it.
func TestEveryNodeOfAClusterHonoursTheContractOfSchema20(t *testing.T) {
	t.Parallel()
	porttest.Schema20Contract(t, func(t *testing.T) porttest.Schema20 {
		c := newTestCluster(t)
		c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
		c.register("m1", "m2", "m3", "s4")
		eventually(t, "the node to see every member's version", func() bool {
			level, err := c.store("s4").entryVersion()
			return err == nil && level == entrySchema20
		})
		return schema20Store{caughtUp{c.store("s4")}}
	})
}

// TestEveryNodeBelowLevel20RefusesTheThrottlingSettings: through a node of
// this release, in a cluster one member of which runs the release of schema
// 19.
func TestEveryNodeBelowLevel20RefusesTheThrottlingSettings(t *testing.T) {
	t.Parallel()
	c := newTestCluster(t)
	c.schema19["s4"] = true
	c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
	c.register("m1", "m2", "m3", "s4")
	eventually(t, "the node to see every member's version", func() bool {
		level, err := c.store("m2").entryVersion()
		return err == nil && level == entrySchema19
	})
	porttest.Schema20BelowContract(t, schema20Store{caughtUp{c.store("m2")}})
}

// nothingOfSchema20 fails the test when a node's log holds an entry of
// schema 20 or its state is of schema 20.
func nothingOfSchema20(t *testing.T, step, id string, s *Store) {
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
			if log.Type == raft.LogCommand && len(log.Data) > 0 && log.Data[0] >= entrySchema20 {
				return fmt.Errorf("entry %d is of schema %d", i, log.Data[0])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("%s: the log of %s: %v", step, id, err)
	}
	if schema := stateSchemaOf(t, s.fsm); schema >= stateSchema20 {
		t.Fatalf("%s: the state of %s is of schema %d", step, id, schema)
	}
}

// TestRollingUpgradeToSchema20: while any member is of the release of schema
// 19, a change of the throttling settings is unavailable - definitely, and
// nothing is changed - the reads answer the built-in document, which
// enforces nothing, and nothing of schema 20 is in the log of any node.
// Once every member has registered schema 20, a document is accepted
// through a node that does not lead, every node holds the same document,
// and the state of every node is of schema 20.
func TestRollingUpgradeToSchema20(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	c.clock = porttest.NewClock(schema20At)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema19[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 19", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema19
		})
	}
	if err := c.store("s4").CreateBucket(ctx, bucket.Bucket{Name: "photos", CreatedAt: schema20At}); err != nil {
		t.Fatal(err)
	}
	refused := func(step, through string) {
		t.Helper()
		store := c.store(through)
		var below *ports.BelowLevelError
		_, err := store.PutThrottleSettings(ctx, porttest.SampleThrottleSettings(0), audit.Record{})
		if !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown) || !errors.As(err, &below) || below.Needs != ports.Level20 {
			t.Fatalf("%s: a document through %s = %v, want a definite %v", step, through, err, domain.ErrUnavailable)
		}
		if got, err := store.GetThrottleSettings(ctx); err != nil || got.Enabled || got.Revision != 0 {
			t.Fatalf("%s: GetThrottleSettings through %s = %+v, %v", step, through, got, err)
		}
		if _, err := store.PutVersion(ctx, porttest.SampleVersion("photos", step+".jpg", 1)); err != nil {
			t.Fatalf("%s: a put through %s = %v", step, through, err)
		}
		for _, id := range nodes {
			nothingOfSchema20(t, step, id, c.store(id))
		}
	}
	refused("every node of schema 19", "s4")
	for i, id := range nodes {
		c.stop(id)
		c.mu.Lock()
		c.schema19[id] = false
		c.mu.Unlock()
		c.start(id, i < 3)
		c.ready(id)
		c.register(id)
		if i < len(nodes)-1 {
			refused(fmt.Sprintf("%d of %d nodes upgraded", i+1, len(nodes)), id)
		}
	}
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 20", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema20
		})
	}
	s := c.store("s4")
	stored, err := s.PutThrottleSettings(ctx, porttest.SampleThrottleSettings(0), audit.Record{})
	if err != nil || stored.Revision != 1 {
		t.Fatalf("a document at level 20 = %+v, %v", stored, err)
	}
	var reference map[string]string
	for _, id := range nodes {
		store := c.store(id)
		eventually(t, "the state of "+id+" to be of schema 20 and hold the document", func() bool {
			if stateSchemaOf(t, store.fsm) != stateSchema20 {
				return false
			}
			got, err := store.LocalThrottleSettings(ctx)
			return err == nil && got.Revision == 1
		})
		if level, err := store.MetadataLevel(); err != nil || level != ports.Level20 {
			t.Errorf("node %s says level %d, %v", id, level, err)
		}
		state := rawState(t, store.fsm, throttleBucket())
		if reference == nil {
			reference = state
		} else if !maps.Equal(reference, state) {
			t.Errorf("node %s holds another document", id)
		}
	}
}

// TestAMemberThatHasNotRegisteredDoesNotTakeSchema20Back: once the state is
// of schema 20, a member that has not registered runs this release or a
// newer one (the release of schema 19 cannot open the state), and the
// cluster goes on writing schema 20.
func TestAMemberThatHasNotRegisteredDoesNotTakeSchema20Back(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	store := c.store("m1")
	eventually(t, "m1 to see every member on schema 20", func() bool {
		level, err := store.entryVersion()
		return err == nil && level == entrySchema20
	})
	if _, err := store.PutThrottleSettings(ctx, porttest.SampleThrottleSettings(0), audit.Record{}); err != nil {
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
		if level, err := s.entryVersion(); err != nil || level != entrySchema20 {
			t.Fatalf("with an unregistered member %s writes schema %d, %v", id, level, err)
		}
	}
}
