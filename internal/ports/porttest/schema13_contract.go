package porttest

import (
	"context"
	"errors"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// Schema13 is everything the contract of entry schema 13 exercises: the
// identities, the trail their changes are appended to, what ADR-0046 added -
// the settings of uploads and a user's upload limit - and the level.
type Schema13 interface {
	ports.IAMStore
	ports.AuditLog
	ports.UploadSettingsStore
	Leveled
}

// limitAudit is the record of a change of the settings of uploads.
func limitAudit(detail string) audit.Record {
	return audit.Record{
		Time: contractTime, Actor: "root", Action: "admin:PutUploadSettings", Resource: "upload-settings",
		Outcome: audit.Succeeded, Details: map[string]string{"default_max_upload_bytes": detail},
	}
}

// Schema13Contract is the behaviour every store of entry schema 13 must
// have. open returns a new, empty store every member of whose cluster knows
// entry schema 13.
func Schema13Contract(t *testing.T, open func(t *testing.T) Schema13) {
	t.Helper()
	ctx := context.Background()
	opened := func(t *testing.T) Schema13 {
		t.Helper()
		s := open(t)
		if level := levelOf(t, s); level < ports.Level13 {
			t.Fatalf("the store is at metadata level %d: this contract is of level %d", level, ports.Level13)
		}
		return s
	}

	t.Run("the settings of uploads", func(t *testing.T) {
		t.Parallel()
		s := opened(t)
		if got, err := s.GetUploadSettings(ctx); err != nil || got != object.DefaultUploadSettings() {
			t.Fatalf("the settings before any were kept = %+v, %v; want %+v", got, err, object.DefaultUploadSettings())
		}
		before, err := s.LatestAuditSequence(ctx)
		if err != nil {
			t.Fatal(err)
		}
		const eightMiB = 8 << 20
		if err := s.PutUploadSettings(ctx, object.UploadSettings{DefaultMaxBytes: eightMiB}, limitAudit("8388608")); err != nil {
			t.Fatal(err)
		}
		if got, err := s.GetUploadSettings(ctx); err != nil || got.DefaultMaxBytes != eightMiB {
			t.Errorf("GetUploadSettings = %+v, %v", got, err)
		}
		records, err := s.ListAudit(ctx, before, 10)
		if err != nil || len(records) != 1 || records[0].Action != "admin:PutUploadSettings" || records[0].Details["default_max_upload_bytes"] != "8388608" {
			t.Errorf("the trail after the change = %+v, %v", records, err)
		}
		for _, limit := range []int64{0, -1, object.MaxMultipartSize + 1} {
			if err := s.PutUploadSettings(ctx, object.UploadSettings{DefaultMaxBytes: limit}, limitAudit("x")); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("a default of %d = %v, want %v", limit, err, domain.ErrInvalidArgument)
			}
		}
		if records, err := s.ListAudit(ctx, before, 10); err != nil || len(records) != 1 {
			t.Errorf("a refusal was audited: %d records, %v", len(records), err)
		}
		for _, limit := range []int64{1, object.MaxMultipartSize} {
			if err := s.PutUploadSettings(ctx, object.UploadSettings{DefaultMaxBytes: limit}, audit.Record{}); err != nil {
				t.Errorf("a default of %d = %v", limit, err)
			}
		}
		if got, err := s.UploadLimitOf(ctx, ""); err != nil || got.Settings.DefaultMaxBytes != object.MaxMultipartSize || got.UserBytes != 0 || !got.UserCreatedAt.IsZero() {
			t.Errorf("UploadLimitOf no user = %+v, %v", got, err)
		}
	})

	t.Run("a user's own limit", func(t *testing.T) {
		t.Parallel()
		s := opened(t)
		const limit = 32 << 20
		if err := s.PutUploadSettings(ctx, object.UploadSettings{DefaultMaxBytes: 8 << 20}, audit.Record{}); err != nil {
			t.Fatal(err)
		}
		alice := iam.User{Name: "alice", MaxUploadBytes: limit, CreatedAt: contractTime}
		bob := iam.User{Name: "bob", CreatedAt: contractTime.Add(1)}
		for _, u := range []iam.User{alice, bob} {
			if err := s.PutUser(ctx, u, true, audit.Record{}); err != nil {
				t.Fatalf("PutUser %s: %v", u.Name, err)
			}
		}
		got, err := s.GetUser(ctx, "alice")
		if err != nil || got.MaxUploadBytes != limit || got.Version() != alice.Version() {
			t.Fatalf("GetUser(alice) = %+v, %v", got, err)
		}
		if l, err := s.UploadLimitOf(ctx, "alice"); err != nil || l.UserBytes != limit || !l.UserCreatedAt.Equal(contractTime) || l.Bytes() != limit || l.Settings.DefaultMaxBytes != 8<<20 {
			t.Errorf("UploadLimitOf(alice) = %+v, %v", l, err)
		}
		if l, err := s.UploadLimitOf(ctx, "bob"); err != nil || l.UserBytes != 0 || l.Bytes() != 8<<20 || !l.UserCreatedAt.Equal(contractTime.Add(1)) {
			t.Errorf("UploadLimitOf(bob) = %+v, %v", l, err)
		}
		if _, err := s.UploadLimitOf(ctx, "carol"); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("UploadLimitOf a user who is not there = %v, want %v", err, domain.ErrEntityNotFound)
		}
		// A limit below the default holds as well as one above it.
		lower := got
		lower.MaxUploadBytes = 1
		if err := s.ReplaceUser(ctx, lower, got.Version(), true, audit.Record{}); err != nil {
			t.Fatal(err)
		}
		if l, err := s.UploadLimitOf(ctx, "alice"); err != nil || l.Bytes() != 1 {
			t.Errorf("UploadLimitOf(alice) below the default = %+v, %v", l, err)
		}
		// The version follows the limit: a change made from the version
		// before is refused.
		if err := s.ReplaceUser(ctx, got, got.Version(), true, audit.Record{}); !errors.Is(err, domain.ErrPreconditionFailed) {
			t.Errorf("a change from the version before the limit changed = %v, want %v", err, domain.ErrPreconditionFailed)
		}
		// 0 removes the limit, and the user is the default's again.
		none := lower
		none.MaxUploadBytes = 0
		if err := s.ReplaceUser(ctx, none, lower.Version(), true, audit.Record{}); err != nil {
			t.Fatal(err)
		}
		if l, err := s.UploadLimitOf(ctx, "alice"); err != nil || l.UserBytes != 0 || l.Bytes() != 8<<20 {
			t.Errorf("UploadLimitOf(alice) without a limit = %+v, %v", l, err)
		}
		for _, bad := range []int64{-1, object.MaxMultipartSize + 1} {
			u := iam.User{Name: "dave", MaxUploadBytes: bad, CreatedAt: contractTime}
			if err := s.PutUser(ctx, u, true, audit.Record{}); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("a user with a limit of %d = %v, want %v", bad, err, domain.ErrInvalidArgument)
			}
		}
		if _, err := s.GetUser(ctx, "dave"); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("a refused user was made: %v", err)
		}
	})
}

// UploadLimitsBelowLevel13Contract is what a store answers while a member
// of its cluster does not know entry schema 13 (ADR-0046): the settings of
// uploads, read or changed, and a user with an upload limit, made or given
// one, are each domain.ErrUnavailable, definitely, and change nothing; a
// user without a limit is made as before, and the limit an upload is held to
// is the built-in default. open returns a new, empty store of a cluster at
// metadata level 12.
func UploadLimitsBelowLevel13Contract(t *testing.T, open func(t *testing.T) Schema13) {
	t.Helper()
	ctx := context.Background()
	t.Run("nothing of schema 13 below level 13", func(t *testing.T) {
		t.Parallel()
		s := open(t)
		if level := levelOf(t, s); level != ports.Level12 {
			t.Fatalf("the store is at metadata level %d, want %d", level, ports.Level12)
		}
		before, err := s.LatestAuditSequence(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.GetUploadSettings(ctx); !definitelyUnavailable(err) {
			t.Errorf("the settings = %v, want a definite %v", err, domain.ErrUnavailable)
		}
		if err := s.PutUploadSettings(ctx, object.UploadSettings{DefaultMaxBytes: 8 << 20}, limitAudit("8388608")); !definitelyUnavailable(err) {
			t.Errorf("a change of the settings = %v, want a definite %v", err, domain.ErrUnavailable)
		}
		limited := iam.User{Name: "alice", MaxUploadBytes: 32 << 20, CreatedAt: contractTime}
		if err := s.PutUser(ctx, limited, true, audit.Record{}); !definitelyUnavailable(err) {
			t.Errorf("a user made with a limit = %v, want a definite %v", err, domain.ErrUnavailable)
		}
		if _, err := s.GetUser(ctx, "alice"); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("the user refused for the level was made: %v", err)
		}
		plain := iam.User{Name: "bob", CreatedAt: contractTime}
		if err := s.PutUser(ctx, plain, true, audit.Record{}); err != nil {
			t.Fatalf("a user without a limit = %v", err)
		}
		given := plain
		given.MaxUploadBytes = 1 << 20
		if err := s.ReplaceUser(ctx, given, plain.Version(), true, audit.Record{}); !definitelyUnavailable(err) {
			t.Errorf("a user given a limit = %v, want a definite %v", err, domain.ErrUnavailable)
		}
		if got, err := s.GetUser(ctx, "bob"); err != nil || got.MaxUploadBytes != 0 || got.Version() != plain.Version() {
			t.Errorf("after the refusal bob is %+v, %v", got, err)
		}
		if l, err := s.UploadLimitOf(ctx, "bob"); err != nil || l.Bytes() != object.MaxMultipartSize || l.Settings != object.DefaultUploadSettings() {
			t.Errorf("UploadLimitOf(bob) below level 13 = %+v, %v", l, err)
		}
		if l, err := s.UploadLimitOf(ctx, ""); err != nil || l.Bytes() != object.MaxMultipartSize {
			t.Errorf("UploadLimitOf no user below level 13 = %+v, %v", l, err)
		}
		if after, err := s.LatestAuditSequence(ctx); err != nil || after != before {
			t.Errorf("a refusal was audited: the trail went from %d to %d, %v", before, after, err)
		}
		if level := levelOf(t, s); level != ports.Level12 {
			t.Errorf("after the refusals the store is at metadata level %d", level)
		}
	})
}
