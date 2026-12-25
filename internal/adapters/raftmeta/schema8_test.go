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

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// Entry schema 8 (PLAN Goal AB, ADR-0038, PLAN 8.0.13a): changes made only
// from what was read.

const schema8File = "schema8.golden.txt"

// schema8Entries are the entries the golden file pins, by name.
func schema8Entries() map[string]entry {
	at := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	return map[string]entry{
		"subbucket.put to create": {Type: cmdPutSubBucket, PutSubBucket: &subBucketCmd{
			Bucket: "b", Create: true, SubBucket: subBucketRecord{Name: "reports", CreatedAt: at},
		}},
		"subbucket.delete without a policy": {Type: cmdDeleteSubBucket, DeleteSubBucket: &subBucketRefCmd{
			Bucket: "b", Name: "reports", NoPolicy: true,
		}},
		"target.put from what was read": {Type: cmdPutTarget, PutTarget: &targetCmd{
			Target: targetToRecord(porttest.SampleTarget("hook", delivery.KindWebhook)),
			Read:   &targetReadRecord{UpdatedAt: at},
		}},
	}
}

// schema8Lines is what the golden file holds: each entry as it is written.
func schema8Lines(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	entries := schema8Entries()
	for _, name := range []string{"subbucket.put to create", "subbucket.delete without a policy", "target.put from what was read"} {
		data, err := encodeEntry(entries[name], entrySchema8)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "entry\t%s\t%s\n", name, data[1:])
	}
	return b.String()
}

// TestTheEntriesOfSchema8ArePinned: the bytes of every entry schema 8 added
// are those of the golden file; each is of schema 8; the release of schema 7
// cannot read one, and this one refuses one that claims schema 7.
func TestTheEntriesOfSchema8ArePinned(t *testing.T) {
	t.Parallel()
	raw, err := fs.ReadFile(os.DirFS("testdata"), schema8File)
	if err != nil {
		t.Fatal(err)
	}
	if got := schema8Lines(t); got != string(raw) {
		t.Errorf("the entries of schema 8 are written as\n%s\nthe golden file says\n%s", got, raw)
	}
	for name, e := range schema8Entries() {
		if got := versionOf(e); got != entrySchema8 {
			t.Errorf("versionOf(%s) = %d, want %d", name, got, entrySchema8)
		}
		data, err := encodeEntry(e, entrySchema8)
		if err != nil {
			t.Fatal(err)
		}
		back, err := decodeEntry(data, entrySchema8)
		if err != nil || !reflect.DeepEqual(back, e) {
			t.Errorf("%s decodes as %+v, %v", name, back, err)
		}
		if _, err := decodeEntry(data, entrySchema7); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("the release of schema 7 reads %s: %v", name, err)
		}
		claimed := append([]byte{entrySchema7}, data[1:]...)
		if _, err := decodeEntry(claimed, entrySchema8); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("this binary reads %s in an entry that claims schema 7: %v", name, err)
		}
	}
	// A put of a sub-bucket without a condition is written as before.
	if got := versionOf(entry{Type: cmdPutSubBucket, PutSubBucket: &subBucketCmd{Bucket: "b"}}); got != entrySchema3 {
		t.Errorf("a put of a sub-bucket without a condition is of schema %d", got)
	}
	if MetadataVersion != entrySchema18 {
		t.Errorf("MetadataVersion = %d: this release announces schema 18 (ADR-0056, ADR-0057)", MetadataVersion)
	}
}

// TestTheConditionsOfSchema8: a sub-bucket created only if absent, removed
// only without a policy, a target put only as it was read - each refused by
// the state machine - and the release of schema 7 stops at them.
func TestTheConditionsOfSchema8(t *testing.T) {
	t.Parallel()
	withBucket := func(t *testing.T) *machine {
		t.Helper()
		m := newMachine(t)
		m.ok(entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "b", CreatedAt: m.at}})
		return m
	}
	policy := []byte(`{"Version":"2012-10-17","Statement":[]}`)

	t.Run("a sub-bucket is created only if absent", func(t *testing.T) {
		t.Parallel()
		m := withBucket(t)
		create := schema8Entries()["subbucket.put to create"]
		if r := m.as(entrySchema8, create); r.err != nil {
			t.Fatalf("the first create: %v", r.err)
		}
		cmd := *create.PutSubBucket
		cmd.SubBucket.Policy = policy
		if r := m.as(entrySchema8, entry{Type: cmdPutSubBucket, PutSubBucket: &cmd}); !errors.Is(r.err, domain.ErrSubBucketExists) {
			t.Errorf("a second create = %v, want %v", r.err, domain.ErrSubBucketExists)
		}
	})

	t.Run("a sub-bucket is removed without a policy asked only if it has none", func(t *testing.T) {
		t.Parallel()
		m := withBucket(t)
		m.ok(entry{Type: cmdPutSubBucket, PutSubBucket: &subBucketCmd{Bucket: "b", SubBucket: subBucketRecord{
			Name: "reports", CreatedAt: m.at, Policy: policy,
		}}})
		remove := schema8Entries()["subbucket.delete without a policy"]
		if r := m.as(entrySchema8, remove); !errors.Is(r.err, domain.ErrConflict) {
			t.Errorf("removing one that has a policy = %v, want a conflict", r.err)
		}
		m.ok(entry{Type: cmdPutSubBucket, PutSubBucket: &subBucketCmd{Bucket: "b", SubBucket: subBucketRecord{Name: "reports", CreatedAt: m.at}}})
		if r := m.as(entrySchema8, remove); r.err != nil {
			t.Errorf("removing one without a policy = %v", r.err)
		}
	})

	t.Run("a target is put only as it was read", func(t *testing.T) {
		t.Parallel()
		m := withBucket(t)
		read := schema8Entries()["target.put from what was read"]
		if r := m.as(entrySchema8, read); !errors.Is(r.err, domain.ErrConflict) {
			t.Errorf("a change of a target that is not there = %v, want a conflict", r.err)
		}
		cmd := *read.PutTarget
		cmd.Read = &targetReadRecord{Absent: true}
		absent := entry{Type: cmdPutTarget, PutTarget: &cmd}
		if r := m.as(entrySchema8, absent); r.err != nil {
			t.Fatalf("a create of a target that is not there: %v", r.err)
		}
		if r := m.as(entrySchema8, absent); !errors.Is(r.err, domain.ErrConflict) {
			t.Errorf("a second create = %v, want a conflict", r.err)
		}
	})

	t.Run("the release of schema 7 stops at them", func(t *testing.T) {
		t.Parallel()
		for name, e := range schema8Entries() {
			m := newMachine7(t)
			if r := m.raw(entrySchema8, e); !r.fatal || !errors.Is(r.err, domain.ErrUnsupportedFormat) {
				t.Errorf("the release of schema 7 applied %s: %+v", name, r)
			}
		}
	})
}

// TestRollingUpgradeToSchema8: while any member is of the release of schema
// 7, a create of a sub-bucket is refused, definitely; once every member has
// registered schema 8 it is made through a node that does not lead, and a
// second create of the name is refused, whichever node it comes through.
func TestRollingUpgradeToSchema8(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.schema7[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	if err := c.store("m2").CreateBucket(ctx, bucket.Bucket{Name: "b", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	sub := bucket.SubBucket{Name: "reports", CreatedAt: time.Now().UTC()}
	refused := func(step string) {
		t.Helper()
		err := c.store("s4").CreateSubBucket(ctx, "b", sub, audit.Record{})
		if !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Fatalf("%s: CreateSubBucket = %v, want a definite %v", step, err, domain.ErrUnavailable)
		}
	}
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 7", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema7
		})
	}
	refused("every node of schema 7")
	for i, id := range nodes {
		c.stop(id)
		c.mu.Lock()
		c.schema7[id] = false
		c.mu.Unlock()
		c.start(id, i < 3)
		c.ready(id)
		c.register(id)
		if i < len(nodes)-1 {
			refused(fmt.Sprintf("%d of %d nodes upgraded", i+1, len(nodes)))
		}
	}
	// This binary is of schema 10 (ADR-0041): every member upgraded from 7
	// is past 8.
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 8 or later", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level >= entrySchema8
		})
	}
	if err := c.store("s4").CreateSubBucket(ctx, "b", sub, audit.Record{}); err != nil {
		t.Fatalf("CreateSubBucket at level 8: %v", err)
	}
	if err := c.store("m1").CreateSubBucket(ctx, "b", sub, audit.Record{}); !errors.Is(err, domain.ErrSubBucketExists) {
		t.Errorf("a second create at level 8 = %v, want %v", err, domain.ErrSubBucketExists)
	}
	for _, id := range nodes {
		c.ready(id)
		s := c.store(id)
		eventually(t, "node "+id+" to know the sub-bucket", func() bool {
			_, err := s.GetSubBucket(ctx, "b", "reports")
			return err == nil
		})
	}
}
