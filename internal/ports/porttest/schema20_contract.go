package porttest

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/throttle"
	"github.com/albievan/cactusfs/internal/ports"
)

// Schema20 is everything the contract of entry schema 20 exercises
// (ADR-0059): the throttling settings, the trail their changes are
// appended to, and the level.
type Schema20 interface {
	ports.ThrottleSettingsStore
	ports.AuditLog
	Leveled
}

// SampleThrottleSettings returns a document at revision rev with one limit
// of each kind of key: a user, an access key, an address, a bucket and a
// sub-bucket, and the queues on.
func SampleThrottleSettings(rev uint64) throttle.Settings {
	s := throttle.DefaultSettings()
	s.Revision = rev
	s.Enabled = true
	s.Defaults.User = throttle.Limit{Rate: 50_000}
	s.Queue.Enabled = true
	s.Entries = []throttle.Entry{
		{Scope: throttle.ScopeUser, Key: "alice", Limit: throttle.Limit{Rate: 2_500, Burst: 5}},
		{Scope: throttle.ScopeAccessKey, Key: "AKIAALICE0000000", Limit: throttle.Limit{Rate: 1_000, Queue: throttle.QueueOn, MaxWaitMS: 2_000}},
		{Scope: throttle.ScopeAddress, Key: "10.1.0.0/16", Limit: throttle.Limit{Rate: 500}},
		{Scope: throttle.ScopeBucket, Key: "photos", Limit: throttle.Limit{Rate: 100_000, QueueDepth: 10}},
		{Scope: throttle.ScopeSubBucket, Key: "photos/2026", Limit: throttle.Limit{Rate: 1}},
	}
	return s
}

// throttleAudit is the record of a change of the throttling settings.
func throttleAudit() audit.Record {
	return audit.Record{
		Time: contractTime, Actor: "root", Action: "admin:PutThrottleSettings", Resource: "throttling",
		Outcome: audit.Succeeded, Details: map[string]string{"entries": "5"},
	}
}

// Schema20Contract is the behaviour every store of entry schema 20 must
// have. open returns a new, empty store every member of whose cluster knows
// entry schema 20.
func Schema20Contract(t *testing.T, open func(t *testing.T) Schema20) {
	t.Helper()
	ctx := context.Background()
	opened := func(t *testing.T) Schema20 {
		t.Helper()
		s := open(t)
		if level := levelOf(t, s); level < ports.Level20 {
			t.Fatalf("the store is at metadata level %d: this contract is of level %d", level, ports.Level20)
		}
		return s
	}

	t.Run("the built-in settings before any were stored", func(t *testing.T) {
		t.Parallel()
		s := opened(t)
		for name, get := range map[string]func(context.Context) (throttle.Settings, error){
			"GetThrottleSettings": s.GetThrottleSettings, "LocalThrottleSettings": s.LocalThrottleSettings,
		} {
			got, err := get(ctx)
			if err != nil || !reflect.DeepEqual(got, throttle.DefaultSettings()) {
				t.Errorf("%s = %+v, %v; want %+v", name, got, err, throttle.DefaultSettings())
			}
		}
	})

	t.Run("a put replaces the document at the next revision, audited", func(t *testing.T) {
		t.Parallel()
		s := opened(t)
		before, err := s.LatestAuditSequence(ctx)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := s.PutThrottleSettings(ctx, SampleThrottleSettings(0), throttleAudit())
		if err != nil {
			t.Fatal(err)
		}
		want := SampleThrottleSettings(1)
		if !reflect.DeepEqual(stored, want) {
			t.Errorf("PutThrottleSettings = %+v, want %+v", stored, want)
		}
		for name, get := range map[string]func(context.Context) (throttle.Settings, error){
			"GetThrottleSettings": s.GetThrottleSettings, "LocalThrottleSettings": s.LocalThrottleSettings,
		} {
			if got, err := get(ctx); err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("%s after the put = %+v, %v", name, got, err)
			}
		}
		records, err := s.ListAudit(ctx, before, 10)
		if err != nil || len(records) != 1 || records[0].Action != "admin:PutThrottleSettings" || records[0].Details["entries"] != "5" {
			t.Errorf("the trail after the put = %+v, %v", records, err)
		}
		next := want
		next.Entries = next.Entries[:1]
		if stored, err := s.PutThrottleSettings(ctx, next, audit.Record{}); err != nil || stored.Revision != 2 || len(stored.Entries) != 1 {
			t.Errorf("a second put = %+v, %v", stored, err)
		}
		if records, err := s.ListAudit(ctx, before, 10); err != nil || len(records) != 1 {
			t.Errorf("a record without an actor was appended: %d records, %v", len(records), err)
		}
	})

	t.Run("a put based on another revision is a conflict and changes nothing", func(t *testing.T) {
		t.Parallel()
		s := opened(t)
		if _, err := s.PutThrottleSettings(ctx, SampleThrottleSettings(0), audit.Record{}); err != nil {
			t.Fatal(err)
		}
		before, err := s.LatestAuditSequence(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, rev := range []uint64{0, 2, 7} {
			stale := SampleThrottleSettings(rev)
			stale.Enabled = false
			if _, err := s.PutThrottleSettings(ctx, stale, throttleAudit()); !errors.Is(err, domain.ErrConflict) {
				t.Errorf("a put based on revision %d = %v, want %v", rev, err, domain.ErrConflict)
			}
		}
		if got, err := s.GetThrottleSettings(ctx); err != nil || !reflect.DeepEqual(got, SampleThrottleSettings(1)) {
			t.Errorf("after the conflicts = %+v, %v", got, err)
		}
		if after, err := s.LatestAuditSequence(ctx); err != nil || after != before {
			t.Errorf("a conflict was audited: %d, then %d, %v", before, after, err)
		}
	})

	t.Run("a document the domain refuses is not stored", func(t *testing.T) {
		t.Parallel()
		s := opened(t)
		for name, change := range map[string]func(*throttle.Settings){
			"an unknown mode":     func(s *throttle.Settings) { s.Mode = "fast" },
			"a negative rate":     func(s *throttle.Settings) { s.Defaults.Bucket.Rate = -1 },
			"two equal keys":      func(s *throttle.Settings) { s.Entries = append(s.Entries, s.Entries[0]) },
			"an address not CIDR": func(s *throttle.Settings) { s.Entries[2].Key = "10.1.2.3/16" },
		} {
			doc := SampleThrottleSettings(0)
			change(&doc)
			if _, err := s.PutThrottleSettings(ctx, doc, throttleAudit()); !errors.Is(err, domain.ErrInvalidArgument) || !errors.Is(err, throttle.ErrInvalidSettings) {
				t.Errorf("%s = %v, want %v", name, err, throttle.ErrInvalidSettings)
			}
		}
		if got, err := s.GetThrottleSettings(ctx); err != nil || got.Revision != 0 {
			t.Errorf("after the refusals = %+v, %v", got, err)
		}
	})
}

// Schema20BelowContract is the behaviour of a store of entry schema 20
// whose cluster is below ports.Level20: a put is refused with a
// *ports.BelowLevelError and proposes nothing, and reads answer the
// built-in document, which enforces nothing.
func Schema20BelowContract(t *testing.T, s Schema20) {
	t.Helper()
	ctx := context.Background()
	if level := levelOf(t, s); level >= ports.Level20 {
		t.Fatalf("the store is at metadata level %d: this contract is of a level below %d", level, ports.Level20)
	}
	_, err := s.PutThrottleSettings(ctx, SampleThrottleSettings(0), throttleAudit())
	var below *ports.BelowLevelError
	if !errors.As(err, &below) || below.Needs != ports.Level20 || !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("a put below level 20 = %v, want a *ports.BelowLevelError of level %d", err, ports.Level20)
	}
	for name, get := range map[string]func(context.Context) (throttle.Settings, error){
		"GetThrottleSettings": s.GetThrottleSettings, "LocalThrottleSettings": s.LocalThrottleSettings,
	} {
		if got, err := get(ctx); err != nil || !reflect.DeepEqual(got, throttle.DefaultSettings()) || got.Enabled {
			t.Errorf("%s below level 20 = %+v, %v", name, got, err)
		}
	}
}
