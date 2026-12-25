package app_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// userWithPolicy makes a user of the fixture's IAM whose one role grants
// the statements given, and returns them as their console session would.
func (e *engineFixture) userWithPolicy(t *testing.T, name string, statements ...string) iam.Principal {
	t.Helper()
	ctx := context.Background()
	doc, err := iam.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[` + strings.Join(statements, ",") + `]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.b.trail.PutPolicy(ctx, iam.Policy{Name: name + "-policy", Document: doc, CreatedAt: testNow}, true, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := e.b.trail.PutRole(ctx, iam.Role{Name: name + "-role", Policies: []string{name + "-policy"}, CreatedAt: testNow}, true, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := e.b.trail.PutUser(ctx, iam.User{Name: name, Roles: []string{name + "-role"}, CreatedAt: testNow}, true, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	identity, err := e.b.trail.ResolveUser(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	return iam.Principal{User: name, UserCreatedAt: identity.User.CreatedAt, Policies: identity.Policies, PolicyNames: identity.PolicyNames}
}

// grant is a statement allowing actions on resources.
func grant(actions, resources string) string {
	return fmt.Sprintf(`{"Effect":"Allow","Action":%s,"Resource":%s}`, actions, resources)
}

// refuse is a statement denying actions on resources.
func refuse(actions, resources string) string {
	return fmt.Sprintf(`{"Effect":"Deny","Action":%s,"Resource":%s}`, actions, resources)
}

// startRestore is the right to start a restore.
var startRestore = grant(`"admin:StartRestore"`, `"*"`)

// TestRestoreRightsByKey: a data restore asks the initiator's rights key by
// key - to list and read the source, to write each key in the target - so
// a key-scoped deny holds and a key-scoped allow is enough; the dry run
// counts what is denied, and a restore of which nothing may be written is
// refused (review of PLAN BQ.16-BQ.19, BLOCKER 2 and MAJOR 2).
func TestRestoreRightsByKey(t *testing.T) {
	t.Parallel()
	read := grant(`["s3:ListBucket","s3:GetObject"]`, `["arn:aws:s3:::photos","arn:aws:s3:::photos/*"]`)
	for _, tc := range []struct {
		name       string
		statements []string
		// start is what Start fails with; then nothing runs.
		start error
		// denied and versions are what the dry run and the restore count.
		denied, versions int64
		state            backup.RestoreState
		written          []string
	}{
		{
			name:       "everything allowed",
			statements: []string{startRestore, read, grant(`"s3:PutObject"`, `"arn:aws:s3:::fresh/*"`)},
			versions:   2, state: backup.RestoreDone, written: []string{"a", "b"},
		},
		{
			name:       "a key-scoped deny",
			statements: []string{startRestore, read, grant(`"s3:PutObject"`, `"arn:aws:s3:::fresh/*"`), refuse(`"s3:PutObject"`, `"arn:aws:s3:::fresh/b"`)},
			denied:     1, versions: 1, state: backup.RestorePartial, written: []string{"a"},
		},
		{
			name:       "a key-scoped allow",
			statements: []string{startRestore, read, grant(`"s3:PutObject"`, `"arn:aws:s3:::fresh/a"`)},
			denied:     1, versions: 1, state: backup.RestorePartial, written: []string{"a"},
		},
		{
			name:       "a source key not readable",
			statements: []string{startRestore, read, grant(`"s3:PutObject"`, `"arn:aws:s3:::fresh/*"`), refuse(`"s3:GetObject"`, `"arn:aws:s3:::photos/a"`)},
			denied:     1, versions: 1, state: backup.RestorePartial, written: []string{"b"},
		},
		{
			name:       "nothing may be written",
			statements: []string{startRestore, read},
			start:      domain.ErrAccessDenied, denied: 2,
		},
		{
			name:       "the source may not be listed",
			statements: []string{startRestore, grant(`"s3:GetObject"`, `"arn:aws:s3:::photos/*"`), grant(`"s3:PutObject"`, `"arn:aws:s3:::fresh/*"`)},
			start:      domain.ErrAccessDenied,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			e, r := backedUp(t)
			e.createBucket(t, "fresh")
			p := e.userWithPolicy(t, "carol", tc.statements...)
			service, executor := e.restorer()
			q := backup.RestoreRequest{Kind: backup.RestoreData, Backup: r.ID, Mode: backup.ModeCurrent, Selections: []backup.Selection{{Bucket: "photos", Target: "fresh"}}}
			dry := q
			dry.DryRun = true
			report, err := service.Start(ctx, p, dry)
			switch {
			case errors.Is(tc.start, domain.ErrAccessDenied) && tc.denied == 0:
				if !errors.Is(err, domain.ErrAccessDenied) {
					t.Fatalf("the dry run = %v, want refused", err)
				}
			case err != nil:
				t.Fatalf("the dry run = %v", err)
			default:
				if s := report.Report.Selections[0]; s.Denied != tc.denied || s.Versions != tc.versions {
					t.Errorf("the dry run counts %d denied and %d versions, want %d and %d", s.Denied, s.Versions, tc.denied, tc.versions)
				}
			}
			started, err := service.Start(ctx, p, q)
			if tc.start != nil {
				if !errors.Is(err, tc.start) {
					t.Errorf("Start = %v, want %v", err, tc.start)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			claimed, err := e.b.store.ClaimRestore(ctx, started.Restore.ID, "node-a", started.Restore.Epoch)
			if err != nil {
				t.Fatal(err)
			}
			if err := executor.Run(ctx, claimed.ID); err != nil {
				t.Fatal(err)
			}
			got, _ := e.b.store.GetRestore(ctx, claimed.ID)
			if got.State != tc.state || got.Stats.Denied != tc.denied || got.Stats.Versions != tc.versions {
				t.Errorf("the restore = %s %s %+v", got.State, got.Class, got.Stats)
			}
			var keys []string
			for key := range latestOf(e.stateOf(t, "fresh")) {
				keys = append(keys, key)
			}
			if !sameKeys(keys, tc.written) {
				t.Errorf("written %v, want %v", keys, tc.written)
			}
		})
	}
}

// sameKeys reports whether two lists hold the same keys.
func sameKeys(a, b []string) bool {
	seen := map[string]int{}
	for _, k := range a {
		seen[k]++
	}
	for _, k := range b {
		seen[k]--
	}
	for _, n := range seen {
		if n != 0 {
			return false
		}
	}
	return true
}

// TestRestoreRightsOfLocksAndTags: keeping a version's retention, legal
// hold or tags needs the right to set them.
func TestRestoreRightsOfLocksAndTags(t *testing.T) {
	t.Parallel()
	base := []string{
		startRestore, grant(`["s3:ListBucket","s3:GetObject"]`, `["arn:aws:s3:::photos","arn:aws:s3:::photos/*"]`),
		grant(`"s3:PutObject"`, `"arn:aws:s3:::fresh/*"`),
	}
	for _, tc := range []struct {
		name   string
		tagged bool
		extra  []string
		denied int64
	}{
		{"tags without the right", true, nil, 1},
		{"tags with the right", true, []string{grant(`"s3:PutObjectTagging"`, `"arn:aws:s3:::fresh/*"`)}, 0},
		{"no tags", false, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			e := newEngineFixture(t, nil)
			in := app.PutInput{Bucket: "photos", Key: "t", Body: bytes.NewReader([]byte("tagged")), Size: 6}
			if tc.tagged {
				in.Tags = []object.Tag{{Key: "k", Value: "v"}}
			}
			if _, err := e.objects.Put(ctx, porttest.Root(), in); err != nil {
				t.Fatal(err)
			}
			r := e.backup(t)
			e.createBucket(t, "fresh")
			service, _ := e.restorer()
			p := e.userWithPolicy(t, "dave", append(base, tc.extra...)...)
			report, err := service.Start(ctx, p, backup.RestoreRequest{
				Kind: backup.RestoreData, Backup: r.ID, Mode: backup.ModeCurrent, DryRun: true, Selections: []backup.Selection{{Bucket: "photos", Target: "fresh"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := report.Report.Selections[0].Denied; got != tc.denied {
				t.Errorf("denied %d, want %d", got, tc.denied)
			}
		})
	}
}

// TestRestoreCreatesItsTarget: a target that is not there is created by
// the restore, as its caller, keeping versions and with Object Lock as the
// backed-up bucket had it - in both modes - once the caller may create it
// (review of PLAN BQ.16-BQ.19, MAJOR 1).
func TestRestoreCreatesItsTarget(t *testing.T) {
	t.Parallel()
	for _, mode := range []backup.RestoreMode{backup.ModeFaithful, backup.ModeCurrent} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			e, r := backedUp(t)
			service, _ := e.restorer()
			q := backup.RestoreRequest{Kind: backup.RestoreData, Backup: r.ID, Mode: mode, Selections: []backup.Selection{{Bucket: "photos", Target: "made"}}}
			noCreate := e.userWithPolicy(t, "erin", startRestore,
				grant(`["s3:ListBucket","s3:GetObject"]`, `["arn:aws:s3:::photos","arn:aws:s3:::photos/*"]`), grant(`"s3:PutObject"`, `"arn:aws:s3:::made/*"`))
			if _, err := service.Start(ctx, noCreate, q); !errors.Is(err, domain.ErrAccessDenied) {
				t.Errorf("a restore by one who may not create the target = %v", err)
			}
			if _, err := e.meta.GetBucket(ctx, "made"); !errors.Is(err, domain.ErrBucketNotFound) {
				t.Errorf("the target was made for one who may not: %v", err)
			}
			got := e.restore(t, porttest.Root(), q)
			if got.State != backup.RestoreDone {
				t.Fatalf("the restore = %s %s %+v\n%s", got.State, got.Class, got.Stats, e.logs)
			}
			b, err := e.meta.GetBucket(ctx, "made")
			if err != nil || b.Versioning != "Enabled" || b.ObjectLock || b.CreatedBy != "root" {
				t.Errorf("the target made = %+v, %v", b, err)
			}
			if len(latestOf(e.stateOf(t, "made"))) != 2 {
				t.Errorf("the target holds %v", e.stateOf(t, "made"))
			}
			var made bool
			e.b.auditor.Flush(ctx)
			records, err := e.b.trail.ListAudit(ctx, 0, 1000)
			if err != nil {
				t.Fatal(err)
			}
			for _, rec := range records {
				if rec.Action == string(iam.ActionCreateBucket) && strings.HasSuffix(rec.Resource, ":::made") && rec.Details["restore_of"] == r.ID {
					made = true
				}
			}
			if !made {
				t.Errorf("the target's creation was not audited: %+v", records)
			}
		})
	}
}

// TestRestoreLeaseAndFence: one object that takes longer than the lease to
// read keeps its claim, renewed as it goes; a node whose claim was taken
// over commits nothing more (review of PLAN BQ.16-BQ.19, BLOCKER 3).
func TestRestoreLeaseAndFence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// takeOver has node-b take the claim while node-a reads.
		takeOver bool
	}{
		{"renewed while it reads", false},
		{"taken over while it reads", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			e := newEngineFixture(t, nil)
			big := randomBytes(t, repo.ChunkSize+1)
			e.put(t, "photos", "big", big)
			r := e.backup(t)
			e.createBucket(t, "fresh")
			service, executor := e.restorer()
			started, err := service.Start(ctx, porttest.Root(), backup.RestoreRequest{
				Kind: backup.RestoreData, Backup: r.ID, Mode: backup.ModeCurrent, Selections: []backup.Selection{{Bucket: "photos", Target: "fresh"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			claimed, err := e.b.store.ClaimRestore(ctx, started.Restore.ID, "node-a", started.Restore.Epoch)
			if err != nil {
				t.Fatal(err)
			}
			chunks, tookOver := 0, false
			e.vault(t).OnGet(func(name string) {
				if class, _, _, err := repo.ParseName(name); err != nil || class != repo.ClassChunk {
					return
				}
				chunks++
				// Each chunk takes three quarters of the lease.
				e.clock.Advance(backup.Lease * 3 / 4)
				if chunks < 2 {
					return
				}
				now, _ := e.b.store.GetRestore(ctx, claimed.ID)
				if tc.takeOver {
					e.clock.Advance(2 * backup.Lease)
					if _, err := e.b.store.ClaimRestore(ctx, claimed.ID, "node-b", now.Epoch); err != nil {
						t.Errorf("node-b could not take over: %v", err)
					}
					tookOver = true
					return
				}
				// Past the lease the claim was taken with, it holds.
				if _, err := e.b.store.ClaimRestore(ctx, claimed.ID, "node-b", now.Epoch); !errors.Is(err, backup.ErrNotHolder) {
					t.Errorf("node-b took a claim being renewed: %v", err)
				}
			})
			if err := executor.Run(ctx, claimed.ID); err != nil {
				t.Fatal(err)
			}
			got, _ := e.b.store.GetRestore(ctx, claimed.ID)
			written := latestOf(e.stateOf(t, "fresh"))
			if tc.takeOver {
				if !tookOver || got.Holder != "node-b" || got.State != backup.RestoreRunning {
					t.Errorf("after the takeover = %s held by %s", got.State, got.Holder)
				}
				if len(written) != 0 {
					t.Errorf("the node taken over wrote %d keys", len(written))
				}
				return
			}
			if got.State != backup.RestoreDone || written["big"] != string(big) {
				t.Errorf("the restore = %s %s %+v; big written: %v", got.State, got.Class, got.Stats, written["big"] == string(big))
			}
		})
	}
}

// TestRestoreByAnAPIKey: a restore asked with an API key is held by that
// key: its inline policy bounds it, and its revocation stops it (review of
// PLAN BQ.16-BQ.19, MAJOR 3).
func TestRestoreByAnAPIKey(t *testing.T) {
	t.Parallel()
	statements := []string{
		startRestore, grant(`["s3:ListBucket","s3:GetObject"]`, `["arn:aws:s3:::photos","arn:aws:s3:::photos/*"]`),
		grant(`"s3:PutObject"`, `"arn:aws:s3:::fresh/*"`),
	}
	for _, tc := range []struct {
		name    string
		bound   string
		revoke  bool
		state   backup.RestoreState
		class   backup.Class
		written int
	}{
		{"the key's bound holds", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"*","Resource":"*"},{"Effect":"Deny","Action":"s3:PutObject","Resource":"arn:aws:s3:::fresh/b"}]}`, false, backup.RestorePartial, "", 1},
		{"revoked as it runs", "", true, backup.RestoreFailed, backup.ClassForbidden, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			e, r := backedUp(t)
			e.createBucket(t, "fresh")
			p := e.userWithPolicy(t, "frank", statements...)
			key := iam.APIKey{AccessKeyID: "AKIDFRANK00000000001", Owner: "frank", CreatedAt: testNow}
			if tc.bound != "" {
				doc, err := iam.ParsePolicy([]byte(tc.bound))
				if err != nil {
					t.Fatal(err)
				}
				key.InlinePolicy = &doc
			}
			if err := e.b.trail.CreateAPIKey(ctx, key, audit.Record{}); err != nil {
				t.Fatal(err)
			}
			p.AccessKeyID, p.Boundary = key.AccessKeyID, key.InlinePolicy
			service, executor := e.restorer()
			started, err := service.Start(ctx, p, backup.RestoreRequest{
				Kind: backup.RestoreData, Backup: r.ID, Mode: backup.ModeCurrent, Selections: []backup.Selection{{Bucket: "photos", Target: "fresh"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if started.Restore.InitiatorKey != key.AccessKeyID {
				t.Errorf("the restore keeps the key %q", started.Restore.InitiatorKey)
			}
			claimed, err := e.b.store.ClaimRestore(ctx, started.Restore.ID, "node-a", started.Restore.Epoch)
			if err != nil {
				t.Fatal(err)
			}
			if tc.revoke {
				revoked := false
				e.vault(t).OnGet(func(name string) {
					if class, _, _, err := repo.ParseName(name); err != nil || class != repo.ClassChunk || revoked {
						return
					}
					revoked = true
					if err := e.b.trail.DeleteAPIKey(ctx, key.AccessKeyID, audit.Record{}); err != nil {
						t.Error(err)
					}
					e.clock.Advance(2 * backup.CheckpointEvery)
				})
			}
			if err := executor.Run(ctx, claimed.ID); err != nil {
				t.Fatal(err)
			}
			got, _ := e.b.store.GetRestore(ctx, claimed.ID)
			if got.State != tc.state || got.Class != tc.class {
				t.Errorf("the restore = %s %s %+v", got.State, got.Class, got.Stats)
			}
			if n := len(latestOf(e.stateOf(t, "fresh"))); n != tc.written {
				t.Errorf("%d keys written, want %d", n, tc.written)
			}
		})
	}
}

// TestRestoreConflictAtCommit: a key written into the target after the
// restore looked and before it commits is not written over, unless the
// policy is a new version: the commit is made only where the key is still
// absent, decided where it is committed.
func TestRestoreConflictAtCommit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		policy backup.ConflictPolicy
		state  backup.RestoreState
		mine   bool
	}{
		{backup.ConflictSkip, backup.RestoreDone, true},
		{backup.ConflictFail, backup.RestoreFailed, true},
		{backup.ConflictNewVersion, backup.RestoreDone, false},
	} {
		t.Run(string(tc.policy), func(t *testing.T) {
			t.Parallel()
			e, r := backedUp(t)
			e.createBucket(t, "fresh")
			wrote := false
			e.vault(t).OnGet(func(name string) {
				if class, _, _, err := repo.ParseName(name); err != nil || class != repo.ClassChunk || wrote {
					return
				}
				wrote = true
				e.put(t, "fresh", "a", []byte("mine"))
			})
			got := e.restore(t, porttest.Root(), backup.RestoreRequest{
				Kind: backup.RestoreData, Backup: r.ID, Mode: backup.ModeCurrent, Conflict: tc.policy,
				Selections: []backup.Selection{{Bucket: "photos", Target: "fresh"}},
			})
			if got.State != tc.state || (tc.policy != backup.ConflictNewVersion && got.Stats.Conflicts != 1) {
				t.Errorf("the restore = %s %s %+v", got.State, got.Class, got.Stats)
			}
			if now := latestOf(e.stateOf(t, "fresh"))["a"]; (now == "mine") != tc.mine {
				t.Errorf("a = %q after the restore", now)
			}
		})
	}
}

// TestRestoreKeyAsks: what a restore asks of its initiator for one entry:
// to read the source key and to write it in the target - a delete marker
// is asked as a deletion, s3:DeleteObject - and to set the retention, the
// legal hold and the tags it keeps (review of PLAN BQ.20).
func TestRestoreKeyAsks(t *testing.T) {
	t.Parallel()
	p := porttest.Root()
	keep := backup.RestoreRequest{ObjectLock: backup.LockKeep}
	drop := backup.RestoreRequest{ObjectLock: backup.LockDrop}
	for _, tc := range []struct {
		name  string
		q     backup.RestoreRequest
		entry repo.Entry
		want  []iam.Action
	}{
		{"a version", keep, repo.Entry{Bucket: "photos", Key: "a"}, []iam.Action{iam.ActionGetObject, iam.ActionPutObject}},
		{"a delete marker", keep, repo.Entry{Bucket: "photos", Key: "a", DeleteMarker: true, LegalHold: true}, []iam.Action{iam.ActionGetObject, iam.ActionDeleteObject}},
		{
			"a locked, held, tagged version", keep,
			repo.Entry{Bucket: "photos", Key: "a", LockMode: "GOVERNANCE", LegalHold: true, Tags: map[string]string{"t": "v"}},
			[]iam.Action{iam.ActionGetObject, iam.ActionPutObject, iam.ActionPutObjectRetention, iam.ActionPutObjectLegalHold, iam.ActionPutObjectTagging},
		},
		{"locks dropped", drop, repo.Entry{Bucket: "photos", Key: "a", LockMode: "GOVERNANCE", LegalHold: true}, []iam.Action{iam.ActionGetObject, iam.ActionPutObject}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			asks := app.RestoreKeyAsks(p, tc.q, tc.entry, "copy")
			got := make([]iam.Action, 0, len(asks))
			for i, ask := range asks {
				got = append(got, ask.Action)
				if want := map[bool]string{true: "photos", false: "copy"}[i == 0]; ask.Resource.Bucket != want || ask.Resource.Key != "a" {
					t.Errorf("ask %d is of %+v", i, ask.Resource)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("asks = %v, want %v", got, tc.want)
			}
		})
	}
}
