package porttest

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/share"
	"github.com/albievan/cactusfs/internal/ports"
)

// Schema17 is everything the contract of entry schema 17 exercises
// (ADR-0053): the table of shares and the settings of sharing of schema 16,
// and the identities of the same cluster, whose users may have sharing
// limits of their own. Users is the identities: the same store as the
// shares, or, for a fake, the identities the shares read their senders from.
type Schema17 struct {
	Schema16
	Users ports.IAMStore
}

// senderMade is when the contract's senders were made: the
// SenderUserCreatedAt of newShare.
var senderMade = contractTime.Add(-time.Hour)

// defaultsAudit is the record of the defaults of sharing stored by the
// sweeper.
func defaultsAudit() audit.Record {
	return audit.Record{
		Time: contractTime, Actor: "system", Action: "admin:PutSharingSettings", Resource: "arn:cactusfs:admin:::sharing-settings",
		Outcome: audit.Succeeded, Details: map[string]string{"record_retention_days": "120"},
	}
}

// Schema17Contract is the behaviour every store of entry schema 17 must
// have. open returns a new, empty store every member of whose cluster knows
// entry schema 17, and the clock its entries take their time from.
func Schema17Contract(t *testing.T, open func(t *testing.T) (Schema17, *Clock)) {
	t.Helper()
	ctx := context.Background()
	opened := func(t *testing.T) (Schema17, *Clock) {
		t.Helper()
		s, clock := open(t)
		if level := levelOf(t, s); level < ports.Level17 {
			t.Fatalf("the store is at metadata level %d: this contract is of level %d", level, ports.Level17)
		}
		return s, clock
	}

	t.Run("a user's own sharing limits", func(t *testing.T) {
		t.Parallel()
		s, _ := opened(t)
		alice := iam.User{Name: "alice", MaxShareBytes: 8 << 30, MaxSharesPerDay: 50, CreatedAt: senderMade}
		if err := s.Users.PutUser(ctx, alice, true, audit.Record{}); err != nil {
			t.Fatal(err)
		}
		got, err := s.Users.GetUser(ctx, "alice")
		if err != nil || got.MaxShareBytes != 8<<30 || got.MaxSharesPerDay != 50 || got.Version() != alice.Version() {
			t.Fatalf("GetUser(alice) = %+v, %v", got, err)
		}
		// Below the global settings as well as above them; then cleared.
		lower := got
		lower.MaxShareBytes, lower.MaxSharesPerDay = 1, 1
		if err := s.Users.ReplaceUser(ctx, lower, got.Version(), true, audit.Record{}); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Users.GetUser(ctx, "alice"); err != nil || got.MaxShareBytes != 1 || got.MaxSharesPerDay != 1 {
			t.Errorf("after a change below the global settings: %+v, %v", got, err)
		}
		cleared := lower
		cleared.MaxShareBytes, cleared.MaxSharesPerDay = 0, 0
		if err := s.Users.ReplaceUser(ctx, cleared, lower.Version(), true, audit.Record{}); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Users.GetUser(ctx, "alice"); err != nil || got.MaxShareBytes != 0 || got.MaxSharesPerDay != 0 ||
			got.Version() != (iam.User{Name: "alice", CreatedAt: senderMade}).Version() {
			t.Errorf("after the limits were cleared: %+v, %v", got, err)
		}
		for name, u := range map[string]iam.User{
			"64 GiB and a byte": {Name: "bob", MaxShareBytes: iam.MaxShareObjectBytes + 1, CreatedAt: senderMade},
			"negative bytes":    {Name: "bob", MaxShareBytes: -1, CreatedAt: senderMade},
			"1001 a day":        {Name: "bob", MaxSharesPerDay: iam.MaxSharesPerDay + 1, CreatedAt: senderMade},
			"negative a day":    {Name: "bob", MaxSharesPerDay: -1, CreatedAt: senderMade},
		} {
			if err := s.Users.PutUser(ctx, u, true, audit.Record{}); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("a user with %s = %v, want %v", name, err, domain.ErrInvalidArgument)
			}
		}
		if _, err := s.Users.GetUser(ctx, "bob"); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("a refused user was made: %v", err)
		}
		for _, u := range []iam.User{
			{Name: "carol", MaxShareBytes: iam.MaxShareObjectBytes, MaxSharesPerDay: iam.MaxSharesPerDay, CreatedAt: senderMade},
			{Name: "dave", MaxShareBytes: 1, CreatedAt: senderMade},
		} {
			if err := s.Users.PutUser(ctx, u, true, audit.Record{}); err != nil {
				t.Errorf("a user with the bounds %+v = %v", u, err)
			}
		}
	})

	t.Run("the day's count is the sender's own", func(t *testing.T) {
		t.Parallel()
		s, clock := opened(t)
		settings := share.DefaultSettings()
		settings.MaxSharesPerDay = 2
		if err := s.PutSharingSettings(ctx, settings, audit.Record{}); err != nil {
			t.Fatal(err)
		}
		for _, u := range []iam.User{
			// Above the global setting, below it, none of their own; and
			// one whose limit is of a user made again since the share's
			// sender: the global setting holds for her.
			{Name: "alice", MaxSharesPerDay: 3, CreatedAt: senderMade},
			{Name: "bob", MaxSharesPerDay: 1, CreatedAt: senderMade},
			{Name: "carol", CreatedAt: senderMade},
			{Name: "erin", MaxSharesPerDay: 5, CreatedAt: senderMade.Add(time.Minute)},
		} {
			if err := s.Users.PutUser(ctx, u, true, audit.Record{}); err != nil {
				t.Fatal(err)
			}
		}
		made := map[string]int{}
		for round := range 4 {
			for _, user := range []string{"alice", "bob", "carol", "erin", "frank"} {
				id := fmt.Sprintf("%s-%d", user, round)
				if _, err := s.IssueShareCode(ctx, newCode("code-"+id, user), audit.Record{}); err != nil {
					t.Fatalf("IssueShareCode %s: %v", id, err)
				}
				_, err := s.CreateShare(ctx, newShare(id, user), "code-"+id, audit.Record{})
				switch {
				case err == nil:
					made[user]++
				case !errors.Is(err, domain.ErrTooManyAttempts):
					t.Errorf("share %s = %v", id, err)
				}
			}
			clock.Advance(share.CodeWindow)
		}
		// frank has no record: the global setting.
		want := map[string]int{"alice": 3, "bob": 1, "carol": 2, "erin": 2, "frank": 2}
		for user, n := range want {
			if made[user] != n {
				t.Errorf("%s made %d shares in a day, want %d", user, made[user], n)
			}
		}
	})

	t.Run("the defaults of sharing are stored once, never over stored ones", func(t *testing.T) {
		t.Parallel()
		s, _ := opened(t)
		if stored, err := s.SharingSettingsStored(ctx); err != nil || stored {
			t.Fatalf("SharingSettingsStored of a new store = %v, %v", stored, err)
		}
		if got, err := s.GetSharingSettings(ctx); err != nil || got != share.Schema16Settings() {
			t.Fatalf("the settings before any were stored = %+v, %v", got, err)
		}
		before, err := s.LatestAuditSequence(ctx)
		if err != nil {
			t.Fatal(err)
		}
		bad := share.DefaultSettings()
		bad.MaxSharesPerDay = 0
		if kept, err := s.StoreSharingDefaults(ctx, bad, defaultsAudit()); kept || !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("defaults out of their bounds = %v, %v", kept, err)
		}
		if kept, err := s.StoreSharingDefaults(ctx, share.DefaultSettings(), defaultsAudit()); err != nil || !kept {
			t.Fatalf("StoreSharingDefaults = %v, %v", kept, err)
		}
		if got, err := s.GetSharingSettings(ctx); err != nil || got != share.DefaultSettings() {
			t.Errorf("the settings after the defaults were stored = %+v, %v", got, err)
		}
		other := share.DefaultSettings()
		other.RecordRetention = 7 * 24 * time.Hour
		if kept, err := s.StoreSharingDefaults(ctx, other, defaultsAudit()); err != nil || kept {
			t.Errorf("the defaults again = %v, %v; want them not kept", kept, err)
		}
		if got, err := s.GetSharingSettings(ctx); err != nil || got != share.DefaultSettings() {
			t.Errorf("the defaults again changed the settings: %+v, %v", got, err)
		}
		if stored, err := s.SharingSettingsStored(ctx); err != nil || !stored {
			t.Errorf("SharingSettingsStored after the defaults = %v, %v", stored, err)
		}
		records, err := s.ListAudit(ctx, before, 10)
		if err != nil || len(records) != 1 || records[0].Actor != "system" || records[0].Details["record_retention_days"] != "120" {
			t.Errorf("the trail = %+v, %v; want the one record of the defaults kept", records, err)
		}

		admin, _ := opened(t)
		mine := share.DefaultSettings()
		mine.RecordRetention, mine.MaxSharesPerDay = 30*24*time.Hour, 7
		if err := admin.PutSharingSettings(ctx, mine, audit.Record{}); err != nil {
			t.Fatal(err)
		}
		if stored, err := admin.SharingSettingsStored(ctx); err != nil || !stored {
			t.Errorf("SharingSettingsStored after an administrator's = %v, %v", stored, err)
		}
		if kept, err := admin.StoreSharingDefaults(ctx, share.DefaultSettings(), defaultsAudit()); err != nil || kept {
			t.Errorf("the defaults over an administrator's settings = %v, %v; want them not kept", kept, err)
		}
		if got, err := admin.GetSharingSettings(ctx); err != nil || got != mine {
			t.Errorf("an administrator's settings became %+v, %v", got, err)
		}
	})
}

// BelowLevel17Contract is the behaviour of a store whose cluster knows entry
// schema 16 but not 17: a user with sharing limits of their own is neither
// made nor changed, and the defaults of sharing are not stored - each a
// definite *ports.BelowLevelError that names level 17 - while a user
// without limits, and the settings of schema 16, work as before. open
// returns a new, empty store of a cluster at level 16.
func BelowLevel17Contract(t *testing.T, open func(t *testing.T) Schema17) {
	t.Helper()
	ctx := context.Background()
	s := open(t)
	if level := levelOf(t, s); level != ports.Level16 {
		t.Fatalf("the store is at metadata level %d: this contract is of level %d", level, ports.Level16)
	}
	refused := func(name string, err error) {
		t.Helper()
		var below *ports.BelowLevelError
		if !definitelyUnavailable(err) || !errors.As(err, &below) || below.Needs != ports.Level17 {
			t.Errorf("%s below level 17 = %v, want a definite *ports.BelowLevelError of level 17", name, err)
		}
	}
	refused("a user made with a largest file", s.Users.PutUser(ctx, iam.User{Name: "alice", MaxShareBytes: 1 << 30, CreatedAt: senderMade}, true, audit.Record{}))
	refused("a user made with files a day", s.Users.PutUser(ctx, iam.User{Name: "alice", MaxSharesPerDay: 5, CreatedAt: senderMade}, true, audit.Record{}))
	if _, err := s.Users.GetUser(ctx, "alice"); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("a refused user was made: %v", err)
	}
	plain := iam.User{Name: "alice", CreatedAt: senderMade}
	if err := s.Users.PutUser(ctx, plain, true, audit.Record{}); err != nil {
		t.Fatalf("a user without limits = %v", err)
	}
	limited := plain
	limited.MaxSharesPerDay = 5
	refused("a user given files a day", s.Users.ReplaceUser(ctx, limited, plain.Version(), true, audit.Record{}))
	if got, err := s.Users.GetUser(ctx, "alice"); err != nil || got.MaxSharesPerDay != 0 {
		t.Errorf("a refused change changed the user: %+v, %v", got, err)
	}
	kept, err := s.StoreSharingDefaults(ctx, share.DefaultSettings(), defaultsAudit())
	refused("StoreSharingDefaults", err)
	if kept {
		t.Error("the defaults were kept below level 17")
	}
	if stored, err := s.SharingSettingsStored(ctx); err != nil || stored {
		t.Errorf("SharingSettingsStored below level 17 = %v, %v", stored, err)
	}
	if got, err := s.GetSharingSettings(ctx); err != nil || got != share.Schema16Settings() {
		t.Errorf("the settings below level 17 = %+v, %v", got, err)
	}
	if level := levelOf(t, s); level != ports.Level16 {
		t.Errorf("after the refusals the store is at metadata level %d", level)
	}
}
