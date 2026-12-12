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

	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/mail"
	"github.com/albievan/cactusfs/internal/ports"
)

// Entry schema 7 (ADR-0036): the settings of email, a user's email address
// and the tokens that reset a password. What it is written as, what a member
// below level 7 makes of it, what each command does, and the rolling upgrade
// from the release of schema 6.

const schema7File = "schema7.golden.txt"

func newMachine7(t *testing.T) *machine {
	t.Helper()
	m := newMachine(t)
	m.f.supported = entrySchema7
	return m
}

// schema7Entries are the entries the golden file pins, by name.
func schema7Entries() map[string]entry {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	settings := mailSettingsToRecord(ports.StoredMailSettings{
		Settings: mail.Settings{
			Host: "smtp.example.com", Port: 587, TLS: mail.TLSStartTLS, Username: "relay",
			From: "cactusfs@example.com", ConsoleURL: "https://console.example.com",
		},
		UpdatedAt: at,
	})
	settings.KMSKeyID, settings.WrappedKey, settings.Nonce, settings.Ciphertext = "local:1", []byte{1, 2}, []byte{3}, []byte{4, 5}
	return map[string]entry{
		cmdPutMailSettings:    {Type: cmdPutMailSettings, IAM: &iamCmd{Mail: settings}},
		cmdDeleteMailSettings: {Type: cmdDeleteMailSettings, IAM: &iamCmd{}},
		cmdIssueReset: {Type: cmdIssueReset, IAM: &iamCmd{Reset: &resetRecord{
			TokenHash: "ab12", User: "auser", CreatedAt: at, ExpiresAt: at.Add(30 * time.Minute),
		}}},
		cmdRedeemReset: {Type: cmdRedeemReset, IAM: &iamCmd{
			Redeem:  &redeemCmd{TokenHash: "ab12", User: "auser", PasswordHash: "hash-2"},
			Session: &sessionRecord{TokenHash: "pwchange:x", User: "auser", CreatedAt: at, ExpiresAt: at.Add(time.Hour)},
		}},
		"iam.user.put with an email": {Type: cmdPutUser, IAM: &iamCmd{Create: true, User: &userRecord{
			Name: "auser", PasswordHash: "hash-1", Email: "auser@example.com", CreatedAt: at,
		}}},
		// PLAN Goal AA: policies of a user's own, and a change at a version.
		"iam.user.put with policies": {Type: cmdPutUser, IAM: &iamCmd{Create: true, User: &userRecord{
			Name: "puser", Policies: []string{"p-read", "auditor"}, CreatedAt: at,
		}, Known: []string{"auditor"}}},
		"iam.user.put at a version": {Type: cmdPutUser, IAM: &iamCmd{User: &userRecord{
			Name: "auser", Roles: []string{"read-only"}, CreatedAt: at,
		}, Known: []string{"read-only"}, IfMatch: "0123456789abcdef0123456789abcdef", KeepPassword: true}},
		"iam.group.put at a version": {Type: cmdPutGroup, IAM: &iamCmd{Group: &groupRecord{
			Name: "team", Roles: []string{"read-only"}, CreatedAt: at,
		}, Known: []string{"read-only"}, IfMatch: "fedcba9876543210fedcba9876543210"}},
	}
}

// schema7Lines is what the golden file holds: each entry as it is written.
func schema7Lines(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	entries := schema7Entries()
	for _, name := range []string{
		cmdPutMailSettings, cmdDeleteMailSettings, cmdIssueReset, cmdRedeemReset, "iam.user.put with an email",
		"iam.user.put with policies", "iam.user.put at a version", "iam.group.put at a version",
	} {
		data, err := encodeEntry(entries[name], entrySchema7)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "entry\t%s\t%s\n", name, data[1:])
	}
	return b.String()
}

// TestTheEntriesOfSchema7ArePinned: every command of schema 7, and a user
// with an email, are of schema 7 and are written as the golden file says;
// the release of schema 6 refuses each, as an entry of a schema it does not
// know and as a command it does not know in an entry that claims schema 6.
func TestTheEntriesOfSchema7ArePinned(t *testing.T) {
	t.Parallel()
	raw, err := fs.ReadFile(os.DirFS("testdata"), schema7File)
	if err != nil {
		t.Fatal(err)
	}
	if got := schema7Lines(t); got != string(raw) {
		t.Errorf("the entries of schema 7 are written as\n%s\nthe golden file says\n%s", got, raw)
	}
	for name, e := range schema7Entries() {
		if got := versionOf(e); got != entrySchema7 {
			t.Errorf("versionOf(%s) = %d, want %d", name, got, entrySchema7)
		}
		data, err := encodeEntry(e, entrySchema7)
		if err != nil {
			t.Fatal(err)
		}
		back, err := decodeEntry(data, entrySchema7)
		if err != nil || !reflect.DeepEqual(back, e) {
			t.Errorf("%s decodes as %+v, %v", name, back, err)
		}
		if _, err := decodeEntry(data, entrySchema6); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("the release of schema 6 reads %s: %v", name, err)
		}
		claimed := append([]byte{entrySchema6}, data[1:]...)
		if _, err := decodeEntry(claimed, entrySchema7); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("this binary reads %s in an entry that claims schema 6: %v", name, err)
		}
	}
	// A user without an email is written as before.
	plain := entry{Type: cmdPutUser, IAM: &iamCmd{User: &userRecord{Name: "buser"}}}
	if got := versionOf(plain); got != entrySchemaVersion {
		t.Errorf("a user without an email is of schema %d", got)
	}
	if MetadataVersion < entrySchema7 {
		t.Errorf("MetadataVersion = %d: this release applies schema 7", MetadataVersion)
	}
}

// resetFixture is a state machine of schema 7 with a user who can sign in.
func resetFixture(t *testing.T) *machine {
	t.Helper()
	m := newMachine7(t)
	m.as(entrySchema7, entry{Type: cmdPutUser, IAM: &iamCmd{Create: true, User: &userRecord{
		Name: "auser", PasswordHash: "hash-1", Email: "auser@example.com", CreatedAt: m.at,
	}}})
	return m
}

func (m *machine) issue(hash string, life time.Duration) applyResult {
	m.t.Helper()
	return m.as(entrySchema7, entry{Type: cmdIssueReset, IAM: &iamCmd{Reset: &resetRecord{
		TokenHash: hash, User: "auser", CreatedAt: m.at, ExpiresAt: m.at.Add(life),
	}, Audit: auditToRecord(audit.Record{Actor: "anonymous", Action: "auth:RequestPasswordReset", Outcome: audit.Succeeded})}})
}

func (m *machine) redeem(hash string) applyResult {
	m.t.Helper()
	return m.as(entrySchema7, entry{Type: cmdRedeemReset, IAM: &iamCmd{
		Redeem:  &redeemCmd{TokenHash: hash, User: "auser", PasswordHash: "hash-2"},
		Session: &sessionRecord{TokenHash: "pwchange:auser", User: "auser", CreatedAt: m.at, ExpiresAt: m.at.Add(time.Hour)},
		Audit:   auditToRecord(audit.Record{Actor: "user/auser", Action: "auth:ResetPassword", Outcome: audit.Succeeded}),
	}})
}

func (m *machine) user() userRecord {
	m.t.Helper()
	var u userRecord
	if err := m.f.view(func(tx *bbolt.Tx) error {
		_, err := getJSON(tx, usersBucket(), "auser", &u)
		return err
	}); err != nil {
		m.t.Fatal(err)
	}
	return u
}

func (m *machine) tokens() int {
	m.t.Helper()
	return len(rawStateOf(rawState(m.t, m.f, resetsBucket()), resetsBucket()))
}

func TestResettingAPassword(t *testing.T) {
	t.Parallel()

	t.Run("a token is issued, supersedes the one before, and is redeemed once", func(t *testing.T) {
		t.Parallel()
		m := resetFixture(t)
		if got := stateSchema(t, m.f); got != stateSchema7 {
			t.Fatalf("state schema %d after a user with an email", got)
		}
		m.issue("first", 30*time.Minute)
		m.issue("second", 30*time.Minute)
		if m.tokens() != 1 {
			t.Fatalf("%d tokens after two issues, want the last one only", m.tokens())
		}
		if r := m.redeem("first"); !errors.Is(r.err, domain.ErrInvalidResetToken) {
			t.Errorf("a superseded token = %v", r.err)
		}
		if r := m.redeem("second"); r.err != nil {
			t.Fatalf("redeem: %v", r.err)
		}
		if u := m.user(); u.PasswordHash != "hash-2" || u.Email != "auser@example.com" {
			t.Errorf("the user after the reset = %+v", u)
		}
		if m.tokens() != 0 {
			t.Error("a redeemed token is still there")
		}
		marks := rawStateOf(rawState(t, m.f, sessionsBucket()), sessionsBucket())
		if _, has := marks[fmt.Sprintf("%s/%x", sessionsBucket(), "pwchange:auser")]; !has {
			t.Errorf("the mark that ends the sessions is not kept: %v", marks)
		}
		if r := m.redeem("second"); !errors.Is(r.err, domain.ErrInvalidResetToken) {
			t.Errorf("a token used twice = %v", r.err)
		}
	})

	t.Run("an expired token is refused and goes", func(t *testing.T) {
		t.Parallel()
		m := resetFixture(t)
		m.issue("old", time.Second)
		m.at = m.at.Add(time.Minute)
		if r := m.redeem("old"); !errors.Is(r.err, domain.ErrInvalidResetToken) {
			t.Errorf("an expired token = %v", r.err)
		}
		if m.tokens() != 0 || m.user().PasswordHash != "hash-1" {
			t.Errorf("an expired token changed the password or stayed: %d tokens", m.tokens())
		}
	})

	t.Run("a change of the user makes the tokens go", func(t *testing.T) {
		t.Parallel()
		m := resetFixture(t)
		m.issue("t", 30*time.Minute)
		u := m.user()
		u.Disabled = true
		m.as(entrySchema7, entry{Type: cmdPutUser, IAM: &iamCmd{User: &u}})
		if m.tokens() != 0 {
			t.Error("disabling a user left a token")
		}
		if r := m.issue("again", 30*time.Minute); !errors.Is(r.err, domain.ErrEntityNotFound) {
			t.Errorf("a token for a disabled user = %v", r.err)
		}
	})

	t.Run("a change of the email address makes the tokens go", func(t *testing.T) {
		t.Parallel()
		m := resetFixture(t)
		m.issue("t", 30*time.Minute)
		u := m.user()
		u.Email = "elsewhere@example.com"
		m.as(entrySchema7, entry{Type: cmdPutUser, IAM: &iamCmd{User: &u}})
		if m.tokens() != 0 {
			t.Error("a new email address left a token mailed to the old one")
		}
		if r := m.redeem("t"); !errors.Is(r.err, domain.ErrInvalidResetToken) {
			t.Errorf("a token mailed to the old address = %v", r.err)
		}
	})

	t.Run("the sweep removes expired tokens", func(t *testing.T) {
		t.Parallel()
		m := resetFixture(t)
		m.issue("t", time.Second)
		m.as(entrySchema7, entry{Type: cmdExpireSessions, IAM: &iamCmd{At: m.at.Add(time.Hour)}})
		if m.tokens() != 0 {
			t.Error("an expired token outlived the sweep")
		}
	})

	t.Run("mail settings are kept and removed", func(t *testing.T) {
		t.Parallel()
		m := newMachine7(t)
		put := schema7Entries()[cmdPutMailSettings]
		m.as(entrySchema7, put)
		state := rawStateOf(rawState(t, m.f, mailBucket()), mailBucket())
		if len(state) != 1 {
			t.Fatalf("the mail settings = %v", state)
		}
		if r := m.as(entrySchema7, schema7Entries()[cmdDeleteMailSettings]); r.err != nil {
			t.Fatalf("delete: %v", r.err)
		}
		if r := m.as(entrySchema7, schema7Entries()[cmdDeleteMailSettings]); !errors.Is(r.err, domain.ErrEntityNotFound) {
			t.Errorf("deleting none = %v", r.err)
		}
		bad := *put.IAM.Mail
		bad.TLS = "none"
		if r := m.as(entrySchema7, entry{Type: cmdPutMailSettings, IAM: &iamCmd{Mail: &bad}}); !errors.Is(r.err, domain.ErrInvalidArgument) {
			t.Errorf("settings without TLS to another machine = %v", r.err)
		}
	})

	t.Run("the release of schema 6 stops at it", func(t *testing.T) {
		t.Parallel()
		m := newMachine6(t)
		if r := m.raw(entrySchema7, schema7Entries()[cmdPutMailSettings]); !r.fatal || !errors.Is(r.err, domain.ErrUnsupportedFormat) {
			t.Fatalf("the release of schema 6 applied mail.settings.put: %+v", r)
		}
	})
}

// TestAStateOfSchema7IsOpenedOnlyByABinaryOfSchema7.
func TestAStateOfSchema7IsOpenedOnlyByABinaryOfSchema7(t *testing.T) {
	t.Parallel()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	f, err := openFSMOf(root, entrySchema7)
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{t: t, f: f, at: time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)}
	m.as(entrySchema7, schema7Entries()[cmdPutMailSettings])
	if err := f.close(); err != nil {
		t.Fatal(err)
	}
	if f, err := openFSMOf(root, entrySchema6); !errors.Is(err, domain.ErrUnsupportedFormat) {
		if f != nil {
			_ = f.close()
		}
		t.Fatalf("the release of schema 6 opens a state of schema 7: %v", err)
	}
	if f, err = openFSM(root); err != nil {
		t.Fatalf("this binary does not open its own state: %v", err)
	}
	_ = f.close()
}

// TestRollingUpgradeToSchema7: while any member is of the release of schema
// 6, mail settings are refused - nothing is logged - and once every member
// has registered schema 7 they are kept, through a node that does not lead.
func TestRollingUpgradeToSchema7(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema6[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	settings := schema7Entries()[cmdPutMailSettings].IAM.Mail.toDomain()
	refused := func(step string) {
		t.Helper()
		err := c.store("m2").PutMailSettings(ctx, settings, audit.Record{})
		if !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Fatalf("%s: PutMailSettings = %v, want a definite %v", step, err, domain.ErrUnavailable)
		}
		for _, id := range nodes {
			if err := c.store(id).WaitReady(ctx); err != nil {
				t.Fatalf("%s: node %s did not become ready: %v", step, id, err)
			}
			if schema := stateSchema(t, c.store(id).fsm); schema >= stateSchema7 {
				t.Errorf("%s: node %s: state schema %d", step, id, schema)
			}
		}
	}
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 6", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema6
		})
	}
	refused("every node of schema 6")
	for i, id := range nodes {
		c.stop(id)
		c.mu.Lock()
		c.schema6[id] = false
		c.mu.Unlock()
		c.start(id, i < 3)
		c.ready(id)
		c.register(id)
		if i < len(nodes)-1 {
			refused(fmt.Sprintf("%d of %d nodes upgraded", i+1, len(nodes)))
		}
	}
	for _, id := range nodes {
		// Upgraded to this release, which applies schema 7 and what came
		// after it.
		eventually(t, "node "+id+" to see every member on this release's schema", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == MetadataVersion
		})
	}
	if err := c.store("m2").PutMailSettings(ctx, settings, audit.Record{}); err != nil {
		t.Fatalf("PutMailSettings at level 7: %v", err)
	}
	for _, id := range nodes {
		c.ready(id)
		s := c.store(id)
		eventually(t, "node "+id+" to know the mail settings", func() bool {
			got, err := s.GetMailSettings(ctx)
			return err == nil && got.Settings.Host == "smtp.example.com"
		})
	}
}
