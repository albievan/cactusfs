package share

import (
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain/iam"
)

// TestTheBoundsOfAUserAreTheGlobalOnes (ADR-0053): the most a user's own
// limits may be is the most the global settings may be - one constant each,
// kept in package iam, which this one imports.
func TestTheBoundsOfAUserAreTheGlobalOnes(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name      string
		got, want int64
	}{
		{"the largest file", MaxMaxObjectBytes, iam.MaxShareObjectBytes},
		{"the files of a day", MaxMaxSharesPerDay, iam.MaxSharesPerDay},
		{"64 GiB", MaxMaxObjectBytes, 64 << 30},
		{"1000 a day", MaxMaxSharesPerDay, 1000},
	} {
		if c.got != c.want {
			t.Errorf("%s: %d, want %d", c.name, c.got, c.want)
		}
	}
}

// TestTheSettingsOfSchema16AreFrozen (PLAN AY.3): what the replicated state
// reads while none are stored is what the release of schema 16 read; the
// defaults of now differ from it only in the retention.
func TestTheSettingsOfSchema16AreFrozen(t *testing.T) {
	t.Parallel()
	frozen := Settings{Enabled: true, LinkTTL: time.Hour, MaxObjectBytes: 2 << 30, MaxSharesPerDay: 20, RecordRetention: 90 * 24 * time.Hour}
	if got := Schema16Settings(); got != frozen {
		t.Errorf("Schema16Settings = %+v, want %+v", got, frozen)
	}
	now := frozen
	now.RecordRetention = 120 * 24 * time.Hour
	if got := DefaultSettings(); got != now {
		t.Errorf("DefaultSettings = %+v, want %+v", got, now)
	}
}

// TestForUser: a user's own limit takes the place of the global one, above
// or below it; 0 leaves the global one; nothing else changes.
func TestForUser(t *testing.T) {
	t.Parallel()
	global := Settings{Enabled: true, LinkTTL: 30 * time.Minute, MaxObjectBytes: 1 << 30, MaxSharesPerDay: 10, RecordRetention: 7 * 24 * time.Hour}
	with := func(bytes int64, perDay int) Settings {
		s := global
		s.MaxObjectBytes, s.MaxSharesPerDay = bytes, perDay
		return s
	}
	for _, c := range []struct {
		name   string
		bytes  int64
		perDay int
		want   Settings
	}{
		{"none of their own", 0, 0, global},
		{"more bytes", 4 << 30, 0, with(4<<30, 10)},
		{"fewer bytes", 1, 0, with(1, 10)},
		{"more a day", 0, 1000, with(1<<30, 1000)},
		{"fewer a day", 0, 1, with(1<<30, 1)},
		{"both", 64 << 30, 3, with(64<<30, 3)},
		{"the global values themselves", 1 << 30, 10, global},
	} {
		if got := global.ForUser(c.bytes, c.perDay); got != c.want {
			t.Errorf("%s: ForUser(%d, %d) = %+v, want %+v", c.name, c.bytes, c.perDay, got, c.want)
		}
	}
}

// TestPropertyForUserKeepsTheBounds: for any valid global settings and any
// limits a user may have (iam.ValidateShareLimits), the settings for the
// user are valid, each limit is the user's when set and the global one
// otherwise, and what is not a limit is the global settings'.
func TestPropertyForUserKeepsTheBounds(t *testing.T) {
	t.Parallel()
	rng := splitMix64(17)
	for range 5000 {
		global := DefaultSettings()
		global.Enabled = rng.intn(2) == 0
		global.LinkTTL = time.Duration(5+rng.intn(1436)) * time.Minute
		global.MaxObjectBytes = 1 + int64(rng.next()%uint64(MaxMaxObjectBytes))
		global.MaxSharesPerDay = 1 + rng.intn(MaxMaxSharesPerDay)
		global.RecordRetention = time.Duration(1+rng.intn(3650)) * 24 * time.Hour
		if err := global.Validate(); err != nil {
			t.Fatalf("the sample %+v: %v", global, err)
		}
		var bytes int64
		var perDay int
		if rng.intn(2) == 0 {
			bytes = 1 + int64(rng.next()%uint64(iam.MaxShareObjectBytes))
		}
		if rng.intn(2) == 0 {
			perDay = 1 + rng.intn(iam.MaxSharesPerDay)
		}
		if err := iam.ValidateShareLimits(bytes, perDay); err != nil {
			t.Fatalf("the sample %d, %d: %v", bytes, perDay, err)
		}
		got := global.ForUser(bytes, perDay)
		if err := got.Validate(); err != nil {
			t.Fatalf("ForUser(%d, %d) of %+v = %+v: %v", bytes, perDay, global, got, err)
		}
		wantBytes, wantPerDay := global.MaxObjectBytes, global.MaxSharesPerDay
		if bytes != 0 {
			wantBytes = bytes
		}
		if perDay != 0 {
			wantPerDay = perDay
		}
		rest := got
		rest.MaxObjectBytes, rest.MaxSharesPerDay = global.MaxObjectBytes, global.MaxSharesPerDay
		if got.MaxObjectBytes != wantBytes || got.MaxSharesPerDay != wantPerDay || rest != global {
			t.Fatalf("ForUser(%d, %d) of %+v = %+v", bytes, perDay, global, got)
		}
	}
}
