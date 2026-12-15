package raftmeta

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// Entry schema 10 (PLAN AG.11, ADR-0041): bulk deletions that survive their
// node. Schema 9 is reserved for PLAN Goal AC and never written.

const schema10File = "schema10.golden.txt"

const schema10ID = "0123456789abcdef0123456789abcdef"

func schema10Record() *deletionRecord {
	at := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	return &deletionRecord{
		V: deletionRecordVersion, ID: schema10ID, Kind: string(activity.KindDeleteAll), Bucket: "b", Prefix: "logs/",
		User: "alice", UserCreated: at.Add(-time.Hour), AccessKeyID: "AKALICE", Via: string(activity.ViaAPIKey),
		State: string(activity.StateQueued), Created: at, Total: -1, Owner: "n1", SourceIP: "203.0.113.7", Secure: true,
	}
}

// schema10Entries are the entries the golden file pins, by name.
func schema10Entries() map[string]entry {
	progress := &progressRecord{
		CursorAfter: "logs/0500", Listed: 500, Deleted: 498, Failed: 2, Total: -1,
		Refusals: []refusalRecord{{Reason: "access denied", Count: 2}},
	}
	return map[string]entry{
		cmdCreateActivity:   {Type: cmdCreateActivity, Activity: &activityCmd{ID: schema10ID, Record: schema10Record()}},
		cmdClaimActivity:    {Type: cmdClaimActivity, Activity: &activityCmd{ID: schema10ID, Node: "n2", FromEpoch: 1}},
		cmdProgressActivity: {Type: cmdProgressActivity, Activity: &activityCmd{ID: schema10ID, Node: "n2", Epoch: 2, Progress: progress}},
		cmdCancelActivity:   {Type: cmdCancelActivity, Activity: &activityCmd{ID: schema10ID, By: "user/alice"}},
		cmdEndActivity: {Type: cmdEndActivity, Activity: &activityCmd{
			ID: schema10ID, Node: "n2", Epoch: 2, Final: string(activity.StateDone), Progress: progress,
		}},
	}
}

var schema10Names = []string{cmdCreateActivity, cmdClaimActivity, cmdProgressActivity, cmdCancelActivity, cmdEndActivity}

// schema10Lines is what the golden file holds: each entry as it is written.
func schema10Lines(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	entries := schema10Entries()
	for _, name := range schema10Names {
		data, err := encodeEntry(entries[name], entrySchema10)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "entry\t%s\t%s\n", name, data[1:])
	}
	return b.String()
}

// TestTheEntriesOfSchema10ArePinned: the bytes of every entry schema 10
// added are those of the golden file; each is of schema 10; the release of
// schema 8 cannot read one, this one refuses one that claims an older
// schema, and every binary refuses an entry of the reserved schema 9.
func TestTheEntriesOfSchema10ArePinned(t *testing.T) {
	t.Parallel()
	raw, err := fs.ReadFile(os.DirFS("testdata"), schema10File)
	if err != nil {
		t.Fatal(err)
	}
	if got := schema10Lines(t); got != string(raw) {
		t.Errorf("the entries of schema 10 are written as\n%s\nthe golden file says\n%s", got, raw)
	}
	for name, e := range schema10Entries() {
		if got := versionOf(e); got != entrySchema10 {
			t.Errorf("versionOf(%s) = %d, want %d", name, got, entrySchema10)
		}
		data, err := encodeEntry(e, entrySchema10)
		if err != nil {
			t.Fatal(err)
		}
		back, err := decodeEntry(data, entrySchema10)
		if err != nil || !reflect.DeepEqual(back, e) {
			t.Errorf("%s decodes as %+v, %v", name, back, err)
		}
		if _, err := decodeEntry(data, entrySchema8); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("the release of schema 8 reads %s: %v", name, err)
		}
		claimed, err := encodeEntry(e, entrySchema8)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := decodeEntry(claimed, entrySchema10); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("this binary reads %s in an entry that claims schema 8: %v", name, err)
		}
		nine, err := encodeEntry(entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "b"}}, entrySchema9)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := decodeEntry(nine, entrySchema10); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("an entry of the reserved schema 9 is read: %v", err)
		}
	}
}

// TestStoredDeletionsAreAppliedByTheRules: the state machine decides each
// command by the domain's rules on the entry's time: a claim within the
// lease is refused, one after it taken; the old holder is out; an end
// forgets the keys; and the state is of schema 10.
func TestStoredDeletionsAreAppliedByTheRules(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	m.at = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	created := m.as(entrySchema10, entry{Type: cmdCreateActivity, Activity: &activityCmd{
		ID: schema10ID, Record: func() *deletionRecord { r := schema10Record(); r.Kind = string(activity.KindDeleteKeys); return r }(),
		Keys: []string{"a", "b"},
	}})
	if created.err != nil {
		t.Fatal(created.err)
	}
	if r := m.as(entrySchema10, entry{Type: cmdClaimActivity, Activity: &activityCmd{ID: schema10ID, Node: "n2", FromEpoch: 1}}); !errors.Is(r.err, domain.ErrConflict) {
		t.Errorf("a claim within the lease = %v", r.err)
	}
	m.at = m.at.Add(activity.Lease)
	if r := m.as(entrySchema10, entry{Type: cmdClaimActivity, Activity: &activityCmd{ID: schema10ID, Node: "n2", FromEpoch: 1}}); r.err != nil {
		t.Fatalf("a claim after the lease = %v", r.err)
	}
	if r := m.as(entrySchema10, entry{Type: cmdProgressActivity, Activity: &activityCmd{
		ID: schema10ID, Node: "n1", Epoch: 1,
		Progress: &progressRecord{Total: 2},
	}}); !errors.Is(r.err, domain.ErrConflict) {
		t.Errorf("the old holder's checkpoint = %v", r.err)
	}
	ended := m.as(entrySchema10, entry{Type: cmdEndActivity, Activity: &activityCmd{
		ID: schema10ID, Node: "n2", Epoch: 2,
		Final: string(activity.StateDone), Progress: &progressRecord{CursorNext: 2, Listed: 2, Deleted: 2, Total: 2},
	}})
	if ended.err != nil {
		t.Fatal(ended.err)
	}
	if r := m.as(entrySchema10, entry{Type: cmdCancelActivity, Activity: &activityCmd{ID: "ffffffffffffffffffffffffffffffff", By: "root"}}); !errors.Is(r.err, domain.ErrEntityNotFound) {
		t.Errorf("a cancel of nothing = %v", r.err)
	}
	err := m.f.view(func(tx *bbolt.Tx) error {
		if keys := tx.Bucket(activityKeysBucket()); keys != nil && keys.Get([]byte(schema10ID)) != nil {
			t.Error("the keys of an ended deletion are kept")
		}
		if schema := readStateSchema(tx); schema != stateSchema10 {
			t.Errorf("the state is of schema %d", schema)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// An entry without the leader's time is refused.
	m.index++
	data, _ := encodeEntry(entry{Type: cmdCancelActivity, Activity: &activityCmd{ID: schema10ID, By: "root"}}, entrySchema10)
	if r := result(t, m.f.Apply(&raft.Log{Index: m.index, Type: raft.LogCommand, Data: data})); !errors.Is(r.err, domain.ErrInvalidArgument) {
		t.Errorf("an entry without a time = %v", r.err)
	}
}

// TestAStateOfSchema10IsOpenedOnlyByABinaryOfSchema10.
func TestAStateOfSchema10IsOpenedOnlyByABinaryOfSchema10(t *testing.T) {
	t.Parallel()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	f, err := openFSMOf(root, entrySchema10)
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{t: t, f: f, at: time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)}
	m.as(entrySchema10, schema10Entries()[cmdCreateActivity])
	if err := f.close(); err != nil {
		t.Fatal(err)
	}
	if f, err := openFSMOf(root, entrySchema8); !errors.Is(err, domain.ErrUnsupportedFormat) {
		if f != nil {
			_ = f.close()
		}
		t.Fatalf("the release of schema 8 opens a state of schema 10: %v", err)
	}
	if f, err = openFSM(root); err != nil {
		t.Fatalf("this binary does not open its own state: %v", err)
	}
	_ = f.close()
}

func TestTheStoreHonoursTheActivityContract(t *testing.T) {
	t.Parallel()
	porttest.ActivityStoreContract(t, func(t *testing.T) ports.ActivityStore { return openStore(t, t.TempDir()) })
}

// TestRollingUpgradeToSchema10: while any member is of the release of schema
// 8, a deletion is not stored - definitely, nothing logged - and once every
// member has registered schema 10 it is, through a node that does not lead.
func TestRollingUpgradeToSchema10(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema8[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	r := schema10Record().toDomain()
	r.Owner = "s4"
	refused := func(step string) {
		t.Helper()
		if stored, err := c.store("s4").ActivitiesStored(ctx); err != nil || stored {
			t.Fatalf("%s: ActivitiesStored = %v, %v", step, stored, err)
		}
		_, err := c.store("s4").CreateActivity(ctx, r, nil)
		if !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Fatalf("%s: CreateActivity = %v, want a definite %v", step, err, domain.ErrUnavailable)
		}
	}
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 8", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema8
		})
	}
	refused("every node of schema 8")
	for i, id := range nodes {
		c.stop(id)
		c.mu.Lock()
		c.schema8[id] = false
		c.mu.Unlock()
		c.start(id, i < 3)
		c.ready(id)
		c.register(id)
		if i < len(nodes)-1 {
			refused(fmt.Sprintf("%d of %d nodes upgraded", i+1, len(nodes)))
		}
	}
	// This binary is of schema 11 (ADR-0043): every member upgraded from 8
	// is past 10.
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 10 or later", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level >= entrySchema10
		})
	}
	created, err := c.store("s4").CreateActivity(ctx, r, nil)
	if err != nil || created.Epoch != 1 || created.Owner != "s4" {
		t.Fatalf("CreateActivity once all are of schema 10 = %+v, %v", created, err)
	}
	// Only its holder moves it on: another node's checkpoint in its name
	// is refused over node RPC (Subject names the holder).
	registers, _, _, err := c.store("m1").Subject(mustEncode(t, entry{Type: cmdProgressActivity, Activity: &activityCmd{ID: r.ID, Node: "s4", Epoch: 1}}))
	if err != nil || registers != "s4" {
		t.Errorf("Subject of a checkpoint = %q, %v", registers, err)
	}
}

func mustEncode(t *testing.T, e entry) []byte {
	t.Helper()
	data, err := encodeEntry(e, entrySchema10)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
