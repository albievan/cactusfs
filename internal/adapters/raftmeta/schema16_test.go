package raftmeta

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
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
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/domain/share"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// Entry schema 16 (PLAN AT.7, ADR-0051): files sent by email.

const schema16File = "schema16.golden.txt"

// schema16At is the time of the golden file's entries.
var schema16At = time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

// shareObject is the object version the entries of the tests share.
var shareObject = share.ObjectRef{Bucket: "photos", Key: "2026/report.pdf", VersionID: "null"}

// sharePackage is the package the golden file's shares are packed with.
func sharePackage(n byte) *sharePackageRecord {
	return &sharePackageRecord{
		DataID: object.ID{0xa0, n}.String(),
		Layout: layoutRecord{DataShards: 2, ParityShards: 2, StripeSize: 65536, StoredSize: 1100, Shards: []shardRecord{
			{DriveID: "d1", Size: 32768}, {DriveID: "d2", Size: 32768}, {DriveID: "d3", Size: 32768}, {DriveID: "d4", Size: 32768},
		}},
		Encryption:  encryptionRecord{Scheme: object.StreamSchemeV1, KMSKeyID: "cactusfs-sse", WrappedKey: []byte("wrapped"), NoncePrefix: []byte{1, 2, 3, 4}, SegmentSize: 65536},
		ArchiveSize: 1024,
	}
}

// codeOf is a code request of user for the tests' object version.
func codeOf(id, user string) share.CodeRequest {
	return share.CodeRequest{Version: share.RecordVersion, ID: id, User: user, Object: shareObject, CodeHash: "$argon2id$v=19$m=19456,t=2,p=1$code-" + id, State: share.CodePending}
}

// shareOf is a share of user, preparing.
func shareOf(id, user string) share.Share {
	return share.Share{
		Version: share.RecordVersion, ID: id, SenderUser: user, SenderEmail: user + "@example.com", SenderUserCreatedAt: schema16At.Add(-24 * time.Hour), Object: shareObject,
		ArchiveName: "report.pdf", Size: 1000, DestinationEmail: "bob@example.org", CodeRequestedAt: schema16At,
		Status: share.StatusPreparing, OTPHash: "$argon2id$v=19$m=19456,t=2,p=1$otp-" + id,
		TokenHash: fmt.Sprintf("%064x", sha256.Sum256([]byte("token-"+id))),
	}
}

// The entries of the commands of schema 16.
func shareEntry(kind string, cmd shareCmd) entry { return entry{Type: kind, EmailShare: &cmd} }

func issueEntry(id, user string) entry {
	return shareEntry(cmdIssueShareCode, shareCmd{Code: shareCodeToRecord(codeOf(id, user))})
}

func createEntry(id, user, code string) entry {
	return shareEntry(cmdCreateShare, shareCmd{Share: shareToRecord(shareOf(id, user)), CodeID: code})
}
func stepEntry(kind, id string) entry { return shareEntry(kind, shareCmd{ID: id}) }
func packEntry(id string, n byte) entry {
	return shareEntry(cmdPackShare, shareCmd{ID: id, Package: sharePackage(n)})
}

func ticketEntry(kind, id, ticket string) entry {
	return shareEntry(kind, shareCmd{ID: id, TicketHash: ticket})
}

// namedEntry is an entry of the golden file and its name there.
type namedEntry struct {
	name string
	e    entry
	// pause is how long passes before it.
	pause time.Duration
}

// schema16Entries are the entries the golden file pins, in its order: every
// command of schema 16, each applied after the ones before.
func schema16Entries() []namedEntry {
	settings := sharingSettingsToRecord(share.Settings{
		Enabled: true, LinkTTL: 30 * time.Minute, MaxObjectBytes: 1 << 30, MaxSharesPerDay: 10, RecordRetention: 30 * 24 * time.Hour,
	})
	audited := shareEntry(cmdRevokeShare, shareCmd{ID: "s3", Audit: auditToRecord(audit.Record{
		Time: schema16At, Actor: "user/alice", Action: "admin:RevokeEmailShare", Resource: "email-share/s3", Outcome: audit.Succeeded,
		SourceIP: "198.51.100.4",
	})})
	sweep := auditToRecord(audit.Record{Time: schema16At, Actor: "system", Action: "share:Sweep", Resource: "email-shares", Outcome: audit.Succeeded})
	return []namedEntry{
		{name: "share.settings.put", e: shareEntry(cmdPutSharingSettings, shareCmd{Settings: &settings})},
		{name: "share.code.issue", e: issueEntry("c1", "alice")},
		{name: "share.code.fail", e: stepEntry(cmdFailShareCode, "c1")},
		{name: "share.create", e: createEntry("s1", "alice", "c1")},
		{name: "share.pack", e: packEntry("s1", 1)},
		{name: "share.sent", e: stepEntry(cmdShareSent, "s1")},
		{name: "share.otp.fail", e: stepEntry(cmdFailShareOTP, "s1")},
		{name: "share.claim", e: ticketEntry(cmdClaimShare, "s1", "ticket-1")},
		{name: "share.claim.renew that opens the download", e: shareEntry(cmdRenewShareClaim, shareCmd{ID: "s1", TicketHash: "ticket-1", Open: true})},
		{name: "share.claim.renew", e: ticketEntry(cmdRenewShareClaim, "s1", "ticket-1")},
		{name: "share.complete", e: shareEntry(cmdCompleteShare, shareCmd{ID: "s1", TicketHash: "ticket-1", IP: "203.0.113.7"})},
		{name: "share.code.issue of c2", e: issueEntry("c2", "alice")},
		{name: "share.create of s2", e: createEntry("s2", "alice", "c2")},
		{name: "share.failed", e: stepEntry(cmdShareFailed, "s2")},
		{name: "share.code.issue of c3", e: issueEntry("c3", "alice")},
		{name: "share.create of s3", e: createEntry("s3", "alice", "c3")},
		{name: "share.revoke with its audit record", e: audited},
		{name: "share.code.issue of c4", e: issueEntry("c4", "bob"), pause: share.CodeWindow},
		{name: "share.create of s4", e: createEntry("s4", "bob", "c4")},
		{name: "share.void", e: shareEntry(cmdVoidShare, shareCmd{ID: "s4", Reason: share.VoidSenderNotAllowed})},
		{name: "share.code.issue of c5", e: issueEntry("c5", "bob")},
		{name: "share.create of s5", e: createEntry("s5", "bob", "c5")},
		{name: "share.pack of s5", e: packEntry("s5", 5)},
		{name: "share.sent of s5", e: stepEntry(cmdShareSent, "s5")},
		{name: "share.expire with the sweeper's record", e: shareEntry(cmdExpireShares, shareCmd{Limit: 10, Audit: sweep}), pause: time.Hour},
		{name: "share.purge with the sweeper's record", e: shareEntry(cmdPurgeShares, shareCmd{Limit: 10, Audit: sweep}), pause: 30*24*time.Hour - 30*time.Minute},
	}
}

// shareRows returns the rows of the buckets of schema 16, in bucket and key
// order, as "<bucket>\t<key %q>\t<value %q>" lines.
func shareRows(t *testing.T, f *fsm) []string {
	t.Helper()
	var rows []string
	if err := f.view(func(tx *bbolt.Tx) error {
		for _, name := range [][]byte{
			sharingSettingsBucket(), shareCodesBucket(), sharesBucket(), shareTokensBucket(), sharesBySenderBucket(),
			sharesByTimeBucket(), shareDataBucket(),
		} {
			holder := tx.Bucket(name)
			if holder == nil {
				continue
			}
			if err := holder.ForEach(func(k, v []byte) error {
				rows = append(rows, fmt.Sprintf("%s\t%q\t%q", name, k, v))
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return rows
}

// applySchema16Entries applies the golden file's entries to a new state
// machine and returns it with what each answered. before, when it is not
// nil, is given the state before the last two entries, the expiry and the
// purge, while a share lives.
func applySchema16Entries(t *testing.T, before func(*fsm)) (*machine, []applyResult) {
	t.Helper()
	m := newMachine11(t)
	m.at = schema16At.Add(-time.Second)
	var results []applyResult
	entries := schema16Entries()
	for i, n := range entries {
		if i == len(entries)-2 && before != nil {
			before(m.f)
		}
		m.at = m.at.Add(n.pause)
		r := m.as(entrySchema16, n.e)
		if r.err != nil {
			t.Fatalf("%s: %v", n.name, r.err)
		}
		results = append(results, r)
	}
	return m, results
}

// schema16Lines is what the golden file holds: each entry as it is written,
// what each answered, then the rows they left, as they are stored.
func schema16Lines(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	entries := schema16Entries()
	for _, n := range entries {
		data, err := encodeEntry(n.e, entrySchema16)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "entry\t%s\t%s\n", n.name, data[1:])
	}
	var rows []string
	m, results := applySchema16Entries(t, func(f *fsm) { rows = shareRows(t, f) })
	for i, r := range results {
		data, err := encodeResult(r)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "answer\t%s\t%s\n", entries[i].name, data)
	}
	for _, line := range rows {
		fmt.Fprintf(&b, "record\t%s\n", line)
	}
	for _, line := range shareRows(t, m.f) {
		fmt.Fprintf(&b, "record after the expiry and the purge\t%s\n", line)
	}
	return b.String()
}

// TestTheEntriesOfSchema16ArePinned: the bytes of every entry schema 16
// added, of what each answered and of the rows they left are those of the
// golden file; each entry needs schema 16 and is written as 16 at 15 and
// 16 - which propose refuses at 15; the release of schema 15 cannot read
// one; and what schema 15 said is written as before.
func TestTheEntriesOfSchema16ArePinned(t *testing.T) {
	t.Parallel()
	raw, err := fs.ReadFile(os.DirFS("testdata"), schema16File)
	if err != nil {
		t.Fatal(err)
	}
	if got := schema16Lines(t); got != string(raw) {
		t.Errorf("the entries of schema 16 are written as\n%s\nthe golden file says\n%s", got, raw)
	}
	seen := map[string]bool{}
	for _, n := range schema16Entries() {
		e := n.e
		seen[e.Type] = true
		if got := versionOf(e); got != entrySchema16 {
			t.Errorf("versionOf(%s) = %d, want %d", n.name, got, entrySchema16)
		}
		for _, level := range []byte{entrySchema15, entrySchema16} {
			if _, schema := written(e, level); schema != entrySchema16 {
				t.Errorf("%s is written as schema %d at level %d", n.name, schema, level)
			}
		}
		data, err := encodeEntry(e, entrySchema16)
		if err != nil {
			t.Fatal(err)
		}
		back, err := decodeEntry(data, entrySchema16)
		if err != nil || !reflect.DeepEqual(back, e) {
			t.Errorf("%s decodes as %+v, %v", n.name, back, err)
		}
		if _, err := decodeEntry(data, entrySchema15); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("the release of schema 15 reads %s: %v", n.name, err)
		}
		// In an entry that claims schema 15 it stops this binary, as the
		// release of 15 stops at a command it does not know.
		old, err := encodeEntry(e, entrySchema15)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := decodeEntry(old, entrySchema16); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("this binary reads %s in an entry of schema 15: %v", n.name, err)
		}
	}
	for _, kind := range []string{
		cmdPutSharingSettings, cmdIssueShareCode, cmdFailShareCode, cmdCreateShare, cmdPackShare, cmdShareSent, cmdShareFailed,
		cmdFailShareOTP, cmdClaimShare, cmdRenewShareClaim, cmdCompleteShare, cmdRevokeShare, cmdVoidShare, cmdExpireShares, cmdPurgeShares,
	} {
		if !seen[kind] {
			t.Errorf("the golden file pins no %s", kind)
		}
		if !isShareCommand(kind) {
			t.Errorf("%s is not a command of schema 16", kind)
		}
		// A command without what it needs stops the state machine.
		data, err := encodeEntry(shareEntry(kind, shareCmd{}), entrySchema16)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := decodeEntry(data, entrySchema16); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("an empty %s decodes: %v", kind, err)
		}
	}
	// What schema 15 and before said is written as before; a put, a
	// completion and a sub-bucket of the first level are written in the
	// cluster's schema.
	if got := versionOf(claimEntry("photos", claimRecord(numberedRule, "a", "k", 1))); got != entrySchema15 {
		t.Errorf("versionOf(a claim of numbers) = %d, want %d", got, entrySchema15)
	}
	put := entry{Type: cmdPutObject, PutObject: versionToRecord(porttest.SampleVersion("photos", "a.jpg", 1))}
	for level, want := range map[byte]byte{entrySchema14: entrySchema14, entrySchema15: entrySchema15, entrySchema16: entrySchema16} {
		for _, e := range []entry{put, subPut("a")} {
			if _, schema := written(e, level); schema != want {
				t.Errorf("%s is written as schema %d at level %d, want %d", e.Type, schema, level, want)
			}
		}
	}
}

// TestTheGoldenFilesOfSchema15AndBeforeAreUnchanged: the entries of schemas
// 7 to 15 are written as they were.
func TestTheGoldenFilesOfSchema15AndBeforeAreUnchanged(t *testing.T) {
	t.Parallel()
	for file, lines := range map[string]func(*testing.T) string{
		schema7File: schema7Lines, schema8File: schema8Lines, schema10File: schema10Lines, schema11File: schema11Lines,
		schema12File: schema12Lines, schema13File: schema13Lines, schema14File: schema14Lines, schema15File: schema15Lines,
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

// schema16Frozen is the SHA-256 of testdata/schema16.golden.txt as it stood
// when schema 16 was announced (PLAN AT.7).
const schema16Frozen = "84f47a8bf0410ee7c969ddaf5501c9a4474b6b881a1f518d7c253d146e8d0489"

// TestTheGoldenFileOfSchema16IsFrozen: the file that pins the entries, the
// answers and the stored records of schema 16 is the bytes it was when
// schema 16 was announced. A change is a change of what two releases write:
// it needs a schema 17, with its ADR, its migration and its upgrade test -
// not a new sum here.
func TestTheGoldenFileOfSchema16IsFrozen(t *testing.T) {
	t.Parallel()
	content, err := fs.ReadFile(os.DirFS("testdata"), schema16File)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(content); hex.EncodeToString(sum[:]) != schema16Frozen {
		t.Errorf("testdata/%s was changed (SHA-256 %x): the bytes of schema 16 are frozen since it was announced, and a change of them needs a schema 17", schema16File, sum)
	}
}

// TestShareCommandsWhereTheyAreApplied: what the apply refuses - each
// refusal changes nothing - and what it judges at the entry's time.
func TestShareCommandsWhereTheyAreApplied(t *testing.T) {
	t.Parallel()
	m := newMachine11(t)
	m.at = schema16At
	before := shareRows(t, m.f)
	badSettings := sharingSettingsToRecord(share.DefaultSettings())
	badSettings.LinkTTLSeconds = int64(25 * time.Hour / time.Second)
	newCode := codeOf("c1", "alice")
	newCode.State = share.CodeConsumed
	newShare := shareOf("s1", "alice")
	newShare.Status = share.StatusSent
	longToken := shareOf("s1", "alice")
	longToken.TokenHash = strings.Repeat("a", maxShareKeyBytes+1)
	badPackage := sharePackage(1)
	badPackage.DataID = "not a data ID"
	for name, c := range map[string]struct {
		e    entry
		want error
	}{
		"settings out of bounds":    {shareEntry(cmdPutSharingSettings, shareCmd{Settings: &badSettings}), domain.ErrInvalidArgument},
		"a code issued consumed":    {shareEntry(cmdIssueShareCode, shareCmd{Code: shareCodeToRecord(newCode)}), domain.ErrInvalidArgument},
		"a wrong code of no code":   {stepEntry(cmdFailShareCode, "c1"), domain.ErrEntityNotFound},
		"a share made sent":         {shareEntry(cmdCreateShare, shareCmd{Share: shareToRecord(newShare), CodeID: "c1"}), domain.ErrInvalidArgument},
		"a share of a long token":   {shareEntry(cmdCreateShare, shareCmd{Share: shareToRecord(longToken), CodeID: "c1"}), domain.ErrInvalidArgument},
		"a share of no code":        {createEntry("s1", "alice", "c1"), domain.ErrCodeSpent},
		"a step of no share":        {stepEntry(cmdShareSent, "s1"), domain.ErrEntityNotFound},
		"a package of no data":      {shareEntry(cmdPackShare, shareCmd{ID: "s1", Package: badPackage}), domain.ErrInvalidArgument},
		"a download of no address":  {shareEntry(cmdCompleteShare, shareCmd{ID: "s1", TicketHash: "t", IP: "here"}), domain.ErrInvalidArgument},
		"a claim of a long ticket":  {ticketEntry(cmdClaimShare, "s1", strings.Repeat("t", maxShareKeyBytes+1)), domain.ErrInvalidArgument},
		"an expiry of too many":     {shareEntry(cmdExpireShares, shareCmd{Limit: ports.MaxSharesExpiredAtOnce + 1}), domain.ErrInvalidArgument},
		"a purge of too many":       {shareEntry(cmdPurgeShares, shareCmd{Limit: ports.MaxSharesPurgedAtOnce + 1}), domain.ErrInvalidArgument},
		"a revocation of no share":  {stepEntry(cmdRevokeShare, "s1"), domain.ErrEntityNotFound},
		"a void of no share":        {shareEntry(cmdVoidShare, shareCmd{ID: "s1", Reason: "x"}), domain.ErrEntityNotFound},
		"a renewal of no share":     {ticketEntry(cmdRenewShareClaim, "s1", "t"), domain.ErrEntityNotFound},
		"a wrong password, nothing": {stepEntry(cmdFailShareOTP, "s1"), domain.ErrEntityNotFound},
	} {
		if r := m.as(entrySchema16, c.e); !errors.Is(r.err, c.want) {
			t.Errorf("%s = %v, want %v", name, r.err, c.want)
		}
	}
	// The refusals made the buckets and nothing in them.
	if after := shareRows(t, m.f); !slices.Equal(after, before) {
		t.Errorf("the refusals left rows %v", after)
	}
	// A code is judged at the entry's time: issued at it, and spent once
	// its life is over.
	r := m.as(entrySchema16, issueEntry("c1", "alice"))
	if r.err != nil || r.emailShare == nil || r.emailShare.Code == nil || !r.emailShare.Code.RequestedAt.Equal(m.at) ||
		!r.emailShare.Code.ExpiresAt.Equal(m.at.Add(share.CodeLife)) {
		t.Fatalf("share.code.issue = %+v, %v", r.emailShare, r.err)
	}
	m.at = m.at.Add(share.CodeLife)
	if r := m.as(entrySchema16, createEntry("s1", "alice", "c1")); !errors.Is(r.err, domain.ErrCodeSpent) {
		t.Errorf("a share made with a code past its life = %v", r.err)
	}
	// A record the state cannot read stops the state machine.
	if err := m.f.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(sharesBucket()).Put([]byte("broken"), []byte("{"))
	}); err != nil {
		t.Fatal(err)
	}
	if r := m.raw(entrySchema16, stepEntry(cmdRevokeShare, "broken")); !r.fatal || !errors.Is(r.err, domain.ErrIntegrity) {
		t.Errorf("a step of a broken share = %v, fatal %v", r.err, r.fatal)
	}
}

// claimLog is a log in which a share is sent and then claimed by two
// tickets, as two nodes would propose for one link.
func claimLog() []entry {
	return []entry{
		issueEntry("c1", "alice"), createEntry("s1", "alice", "c1"), packEntry("s1", 1), stepEntry(cmdShareSent, "s1"),
		ticketEntry(cmdClaimShare, "s1", "ticket-a"), ticketEntry(cmdClaimShare, "s1", "ticket-b"),
		shareEntry(cmdCompleteShare, shareCmd{ID: "s1", TicketHash: "ticket-b", IP: "203.0.113.8"}),
		shareEntry(cmdCompleteShare, shareCmd{ID: "s1", TicketHash: "ticket-a", IP: "203.0.113.7"}),
		shareEntry(cmdCompleteShare, shareCmd{ID: "s1", TicketHash: "ticket-a", IP: "203.0.113.7"}),
	}
}

// TestAClaimIsWonOnce: of two claims of one share in one log, the first wins
// and the second is refused on every replica; only the winning ticket
// completes the download, once.
func TestAClaimIsWonOnce(t *testing.T) {
	t.Parallel()
	for replica := range 3 {
		m := newMachine11(t)
		m.at = schema16At
		var errs []error
		for _, e := range claimLog() {
			errs = append(errs, m.as(entrySchema16, e).err)
		}
		want := []error{nil, nil, nil, nil, nil, domain.ErrShareClaimed, domain.ErrShareClaimed, nil, domain.ErrShareGone}
		for i := range want {
			if (want[i] == nil) != (errs[i] == nil) || (want[i] != nil && !errors.Is(errs[i], want[i])) {
				t.Errorf("replica %d, entry %d: %v, want %v", replica, i, errs[i], want[i])
			}
		}
	}
}

// TestSharesAreTheSameOnEveryReplica: one log of every command, applied by
// three state machines, leaves the same bytes in each, and the same answers.
func TestSharesAreTheSameOnEveryReplica(t *testing.T) {
	t.Parallel()
	log := append([]namedEntry{}, schema16Entries()...)
	for i := range 12 {
		id := fmt.Sprintf("x%d", i)
		user := []string{"carol", "dave", "erin"}[i%3]
		log = append(log,
			namedEntry{name: "issue " + id, e: issueEntry("code-"+id, user), pause: share.CodeWindow},
			namedEntry{name: "create " + id, e: createEntry(id, user, "code-"+id)},
			namedEntry{name: "pack " + id, e: packEntry(id, byte(10+i))},
			namedEntry{name: "sent " + id, e: stepEntry(cmdShareSent, id)})
		if i%4 == 3 {
			log = append(log, namedEntry{name: "expire", e: shareEntry(cmdExpireShares, shareCmd{Limit: 2}), pause: time.Hour})
		}
	}
	log = append(log, namedEntry{name: "purge", e: shareEntry(cmdPurgeShares, shareCmd{Limit: 5}), pause: 31 * 24 * time.Hour})
	var states [][]string
	var answers [][]string
	for range 3 {
		m := newMachine11(t)
		m.at = schema16At
		var given []string
		for _, n := range log {
			m.at = m.at.Add(n.pause)
			r := m.as(entrySchema16, n.e)
			data, err := encodeResult(r)
			if err != nil {
				t.Fatal(err)
			}
			given = append(given, string(data))
		}
		answers = append(answers, given)
		states = append(states, shareRows(t, m.f))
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

// TestBatchesOfSchema16AreBounded: an expiry ends at most its limit of the
// due shares, oldest first, and says which; a purge removes at most its
// limit of records, then the rest.
func TestBatchesOfSchema16AreBounded(t *testing.T) {
	t.Parallel()
	m := newMachine11(t)
	m.at = schema16At
	var ids []string
	for i := range 5 {
		id := fmt.Sprintf("s%d", i)
		ids = append(ids, id)
		m.at = m.at.Add(share.CodeWindow)
		for _, e := range []entry{issueEntry("c"+id, "alice"), createEntry(id, "alice", "c"+id), packEntry(id, byte(i+1)), stepEntry(cmdShareSent, id)} {
			if r := m.as(entrySchema16, e); r.err != nil {
				t.Fatalf("%s: %v", e.Type, r.err)
			}
		}
	}
	m.at = m.at.Add(2 * time.Hour)
	r := m.as(entrySchema16, shareEntry(cmdExpireShares, shareCmd{Limit: 3}))
	if r.err != nil || len(r.emailShare.Shares) != 3 {
		t.Fatalf("an expiry of 3 = %+v, %v", r.emailShare, r.err)
	}
	for i, s := range r.emailShare.Shares {
		if s.ID != ids[i] || s.Status != string(share.StatusExpired) || s.DataID == "" {
			t.Errorf("expired %d: %s %s, package %q", i, s.ID, s.Status, s.DataID)
		}
	}
	if r := m.as(entrySchema16, shareEntry(cmdExpireShares, shareCmd{Limit: 3})); r.err != nil || len(r.emailShare.Shares) != 2 {
		t.Errorf("the rest = %+v, %v", r.emailShare, r.err)
	}
	if r := m.as(entrySchema16, shareEntry(cmdExpireShares, shareCmd{Limit: 3})); r.err != nil || len(r.emailShare.Shares) != 0 {
		t.Errorf("nothing left = %+v, %v", r.emailShare, r.err)
	}
	m.at = m.at.Add(share.Schema16RecordRetention)
	for _, want := range []int{2, 2, 1, 0} {
		if r := m.as(entrySchema16, shareEntry(cmdPurgeShares, shareCmd{Limit: 2})); r.err != nil || r.emailShare.Purged != want {
			t.Errorf("a purge of 2 = %+v, %v; want %d", r.emailShare, r.err, want)
		}
	}
	for _, line := range shareRows(t, m.f) {
		if !strings.HasPrefix(line, "emailsharecodes\t\"cooldown") {
			t.Errorf("a row is left after every record was purged: %s", line)
		}
	}
}

// TestSharesSurviveASnapshot: a snapshot holds the shares, their codes and
// the settings, and a state restored from it answers the same entries
// alike.
func TestSharesSurviveASnapshot(t *testing.T) {
	t.Parallel()
	source, _ := applySchema16Entries(t, nil)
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
	if schema := stateSchemaOf(t, target.f); schema != stateSchema16 {
		t.Errorf("the restored state is of schema %d", schema)
	}
	if !slices.Equal(shareRows(t, target.f), shareRows(t, source.f)) {
		t.Error("the restored rows are not the source's")
	}
	target.index, target.at = source.index, source.at
	next := []entry{issueEntry("c9", "carol"), createEntry("s9", "carol", "c9"), stepEntry(cmdRevokeShare, "s9"), shareEntry(cmdPurgeShares, shareCmd{Limit: 10})}
	for name, m := range map[string]*machine{"source": source, "target": target} {
		for _, e := range next {
			if r := m.as(entrySchema16, e); r.err != nil {
				t.Errorf("%s: %s = %v", name, e.Type, r.err)
			}
		}
	}
	if !slices.Equal(shareRows(t, target.f), shareRows(t, source.f)) {
		t.Error("the source and the restored state part")
	}
}

// TestAStateOfSchema16IsOpenedOnlyByABinaryOfSchema16.
func TestAStateOfSchema16IsOpenedOnlyByABinaryOfSchema16(t *testing.T) {
	t.Parallel()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	f, err := openFSMOf(root, entrySchema16)
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{t: t, f: f, at: schema16At}
	m.as(entrySchema16, shareEntry(cmdPurgeShares, shareCmd{Limit: 1}))
	if err := f.close(); err != nil {
		t.Fatal(err)
	}
	if f, err := openFSMOf(root, entrySchema15); !errors.Is(err, domain.ErrUnsupportedFormat) {
		if f != nil {
			_ = f.close()
		}
		t.Fatalf("the release of schema 15 opens a state of schema 16: %v", err)
	}
	if f, err = openFSM(root); err != nil {
		t.Fatalf("this binary does not open its own state: %v", err)
	}
	_ = f.close()
}

// openStoreAt opens a store of one node whose entries take their time from
// clock.
func openStoreAt(t *testing.T, clock ports.Clock) *Store {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	store, err := Open(ctx, Config{
		Dir: t.TempDir(), Logger: slog.New(slog.DiscardHandler), Entropy: rand.Reader, Clock: clock,
		Timing: Timing{Heartbeat: 50 * time.Millisecond, Election: 50 * time.Millisecond, LeaderLease: 50 * time.Millisecond, Commit: 5 * time.Millisecond},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestStoreSchema16Contract(t *testing.T) {
	t.Parallel()
	porttest.Schema16Contract(t, func(t *testing.T) (porttest.Schema16, *porttest.Clock) {
		clock := porttest.NewClock(schema16At)
		return openStoreAt(t, clock), clock
	})
}

// TestEveryNodeOfAClusterHonoursTheContractOfSchema16: what schema 16
// added, asked of a node that neither leads nor votes, in a cluster whose
// members have all said that they apply it - and nothing newer: they run the
// release of schema 16.
func TestEveryNodeOfAClusterHonoursTheContractOfSchema16(t *testing.T) {
	t.Parallel()
	porttest.Schema16Contract(t, func(t *testing.T) (porttest.Schema16, *porttest.Clock) {
		c := newTestCluster(t)
		clock := porttest.NewClock(schema16At)
		c.clock = clock
		for _, id := range []string{"m1", "m2", "m3", "s4"} {
			c.schema16[id] = true
		}
		c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
		c.register("m1", "m2", "m3", "s4")
		eventually(t, "the node to see every member's version", func() bool {
			level, err := c.store("s4").entryVersion()
			return err == nil && level == entrySchema16
		})
		return c.store("s4"), clock
	})
}

// TestEveryNodeBelowLevel16RefusesWhatOnlySchema16Says: through a node of
// this release, in a cluster one member of which runs the release of schema
// 15.
func TestEveryNodeBelowLevel16RefusesWhatOnlySchema16Says(t *testing.T) {
	t.Parallel()
	porttest.BelowLevel16Contract(t, func(t *testing.T) porttest.Schema16 {
		c := newTestCluster(t)
		c.schema15["s4"] = true
		c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
		c.register("m1", "m2", "m3", "s4")
		eventually(t, "the node to see every member's version", func() bool {
			level, err := c.store("m2").entryVersion()
			return err == nil && level == entrySchema15
		})
		return c.store("m2")
	})
}

// TestAPackageIsReferencedWhileItsShareLives: the collector's question,
// ObjectIndex.IsDataReferenced, is answered yes for a package from the
// entry that packs it until its share ends, and no after it - whatever no
// version names it.
func TestAPackageIsReferencedWhileItsShareLives(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	clock := porttest.NewClock(schema16At)
	s := openStoreAt(t, clock)
	pkg := ports.SharePackage{Extent: object.Extent{DataID: object.ID{0xa0, 7}}, ArchiveSize: 10}
	referenced := func(when string, want bool) {
		t.Helper()
		if got, err := s.IsDataReferenced(ctx, pkg.Extent.DataID); err != nil || got != want {
			t.Errorf("%s: IsDataReferenced = %v, %v; want %v", when, got, err, want)
		}
	}
	if _, err := s.IssueShareCode(ctx, codeOf("c1", "alice"), audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateShare(ctx, shareOf("s1", "alice"), "c1", audit.Record{}); err != nil {
		t.Fatal(err)
	}
	referenced("before the package is recorded", false)
	if _, err := s.PackShare(ctx, "s1", pkg, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	referenced("while it prepares", true)
	if _, err := s.MarkShareSent(ctx, "s1", audit.Record{}); err != nil {
		t.Fatal(err)
	}
	referenced("while it is sent", true)
	clock.Advance(share.DefaultLinkTTL)
	ended, err := s.ExpireShares(ctx, 10, audit.Record{})
	if err != nil || len(ended) != 1 || ended[0].Extent.DataID != pkg.Extent.DataID {
		t.Fatalf("ExpireShares = %+v, %v", ended, err)
	}
	referenced("once it expired", false)
}

// TestTheAnswerOfSchema16CrossesTheWire: what an entry of schema 16 answers
// reaches the node that proposed it, refusals included.
func TestTheAnswerOfSchema16CrossesTheWire(t *testing.T) {
	t.Parallel()
	_, results := applySchema16Entries(t, nil)
	for i, r := range results {
		data, err := encodeResult(r)
		if err != nil {
			t.Fatal(err)
		}
		back, err := decodeResult(data)
		if err != nil || !reflect.DeepEqual(back.emailShare, r.emailShare) {
			t.Errorf("answer %d decodes as %+v, %v", i, back.emailShare, err)
		}
	}
	for _, refusal := range []error{domain.ErrShareGone, domain.ErrShareClaimed, domain.ErrCodeSpent, domain.ErrTooManyAttempts} {
		data, err := encodeResult(applyResult{err: fmt.Errorf("%w: share s1", refusal)})
		if err != nil {
			t.Fatal(err)
		}
		if back, err := decodeResult(data); err != nil || !errors.Is(back.err, refusal) {
			t.Errorf("a refusal %v crosses as %v, %v", refusal, back.err, err)
		}
	}
}

// nothingOfSchema16 fails the test when a node's log holds an entry of
// schema 16 or its state is of schema 16.
func nothingOfSchema16(t *testing.T, step, id string, s *Store) {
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
			if log.Type == raft.LogCommand && len(log.Data) > 0 && log.Data[0] >= entrySchema16 {
				return fmt.Errorf("entry %d is of schema %d", i, log.Data[0])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("%s: the log of %s: %v", step, id, err)
	}
	if schema := stateSchemaOf(t, s.fsm); schema >= stateSchema16 {
		t.Fatalf("%s: the state of %s is of schema %d", step, id, schema)
	}
}

// TestRollingUpgradeToSchema16: while any member is of the release of schema
// 15, the settings of sharing, a code and a share are unavailable -
// definitely, and nothing is changed - a claim of numbers (schema 15) is
// made, and nothing of schema 16 is in the log of any node. Once every
// member has registered schema 16 they are accepted through a node that does
// not lead, and the state of every node is of schema 16.
func TestRollingUpgradeToSchema16(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema15[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 15", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema15
		})
	}
	s := c.store("s4")
	if err := s.CreateBucket(ctx, bucket.Bucket{Name: "photos", CreatedAt: schema16At}); err != nil {
		t.Fatal(err)
	}
	claims := []bucket.TransformClaim{{RuleID: numberedRule, Item: "box", Key: "incoming/box/a", DataID: fmt.Sprintf("%032x", 1)}}
	codes := 0
	refused := func(step, through string) {
		t.Helper()
		store := c.store(through)
		codes++
		for what, err := range map[string]error{
			"the settings of sharing": store.PutSharingSettings(ctx, share.DefaultSettings(), audit.Record{}),
			"a code": func() error {
				_, err := store.IssueShareCode(ctx, codeOf(fmt.Sprintf("c%d", codes), "alice"), audit.Record{})
				return err
			}(),
			"a list": func() error {
				_, _, err := store.ListShares(ctx, ports.ShareFilter{})
				return err
			}(),
		} {
			var below *ports.BelowLevelError
			if !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown) || !errors.As(err, &below) || below.Needs != ports.Level16 {
				t.Fatalf("%s: %s through %s = %v, want a definite %v", step, what, through, err, domain.ErrUnavailable)
			}
		}
		if _, err := store.ClaimTransformNumbers(ctx, "photos", claims); err != nil {
			t.Fatalf("%s: a claim of numbers through %s = %v", step, through, err)
		}
		for _, id := range nodes {
			nothingOfSchema16(t, step, id, c.store(id))
		}
	}
	refused("every node of schema 15", "s4")
	for i, id := range nodes {
		c.stop(id)
		c.mu.Lock()
		c.schema15[id], c.schema16[id] = false, true
		c.mu.Unlock()
		c.start(id, i < 3)
		c.ready(id)
		c.register(id)
		if i < len(nodes)-1 {
			refused(fmt.Sprintf("%d of %d nodes upgraded", i+1, len(nodes)), id)
		}
	}
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 16", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema16
		})
	}
	s = c.store("s4")
	settings := share.DefaultSettings()
	settings.LinkTTL = 2 * time.Hour
	if err := s.PutSharingSettings(ctx, settings, audit.Record{}); err != nil {
		t.Errorf("the settings at level 16 = %v", err)
	}
	if _, err := s.IssueShareCode(ctx, codeOf("c-16", "alice"), audit.Record{}); err != nil {
		t.Errorf("a code at level 16 = %v", err)
	}
	for _, id := range nodes {
		store := c.store(id)
		eventually(t, "the state of "+id+" to be of schema 16", func() bool {
			return stateSchemaOf(t, store.fsm) == stateSchema16
		})
		if level, err := store.MetadataLevel(); err != nil || level != ports.Level16 {
			t.Errorf("node %s says level %d, %v", id, level, err)
		}
		if got, err := store.GetSharingSettings(ctx); err != nil || got != settings {
			t.Errorf("through %s the settings are %+v, %v", id, got, err)
		}
		if got, err := store.GetShareCode(ctx, "c-16"); err != nil || got.User != "alice" {
			t.Errorf("through %s the code is %+v, %v", id, got, err)
		}
	}
}

// TestAMemberThatHasNotRegisteredDoesNotTakeSchema16Back: once the state is
// of schema 16, a member that has not registered runs this release or a
// newer one (the release of schema 15 cannot open the state), and the
// cluster goes on writing schema 16. Every member runs the release of schema
// 16; for schema 17 see TestAMemberThatHasNotRegisteredDoesNotTakeSchema17Back.
func TestAMemberThatHasNotRegisteredDoesNotTakeSchema16Back(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema16[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	store := c.store("m1")
	eventually(t, "m1 to see every member on schema 16", func() bool {
		level, err := store.entryVersion()
		return err == nil && level == entrySchema16
	})
	if _, err := store.PurgeShares(ctx, 1, audit.Record{}); err != nil {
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
		if level, err := s.entryVersion(); err != nil || level != entrySchema16 {
			t.Fatalf("with an unregistered member %s writes schema %d, %v", id, level, err)
		}
	}
}

// TestTheConstantsOfSchema16AreFrozen: the bounds the apply of schema 16
// judges by - a share's deadlines and leases, the limits of codes and of
// passwords - are part of the replicated format: a change of any of them
// is a change of what two releases decide, and needs a schema 17.
func TestTheConstantsOfSchema16AreFrozen(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ got, want int64 }{
		"BuildTimeout":    {int64(share.BuildTimeout), int64(time.Hour)},
		"BuildRate":       {share.BuildRate, 1 << 20},
		"ClaimLease":      {int64(share.ClaimLease), int64(2 * time.Minute)},
		"RenewLease":      {int64(share.RenewLease), int64(3 * time.Minute)},
		"MaxPastExpiry":   {int64(share.MaxPastExpiry), int64(6 * time.Hour)},
		"CodeLife":        {int64(share.CodeLife), int64(10 * time.Minute)},
		"CodeWindow":      {int64(share.CodeWindow), int64(15 * time.Minute)},
		"CodeCooldown":    {int64(share.CodeCooldown), int64(15 * time.Minute)},
		"CodesPerWindow":  {share.CodesPerWindow, 3},
		"MaxCodeFailures": {share.MaxCodeFailures, 5},
		"MaxOTPFailures":  {share.MaxOTPFailures, 5},
		"purgedCodesAge":  {int64(purgedCodesAge), int64(24 * time.Hour)},
	} {
		if c.got != c.want {
			t.Errorf("%s is %d, frozen by schema 16 at %d", name, c.got, c.want)
		}
	}
}

// TestADeadlineIsTheOneStored: a share keeps the build's deadline it was
// made with, and its live row is found by it whatever the constants say
// now. A share stored by a release whose constants gave another deadline -
// its record and its live row rewritten here to stand for one - is moved,
// expired and purged with no live row left behind and no stop of the state
// machine.
func TestADeadlineIsTheOneStored(t *testing.T) {
	t.Parallel()
	m := newMachine11(t)
	m.at = schema16At
	made := shareOf("s1", "alice")
	made.Size = 7200 * share.BuildRate
	for _, e := range []entry{issueEntry("c1", "alice"), shareEntry(cmdCreateShare, shareCmd{Share: shareToRecord(made), CodeID: "c1"})} {
		if r := m.as(entrySchema16, e); r.err != nil {
			t.Fatalf("%s: %v", e.Type, r.err)
		}
	}
	var stored *share.Share
	if err := m.f.view(func(tx *bbolt.Tx) (err error) {
		stored, err = readShare(tx, "s1")
		return err
	}); err != nil || stored == nil {
		t.Fatalf("the share: %v", err)
	}
	if want := share.BuildDeadlineOf(stored.CreatedAt, made.Size); !stored.BuildBy.Equal(want) {
		t.Fatalf("the build's deadline is %v, want %v", stored.BuildBy, want)
	}
	// As a release whose constants were others would have stored it.
	other := stored.CreatedAt.Add(17 * time.Minute)
	if err := m.f.db.Update(func(tx *bbolt.Tx) error {
		byTime := tx.Bucket(sharesByTimeBucket())
		if err := byTime.Delete(liveRow(stored.BuildBy, "s1")); err != nil {
			return err
		}
		if err := byTime.Put(liveRow(other, "s1"), nil); err != nil {
			return err
		}
		moved := *stored
		moved.BuildBy = other
		data, err := json.Marshal(shareToRecord(moved))
		if err != nil {
			return err
		}
		return tx.Bucket(sharesBucket()).Put([]byte("s1"), data)
	}); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		e     entry
		pause time.Duration
	}{
		{packEntry("s1", 1), 0},
		{stepEntry(cmdShareSent, "s1"), 0},
		{shareEntry(cmdExpireShares, shareCmd{Limit: 10}), 2 * time.Hour},
		{shareEntry(cmdPurgeShares, shareCmd{Limit: 10}), share.Schema16RecordRetention},
		{shareEntry(cmdExpireShares, shareCmd{Limit: 10}), time.Hour},
	} {
		m.at = m.at.Add(step.pause)
		if r := m.raw(entrySchema16, step.e); r.fatal || r.err != nil {
			t.Fatalf("%s: %v, fatal %v", step.e.Type, r.err, r.fatal)
		}
	}
	for _, line := range shareRows(t, m.f) {
		if strings.Contains(line, "s1") {
			t.Errorf("a row of the purged share is left: %s", line)
		}
	}
}
