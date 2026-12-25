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
	"github.com/albievan/cactusfs/internal/domain/share"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// Entry schema 17 (PLAN AY.8, ADR-0053): a user's own sharing limits, and
// the defaults of sharing stored once.

const schema17File = "schema17.golden.txt"

// schema17Sender is when the senders of the tests were made: the
// SenderUserCreatedAt of shareOf.
var schema17Sender = schema16At.Add(-24 * time.Hour)

// sharingUser is alice with sharing limits of her own: 4 GiB, 3 a day.
func sharingUser() iam.User {
	return iam.User{Name: "alice", MaxShareBytes: 4 << 30, MaxSharesPerDay: 3, CreatedAt: schema17Sender}
}

// defaultsEntry is share.settings.put of settings kept only while none are
// stored, with the sweeper's record.
func defaultsEntry(settings share.Settings) entry {
	record := sharingSettingsToRecord(settings)
	return shareEntry(cmdPutSharingSettings, shareCmd{Settings: &record, IfNone: true, Audit: auditToRecord(audit.Record{
		Time: schema16At, Actor: "system", Action: "admin:PutSharingSettings", Resource: "arn:cactusfs:admin:::sharing-settings",
		Outcome: audit.Succeeded, Details: map[string]string{"record_retention_days": "120"},
	})})
}

// schema17Entries are the entries the golden file pins, in its order.
func schema17Entries() []namedEntry {
	alice := sharingUser()
	replaced := alice
	replaced.Roles, replaced.MaxShareBytes, replaced.MaxSharesPerDay = []string{iam.RoleReadWrite}, 1<<20, 0
	return []namedEntry{
		{name: "iam.user.put creating a user with sharing limits", e: userPut(alice, true)},
		{name: "iam.user.put replacing a user with sharing limits", e: entry{Type: cmdPutUser, IAM: &iamCmd{
			User: userToRecord(replaced), Known: []string{iam.RoleReadWrite}, IfMatch: alice.Version(), KeepPassword: true,
		}}},
		{name: "share.settings.put kept while none are stored", e: defaultsEntry(share.DefaultSettings())},
		{name: "share.settings.put not kept over stored settings", e: defaultsEntry(share.Schema16Settings())},
	}
}

// schema17Lines is what the golden file holds: each entry as it is written,
// what each answered, then the user and the settings as they are stored.
func schema17Lines(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	entries := schema17Entries()
	for _, n := range entries {
		data, err := encodeEntry(n.e, entrySchema17)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "entry\t%s\t%s\n", n.name, data[1:])
	}
	m := newMachine11(t)
	m.at = schema16At
	for _, n := range entries {
		r := m.as(entrySchema17, n.e)
		if r.err != nil {
			t.Fatalf("%s: %v", n.name, r.err)
		}
		data, err := encodeResult(r)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "answer\t%s\t%s\n", n.name, data)
	}
	if err := m.f.view(func(tx *bbolt.Tx) error {
		fmt.Fprintf(&b, "record\tuser\t%s\n", tx.Bucket(usersBucket()).Get([]byte("alice")))
		fmt.Fprintf(&b, "record\tsharing settings\t%s\n", tx.Bucket(sharingSettingsBucket()).Get(sharingSettingsKey()))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// TestTheEntriesOfSchema17ArePinned: the bytes of every entry schema 17
// added, of what each answered and of the stored user and settings are
// those of the golden file; each entry needs schema 17 and is written as 17
// at levels 16 - where it is refused before it is proposed - and 17; the
// release of schema 16 cannot read one, and this binary reads none that
// claims an older schema; a user without sharing limits, and settings put
// by an administrator, are written as before.
func TestTheEntriesOfSchema17ArePinned(t *testing.T) {
	t.Parallel()
	raw, err := fs.ReadFile(os.DirFS("testdata"), schema17File)
	if err != nil {
		t.Fatal(err)
	}
	if got := schema17Lines(t); got != string(raw) {
		t.Errorf("the entries of schema 17 are written as\n%s\nthe golden file says\n%s", got, raw)
	}
	for _, n := range schema17Entries() {
		e := n.e
		if got := versionOf(e); got != entrySchema17 {
			t.Errorf("versionOf(%s) = %d, want %d", n.name, got, entrySchema17)
		}
		for _, level := range []byte{entrySchema16, entrySchema17} {
			if _, schema := written(e, level); schema != entrySchema17 {
				t.Errorf("%s is written as schema %d at level %d", n.name, schema, level)
			}
		}
		data, err := encodeEntry(e, entrySchema17)
		if err != nil {
			t.Fatal(err)
		}
		back, err := decodeEntry(data, entrySchema17)
		if err != nil || !reflect.DeepEqual(back, e) {
			t.Errorf("%s decodes as %+v, %v", n.name, back, err)
		}
		if _, err := decodeEntry(data, entrySchema16); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("the release of schema 16 reads %s: %v", n.name, err)
		}
		for _, claimed := range []byte{entrySchema7, entrySchema13, entrySchema16} {
			old, err := encodeEntry(e, claimed)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := decodeEntry(old, entrySchema17); !errors.Is(err, domain.ErrUnsupportedFormat) {
				t.Errorf("this binary reads %s in an entry that claims schema %d: %v", n.name, claimed, err)
			}
		}
	}
	// if_none on any other command than share.settings.put stops this
	// binary: no release writes it.
	data, err := encodeEntry(shareEntry(cmdPurgeShares, shareCmd{Limit: 1, IfNone: true}), entrySchema17)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeEntry(data, entrySchema17); !errors.Is(err, domain.ErrUnsupportedFormat) {
		t.Errorf("a purge with if_none decodes: %v", err)
	}
	// What schema 16 and before said is written as before.
	plain := iam.User{Name: "bob", CreatedAt: schema17Sender}
	settings := sharingSettingsToRecord(share.DefaultSettings())
	for name, test := range map[string]struct {
		e    entry
		want byte
	}{
		"a user without sharing limits":                {userPut(plain, true), entrySchemaVersion},
		"a user with an upload limit and no other":     {userPut(iam.User{Name: "bob", MaxUploadBytes: 1, CreatedAt: schema17Sender}, true), entrySchema13},
		"a user's sharing limits removed":              {entry{Type: cmdPutUser, IAM: &iamCmd{User: userToRecord(plain), IfMatch: sharingUser().Version()}}, entrySchema7},
		"the settings of sharing put by administrator": {shareEntry(cmdPutSharingSettings, shareCmd{Settings: &settings}), entrySchema16},
	} {
		if got := versionOf(test.e); got != test.want {
			t.Errorf("versionOf(%s) = %d, want %d", name, got, test.want)
		}
	}
	record, err := json.Marshal(userToRecord(plain))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"name":"bob","created_at":"2026-12-19T10:00:00Z"}`; string(record) != want {
		t.Errorf("a user without sharing limits is stored as %s, want %s", record, want)
	}
	// A put, a completion and a sub-bucket of the first level are written
	// in the cluster's schema: the first of them makes the state schema 17.
	put := entry{Type: cmdPutObject, PutObject: versionToRecord(porttest.SampleVersion("photos", "a.jpg", 1))}
	for level, want := range map[byte]byte{entrySchema15: entrySchema15, entrySchema16: entrySchema16, entrySchema17: entrySchema17} {
		for _, e := range []entry{put, subPut("a")} {
			if _, schema := written(e, level); schema != want {
				t.Errorf("%s is written as schema %d at level %d, want %d", e.Type, schema, level, want)
			}
		}
	}
}

// TestTheGoldenFilesOfSchema16AndBeforeAreUnchanged: the entries of schemas
// 7 to 16 are written, answered and stored as they were.
func TestTheGoldenFilesOfSchema16AndBeforeAreUnchanged(t *testing.T) {
	t.Parallel()
	for file, lines := range map[string]func(*testing.T) string{
		schema7File: schema7Lines, schema8File: schema8Lines, schema10File: schema10Lines, schema11File: schema11Lines,
		schema12File: schema12Lines, schema13File: schema13Lines, schema14File: schema14Lines, schema15File: schema15Lines,
		schema16File: schema16Lines,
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

// schema17Frozen is the SHA-256 of testdata/schema17.golden.txt as it stood
// when schema 17 was announced (PLAN AY.8).
const schema17Frozen = "aa3f245e85f282954282a1c413e2e8704b8478dca67f1656b58dd1e83810552e"

// TestTheGoldenFileOfSchema17IsFrozen: the file that pins the entries, the
// answers and the stored records of schema 17 is the bytes it was when
// schema 17 was announced. A change is a change of what two releases write:
// it needs a schema 18, with its ADR, its migration and its upgrade test -
// not a new sum here.
func TestTheGoldenFileOfSchema17IsFrozen(t *testing.T) {
	t.Parallel()
	content, err := fs.ReadFile(os.DirFS("testdata"), schema17File)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(content); hex.EncodeToString(sum[:]) != schema17Frozen {
		t.Errorf("testdata/%s was changed (SHA-256 %x): the bytes of schema 17 are frozen since it was announced, and a change of them needs a schema 18", schema17File, sum)
	}
}

// storedShareLimits returns the sharing limits of a user as a state holds
// them.
func storedShareLimits(t *testing.T, f *fsm, user string) (int64, int) {
	t.Helper()
	var stored userRecord
	if err := f.view(func(tx *bbolt.Tx) error {
		_, err := getJSON(tx, usersBucket(), user, &stored)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return stored.MaxShareBytes, stored.MaxSharesPerDay
}

// TestShareLimitsAreDecidedWhereTheyAreApplied: in an entry of schema 17 a
// user's sharing limits are kept, each validated where it is applied; a
// refusal changes nothing; and an entry below 17 that carries one, or that
// keeps settings only while none are stored, stops the state machine, as
// the release of schema 16 stops at an entry of 17.
func TestShareLimitsAreDecidedWhereTheyAreApplied(t *testing.T) {
	t.Parallel()
	m := newMachine11(t)
	m.ok11(userPut(iam.User{Name: "bob", CreatedAt: schema17Sender}, true))
	if schema := stateSchemaOf(t, m.f); schema >= stateSchema17 {
		t.Fatalf("after entries of schema 11 the state is of schema %d", schema)
	}
	for _, step := range []struct {
		name string
		e    entry
		want error
	}{
		{"a user made with sharing limits", userPut(sharingUser(), true), nil},
		{"64 GiB and a byte", userPut(iam.User{Name: "carol", MaxShareBytes: iam.MaxShareObjectBytes + 1, CreatedAt: schema17Sender}, true), domain.ErrInvalidArgument},
		{"negative bytes", userPut(iam.User{Name: "carol", MaxShareBytes: -1, CreatedAt: schema17Sender}, true), domain.ErrInvalidArgument},
		{"1001 a day", userPut(iam.User{Name: "carol", MaxSharesPerDay: iam.MaxSharesPerDay + 1, CreatedAt: schema17Sender}, true), domain.ErrInvalidArgument},
		{"negative a day", userPut(iam.User{Name: "carol", MaxSharesPerDay: -3, CreatedAt: schema17Sender}, true), domain.ErrInvalidArgument},
		{"bob given the bounds", userPut(iam.User{Name: "bob", MaxShareBytes: iam.MaxShareObjectBytes, MaxSharesPerDay: iam.MaxSharesPerDay, CreatedAt: schema17Sender}, false), nil},
	} {
		r := m.as(entrySchema17, step.e)
		if step.want == nil && r.err != nil || step.want != nil && !errors.Is(r.err, step.want) {
			t.Errorf("%s: %v, want %v", step.name, r.err, step.want)
		}
	}
	if schema := stateSchemaOf(t, m.f); schema != stateSchema17 {
		t.Errorf("after entries of schema 17 the state is of schema %d", schema)
	}
	if bytes, perDay := storedShareLimits(t, m.f, "alice"); bytes != 4<<30 || perDay != 3 {
		t.Errorf("alice's limits are %d, %d", bytes, perDay)
	}
	if bytes, perDay := storedShareLimits(t, m.f, "bob"); bytes != iam.MaxShareObjectBytes || perDay != iam.MaxSharesPerDay {
		t.Errorf("bob's limits are %d, %d", bytes, perDay)
	}
	if bytes, perDay := storedShareLimits(t, m.f, "carol"); bytes != 0 || perDay != 0 {
		t.Errorf("a refused user is stored with limits %d, %d", bytes, perDay)
	}
	// Removed by an entry of an older schema: a user without limits says
	// nothing of 17.
	if r := m.as(entrySchema7, userPut(iam.User{Name: "bob", CreatedAt: schema17Sender}, false)); r.err != nil {
		t.Errorf("bob's limits removed in an entry of schema 7 = %v", r.err)
	}
	if bytes, perDay := storedShareLimits(t, m.f, "bob"); bytes != 0 || perDay != 0 {
		t.Errorf("after the limits were removed bob's are %d, %d", bytes, perDay)
	}
	// An If-Match is judged by the version as stored, limits and all.
	alice := sharingUser()
	without := alice
	without.MaxShareBytes, without.MaxSharesPerDay = 0, 0
	if r := m.as(entrySchema17, entry{Type: cmdPutUser, IAM: &iamCmd{User: userToRecord(alice), IfMatch: without.Version()}}); !errors.Is(r.err, domain.ErrPreconditionFailed) {
		t.Errorf("a change made from the version without the limits = %v, want %v", r.err, domain.ErrPreconditionFailed)
	}
	// What only 17 says, in an entry that claims 16, stops the state
	// machine and changes nothing.
	for name, e := range map[string]entry{
		"a user with sharing limits":             userPut(sharingUser(), false),
		"settings kept only while none are kept": defaultsEntry(share.DefaultSettings()),
	} {
		fresh := newMachine11(t)
		fresh.ok11(userPut(iam.User{Name: "alice", CreatedAt: schema17Sender}, true))
		if r := fresh.raw(entrySchema16, e); !r.fatal || !errors.Is(r.err, domain.ErrUnsupportedFormat) {
			t.Errorf("%s in an entry of schema 16 = %+v, want the state machine to stop", name, r)
		}
		if bytes, perDay := storedShareLimits(t, fresh.f, "alice"); bytes != 0 || perDay != 0 {
			t.Errorf("%s in an entry of schema 16 changed the user: %d, %d", name, bytes, perDay)
		}
	}
}

// TestTheDaysCountIsTheSendersOwnWhereAShareIsApplied: share.create judges
// the day's count by the sender's own limit when the stored user is the
// sender the share names, above or below the global setting; and by the
// global setting for a sender without one, a sender of no record, and one
// whose name is now another user's.
func TestTheDaysCountIsTheSendersOwnWhereAShareIsApplied(t *testing.T) {
	t.Parallel()
	m := newMachine11(t)
	m.at = schema16At
	global := share.DefaultSettings()
	global.MaxSharesPerDay = 2
	settings := sharingSettingsToRecord(global)
	m.as(entrySchema16, shareEntry(cmdPutSharingSettings, shareCmd{Settings: &settings}))
	for _, u := range []iam.User{
		{Name: "alice", MaxSharesPerDay: 3, CreatedAt: schema17Sender},
		{Name: "bob", MaxSharesPerDay: 1, CreatedAt: schema17Sender},
		{Name: "carol", CreatedAt: schema17Sender},
		{Name: "erin", MaxSharesPerDay: 5, CreatedAt: schema17Sender.Add(time.Minute)},
	} {
		if r := m.as(entrySchema17, userPut(u, true)); r.err != nil {
			t.Fatalf("%s: %v", u.Name, r.err)
		}
	}
	made := map[string]int{}
	for round := range 4 {
		m.at = m.at.Add(share.CodeWindow)
		for _, user := range []string{"alice", "bob", "carol", "erin", "frank"} {
			id := fmt.Sprintf("%s-%d", user, round)
			if r := m.as(entrySchema16, issueEntry("c-"+id, user)); r.err != nil {
				t.Fatalf("code %s: %v", id, r.err)
			}
			switch r := m.as(entrySchema16, createEntry(id, user, "c-"+id)); {
			case r.err == nil:
				made[user]++
			case !errors.Is(r.err, domain.ErrTooManyAttempts):
				t.Errorf("share %s = %v", id, r.err)
			}
		}
	}
	for user, want := range map[string]int{"alice": 3, "bob": 1, "carol": 2, "erin": 2, "frank": 2} {
		if made[user] != want {
			t.Errorf("%s made %d shares in a day, want %d", user, made[user], want)
		}
	}
}

// TestSharingDefaultsAreKeptOnlyWhileNoneAreStored: settings kept only while
// none are stored are kept, and audited, once; never over settings stored
// before, and then nothing is audited. Until they are kept a purge judges
// by the retention of schema 16 (90 days); from then on by theirs.
func TestSharingDefaultsAreKeptOnlyWhileNoneAreStored(t *testing.T) {
	t.Parallel()
	ended := func(t *testing.T, m *machine) {
		t.Helper()
		for _, e := range []entry{issueEntry("c1", "alice"), createEntry("s1", "alice", "c1"), stepEntry(cmdShareFailed, "s1")} {
			if r := m.as(entrySchema16, e); r.err != nil {
				t.Fatalf("%s: %v", e.Type, r.err)
			}
		}
	}
	purged := func(t *testing.T, m *machine) int {
		t.Helper()
		r := m.as(entrySchema16, shareEntry(cmdPurgeShares, shareCmd{Limit: 10}))
		if r.err != nil || r.emailShare == nil {
			t.Fatalf("a purge = %+v", r)
		}
		return r.emailShare.Purged
	}

	m := newMachine11(t)
	m.at = schema16At
	ended(t, m)
	m.at = m.at.Add(share.Schema16RecordRetention)
	if n := purged(t, m); n != 1 {
		t.Errorf("without stored settings a share ended 90 days ago is purged %d times, want once", n)
	}

	m = newMachine11(t)
	m.at = schema16At
	r := m.as(entrySchema17, defaultsEntry(share.DefaultSettings()))
	if r.err != nil || r.emailShare == nil || !r.emailShare.Kept || len(r.events) != 1 {
		t.Fatalf("the defaults kept = %+v", r)
	}
	other := share.DefaultSettings()
	other.RecordRetention = 24 * time.Hour
	r = m.as(entrySchema17, defaultsEntry(other))
	if r.err != nil || r.emailShare == nil || r.emailShare.Kept || len(r.events) != 0 {
		t.Errorf("the defaults again = %+v; want them neither kept nor audited", r)
	}
	ended(t, m)
	m.at = m.at.Add(share.Schema16RecordRetention)
	if n := purged(t, m); n != 0 {
		t.Errorf("with the defaults of 120 days a share ended 90 days ago is purged")
	}
	m.at = m.at.Add(share.DefaultRecordRetention - share.Schema16RecordRetention)
	if n := purged(t, m); n != 1 {
		t.Errorf("with the defaults of 120 days a share ended 120 days ago is purged %d times, want once", n)
	}

	// An administrator's settings are never replaced.
	m = newMachine11(t)
	m.at = schema16At
	mine := share.DefaultSettings()
	mine.RecordRetention = 7 * 24 * time.Hour
	settings := sharingSettingsToRecord(mine)
	m.as(entrySchema16, shareEntry(cmdPutSharingSettings, shareCmd{Settings: &settings}))
	if r := m.as(entrySchema17, defaultsEntry(share.DefaultSettings())); r.err != nil || r.emailShare.Kept || len(r.events) != 0 {
		t.Errorf("the defaults over an administrator's settings = %+v", r)
	}
	if err := m.f.view(func(tx *bbolt.Tx) error {
		got, err := readSharingSettings(tx)
		if err == nil && got != mine {
			t.Errorf("an administrator's settings became %+v", got)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	bad := share.DefaultSettings()
	bad.LinkTTL = 0
	if r := m.as(entrySchema17, defaultsEntry(bad)); !errors.Is(r.err, domain.ErrInvalidArgument) {
		t.Errorf("defaults out of their bounds = %v", r.err)
	}
}

// TestTheAnswerOfSchema17CrossesTheWire: whether settings were kept reaches
// the proposer whatever node applied the entry.
func TestTheAnswerOfSchema17CrossesTheWire(t *testing.T) {
	t.Parallel()
	for _, kept := range []bool{true, false} {
		data, err := encodeResult(applyResult{emailShare: &shareAnswer{Kept: kept}})
		if err != nil {
			t.Fatal(err)
		}
		if back, err := decodeResult(data); err != nil || back.emailShare == nil || back.emailShare.Kept != kept {
			t.Errorf("an answer of kept %v decodes as %+v, %v", kept, back.emailShare, err)
		}
	}
}

// TestAStateOfSchema17IsOpenedOnlyByABinaryOfSchema17: the release of
// schema 16 refuses to open a state an entry of 17 was applied to.
func TestAStateOfSchema17IsOpenedOnlyByABinaryOfSchema17(t *testing.T) {
	t.Parallel()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	f, err := openFSMOf(root, entrySchema17)
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{t: t, f: f, at: schema16At}
	m.as(entrySchema17, userPut(sharingUser(), true))
	if err := f.close(); err != nil {
		t.Fatal(err)
	}
	if f, err := openFSMOf(root, entrySchema16); !errors.Is(err, domain.ErrUnsupportedFormat) {
		if f != nil {
			_ = f.close()
		}
		t.Fatalf("the release of schema 16 opens a state of schema 17: %v", err)
	}
	if f, err = openFSM(root); err != nil {
		t.Fatalf("this binary does not open its own state: %v", err)
	}
	_ = f.close()
}

func TestStoreSchema17Contract(t *testing.T) {
	t.Parallel()
	porttest.Schema17Contract(t, func(t *testing.T) (porttest.Schema17, *porttest.Clock) {
		clock := porttest.NewClock(schema16At)
		s := openStoreAt(t, clock)
		return porttest.Schema17{Schema16: s, Users: s}, clock
	})
}

// TestEveryNodeOfAClusterHonoursTheContractOfSchema17: what schema 17
// added, asked of a node that neither leads nor votes, in a cluster whose
// members have all said that they apply it - and nothing newer: they run the
// release of schema 17.
func TestEveryNodeOfAClusterHonoursTheContractOfSchema17(t *testing.T) {
	t.Parallel()
	porttest.Schema17Contract(t, func(t *testing.T) (porttest.Schema17, *porttest.Clock) {
		c := newTestCluster(t)
		clock := porttest.NewClock(schema16At)
		c.clock = clock
		for _, id := range []string{"m1", "m2", "m3", "s4"} {
			c.schema17[id] = true
		}
		c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
		c.register("m1", "m2", "m3", "s4")
		eventually(t, "the node to see every member's version", func() bool {
			level, err := c.store("s4").entryVersion()
			return err == nil && level == entrySchema17
		})
		s := c.store("s4")
		return porttest.Schema17{Schema16: s, Users: s}, clock
	})
}

// TestEveryNodeBelowLevel17RefusesWhatOnlySchema17Says: through a node of
// this release, in a cluster one member of which runs the release of schema
// 16.
func TestEveryNodeBelowLevel17RefusesWhatOnlySchema17Says(t *testing.T) {
	t.Parallel()
	porttest.BelowLevel17Contract(t, func(t *testing.T) porttest.Schema17 {
		c := newTestCluster(t)
		c.schema16["s4"] = true
		c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
		c.register("m1", "m2", "m3", "s4")
		eventually(t, "the node to see every member's version", func() bool {
			level, err := c.store("m2").entryVersion()
			return err == nil && level == entrySchema16
		})
		s := c.store("m2")
		return porttest.Schema17{Schema16: s, Users: s}
	})
}

// nothingOfSchema17 fails the test when a node's log holds an entry of
// schema 17 or its state is of schema 17.
func nothingOfSchema17(t *testing.T, step, id string, s *Store) {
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
			if log.Type == raft.LogCommand && len(log.Data) > 0 && log.Data[0] >= entrySchema17 {
				return fmt.Errorf("entry %d is of schema %d", i, log.Data[0])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("%s: the log of %s: %v", step, id, err)
	}
	if schema := stateSchemaOf(t, s.fsm); schema >= stateSchema17 {
		t.Fatalf("%s: the state of %s is of schema %d", step, id, schema)
	}
}

// TestRollingUpgradeToSchema17: while any member is of the release of schema
// 16, a user with sharing limits and the defaults of sharing are
// unavailable - definitely, and nothing is changed - a user without limits
// and a share are made, and nothing of schema 17 is in the log of any node.
// Once every member has registered schema 17 they are accepted through a
// node that does not lead, the sender's own limit holds, and the state of
// every node is of schema 17.
func TestRollingUpgradeToSchema17(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	clock := porttest.NewClock(schema16At)
	c.clock = clock
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema16[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 16", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema16
		})
	}
	s := c.store("s4")
	if err := s.PutUser(ctx, iam.User{Name: "alice", CreatedAt: schema17Sender}, true, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	settings := share.DefaultSettings()
	settings.MaxSharesPerDay = 1
	if err := s.PutSharingSettings(ctx, settings, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	shares := 0
	refused := func(step, through string) {
		t.Helper()
		store := c.store(through)
		alice, err := store.GetUser(ctx, "alice")
		if err != nil {
			t.Fatal(err)
		}
		limited := alice
		limited.MaxSharesPerDay = 5
		for what, err := range map[string]error{
			"a user given sharing limits": store.ReplaceUser(ctx, limited, alice.Version(), true, audit.Record{}),
			"a user made with them":       store.PutUser(ctx, iam.User{Name: "bob", MaxShareBytes: 1, CreatedAt: schema17Sender}, true, audit.Record{}),
			"the defaults of sharing": func() error {
				_, err := store.StoreSharingDefaults(ctx, share.DefaultSettings(), audit.Record{})
				return err
			}(),
		} {
			var below *ports.BelowLevelError
			if !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown) || !errors.As(err, &below) || below.Needs != ports.Level17 {
				t.Fatalf("%s: %s through %s = %v, want a definite %v", step, what, through, err, domain.ErrUnavailable)
			}
		}
		// A share is made as at 16, held to the global setting.
		shares++
		clock.Advance(24 * time.Hour)
		id := fmt.Sprintf("s%d", shares)
		if _, err := store.IssueShareCode(ctx, codeOf("c-"+id, "alice"), audit.Record{}); err != nil {
			t.Fatalf("%s: a code through %s = %v", step, through, err)
		}
		if _, err := store.CreateShare(ctx, shareOf(id, "alice"), "c-"+id, audit.Record{}); err != nil {
			t.Fatalf("%s: a share through %s = %v", step, through, err)
		}
		for _, id := range nodes {
			nothingOfSchema17(t, step, id, c.store(id))
		}
	}
	refused("every node of schema 16", "s4")
	for i, id := range nodes {
		c.stop(id)
		c.mu.Lock()
		c.schema16[id], c.schema17[id] = false, true
		c.mu.Unlock()
		c.start(id, i < 3)
		c.ready(id)
		c.register(id)
		if i < len(nodes)-1 {
			refused(fmt.Sprintf("%d of %d nodes upgraded", i+1, len(nodes)), id)
		}
	}
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 17", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema17
		})
	}
	s = c.store("s4")
	alice, err := s.GetUser(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	limited := alice
	limited.MaxSharesPerDay = 2
	if err := s.ReplaceUser(ctx, limited, alice.Version(), true, audit.Record{}); err != nil {
		t.Fatalf("a user given sharing limits at level 17 = %v", err)
	}
	clock.Advance(24 * time.Hour)
	for i := range 3 {
		id := fmt.Sprintf("s17-%d", i)
		if _, err := s.IssueShareCode(ctx, codeOf("c-"+id, "alice"), audit.Record{}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CreateShare(ctx, shareOf(id, "alice"), "c-"+id, audit.Record{}); (i < 2) != (err == nil) {
			t.Errorf("share %d of alice's day of 2 = %v", i+1, err)
		}
	}
	if kept, err := s.StoreSharingDefaults(ctx, share.DefaultSettings(), audit.Record{}); err != nil || kept {
		t.Errorf("the defaults over stored settings at level 17 = %v, %v", kept, err)
	}
	for _, id := range nodes {
		store := c.store(id)
		eventually(t, "the state of "+id+" to be of schema 17", func() bool {
			return stateSchemaOf(t, store.fsm) == stateSchema17
		})
		if level, err := store.MetadataLevel(); err != nil || level != ports.Level17 {
			t.Errorf("node %s says level %d, %v", id, level, err)
		}
		if got, err := store.GetUser(ctx, "alice"); err != nil || got.MaxSharesPerDay != 2 {
			t.Errorf("through %s alice is %+v, %v", id, got, err)
		}
	}
}

// TestAMemberThatHasNotRegisteredDoesNotTakeSchema17Back: once the state is
// of schema 17, a member that has not registered runs this release or a
// newer one (the release of schema 16 cannot open the state), and the
// cluster goes on writing schema 17. Every member runs the release of schema
// 17; for schema 18 see TestAMemberThatHasNotRegisteredDoesNotTakeSchema18Back.
func TestAMemberThatHasNotRegisteredDoesNotTakeSchema17Back(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema17[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	store := c.store("m1")
	eventually(t, "m1 to see every member on schema 17", func() bool {
		level, err := store.entryVersion()
		return err == nil && level == entrySchema17
	})
	if err := store.PutUser(ctx, sharingUser(), true, audit.Record{}); err != nil {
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
		if level, err := s.entryVersion(); err != nil || level != entrySchema17 {
			t.Fatalf("with an unregistered member %s writes schema %d, %v", id, level, err)
		}
	}
}
