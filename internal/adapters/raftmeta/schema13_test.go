package raftmeta

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// Entry schema 13 (PLAN AM.3, ADR-0046): the deployment's settings of
// uploads, and a user with an upload limit of their own.

const schema13File = "schema13.golden.txt"

// schema13Names are the entries the golden file pins, in its order.
var schema13Names = []string{
	"upload.settings.put", "iam.user.put creating a user with a limit", "iam.user.put replacing a user with a limit",
}

// schema13At is the time the users of the golden file were made.
var schema13At = time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

// limitedUser is alice, made with an upload limit of 32 MiB.
func limitedUser() iam.User {
	return iam.User{Name: "alice", MaxUploadBytes: 32 << 20, CreatedAt: schema13At}
}

// schema13Entries are the entries the golden file pins, by name.
func schema13Entries() map[string]entry {
	alice := limitedUser()
	replaced := alice
	replaced.Roles, replaced.MaxUploadBytes = []string{iam.RoleReadWrite}, 1<<20
	return map[string]entry{
		"upload.settings.put": uploadSettingsPut(8 << 20),
		"iam.user.put creating a user with a limit": {Type: cmdPutUser, IAM: &iamCmd{
			Create: true, User: userToRecord(alice),
		}},
		"iam.user.put replacing a user with a limit": {Type: cmdPutUser, IAM: &iamCmd{
			User: userToRecord(replaced), Known: []string{iam.RoleReadWrite}, IfMatch: alice.Version(), KeepPassword: true,
		}},
	}
}

// uploadSettingsPut keeps the settings of uploads.
func uploadSettingsPut(limit int64) entry {
	return entry{Type: cmdPutUploadSettings, PutUploadSettings: &uploadSettingsCmd{Settings: uploadSettingsRecord{DefaultMaxBytes: limit}}}
}

// userPut makes a user, or replaces one.
func userPut(u iam.User, create bool) entry {
	return entry{Type: cmdPutUser, IAM: &iamCmd{Create: create, User: userToRecord(u), Known: known(u.Roles)}}
}

// schema13Lines is what the golden file holds: each entry as it is written,
// then the settings of uploads and the user they made, as they are stored.
func schema13Lines(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	entries := schema13Entries()
	for _, name := range schema13Names {
		data, err := encodeEntry(entries[name], entrySchema13)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "entry\t%s\t%s\n", name, data[1:])
	}
	m := newMachine11(t)
	for _, name := range schema13Names {
		if r := m.as(entrySchema13, entries[name]); r.err != nil {
			t.Fatalf("%s: %v", name, r.err)
		}
	}
	if err := m.f.view(func(tx *bbolt.Tx) error {
		fmt.Fprintf(&b, "record\tupload settings\t%s\n", tx.Bucket(uploadSettingsBucket()).Get(uploadSettingsKey()))
		fmt.Fprintf(&b, "record\tuser\t%s\n", tx.Bucket(usersBucket()).Get([]byte("alice")))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// TestTheEntriesOfSchema13ArePinned: the bytes of every entry schema 13
// added, and of the stored settings and user, are those of the golden file;
// each entry needs schema 13 and is written as 13 at level 12 - where it is
// refused - and at 13; the release of schema 12 cannot read one, and this
// binary reads none that claims an older schema; a user without a limit is
// written as before.
func TestTheEntriesOfSchema13ArePinned(t *testing.T) {
	t.Parallel()
	raw, err := fs.ReadFile(os.DirFS("testdata"), schema13File)
	if err != nil {
		t.Fatal(err)
	}
	if got := schema13Lines(t); got != string(raw) {
		t.Errorf("the entries of schema 13 are written as\n%s\nthe golden file says\n%s", got, raw)
	}
	for name, e := range schema13Entries() {
		if got := versionOf(e); got != entrySchema13 {
			t.Errorf("versionOf(%s) = %d, want %d", name, got, entrySchema13)
		}
		for _, level := range []byte{entrySchema12, entrySchema13} {
			if _, schema := written(e, level); schema != entrySchema13 {
				t.Errorf("%s is written as schema %d at level %d", name, schema, level)
			}
		}
		data, err := encodeEntry(e, entrySchema13)
		if err != nil {
			t.Fatal(err)
		}
		back, err := decodeEntry(data, entrySchema13)
		if err != nil || !reflect.DeepEqual(back, e) {
			t.Errorf("%s decodes as %+v, %v", name, back, err)
		}
		if _, err := decodeEntry(data, entrySchema12); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("the release of schema 12 reads %s: %v", name, err)
		}
		// None claims an older schema: a binary of the twelfth would stop
		// at the command and drop the limit.
		for _, claimed := range []byte{entrySchema7, entrySchema12} {
			data, err := encodeEntry(e, claimed)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := decodeEntry(data, entrySchema13); !errors.Is(err, domain.ErrUnsupportedFormat) {
				t.Errorf("this binary reads %s in an entry that claims schema %d: %v", name, claimed, err)
			}
		}
	}
	// A user without a limit says nothing of schema 13: it is written in
	// the schema it always was, and its record has no field for the limit.
	plain := iam.User{Name: "bob", CreatedAt: schema13At}
	for name, test := range map[string]struct {
		e    entry
		want byte
	}{
		"a user without a limit":                {userPut(plain, true), entrySchemaVersion},
		"a user with an email, without a limit": {userPut(iam.User{Name: "bob", Email: "bob@example.com", CreatedAt: schema13At}, true), entrySchema7},
		"a user's limit removed":                {entry{Type: cmdPutUser, IAM: &iamCmd{User: userToRecord(plain), IfMatch: limitedUser().Version()}}, entrySchema7},
	} {
		if got := versionOf(test.e); got != test.want {
			t.Errorf("versionOf(%s) = %d, want %d", name, got, test.want)
		}
	}
	record, err := json.Marshal(userToRecord(plain))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"name":"bob","created_at":"2026-12-17T10:00:00Z"}`; string(record) != want {
		t.Errorf("a user without a limit is stored as %s, want %s", record, want)
	}
	// A put, a completion and a sub-bucket of the first level are written
	// in the cluster's schema, as at 11 and 12: the first of them makes the
	// state schema 13 (writtenAt).
	put := entry{Type: cmdPutObject, PutObject: versionToRecord(porttest.SampleVersion("photos", "a.jpg", 1))}
	for level, want := range map[byte]byte{entrySchema11: entrySchema11, entrySchema12: entrySchema12, entrySchema13: entrySchema13} {
		for _, e := range []entry{put, subPut("a")} {
			if _, schema := written(e, level); schema != want {
				t.Errorf("%s is written as schema %d at level %d, want %d", e.Type, schema, level, want)
			}
		}
	}
}

// TestTheGoldenFilesOfSchema12AndBeforeAreUnchanged: the entries of
// schemas 8 to 12 are written as they were, and so is a user without a
// limit in the entries of schema 7 that hold users.
func TestTheGoldenFilesOfSchema12AndBeforeAreUnchanged(t *testing.T) {
	t.Parallel()
	for file, lines := range map[string]func(*testing.T) string{
		schema7File: schema7Lines, schema8File: schema8Lines, schema10File: schema10Lines, schema11File: schema11Lines, schema12File: schema12Lines,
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

// schema13Frozen is the SHA-256 of testdata/schema13.golden.txt as it stood
// when schema 13 was announced (PLAN AM.3).
const schema13Frozen = "d86b82ae1dbed63e9a47887c3d1d3fe2f77ab0ca82b54371700fc0b8434d43e5"

// TestTheGoldenFileOfSchema13IsFrozen: the file that pins the entries and
// the stored records of schema 13 is the bytes it was when schema 13 was
// announced. A change is a change of what two releases write: it needs a
// schema 14, with its ADR, its migration and its upgrade test - not a new
// sum here.
func TestTheGoldenFileOfSchema13IsFrozen(t *testing.T) {
	t.Parallel()
	content, err := fs.ReadFile(os.DirFS("testdata"), schema13File)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(content); hex.EncodeToString(sum[:]) != schema13Frozen {
		t.Errorf("testdata/%s was changed (SHA-256 %x): the bytes of schema 13 are frozen since it was announced, and a change of them needs a schema 14", schema13File, sum)
	}
}

// storedLimit returns the settings of uploads and the limit of a user as a
// state holds them.
func storedLimit(t *testing.T, f *fsm, user string) (object.UploadSettings, int64) {
	t.Helper()
	var settings object.UploadSettings
	var limit int64
	if err := f.view(func(tx *bbolt.Tx) (err error) {
		if settings, err = readUploadSettings(tx); err != nil {
			return err
		}
		var stored userRecord
		if _, err := getJSON(tx, usersBucket(), user, &stored); err != nil {
			return err
		}
		limit = stored.MaxUploadBytes
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return settings, limit
}

// TestUploadLimitsAreDecidedWhereTheyAreApplied: in an entry of schema 13
// the settings and a user's limit are kept, each validated where it is
// applied; a refusal changes nothing; and an entry below 13 that says either
// stops the state machine, as the release of schema 12 stops at an entry of
// 13.
func TestUploadLimitsAreDecidedWhereTheyAreApplied(t *testing.T) {
	t.Parallel()
	m := newMachine11(t)
	m.ok11(userPut(iam.User{Name: "bob", CreatedAt: schema13At}, true))
	if schema := stateSchemaOf(t, m.f); schema >= stateSchema13 {
		t.Fatalf("after entries of schema 11 the state is of schema %d", schema)
	}
	steps := []struct {
		name string
		e    entry
		want error
	}{
		{"the default kept", uploadSettingsPut(8 << 20), nil},
		{"a default of nothing", uploadSettingsPut(0), domain.ErrInvalidArgument},
		{"a default below nothing", uploadSettingsPut(-1), domain.ErrInvalidArgument},
		{"a default above 5 TiB", uploadSettingsPut(object.MaxMultipartSize + 1), domain.ErrInvalidArgument},
		{"a user made with a limit", userPut(limitedUser(), true), nil},
		{"a user with a limit above 5 TiB", userPut(iam.User{Name: "carol", MaxUploadBytes: object.MaxMultipartSize + 1, CreatedAt: schema13At}, true), domain.ErrInvalidArgument},
		{"a user with a limit below nothing", userPut(iam.User{Name: "carol", MaxUploadBytes: -5, CreatedAt: schema13At}, true), domain.ErrInvalidArgument},
		{"bob given a limit of 1 byte", userPut(iam.User{Name: "bob", MaxUploadBytes: 1, CreatedAt: schema13At}, false), nil},
		{"bob given 5 TiB", userPut(iam.User{Name: "bob", MaxUploadBytes: object.MaxMultipartSize, CreatedAt: schema13At}, false), nil},
	}
	for _, step := range steps {
		r := m.as(entrySchema13, step.e)
		if step.want == nil && r.err != nil || step.want != nil && !errors.Is(r.err, step.want) {
			t.Errorf("%s: %v, want %v", step.name, r.err, step.want)
		}
	}
	if schema := stateSchemaOf(t, m.f); schema != stateSchema13 {
		t.Errorf("after entries of schema 13 the state is of schema %d", schema)
	}
	if settings, limit := storedLimit(t, m.f, "alice"); settings.DefaultMaxBytes != 8<<20 || limit != 32<<20 {
		t.Errorf("stored: the default %d, alice's limit %d", settings.DefaultMaxBytes, limit)
	}
	if _, limit := storedLimit(t, m.f, "bob"); limit != object.MaxMultipartSize {
		t.Errorf("bob's limit is %d", limit)
	}
	if _, limit := storedLimit(t, m.f, "carol"); limit != 0 {
		t.Errorf("a refused user is stored with a limit of %d", limit)
	}
	// A limit removed by an entry of an older schema - a user without one
	// says nothing of 13 - is removed.
	if r := m.as(entrySchema7, userPut(iam.User{Name: "bob", CreatedAt: schema13At}, false)); r.err != nil {
		t.Errorf("bob's limit removed in an entry of schema 7 = %v", r.err)
	}
	if _, limit := storedLimit(t, m.f, "bob"); limit != 0 {
		t.Errorf("after the limit was removed bob's limit is %d", limit)
	}
	// What only 13 says, in an entry that claims 12, stops the state
	// machine: no binary writes it, and a binary of 12 would drop it.
	for name, e := range map[string]entry{"the settings": uploadSettingsPut(8 << 20), "a user with a limit": userPut(limitedUser(), false)} {
		fresh := newMachine11(t)
		fresh.ok11(userPut(iam.User{Name: "alice", CreatedAt: schema13At}, true))
		if r := fresh.raw(entrySchema12, e); !r.fatal || !errors.Is(r.err, domain.ErrUnsupportedFormat) {
			t.Errorf("%s in an entry of schema 12 = %+v, want the state machine to stop", name, r)
		}
		if settings, limit := storedLimit(t, fresh.f, "alice"); settings != object.DefaultUploadSettings() || limit != 0 {
			t.Errorf("%s in an entry of schema 12 changed the state: %+v, %d", name, settings, limit)
		}
	}
}

// TestAUsersVersionIsComputedWithItsLimit: an If-Match is judged where it is
// applied by the version of the user as stored, limit and all.
func TestAUsersVersionIsComputedWithItsLimit(t *testing.T) {
	t.Parallel()
	m := newMachine11(t)
	alice := limitedUser()
	m.as(entrySchema13, userPut(alice, true))
	without := alice
	without.MaxUploadBytes = 0
	stale := entry{Type: cmdPutUser, IAM: &iamCmd{User: userToRecord(alice), IfMatch: without.Version()}}
	if r := m.as(entrySchema13, stale); !errors.Is(r.err, domain.ErrPreconditionFailed) {
		t.Errorf("a change made from the version without the limit = %v, want %v", r.err, domain.ErrPreconditionFailed)
	}
	current := entry{Type: cmdPutUser, IAM: &iamCmd{User: userToRecord(without), IfMatch: alice.Version()}}
	if r := m.as(entrySchema7, current); r.err != nil {
		t.Errorf("a change made from the version with the limit = %v", r.err)
	}
}

// TestAStateOfSchema13IsOpenedOnlyByABinaryOfSchema13.
func TestAStateOfSchema13IsOpenedOnlyByABinaryOfSchema13(t *testing.T) {
	t.Parallel()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	f, err := openFSMOf(root, entrySchema13)
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{t: t, f: f, at: schema13At}
	m.as(entrySchema13, uploadSettingsPut(1<<20))
	if err := f.close(); err != nil {
		t.Fatal(err)
	}
	if f, err := openFSMOf(root, entrySchema12); !errors.Is(err, domain.ErrUnsupportedFormat) {
		if f != nil {
			_ = f.close()
		}
		t.Fatalf("the release of schema 12 opens a state of schema 13: %v", err)
	}
	if f, err = openFSM(root); err != nil {
		t.Fatalf("this binary does not open its own state: %v", err)
	}
	_ = f.close()
}

func TestStoreSchema13Contract(t *testing.T) {
	t.Parallel()
	porttest.Schema13Contract(t, func(t *testing.T) porttest.Schema13 { return openStore(t, t.TempDir()) })
}

// TestEveryNodeOfAClusterHonoursTheContractOfSchema13: what schema 13
// added, asked of a node that neither leads nor votes, in a cluster whose
// members have all said that they apply it - and nothing newer: they run the
// release of schema 13.
func TestEveryNodeOfAClusterHonoursTheContractOfSchema13(t *testing.T) {
	t.Parallel()
	porttest.Schema13Contract(t, func(t *testing.T) porttest.Schema13 {
		c := newTestCluster(t)
		for _, id := range []string{"m1", "m2", "m3", "s4"} {
			c.schema13[id] = true
		}
		c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
		c.register("m1", "m2", "m3", "s4")
		eventually(t, "the node to see every member's version", func() bool {
			level, err := c.store("s4").entryVersion()
			return err == nil && level == entrySchema13
		})
		return c.store("s4")
	})
}

// TestEveryNodeBelowLevel13RefusesWhatOnlySchema13Says: through a node of
// this release, in a cluster one member of which runs the release of schema
// 12.
func TestEveryNodeBelowLevel13RefusesWhatOnlySchema13Says(t *testing.T) {
	t.Parallel()
	porttest.UploadLimitsBelowLevel13Contract(t, func(t *testing.T) porttest.Schema13 {
		c := newTestCluster(t)
		c.schema12["s4"] = true
		c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
		c.register("m1", "m2", "m3", "s4")
		eventually(t, "the node to see every member's version", func() bool {
			level, err := c.store("m2").entryVersion()
			return err == nil && level == entrySchema12
		})
		return c.store("m2")
	})
}

// nothingOfSchema13 fails the test when a node's log holds an entry of
// schema 13 or its state is of schema 13.
func nothingOfSchema13(t *testing.T, step, id string, s *Store) {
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
			if log.Type == raft.LogCommand && len(log.Data) > 0 && log.Data[0] >= entrySchema13 {
				return fmt.Errorf("entry %d is of schema %d", i, log.Data[0])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("%s: the log of %s: %v", step, id, err)
	}
	if schema := stateSchemaOf(t, s.fsm); schema >= stateSchema13 {
		t.Fatalf("%s: the state of %s is of schema %d", step, id, schema)
	}
}

// TestRollingUpgradeToSchema13: while any member is of the release of schema
// 12, the settings of uploads, read or changed, a user made with a limit and
// a user given one are unavailable - definitely, nothing is made or changed,
// and nothing of schema 13 is in the log of any node; a user without a limit
// is made all the while. Once every member has registered schema 13 the
// settings and the limits are kept, through a node that does not lead, and
// the state of every node is of schema 13. Each member is upgraded to the
// release of schema 13 (asSchema13Release); the upgrade to 14 is
// TestRollingUpgradeToSchema14.
func TestRollingUpgradeToSchema13(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema12[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 12", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema12
		})
	}
	s := c.store("s4")
	bob := iam.User{Name: "bob", CreatedAt: schema13At}
	if err := s.PutUser(ctx, bob, true, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	made := 0
	refused := func(step, through string) {
		t.Helper()
		store := c.store(through)
		unavailable := func(what string, err error) {
			t.Helper()
			if !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown) {
				t.Fatalf("%s: %s through %s = %v, want a definite %v", step, what, through, err, domain.ErrUnavailable)
			}
		}
		_, err := store.GetUploadSettings(ctx)
		unavailable("the settings", err)
		unavailable("a change of the settings", store.PutUploadSettings(ctx, object.UploadSettings{DefaultMaxBytes: 8 << 20}, audit.Record{}))
		unavailable("a user made with a limit", store.PutUser(ctx, limitedUser(), true, audit.Record{}))
		given := bob
		given.MaxUploadBytes = 1 << 20
		unavailable("a user given a limit", store.ReplaceUser(ctx, given, bob.Version(), true, audit.Record{}))
		if _, err := store.GetUser(ctx, "alice"); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Fatalf("%s: alice was made: %v", step, err)
		}
		if got, err := store.GetUser(ctx, "bob"); err != nil || got.MaxUploadBytes != 0 {
			t.Fatalf("%s: bob is %+v, %v", step, got, err)
		}
		if l, err := store.UploadLimitOf(ctx, "bob"); err != nil || l.Bytes() != object.MaxMultipartSize {
			t.Fatalf("%s: the limit bob is held to through %s = %+v, %v", step, through, l, err)
		}
		made++
		if err := store.PutUser(ctx, iam.User{Name: fmt.Sprintf("plain%d", made), CreatedAt: schema13At}, true, audit.Record{}); err != nil {
			t.Fatalf("%s: a user without a limit through %s = %v", step, through, err)
		}
		for _, id := range nodes {
			nothingOfSchema13(t, step, id, c.store(id))
		}
	}
	refused("every node of schema 12", "s4")
	for i, id := range nodes {
		c.stop(id)
		c.mu.Lock()
		c.schema12[id], c.schema13[id] = false, true
		c.mu.Unlock()
		c.start(id, i < 3)
		c.ready(id)
		c.register(id)
		if i < len(nodes)-1 {
			// Through a node already upgraded: it is the one that could
			// write schema 13.
			refused(fmt.Sprintf("%d of %d nodes upgraded", i+1, len(nodes)), id)
		}
	}
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 13", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema13
		})
	}
	s = c.store("s4")
	if err := s.PutUploadSettings(ctx, object.UploadSettings{DefaultMaxBytes: 8 << 20}, audit.Record{}); err != nil {
		t.Errorf("the settings at level 13 = %v", err)
	}
	if err := s.PutUser(ctx, limitedUser(), true, audit.Record{}); err != nil {
		t.Errorf("a user made with a limit at level 13 = %v", err)
	}
	given := bob
	given.MaxUploadBytes = 1 << 20
	if err := s.ReplaceUser(ctx, given, bob.Version(), true, audit.Record{}); err != nil {
		t.Errorf("a user given a limit at level 13 = %v", err)
	}
	for _, id := range nodes {
		store := c.store(id)
		eventually(t, "the state of "+id+" to be of schema 13", func() bool {
			return stateSchemaOf(t, store.fsm) == stateSchema13
		})
		if level, err := store.MetadataLevel(); err != nil || level != ports.Level13 {
			t.Errorf("node %s says level %d, %v", id, level, err)
		}
		for user, want := range map[string]int64{"alice": 32 << 20, "bob": 1 << 20, "plain1": 8 << 20} {
			if l, err := store.UploadLimitOf(ctx, user); err != nil || l.Bytes() != want {
				t.Errorf("through %s %s is held to %+v, %v; want %d", id, user, l, err, want)
			}
		}
	}
}

// TestAMemberThatHasNotRegisteredDoesNotTakeSchema13Back: once the state is
// of schema 13, a member that has not registered runs this release or a
// newer one (the release of schema 12 cannot open the state), and the
// cluster goes on writing schema 13. Every member runs the release of schema
// 13; for schema 14 see TestAMemberThatHasNotRegisteredDoesNotTakeSchema14Back.
func TestAMemberThatHasNotRegisteredDoesNotTakeSchema13Back(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema13[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	store := c.store("m1")
	eventually(t, "m1 to see every member on schema 13", func() bool {
		level, err := store.entryVersion()
		return err == nil && level == entrySchema13
	})
	if err := store.PutUploadSettings(ctx, object.UploadSettings{DefaultMaxBytes: 5 << 20}, audit.Record{}); err != nil {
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
		if level, err := s.entryVersion(); err != nil || level != entrySchema13 {
			t.Fatalf("with an unregistered member %s writes schema %d, %v", id, level, err)
		}
		u := iam.User{Name: "through-" + id, MaxUploadBytes: 3 << 20, CreatedAt: schema13At}
		if err := s.PutUser(ctx, u, true, audit.Record{}); err != nil {
			t.Errorf("a user with a limit through %s with an unregistered member = %v", id, err)
		}
		if got, err := s.GetUploadSettings(ctx); err != nil || got.DefaultMaxBytes != 5<<20 {
			t.Errorf("the settings through %s with an unregistered member = %+v, %v", id, got, err)
		}
	}
}
