package raftmeta

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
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
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// Entry schema 18 (PLAN BN.2, BO.3; ADR-0056, ADR-0057): targets scoped to
// sub-buckets, and the audit records of notifications made from the delivery
// report of an acknowledgement.

const schema18File = "schema18.golden.txt"

// schema18At is when the scene of the golden file begins.
var schema18At = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

// scopedTarget is the webhook "hook" scoped to the sub-bucket 2026 of
// "photos" and to the bucket "logs", as a target.put carries it.
func scopedTarget(buckets ...string) entry {
	if len(buckets) == 0 {
		buckets = []string{"photos/2026", "logs"}
	}
	return targetEntry("hook", delivery.KindWebhook, buckets...)
}

// reportAck is an outbox.ack of a target up to a place, with a report of the
// items given.
func reportAck(target string, upto delivery.Seq, mode string, items ...delivery.ReportItem) entry {
	e := ackEntry(target, upto)
	e.AckOutbox.Report = reportToRecord(delivery.AckReport{Node: "m1", Mode: mode, Items: items})
	return e
}

// schema18Scene is a state of schema 17 with the bucket "photos", which
// keeps versions, the webhook "hook" open to it, and its notification rules
// naming the hook for every put.
func schema18Scene(t *testing.T) *machine {
	t.Helper()
	m := newMachine11(t)
	m.at = schema18At
	m.atLevel(entrySchema17, entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "photos", CreatedAt: m.at, CreatedBy: "root"}})
	for _, e := range []entry{
		{Type: cmdSetVersioning, SetVersioning: &versioningCmd{Bucket: "photos", Status: string(bucket.VersioningEnabled)}},
		targetEntry("hook", delivery.KindWebhook, "photos"),
		configEntry("photos", bucket.ConfigNotification, notifyDoc(t, bucket.NotificationRule{ID: "all", Target: "hook", On: []delivery.Event{delivery.EventPut}})),
	} {
		if r := m.atLevel(entrySchema17, e); r.err != nil {
			t.Fatalf("%s: %v", e.Type, r.err)
		}
	}
	return m
}

// put18 puts a version of key in "photos" as a cluster at level 18 writes
// it.
func (m *machine) put18(key string, fill byte) {
	m.t.Helper()
	v := porttest.SampleVersion("photos", key, fill)
	if r := m.atLevel(entrySchema18, entry{Type: cmdPutObject, PutObject: versionToRecord(v)}); r.err != nil {
		m.t.Fatalf("put %s: %v", key, r.err)
	}
}

// schema18Steps are the entries of the golden file in its order, with the
// puts the scene makes between them: the target scoped, two puts - one under
// the sub-bucket, one outside it - then the acknowledgement of the row with
// its report, twice.
type schema18Step struct {
	name string
	// e is the entry, or nil for a put of key.
	e   func(m *machine) entry
	key string
}

func schema18Steps() []schema18Step {
	// The acknowledgement of the one row the puts made; the second is the
	// first made again, once the row was trimmed.
	var seq delivery.Seq
	ack := func(m *machine) entry {
		if rows := storedRows(m.t, m.f); len(rows) == 1 {
			seq = rows[0].Seq
		} else if seq.IsZero() {
			m.t.Fatalf("the scene holds %d rows, want 1", len(rows))
		}
		return reportAck("hook", seq, delivery.ReportEach, delivery.ReportItem{Seq: seq, Attempts: 2, Status: delivery.Status2xx})
	}
	return []schema18Step{
		{name: "target.put of a webhook scoped to a sub-bucket", e: func(*machine) entry { return scopedTarget() }},
		{key: "2026/a.jpg"},
		{key: "2025/b.jpg"},
		{name: "outbox.ack with a delivery report", e: ack},
		{name: "outbox.ack with the same report again", e: ack},
	}
}

// schema18Lines is what the golden file holds: each entry as it is written,
// what each answered, then the target, the rows and the audit records as
// they are stored.
func schema18Lines(t *testing.T) string {
	t.Helper()
	var entries, answers strings.Builder
	m := schema18Scene(t)
	for _, step := range schema18Steps() {
		if step.e == nil {
			m.put18(step.key, 1)
			continue
		}
		e := step.e(m)
		data, err := encodeEntry(e, entrySchema18)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&entries, "entry\t%s\t%s\n", step.name, data[1:])
		r := m.as(entrySchema18, e)
		if r.err != nil {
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
		fmt.Fprintf(&b, "record\ttarget\t%s\n", tx.Bucket(targetsBucket()).Get([]byte("hook")))
		return tx.Bucket(auditBucket()).ForEach(func(key, raw []byte) error {
			fmt.Fprintf(&b, "record\taudit %d\t%s\n", binary.BigEndian.Uint64(key), raw)
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// TestTheEntriesOfSchema18ArePinned: the bytes of every entry schema 18
// added, of what each answered and of the stored target and audit records
// are those of the golden file; each entry needs schema 18 and is written as
// 18 at levels 17 - where it is refused, or held without its report, before
// it is proposed - and 18; the release of schema 17 cannot read one, and an
// acknowledgement with a report that claims an older schema stops this
// binary; a target of whole buckets and an acknowledgement without a report
// are written as before.
func TestTheEntriesOfSchema18ArePinned(t *testing.T) {
	t.Parallel()
	raw, err := fs.ReadFile(os.DirFS("testdata"), schema18File)
	if err != nil {
		t.Fatal(err)
	}
	if got := schema18Lines(t); got != string(raw) {
		t.Errorf("the entries of schema 18 are written as\n%s\nthe golden file says\n%s", got, raw)
	}
	seq := delivery.Seq{Index: 12, Row: 1}
	for name, e := range map[string]entry{
		"a scoped target":                scopedTarget(),
		"an acknowledgement with report": reportAck("hook", seq, delivery.ReportEach, delivery.ReportItem{Seq: seq, Attempts: 1, Status: delivery.Status2xx}),
		"a report in mode failures":      reportAck("hook", seq, delivery.ReportFailures),
	} {
		if got := versionOf(e); got != entrySchema18 {
			t.Errorf("versionOf(%s) = %d, want %d", name, got, entrySchema18)
		}
		if _, schema := written(e, entrySchema18); schema != entrySchema18 {
			t.Errorf("%s is written as schema %d at level 18", name, schema)
		}
		data, err := encodeEntry(e, entrySchema18)
		if err != nil {
			t.Fatal(err)
		}
		back, err := decodeEntry(data, entrySchema18)
		if err != nil || !reflect.DeepEqual(back, e) {
			t.Errorf("%s decodes as %+v, %v", name, back, err)
		}
		if _, err := decodeEntry(data, entrySchema17); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("the release of schema 17 reads %s: %v", name, err)
		}
	}
	// At level 17 a scoped target needs 18, and an acknowledgement is held
	// without its report.
	if held, schema := written(scopedTarget(), entrySchema17); schema != entrySchema18 || held.PutTarget == nil {
		t.Errorf("a scoped target at level 17 is written as schema %d", schema)
	}
	ack := reportAck("hook", seq, delivery.ReportEach, delivery.ReportItem{Seq: seq, Attempts: 1, Status: delivery.Status2xx})
	if held, schema := written(ack, entrySchema17); held.AckOutbox.Report != nil || schema != entrySchema5 {
		t.Errorf("an acknowledgement at level 17 is written as schema %d with report %+v", schema, held.AckOutbox.Report)
	}
	if ack.AckOutbox.Report == nil {
		t.Error("written changed the caller's entry")
	}
	// A report in an entry that claims an older schema stops this binary.
	for _, claimed := range []byte{entrySchema5, entrySchema11, entrySchema17} {
		old, err := encodeEntry(ack, claimed)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := decodeEntry(old, entrySchema18); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("this binary reads a report in an entry that claims schema %d: %v", claimed, err)
		}
	}
	// What schema 17 and before said is written as before.
	for name, test := range map[string]struct {
		e    entry
		want byte
	}{
		"a target of whole buckets":              {targetEntry("hook", delivery.KindWebhook, "photos", "logs-*"), entrySchema5},
		"an acknowledgement without a report":    {ackEntry("hook", seq), entrySchema5},
		"a target put only as it was read":       {entry{Type: cmdPutTarget, PutTarget: &targetCmd{Target: targetToRecord(porttest.SampleTarget("hook", delivery.KindWebhook)), Read: &targetReadRecord{Absent: true}}}, entrySchema8},
		"an acknowledgement of the audit trail":  {entry{Type: cmdAckOutbox, AckOutbox: &ackOutboxCmd{Target: "hook", Upto: seq.String(), AuditUpto: 9}}, entrySchema5},
		"a target with a pattern but no slash":   {targetEntry("hook", delivery.KindWebhook, "photos-*"), entrySchema5},
		"another deployment of a pattern":        {targetEntry("site-b", delivery.KindS3, "*"), entrySchema5},
		"a target with a slash in no list entry": {targetEntry("hook", delivery.KindNATS), entrySchema5},
	} {
		if got := versionOf(test.e); got != test.want {
			t.Errorf("versionOf(%s) = %d, want %d", name, got, test.want)
		}
	}
	// A put, a completion and a sub-bucket of the first level are written
	// in the cluster's schema: the first of them makes the state schema 18.
	put := entry{Type: cmdPutObject, PutObject: versionToRecord(porttest.SampleVersion("photos", "a.jpg", 1))}
	for level, want := range map[byte]byte{entrySchema16: entrySchema16, entrySchema17: entrySchema17, entrySchema18: entrySchema18} {
		for _, e := range []entry{put, subPut("a")} {
			if _, schema := written(e, level); schema != want {
				t.Errorf("%s is written as schema %d at level %d, want %d", e.Type, schema, level, want)
			}
		}
	}
}

// TestTheGoldenFilesOfSchema17AndBeforeAreUnchanged: the entries of schemas
// 7 to 17 are written, answered and stored as they were.
func TestTheGoldenFilesOfSchema17AndBeforeAreUnchanged(t *testing.T) {
	t.Parallel()
	for file, lines := range map[string]func(*testing.T) string{
		schema7File: schema7Lines, schema8File: schema8Lines, schema10File: schema10Lines, schema11File: schema11Lines,
		schema12File: schema12Lines, schema13File: schema13Lines, schema14File: schema14Lines, schema15File: schema15Lines,
		schema16File: schema16Lines, schema17File: schema17Lines,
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

// schema18Frozen is the SHA-256 of testdata/schema18.golden.txt as it stood
// when schema 18 was announced (PLAN BN.2).
const schema18Frozen = "844af0b3dd9a7ee49d57694a4887eb50c6c6fcad8aa9ef7840e9f9ebd55d4de1"

// TestTheGoldenFileOfSchema18IsFrozen: the file that pins the entries, the
// answers and the stored records of schema 18 is the bytes it was when
// schema 18 was announced. A change is a change of what two releases write:
// it needs a schema 19, with its ADR, its migration and its upgrade test -
// not a new sum here.
func TestTheGoldenFileOfSchema18IsFrozen(t *testing.T) {
	t.Parallel()
	content, err := fs.ReadFile(os.DirFS("testdata"), schema18File)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(content); hex.EncodeToString(sum[:]) != schema18Frozen {
		t.Errorf("testdata/%s was changed (SHA-256 %x): the bytes of schema 18 are frozen since it was announced, and a change of them needs a schema 19", schema18File, sum)
	}
}

// notificationTrail returns the audit records of notifications a state
// holds, in their order.
func notificationTrail(t *testing.T, f *fsm) []audit.Record {
	t.Helper()
	var out []audit.Record
	if err := f.view(func(tx *bbolt.Tx) error {
		return tx.Bucket(auditBucket()).ForEach(func(_, raw []byte) error {
			var r auditRecord
			if err := json.Unmarshal(raw, &r); err != nil {
				return err
			}
			if strings.HasPrefix(r.Action, "notification:") {
				out = append(out, r.toDomain())
			}
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestAScopedTargetBelowSchema18IsRefusedAsTheReleaseOf17RefusesIt: a
// target that lists an entry with a slash, in an entry below schema 18, is
// refused where it is applied - as the release of schema 17 refuses it -
// and changes nothing; in an entry of 18 it is kept, and makes the state
// schema 18. Another deployment never lists a sub-bucket.
func TestAScopedTargetBelowSchema18IsRefusedAsTheReleaseOf17RefusesIt(t *testing.T) {
	t.Parallel()
	m := schema18Scene(t)
	for _, schema := range []byte{entrySchema5, entrySchema8, entrySchema17} {
		for _, buckets := range [][]string{{"photos/2026"}, {"photos", "photos/"}, {"logs", "a/b/c"}} {
			// The schema of the state may rise with the entry; the target
			// is not changed.
			if r := m.as(schema, scopedTarget(buckets...)); !errors.Is(r.err, domain.ErrInvalidArgument) || len(r.events) != 0 {
				t.Errorf("%v in an entry of schema %d = %v, %d events", buckets, schema, r.err, len(r.events))
			}
			if got := storedTargets(t, m.f)["hook"].Buckets; !slices.Equal(got, []string{"photos"}) {
				t.Fatalf("%v in an entry of schema %d left the target with %v", buckets, schema, got)
			}
		}
	}
	if schema := stateSchemaOf(t, m.f); schema >= stateSchema18 {
		t.Fatalf("refused entries made the state schema %d", schema)
	}
	if r := m.as(entrySchema18, targetEntry("site-b", delivery.KindS3, "photos/2026")); !errors.Is(r.err, domain.ErrInvalidArgument) {
		t.Errorf("another deployment of a sub-bucket = %v", r.err)
	}
	m.refused("an entry with a slash that names no sub-bucket", entrySchema18, scopedTarget("photos/2026/"), domain.ErrInvalidArgument)
	if r := m.as(entrySchema18, scopedTarget()); r.err != nil {
		t.Fatalf("a scoped target in an entry of schema 18 = %v", r.err)
	}
	if got := storedTargets(t, m.f)["hook"].Buckets; !slices.Equal(got, []string{"photos/2026", "logs"}) {
		t.Errorf("the target is stored with %v", got)
	}
	if schema := stateSchemaOf(t, m.f); schema != stateSchema18 {
		t.Errorf("after an entry of schema 18 the state is of schema %d", schema)
	}
	// Narrowed while the bucket's document names it: kept, for an entry of
	// a sub-bucket admits its bucket (ADR-0056 item 13); moved to another
	// bucket: refused.
	if r := m.as(entrySchema18, scopedTarget("photos/2026/june")); r.err != nil {
		t.Errorf("a narrowing to a deeper sub-bucket = %v", r.err)
	}
	m.refused("a target scoped away from the bucket that names it", entrySchema18, scopedTarget("logs/2026"), domain.ErrEntityInUse)
	// Below 18 the same target of whole buckets is taken.
	if r := m.as(entrySchema17, targetEntry("bus", delivery.KindNATS, "photos")); r.err != nil {
		t.Errorf("a target of whole buckets in an entry of schema 17 = %v", r.err)
	}
}

// TestAScopedTargetIsToldOfTheKeysUnderItsSubBuckets: in a state of schema
// 18 the row of a change goes to a scoped target only for a key under one of
// its sub-buckets; a target of the whole bucket is told of every change; and
// a row is told to nobody when no target of its rules admits the key.
func TestAScopedTargetIsToldOfTheKeysUnderItsSubBuckets(t *testing.T) {
	t.Parallel()
	m := schema18Scene(t)
	for _, e := range []entry{
		targetEntry("bus", delivery.KindNATS, "photos"),
		configEntry("photos", bucket.ConfigNotification, notifyDoc(t,
			bucket.NotificationRule{ID: "all", Target: "hook", On: []delivery.Event{delivery.EventPut}},
			bucket.NotificationRule{ID: "bus", Target: "bus", On: []delivery.Event{delivery.EventPut}},
		)),
	} {
		if r := m.atLevel(entrySchema17, e); r.err != nil {
			t.Fatalf("%s: %v", e.Type, r.err)
		}
	}
	// Before the state is schema 18 the rows are those of schema 17.
	m.atLevel(entrySchema17, entry{Type: cmdPutObject, PutObject: versionToRecord(porttest.SampleVersion("photos", "early.jpg", 1))})
	if got := told(storedRows(t, m.f)); got != "put early.jpg>n:bus,n:hook" {
		t.Fatalf("at schema 17 the rows are %s", got)
	}
	if r := m.as(entrySchema18, scopedTarget("photos/2026", "photos/a/b")); r.err != nil {
		t.Fatal(r.err)
	}
	for i, key := range []string{"2026/x.jpg", "2026", "2026x/y.jpg", "a/b/c/d.jpg", "a/bc/e.jpg", "other.jpg"} {
		m.put18(key, byte(i+2))
	}
	want := "put early.jpg>n:bus,n:hook; put 2026/x.jpg>n:bus,n:hook; put 2026>n:bus; put 2026x/y.jpg>n:bus; put a/b/c/d.jpg>n:bus,n:hook; put a/bc/e.jpg>n:bus; put other.jpg>n:bus"
	if got := told(storedRows(t, m.f)); got != want {
		t.Errorf("the rows are\n%s\nwant\n%s", got, want)
	}
	// A rule of the hook alone, for a key outside its sub-buckets, appends
	// no row at all.
	if r := m.as(entrySchema18, configEntry("photos", bucket.ConfigNotification, notifyDoc(t, bucket.NotificationRule{ID: "all", Target: "hook", On: []delivery.Event{delivery.EventPut}}))); r.err != nil {
		t.Fatal(r.err)
	}
	before := len(storedRows(t, m.f))
	m.put18("elsewhere.jpg", 9)
	if after := len(storedRows(t, m.f)); after != before {
		t.Errorf("a change no target admits appended %d rows", after-before)
	}
}

// TestEachNotificationAcknowledgedIsRecordedOnce: the records an
// acknowledgement with a report appends are those of the items in (acked,
// upto] that are rows of the target as a notification - or rows dropped -
// each once, whatever is acknowledged again; in mode failures those not
// delivered; none for another deployment, and a report that cannot be
// applied refuses the acknowledgement whole.
func TestEachNotificationAcknowledgedIsRecordedOnce(t *testing.T) {
	t.Parallel()
	m := schema18Scene(t)
	if r := m.as(entrySchema18, targetEntry("site-b", delivery.KindS3, "photos")); r.err != nil {
		t.Fatal(r.err)
	}
	for i := range 5 {
		m.put18(fmt.Sprintf("k%d", i), byte(i+1))
	}
	rows := storedRows(t, m.f)
	if len(rows) != 5 {
		t.Fatalf("%d rows", len(rows))
	}
	item := func(i, attempts int, class delivery.Class, status string) delivery.ReportItem {
		return delivery.ReportItem{Seq: rows[i].Seq, Attempts: attempts, Class: class, Status: status}
	}
	cursorBefore := storedCursors(t, m.f)["hook"]
	m.refused("a report of no node", entrySchema18, func() entry {
		e := reportAck("hook", rows[1].Seq, delivery.ReportEach, item(0, 1, "", delivery.Status2xx))
		e.AckOutbox.Report.Node = ""
		return e
	}(), domain.ErrInvalidArgument)
	m.refused("a report whose places do not increase", entrySchema18,
		reportAck("hook", rows[1].Seq, delivery.ReportEach, item(1, 1, "", delivery.Status2xx), item(0, 1, "", delivery.Status2xx)), domain.ErrInvalidArgument)
	m.refused("a report of a place that is none", entrySchema18, func() entry {
		e := reportAck("hook", rows[1].Seq, delivery.ReportEach, item(0, 1, "", delivery.Status2xx))
		e.AckOutbox.Report.Items[0].Seq = "nowhere"
		return e
	}(), domain.ErrInvalidArgument)
	if got := storedCursors(t, m.f)["hook"]; got != cursorBefore {
		t.Fatalf("a refused acknowledgement moved the cursor to %+v", got)
	}

	// The first two, and an item beyond upto that is not recorded yet.
	r := m.as(entrySchema18, reportAck("hook", rows[1].Seq, delivery.ReportEach,
		item(0, 1, "", delivery.Status2xx), item(1, 4, delivery.ClassRejected, delivery.Status4xx), item(2, 1, "", delivery.Status2xx)))
	if r.err != nil || len(r.events) != 2 {
		t.Fatalf("the first acknowledgement = %v, %d events", r.err, len(r.events))
	}
	trail := notificationTrail(t, m.f)
	if len(trail) != 2 || trail[0].Action != delivery.ActionNotificationDelivered || trail[1].Action != delivery.ActionNotificationRefused ||
		trail[0].Details["key"] != "k0" || trail[1].Details["attempts"] != "4" || !trail[0].Time.Equal(m.at) {
		t.Fatalf("the trail is %+v", trail)
	}
	// Made again by a new leader, and behind: nothing.
	for _, upto := range []int{1, 0} {
		if r := m.as(entrySchema18, reportAck("hook", rows[upto].Seq, delivery.ReportEach, item(0, 1, "", delivery.Status2xx), item(1, 1, "", delivery.Status2xx))); r.err != nil || len(r.events) != 0 {
			t.Errorf("an acknowledgement up to %d made again = %v, %d events", upto, r.err, len(r.events))
		}
	}
	// In mode failures the delivered are left out.
	if r := m.as(entrySchema18, reportAck("hook", rows[3].Seq, delivery.ReportFailures,
		item(2, 1, "", delivery.Status2xx), item(3, 9, delivery.ClassSSEC, ""))); r.err != nil || len(r.events) != 1 {
		t.Errorf("an acknowledgement in mode failures = %v, %d events", r.err, len(r.events))
	}
	// Another deployment: its rows are of replication, never recorded.
	if r := m.as(entrySchema18, reportAck("site-b", rows[4].Seq, delivery.ReportEach, item(4, 1, "", delivery.Status2xx))); r.err != nil || len(r.events) != 0 {
		t.Errorf("an acknowledgement of another deployment with a report = %v, %d events", r.err, len(r.events))
	}
	// A place in (acked, upto] that is no row - dropped at the bound - is
	// recorded as such, without bucket or key.
	gone := delivery.Seq{Index: rows[3].Seq.Index, Row: 7}
	if r := m.as(entrySchema18, reportAck("hook", rows[4].Seq, delivery.ReportEach, delivery.ReportItem{Seq: gone, Attempts: 1, Class: delivery.ClassTimeout}, item(4, 1, "", delivery.Status2xx))); r.err != nil {
		t.Fatal(r.err)
	}
	trail = notificationTrail(t, m.f)
	if len(trail) != 5 {
		t.Fatalf("%d records in all, want 5: %+v", len(trail), trail)
	}
	last := trail[len(trail)-2]
	if last.Action != delivery.ActionNotificationFailed || last.Details["row"] != "dropped" || last.Details["key"] != "" || last.Details["bucket"] != "" {
		t.Errorf("the record of a row that is gone = %+v", last)
	}
	for _, r := range trail {
		if err := r.Validate(); err != nil {
			t.Errorf("a record of the trail is not valid: %v", err)
		}
		for key, value := range r.Details {
			if strings.Contains(value, "sealed") || key == "path" || key == "subject" {
				t.Errorf("a record holds %s=%s", key, value)
			}
		}
	}
}

// chance is a sequence of numbers drawn from a seed (Knuth's MMIX linear
// congruential generator, which wraps as Go's int does): the same seed, the
// same history. It chooses what a property test does, and nothing that must
// not be guessed.
type chance struct{ state int }

// IntN returns a number from 0 up to n, n above zero, from the high bits of
// the state, which are the ones that vary.
func (c *chance) IntN(n int) int {
	c.state = c.state*6364136223846793005 + 1442695040888963407
	return (c.state >> 33 & 0x3fffffff) % n
}

// TestNotificationsAreRecordedOnceWhateverIsAcknowledged: a random history
// of reports and acknowledgements - repeated, behind, beyond, in both modes -
// records each row that is the hook's once at most, and exactly the rows the
// cursor passed with a report that named them.
func TestNotificationsAreRecordedOnceWhateverIsAcknowledged(t *testing.T) {
	t.Parallel()
	for seed := range 12 {
		rng := &chance{state: seed*7919 + 18}
		m := schema18Scene(t)
		for i := range 40 {
			m.put18(fmt.Sprintf("k%02d", i), byte(i+1))
		}
		rows := storedRows(t, m.f)
		want := map[string]int{}
		acked := storedCursors(t, m.f)["hook"].Acked
		for range 60 {
			upto := rows[rng.IntN(len(rows))].Seq
			mode := delivery.ReportEach
			if rng.IntN(4) == 0 {
				mode = delivery.ReportFailures
			}
			var items []delivery.ReportItem
			for _, row := range rows {
				if rng.IntN(3) == 0 {
					class := delivery.ClassNone
					if rng.IntN(3) == 0 {
						class = delivery.ClassRejected
					}
					items = append(items, delivery.ReportItem{Seq: row.Seq, Attempts: 1 + rng.IntN(3), Class: class})
				}
			}
			for _, it := range items {
				if it.Seq.After(acked) && !it.Seq.After(upto) && (mode == delivery.ReportEach || it.Class != delivery.ClassNone) {
					want[it.Seq.String()]++
				}
			}
			if r := m.as(entrySchema18, reportAck("hook", upto, mode, items...)); r.err != nil {
				t.Fatalf("seed %d: %v", seed, r.err)
			}
			if upto.After(acked) {
				acked = upto
			}
		}
		got := map[string]int{}
		for _, r := range notificationTrail(t, m.f) {
			got[r.Details["event_id"]]++
		}
		if !maps.Equal(got, want) {
			t.Fatalf("seed %d: recorded %v, want %v", seed, got, want)
		}
		for id, n := range got {
			if n != 1 {
				t.Errorf("seed %d: %s recorded %d times", seed, id, n)
			}
		}
	}
}

// TestEveryMemberComputesTheSameTrail: three state machines that apply the
// same log of schema 18 hold the same audit records, byte for byte, hashes
// and all: the time of a record is the entry's.
func TestEveryMemberComputesTheSameTrail(t *testing.T) {
	t.Parallel()
	var logs [][]byte
	m := schema18Scene(t)
	record := func(e entry) {
		m.index++
		m.at = m.at.Add(time.Second)
		e.At = m.at
		data, err := encodeEntry(e, max(writtenAt(e, versionOf(e), entrySchema18), entrySchemaTimed))
		if err != nil {
			t.Fatal(err)
		}
		logs = append(logs, data)
	}
	record(scopedTarget())
	for i := range 3 {
		record(entry{Type: cmdPutObject, PutObject: versionToRecord(porttest.SampleVersion("photos", fmt.Sprintf("2026/%d", i), byte(i+1)))})
	}
	members := make([]*machine, 3)
	for i := range members {
		members[i] = schema18Scene(t)
		for _, data := range logs {
			members[i].index++
			if r := result(t, members[i].f.Apply(&raft.Log{Index: members[i].index, Type: raft.LogCommand, Data: data})); r.err != nil {
				t.Fatal(r.err)
			}
		}
	}
	rows := storedRows(t, members[0].f)
	ack := reportAck("hook", rows[2].Seq, delivery.ReportEach,
		delivery.ReportItem{Seq: rows[0].Seq, Attempts: 1, Status: delivery.Status2xx},
		delivery.ReportItem{Seq: rows[1].Seq, Attempts: 2, Class: delivery.ClassServer, Status: delivery.Status5xx},
		delivery.ReportItem{Seq: rows[2].Seq, Attempts: 1, Status: delivery.Status2xx})
	ack.At = members[0].at.Add(time.Hour)
	data, err := encodeEntry(ack, entrySchema18)
	if err != nil {
		t.Fatal(err)
	}
	var trails []map[string]string
	for _, member := range members {
		member.index++
		if r := result(t, member.f.Apply(&raft.Log{Index: member.index, Type: raft.LogCommand, Data: data})); r.err != nil {
			t.Fatal(r.err)
		}
		trails = append(trails, rawStateOf(rawState(t, member.f, auditBucket()), auditBucket()))
	}
	if len(trails[0]) == 0 {
		t.Fatal("no record was written")
	}
	for i := 1; i < len(trails); i++ {
		if !maps.Equal(trails[0], trails[i]) {
			t.Errorf("member %d holds another trail than member 0", i)
		}
	}
}

// TestAStateOfSchema18IsOpenedOnlyByABinaryOfSchema18: the release of
// schema 17 refuses to open a state an entry of 18 was applied to.
func TestAStateOfSchema18IsOpenedOnlyByABinaryOfSchema18(t *testing.T) {
	t.Parallel()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	f, err := openFSMOf(root, entrySchema18)
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{t: t, f: f, at: schema18At}
	m.as(entrySchema18, scopedTarget("photos/2026"))
	if err := f.close(); err != nil {
		t.Fatal(err)
	}
	if f, err := openFSMOf(root, entrySchema17); !errors.Is(err, domain.ErrUnsupportedFormat) {
		if f != nil {
			_ = f.close()
		}
		t.Fatalf("the release of schema 17 opens a state of schema 18: %v", err)
	}
	if f, err = openFSM(root); err != nil {
		t.Fatalf("this binary does not open its own state: %v", err)
	}
	_ = f.close()
}

// schema18Store is a store as the contract of schema 18 asks it, with the
// reads of the outbox and the trail made once it has caught up.
type schema18Store struct{ caughtUp }

func TestStoreSchema18Contract(t *testing.T) {
	t.Parallel()
	porttest.Schema18Contract(t, func(t *testing.T) porttest.Schema18 { return openStore(t, t.TempDir()) })
}

// TestEveryNodeOfAClusterHonoursTheContractOfSchema18: what schema 18
// added, asked of a node that neither leads nor votes, in a cluster whose
// members have all said that they apply it - and nothing newer: they run the
// release of schema 18.
func TestEveryNodeOfAClusterHonoursTheContractOfSchema18(t *testing.T) {
	t.Parallel()
	porttest.Schema18Contract(t, func(t *testing.T) porttest.Schema18 {
		c := newTestCluster(t)
		for _, id := range []string{"m1", "m2", "m3", "s4"} {
			c.schema18[id] = true
		}
		c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
		c.register("m1", "m2", "m3", "s4")
		eventually(t, "the node to see every member's version", func() bool {
			level, err := c.store("s4").entryVersion()
			return err == nil && level == entrySchema18
		})
		return schema18Store{caughtUp{c.store("s4")}}
	})
}

// TestEveryNodeBelowLevel18RefusesWhatOnlySchema18Says: through a node of
// this release, in a cluster one member of which runs the release of schema
// 17.
func TestEveryNodeBelowLevel18RefusesWhatOnlySchema18Says(t *testing.T) {
	t.Parallel()
	porttest.BelowLevel18Contract(t, func(t *testing.T) porttest.Schema18 {
		c := newTestCluster(t)
		c.schema17["s4"] = true
		c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
		c.register("m1", "m2", "m3", "s4")
		eventually(t, "the node to see every member's version", func() bool {
			level, err := c.store("m2").entryVersion()
			return err == nil && level == entrySchema17
		})
		return schema18Store{caughtUp{c.store("m2")}}
	})
}

// nothingOfSchema18 fails the test when a node's log holds an entry of
// schema 18 or its state is of schema 18.
func nothingOfSchema18(t *testing.T, step, id string, s *Store) {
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
			if log.Type == raft.LogCommand && len(log.Data) > 0 && log.Data[0] >= entrySchema18 {
				return fmt.Errorf("entry %d is of schema %d", i, log.Data[0])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("%s: the log of %s: %v", step, id, err)
	}
	if schema := stateSchemaOf(t, s.fsm); schema >= stateSchema18 {
		t.Fatalf("%s: the state of %s is of schema %d", step, id, schema)
	}
}

// TestRollingUpgradeToSchema18: while any member is of the release of schema
// 17, a scoped target is unavailable - definitely, and nothing is changed -
// an acknowledgement with a report is made without it and records nothing,
// and nothing of schema 18 is in the log of any node. Once every member has
// registered schema 18, a scoped target is accepted through a node that does
// not lead, an acknowledgement records its notifications, every node holds
// the same trail, and the state of every node is of schema 18.
func TestRollingUpgradeToSchema18(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	clock := porttest.NewClock(schema18At)
	c.clock = clock
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema17[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 17", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema17
		})
	}
	s := c.store("s4")
	if err := s.CreateBucket(ctx, bucket.Bucket{Name: "photos", CreatedAt: schema18At}); err != nil {
		t.Fatal(err)
	}
	hook := porttest.SampleTarget("hook", delivery.KindWebhook)
	hook.Buckets = []string{"photos"}
	if err := s.PutTarget(ctx, hook, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	document := notifyDoc(t, bucket.NotificationRule{ID: "all", Target: "hook", On: []delivery.Event{delivery.EventPut}})
	if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigNotification, document); err != nil {
		t.Fatal(err)
	}
	var puts byte
	ackOne := func(store *Store) (ports.AckResult, delivery.Seq) {
		t.Helper()
		puts++
		if _, err := store.PutVersion(ctx, porttest.SampleVersion("photos", fmt.Sprintf("2026/%d.jpg", puts), puts)); err != nil {
			t.Fatal(err)
		}
		items, _, err := store.ReadOutbox(ctx, "hook", delivery.Seq{}, delivery.MaxOutboxRead)
		if err != nil || len(items) == 0 {
			t.Fatalf("ReadOutbox = %v, %v", items, err)
		}
		last := items[len(items)-1].Seq
		report := &delivery.AckReport{Node: "m1", Mode: delivery.ReportEach}
		for _, item := range items {
			report.Items = append(report.Items, delivery.ReportItem{Seq: item.Seq, Attempts: 1, Status: delivery.Status2xx})
		}
		acked, err := store.AckOutbox(ctx, "hook", last, 0, nil, report)
		if err != nil {
			t.Fatalf("AckOutbox: %v", err)
		}
		return acked, last
	}
	refused := func(step, through string) {
		t.Helper()
		store := c.store(through)
		scoped := hook
		scoped.Buckets = []string{"photos/2026"}
		var below *ports.BelowLevelError
		if err := store.PutTarget(ctx, scoped, audit.Record{}); !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown) || !errors.As(err, &below) || below.Needs != ports.Level18 {
			t.Fatalf("%s: a scoped target through %s = %v, want a definite %v", step, through, err, domain.ErrUnavailable)
		}
		if acked, _ := ackOne(store); acked.Recorded {
			t.Fatalf("%s: a report through %s was recorded", step, through)
		}
		for _, id := range nodes {
			nothingOfSchema18(t, step, id, c.store(id))
		}
	}
	refused("every node of schema 17", "s4")
	for i, id := range nodes {
		c.stop(id)
		c.mu.Lock()
		c.schema17[id], c.schema18[id] = false, true
		c.mu.Unlock()
		c.start(id, i < 3)
		c.ready(id)
		c.register(id)
		if i < len(nodes)-1 {
			refused(fmt.Sprintf("%d of %d nodes upgraded", i+1, len(nodes)), id)
		}
	}
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 18", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema18
		})
	}
	s = c.store("s4")
	scoped := hook
	scoped.Buckets = []string{"photos/2026"}
	if err := s.PutTarget(ctx, scoped, audit.Record{}); err != nil {
		t.Fatalf("a scoped target at level 18 = %v", err)
	}
	acked, last := ackOne(s)
	if !acked.Recorded {
		t.Fatal("a report at level 18 was not recorded")
	}
	var reference map[string]string
	for _, id := range nodes {
		store := c.store(id)
		eventually(t, "the state of "+id+" to be of schema 18 and hold the record", func() bool {
			if stateSchemaOf(t, store.fsm) != stateSchema18 {
				return false
			}
			records := notificationTrail(t, store.fsm)
			return len(records) == 1 && records[0].Details["event_id"] == last.String()
		})
		if level, err := store.MetadataLevel(); err != nil || level != ports.Level18 {
			t.Errorf("node %s says level %d, %v", id, level, err)
		}
		trail := rawStateOf(rawState(t, store.fsm, auditBucket()), auditBucket())
		if reference == nil {
			reference = trail
		} else if !maps.Equal(reference, trail) {
			t.Errorf("node %s holds another trail", id)
		}
	}
}

// TestAMemberThatHasNotRegisteredDoesNotTakeSchema18Back: once the state is
// of schema 18, a member that has not registered runs this release or a
// newer one (the release of schema 17 cannot open the state), and the
// cluster goes on writing schema 18. Every member runs the release of schema
// 18; for schema 19 see TestAMemberThatHasNotRegisteredDoesNotTakeSchema19Back.
func TestAMemberThatHasNotRegisteredDoesNotTakeSchema18Back(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema18[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	store := c.store("m1")
	eventually(t, "m1 to see every member on schema 18", func() bool {
		level, err := store.entryVersion()
		return err == nil && level == entrySchema18
	})
	if err := store.CreateBucket(ctx, bucket.Bucket{Name: "photos", CreatedAt: schema18At}); err != nil {
		t.Fatal(err)
	}
	scoped := porttest.SampleTarget("hook", delivery.KindWebhook)
	scoped.Buckets = []string{"photos/2026"}
	if err := store.PutTarget(ctx, scoped, audit.Record{}); err != nil {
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
		if level, err := s.entryVersion(); err != nil || level != entrySchema18 {
			t.Fatalf("with an unregistered member %s writes schema %d, %v", id, level, err)
		}
	}
}

// TestAReportHeldBackByTheLeaderIsNotRecorded: a node that does not lead may
// believe the cluster at level 18 a moment before its leader does. Its
// acknowledgement with a report is refused for its schema, and sent again
// without the report (heldTo): the cursor moves, nothing is recorded, and
// the answer says so - Recorded false - so the worker keeps nothing back
// as written to the trail.
func TestAReportHeldBackByTheLeaderIsNotRecorded(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	c.clock = porttest.NewClock(schema18At)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema18[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	store := c.store("s4")
	eventually(t, "s4 to see every member on schema 18", func() bool {
		level, err := store.entryVersion()
		return err == nil && level == entrySchema18
	})
	if err := store.CreateBucket(ctx, bucket.Bucket{Name: "photos", CreatedAt: schema18At}); err != nil {
		t.Fatal(err)
	}
	hook := porttest.SampleTarget("hook", delivery.KindWebhook)
	hook.Buckets = []string{"photos"}
	if err := store.PutTarget(ctx, hook, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	document := notifyDoc(t, bucket.NotificationRule{ID: "all", Target: "hook", On: []delivery.Event{delivery.EventPut}})
	if err := store.SetBucketConfig(ctx, "photos", bucket.ConfigNotification, document); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutVersion(ctx, porttest.SampleVersion("photos", "a.jpg", 1)); err != nil {
		t.Fatal(err)
	}
	items, _, err := store.ReadOutbox(ctx, "hook", delivery.Seq{}, delivery.MaxOutboxRead)
	if err != nil || len(items) != 1 {
		t.Fatalf("ReadOutbox = %v, %v", items, err)
	}
	before, err := store.LatestAuditSequence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// From here on s4 believes the cluster at 18, and its leader says 17.
	behind := &behindLeader{LeaderClient: store.leader, level: entrySchema17}
	store.leader = behind
	report := &delivery.AckReport{Node: "m1", Mode: delivery.ReportEach, Items: []delivery.ReportItem{
		{Seq: items[0].Seq, Attempts: 1, Status: delivery.Status2xx},
	}}
	acked, err := store.AckOutbox(ctx, "hook", items[0].Seq, 0, nil, report)
	if err != nil || acked.Recorded {
		t.Fatalf("AckOutbox through a node behind its leader = %+v, %v; want it made, and not recorded", acked, err)
	}
	if got := behind.proposed(); len(got) != 2 || got[0] != entrySchema18 || got[1] > entrySchema17 {
		t.Errorf("the acknowledgement was proposed in the schemas %v, want 18 and then one the leader takes", got)
	}
	left, _, err := store.ReadOutbox(ctx, "hook", delivery.Seq{}, delivery.MaxOutboxRead)
	if err != nil || len(left) != 0 {
		t.Errorf("after the acknowledgement the outbox holds %v, %v; want nothing", left, err)
	}
	after, err := store.LatestAuditSequence(ctx)
	if err != nil || after != before {
		t.Errorf("the trail went from %d to %d (%v): a report held back was recorded", before, after, err)
	}
}
