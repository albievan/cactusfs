package backup_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain/backup"
)

func TestRestoreRequestValidate(t *testing.T) {
	t.Parallel()
	sources := map[string]backup.SourceBucket{"photos": {}, "locked": {LockEnabled: true}, "docs": {}}
	targets := map[string]backup.TargetBucket{
		"photos":     {Exists: true, Empty: false},
		"empty":      {Exists: true, Empty: true},
		"busy":       {Exists: true, Empty: true, Restoring: true},
		"lockless":   {Exists: true, Empty: true},
		"lockedgood": {Exists: true, Empty: true, LockEnabled: true},
	}
	data := func(mode backup.RestoreMode, sel ...backup.Selection) backup.RestoreRequest {
		return backup.RestoreRequest{Backup: hexID(1), Mode: mode, Selections: sel}.Normalized()
	}
	with := func(q backup.RestoreRequest, change func(*backup.RestoreRequest)) backup.RestoreRequest {
		change(&q)
		return q
	}
	config := backup.RestoreRequest{Kind: backup.RestoreConfig, At: now, Sections: []backup.ConfigSection{backup.SectionIAM}}
	many := make([]backup.Selection, backup.MaxSelections+1)
	for i := range many {
		many[i] = backup.Selection{Bucket: fmt.Sprintf("b%04d", i)}
	}
	tooManyPrefixes := make([]string, backup.MaxPrefixes+1)
	for i := range tooManyPrefixes {
		tooManyPrefixes[i] = fmt.Sprintf("p%d/", i)
	}
	tests := []struct {
		name string
		q    backup.RestoreRequest
		want error
	}{
		{"faithful into a new bucket", data(backup.ModeFaithful, backup.Selection{Bucket: "photos", Target: "photos-dr"}), nil},
		{"faithful into an empty bucket", data(backup.ModeFaithful, backup.Selection{Bucket: "photos", Target: "empty"}), nil},
		{"faithful into a bucket with objects", data(backup.ModeFaithful, backup.Selection{Bucket: "photos"}), backup.ErrTargetNotEmpty},
		{"faithful with a conflict policy", with(data(backup.ModeFaithful, backup.Selection{Bucket: "docs"}), func(q *backup.RestoreRequest) { q.Conflict = backup.ConflictSkip }), backup.ErrInvalid},
		{"current into a bucket with objects", data(backup.ModeCurrent, backup.Selection{Bucket: "photos", Prefixes: []string{"2026/"}}), nil},
		{"current, new-version", with(data(backup.ModeCurrent, backup.Selection{Bucket: "photos"}), func(q *backup.RestoreRequest) { q.Conflict = backup.ConflictNewVersion }), nil},
		{"current, a bad policy", with(data(backup.ModeCurrent, backup.Selection{Bucket: "photos"}), func(q *backup.RestoreRequest) { q.Conflict = "overwrite" }), backup.ErrInvalid},
		{"into a bucket being restored", data(backup.ModeCurrent, backup.Selection{Bucket: "photos", Target: "busy"}), backup.ErrTargetState},
		{"locks kept where there is no Object Lock", data(backup.ModeFaithful, backup.Selection{Bucket: "locked", Target: "lockless"}), backup.ErrTargetState},
		{"locks dropped when asked", with(data(backup.ModeFaithful, backup.Selection{Bucket: "locked", Target: "lockless"}), func(q *backup.RestoreRequest) { q.ObjectLock = backup.LockDrop }), nil},
		{"locks kept into a new bucket", data(backup.ModeFaithful, backup.Selection{Bucket: "locked", Target: "fresh"}), nil},
		{"locks kept with Object Lock", data(backup.ModeCurrent, backup.Selection{Bucket: "locked", Target: "lockedgood"}), nil},
		{"a bad lock policy", with(data(backup.ModeFaithful, backup.Selection{Bucket: "docs"}), func(q *backup.RestoreRequest) { q.ObjectLock = "ignore" }), backup.ErrInvalid},
		{"no such bucket", data(backup.ModeCurrent, backup.Selection{Bucket: "gone"}), backup.ErrNotFound},
		{"two into one", data(backup.ModeCurrent, backup.Selection{Bucket: "photos", Target: "x12"}, backup.Selection{Bucket: "docs", Target: "x12"}), backup.ErrInvalid},
		{"a bucket twice", data(backup.ModeCurrent, backup.Selection{Bucket: "docs"}, backup.Selection{Bucket: "docs", Target: "d2x"}), backup.ErrInvalid},
		{"a bad target", data(backup.ModeCurrent, backup.Selection{Bucket: "docs", Target: "D"}), backup.ErrInvalid},
		{"no bucket", data(backup.ModeCurrent), backup.ErrInvalid},
		{"too many buckets", data(backup.ModeCurrent, many...), backup.ErrInvalid},
		{"too many prefixes", data(backup.ModeCurrent, backup.Selection{Bucket: "docs", Prefixes: tooManyPrefixes}), backup.ErrInvalid},
		{"an empty prefix", data(backup.ModeCurrent, backup.Selection{Bucket: "docs", Prefixes: []string{""}}), backup.ErrInvalid},
		{"a prefix twice", data(backup.ModeCurrent, backup.Selection{Bucket: "docs", Prefixes: []string{"a", "a"}}), backup.ErrInvalid},
		{"a prefix not UTF-8", data(backup.ModeCurrent, backup.Selection{Bucket: "docs", Prefixes: []string{"\xff"}}), backup.ErrInvalid},
		{"no mode", data("", backup.Selection{Bucket: "docs"}), backup.ErrInvalid},
		{"sections in a data restore", with(data(backup.ModeCurrent, backup.Selection{Bucket: "docs"}), func(q *backup.RestoreRequest) { q.Sections = []backup.ConfigSection{backup.SectionIAM} }), backup.ErrInvalid},
		{"a backup and a time", with(data(backup.ModeCurrent, backup.Selection{Bucket: "docs"}), func(q *backup.RestoreRequest) { q.At = now }), backup.ErrInvalid},
		{"neither", with(data(backup.ModeCurrent, backup.Selection{Bucket: "docs"}), func(q *backup.RestoreRequest) { q.Backup = "" }), backup.ErrInvalid},
		{"a bad backup", with(data(backup.ModeCurrent, backup.Selection{Bucket: "docs"}), func(q *backup.RestoreRequest) { q.Backup = "x" }), backup.ErrInvalid},
		{"a bad kind", with(data(backup.ModeCurrent, backup.Selection{Bucket: "docs"}), func(q *backup.RestoreRequest) { q.Kind = "all" }), backup.ErrInvalid},
		{"config", config, nil},
		{"config of some buckets", with(config, func(q *backup.RestoreRequest) {
			q.Sections = []backup.ConfigSection{backup.SectionBuckets, backup.SectionIAM}
			q.Selections = []backup.Selection{{Bucket: "docs"}}
		}), nil},
		{"config without sections", with(config, func(q *backup.RestoreRequest) { q.Sections = nil }), backup.ErrInvalid},
		{"config with a mode", with(config, func(q *backup.RestoreRequest) { q.Mode = backup.ModeCurrent }), backup.ErrInvalid},
		{"config, a section twice", with(config, func(q *backup.RestoreRequest) { q.Sections = append(q.Sections, backup.SectionIAM) }), backup.ErrInvalid},
		{"config, a bad section", with(config, func(q *backup.RestoreRequest) { q.Sections = []backup.ConfigSection{"secrets"} }), backup.ErrInvalid},
		{"config, buckets without the section", with(config, func(q *backup.RestoreRequest) { q.Selections = []backup.Selection{{Bucket: "docs"}} }), backup.ErrInvalid},
		{"config, a bucket elsewhere", with(config, func(q *backup.RestoreRequest) {
			q.Sections = []backup.ConfigSection{backup.SectionBuckets}
			q.Selections = []backup.Selection{{Bucket: "docs", Target: "other"}}
		}), backup.ErrInvalid},
		{"config, a bucket twice", with(config, func(q *backup.RestoreRequest) {
			q.Sections = []backup.ConfigSection{backup.SectionBuckets}
			q.Selections = []backup.Selection{{Bucket: "docs"}, {Bucket: "docs"}}
		}), backup.ErrInvalid},
		{"config, no such bucket", with(config, func(q *backup.RestoreRequest) {
			q.Sections = []backup.ConfigSection{backup.SectionBuckets}
			q.Selections = []backup.Selection{{Bucket: "gone"}}
		}), backup.ErrNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.q.Validate(sources, targets)
			if !errors.Is(err, tt.want) || (tt.want == nil) != (err == nil) {
				t.Errorf("Validate = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestRestoreRequestNormalized(t *testing.T) {
	t.Parallel()
	q := backup.RestoreRequest{Mode: backup.ModeCurrent}.Normalized()
	if q.Kind != backup.RestoreData || q.Conflict != backup.ConflictSkip || q.ObjectLock != backup.LockKeep {
		t.Errorf("Normalized = %+v", q)
	}
	c := backup.RestoreRequest{Kind: backup.RestoreConfig}.Normalized()
	if c.Conflict != "" || c.ObjectLock != "" {
		t.Errorf("a config restore normalized = %+v", c)
	}
	if (backup.Selection{Bucket: "a"}).TargetOf() != "a" || (backup.Selection{Bucket: "a", Target: "b"}).TargetOf() != "b" {
		t.Error("TargetOf")
	}
}

func TestResolveAt(t *testing.T) {
	t.Parallel()
	mk := func(n int, cut time.Time, state backup.RunState, data, config bool) backup.Run {
		r := run(n)
		r.State, r.CutTime = state, cut
		if data {
			r.Manifest = hash(n)
		}
		if config {
			r.ConfigManifest = hash(n + 100)
		}
		return r
	}
	t0 := now.Add(-48 * time.Hour)
	runs := []backup.Run{
		mk(1, t0, backup.RunSucceeded, true, true),
		mk(2, t0.Add(24*time.Hour), backup.RunSucceeded, false, true),
		mk(3, t0.Add(25*time.Hour), backup.RunFailed, false, false),
		mk(4, t0.Add(30*time.Hour), backup.RunSucceeded, true, false),
		mk(5, t0.Add(30*time.Hour), backup.RunSucceeded, true, false),
	}
	tests := []struct {
		kind backup.RestoreKind
		at   time.Time
		want string
	}{
		{backup.RestoreData, t0, hexID(1)},
		{backup.RestoreData, t0.Add(29 * time.Hour), hexID(1)},
		{backup.RestoreData, now, hexID(5)},
		{backup.RestoreConfig, now, hexID(2)},
		{backup.RestoreConfig, t0.Add(time.Hour), hexID(1)},
		{backup.RestoreData, t0.Add(-time.Second), ""},
	}
	for _, tt := range tests {
		got, err := backup.ResolveAt(runs, tt.kind, tt.at)
		if tt.want == "" {
			if !errors.Is(err, backup.ErrNotFound) {
				t.Errorf("ResolveAt(%s, %v) = %v", tt.kind, tt.at, err)
			}
			continue
		}
		if err != nil || got.ID != tt.want {
			t.Errorf("ResolveAt(%s, %v) = %s, %v; want %s", tt.kind, tt.at, got.ID, err, tt.want)
		}
	}
}

func restore(n int, targets ...string) backup.Restore {
	var sel []backup.Selection
	for _, t := range targets {
		sel = append(sel, backup.Selection{Bucket: "src", Target: t})
	}
	return backup.Restore{
		ID: hexID(n), Backup: hexID(99), Initiator: "user/alice",
		Request: backup.RestoreRequest{Kind: backup.RestoreData, Backup: hexID(99), Mode: backup.ModeCurrent, Selections: sel},
	}
}

func TestStartRestore(t *testing.T) {
	t.Parallel()
	running, err := backup.StartRestore(nil, restore(1, "a12"), now)
	if err != nil || running.State != backup.RestoreRunning || !running.CreatedAt.Equal(now) {
		t.Fatalf("StartRestore = %+v, %v", running, err)
	}
	ended := restore(2, "b12")
	ended.State = backup.RestoreDone
	configRunning := backup.Restore{
		ID: hexID(3), Backup: hexID(9), Initiator: "x", State: backup.RestoreRunning,
		Request: backup.RestoreRequest{Kind: backup.RestoreConfig},
	}
	tests := []struct {
		name   string
		stored []backup.Restore
		r      backup.Restore
		want   error
	}{
		{"another bucket", []backup.Restore{running}, restore(4, "c12"), nil},
		{"one that ended", []backup.Restore{ended}, restore(4, "b12"), nil},
		{"the same bucket", []backup.Restore{running}, restore(4, "a12"), backup.ErrTargetState},
		{"a second config restore", []backup.Restore{configRunning}, backup.Restore{ID: hexID(4), Backup: hexID(9), Initiator: "x", Request: backup.RestoreRequest{Kind: backup.RestoreConfig}}, backup.ErrTargetState},
		{"data beside config", []backup.Restore{configRunning}, restore(4, "a12"), nil},
		{"the ID taken", []backup.Restore{running}, restore(1, "z12"), backup.ErrInvalid},
		{"a bad ID", nil, func() backup.Restore { r := restore(1, "a12"); r.ID = "x"; return r }(), backup.ErrInvalid},
		{"no backup", nil, func() backup.Restore { r := restore(1, "a12"); r.Backup = ""; return r }(), backup.ErrInvalid},
		{"no initiator", nil, func() backup.Restore { r := restore(1, "a12"); r.Initiator = ""; return r }(), backup.ErrInvalid},
		{"a dry run", nil, func() backup.Restore { r := restore(1, "a12"); r.Request.DryRun = true; return r }(), backup.ErrInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := backup.StartRestore(tt.stored, tt.r, now)
			if !errors.Is(err, tt.want) || (tt.want == nil) != (err == nil) {
				t.Errorf("StartRestore = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestRestoreLifecycle(t *testing.T) {
	t.Parallel()
	start := func() backup.Restore {
		r, err := backup.StartRestore(nil, restore(1, "a12"), now)
		if err != nil {
			t.Fatal(err)
		}
		if r, err = backup.ClaimRestore(r, "n1", 0, now); err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := start()
	if _, err := backup.ClaimRestore(r, "n2", 1, now.Add(time.Second)); !errors.Is(err, backup.ErrNotHolder) {
		t.Errorf("a claim within the lease = %v", err)
	}
	r, err := backup.CheckpointRestore(r, "n1", 1, backup.Cursor{Bucket: "src", Key: "k"}, backup.RestoreStats{Versions: 5}, now)
	if err != nil || r.Cursor.Key != "k" || r.Stats.Versions != 5 {
		t.Fatalf("CheckpointRestore = %+v, %v", r, err)
	}
	r, _ = backup.CheckpointRestore(r, "n1", 1, backup.Cursor{Bucket: "src", Key: "a"}, backup.RestoreStats{Versions: 1}, now)
	if r.Cursor.Key != "k" || r.Stats.Versions != 5 {
		t.Errorf("a checkpoint went back: %+v", r)
	}
	if _, err := backup.CheckpointRestore(r, "n1", 1, backup.Cursor{Key: strings.Repeat("k", 2000)}, backup.RestoreStats{}, now); !errors.Is(err, backup.ErrInvalid) {
		t.Errorf("a long cursor = %v", err)
	}
	if _, err := backup.CheckpointRestore(r, "n2", 1, backup.Cursor{}, backup.RestoreStats{}, now); !errors.Is(err, backup.ErrNotHolder) {
		t.Errorf("a checkpoint by another = %v", err)
	}
	taken, err := backup.ClaimRestore(r, "n2", 1, now.Add(2*backup.Lease))
	if err != nil || taken.Epoch != 2 || taken.Cursor.Key != "k" {
		t.Fatalf("a takeover = %+v, %v", taken, err)
	}
	tests := []struct {
		name  string
		r     backup.Restore
		final backup.RestoreState
		class backup.Class
		stats backup.RestoreStats
		want  backup.RestoreState
		err   error
	}{
		{"done", start(), backup.RestoreDone, "", backup.RestoreStats{}, backup.RestoreDone, nil},
		{"done with a corrupt object is partial", start(), backup.RestoreDone, "", backup.RestoreStats{Corrupt: 1}, backup.RestorePartial, nil},
		{"done when asked to stop is cancelled", backup.CancelRestore(start(), "user/bob", now), backup.RestoreDone, "", backup.RestoreStats{}, backup.RestoreCancelled, nil},
		{"failed", start(), backup.RestoreFailed, backup.ClassForbidden, backup.RestoreStats{}, backup.RestoreFailed, nil},
		{"failed without a class", start(), backup.RestoreFailed, "", backup.RestoreStats{}, "", backup.ErrInvalid},
		{"cancelled", start(), backup.RestoreCancelled, "", backup.RestoreStats{}, backup.RestoreCancelled, nil},
		{"running is no end", start(), backup.RestoreRunning, "", backup.RestoreStats{}, "", backup.ErrInvalid},
	}
	for _, tt := range tests {
		got, err := backup.EndRestore(tt.r, "n1", 1, tt.final, tt.class, tt.stats, now)
		if !errors.Is(err, tt.err) || (tt.err == nil) != (err == nil) {
			t.Errorf("%s: EndRestore = %v", tt.name, err)
			continue
		}
		if err == nil && got.State != tt.want {
			t.Errorf("%s: state %s, want %s", tt.name, got.State, tt.want)
		}
	}
	ended, _ := backup.EndRestore(start(), "n1", 1, backup.RestoreDone, "", backup.RestoreStats{}, now)
	if _, err := backup.EndRestore(ended, "n1", 1, backup.RestoreDone, "", backup.RestoreStats{}, now); !errors.Is(err, backup.ErrEnded) {
		t.Errorf("a second end = %v", err)
	}
	if _, err := backup.ClaimRestore(ended, "n1", 1, now); !errors.Is(err, backup.ErrEnded) {
		t.Errorf("a claim of one ended = %v", err)
	}
	if got := backup.CancelRestore(ended, "x", now); got.State != backup.RestoreDone {
		t.Error("a cancel changed one ended")
	}
	unheld, _ := backup.StartRestore(nil, restore(1, "a12"), now)
	if got := backup.CancelRestore(unheld, "user/bob", now); got.State != backup.RestoreCancelled || got.Class != backup.ClassCancelled {
		t.Errorf("a cancel of an unheld restore = %+v", got)
	}
	asked := backup.CancelRestore(start(), "user/bob", now)
	for _, tc := range []struct {
		name  string
		at    time.Time
		state backup.RestoreState
	}{
		{"holder alive, cancel again waits", now, backup.RestoreRunning},
		{"cancel asked, lease lapsed, cancel again ends it", now.Add(backup.Lease), backup.RestoreCancelled},
	} {
		got := backup.CancelRestore(asked, "user/eve", tc.at)
		if got.State != tc.state || got.CancelledBy != "user/bob" {
			t.Errorf("%s: %+v", tc.name, got)
		}
		if tc.state == backup.RestoreCancelled && (got.Class != backup.ClassCancelled || !got.EndedAt.Equal(tc.at)) {
			t.Errorf("%s: not ended: %+v", tc.name, got)
		}
	}
}

func TestPruneRestores(t *testing.T) {
	t.Parallel()
	var stored []backup.Restore
	for i := range backup.MaxUnsuccessful + 2 {
		r := restore(i, "a12")
		r.State, r.EndedAt = backup.RestoreDone, now.Add(-time.Duration(i)*time.Second)
		stored = append(stored, r)
	}
	old, live := restore(5000, "a12"), restore(5001, "a12")
	old.State, old.EndedAt = backup.RestoreFailed, now.Add(-backup.KeepUnsuccessful-time.Hour)
	live.State = backup.RestoreRunning
	stored = append(stored, old, live)
	got := backup.PruneRestores(stored, now)
	if len(got) != 3 {
		t.Fatalf("PruneRestores = %v", got)
	}
	for _, id := range got {
		if id == live.ID {
			t.Error("forgot one running")
		}
	}
	for _, s := range []backup.ConfigSection{backup.SectionBuckets, backup.SectionIAM, backup.SectionTargets, backup.SectionSettings} {
		if !s.Valid() {
			t.Errorf("%s not valid", s)
		}
	}
}

func TestRestoreRequestSelects(t *testing.T) {
	t.Parallel()
	q := backup.RestoreRequest{Selections: []backup.Selection{
		{Bucket: "photos", Prefixes: []string{"2026/", "raw/"}, Target: "photos-restored"},
		{Bucket: "docs"},
	}}
	for _, tc := range []struct {
		target, key string
		want        bool
	}{
		{"photos-restored", "2026/cat.jpg", true},
		{"photos-restored", "raw/x", true},
		{"photos-restored", "2025/cat.jpg", false},
		{"photos", "2026/cat.jpg", false},
		{"docs", "anything", true},
		{"other", "anything", false},
	} {
		if got := q.Selects(tc.target, tc.key); got != tc.want {
			t.Errorf("Selects(%s, %s) = %v, want %v", tc.target, tc.key, got, tc.want)
		}
	}
}
