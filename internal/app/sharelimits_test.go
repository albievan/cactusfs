package app_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/share"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// Per-user sharing limits (PLAN AY.9, ADR-0053) and the defaults of sharing
// the sweeper stores (PLAN AY.3).

// TestUserShareLimits: a user is made with sharing limits of their own or
// without them (the global settings hold), and a change keeps each when it
// names none, changes it, or removes it with 0; a limit out of its bounds is
// refused, and so is 0 on a creation; below metadata level 17 a creation or
// a change that would leave the user with a limit is unavailable and makes
// or changes nothing; the audit record says what became of each.
func TestUserShareLimits(t *testing.T) {
	t.Parallel()
	bytesOf := func(n int64) *int64 { return &n }
	perDayOf := func(n int) *int { return &n }
	const gib = 1 << 30
	type limits struct {
		bytes  *int64
		perDay *int
	}
	tests := []struct {
		name       string
		level      int
		create     limits
		update     *limits
		wantBytes  int64
		wantPerDay int
		detail     [2]string // the record's max_share_bytes and max_shares_per_day of the last change
		wantErr    error
	}{
		{name: "made without limits"},
		{name: "made with both", create: limits{bytesOf(8 * gib), perDayOf(50)}, wantBytes: 8 * gib, wantPerDay: 50, detail: [2]string{"8589934592", "50"}},
		{name: "made with the bounds", create: limits{bytesOf(iam.MaxShareObjectBytes), perDayOf(iam.MaxSharesPerDay)}, wantBytes: iam.MaxShareObjectBytes, wantPerDay: iam.MaxSharesPerDay, detail: [2]string{"68719476736", "1000"}},
		{name: "made with one byte and one a day", create: limits{bytesOf(1), perDayOf(1)}, wantBytes: 1, wantPerDay: 1, detail: [2]string{"1", "1"}},
		{name: "made with 0 bytes", create: limits{bytes: bytesOf(0)}, wantErr: domain.ErrInvalidArgument},
		{name: "made with 0 a day", create: limits{perDay: perDayOf(0)}, wantErr: domain.ErrInvalidArgument},
		{name: "made with more than 64 GiB", create: limits{bytes: bytesOf(iam.MaxShareObjectBytes + 1)}, wantErr: domain.ErrInvalidArgument},
		{name: "made with more than 1000 a day", create: limits{perDay: perDayOf(iam.MaxSharesPerDay + 1)}, wantErr: domain.ErrInvalidArgument},
		{name: "a change that names none keeps them", create: limits{bytesOf(gib), perDayOf(5)}, update: &limits{}, wantBytes: gib, wantPerDay: 5},
		{name: "a change of one keeps the other", create: limits{bytesOf(gib), perDayOf(5)}, update: &limits{perDay: perDayOf(9)}, wantBytes: gib, wantPerDay: 9, detail: [2]string{"", "9"}},
		{name: "a change that removes both", create: limits{bytesOf(gib), perDayOf(5)}, update: &limits{bytesOf(0), perDayOf(0)}, detail: [2]string{"removed", "removed"}},
		{name: "a change that gives them", update: &limits{bytesOf(2 * gib), perDayOf(3)}, wantBytes: 2 * gib, wantPerDay: 3, detail: [2]string{"2147483648", "3"}},
		{name: "a change to less than nothing", create: limits{bytesOf(gib), perDayOf(5)}, update: &limits{perDay: perDayOf(-1)}, wantBytes: gib, wantPerDay: 5, wantErr: domain.ErrInvalidArgument},
		{name: "a change to more than 64 GiB", create: limits{bytesOf(gib), perDayOf(5)}, update: &limits{bytes: bytesOf(iam.MaxShareObjectBytes + 1)}, wantBytes: gib, wantPerDay: 5, wantErr: domain.ErrInvalidArgument},
		{name: "made with them below level 17", level: ports.Level16, create: limits{perDay: perDayOf(5)}, wantErr: domain.ErrUnavailable},
		{name: "made without them below level 17", level: ports.Level16},
		{name: "given them below level 17", level: ports.Level16, update: &limits{bytes: bytesOf(gib)}, wantErr: domain.ErrUnavailable},
		{name: "removing none below level 17", level: ports.Level16, update: &limits{bytesOf(0), perDayOf(0)}, detail: [2]string{"removed", "removed"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := newIAMFixture(t)
			f.store.IAMLevel = tt.level
			created, err := f.iam.CreateUser(ctx, f.root, app.UserInput{
				Name: "dave", Roles: []string{iam.RoleReadOnly}, MaxShareBytes: tt.create.bytes, MaxSharesPerDay: tt.create.perDay,
			})
			switch {
			case tt.update == nil && tt.wantErr != nil:
				var below *ports.BelowLevelError
				if !errors.Is(err, tt.wantErr) || tt.level != 0 && (!errors.As(err, &below) || below.Needs != ports.Level17) {
					t.Fatalf("CreateUser = %+v, %v, want %v", created, err, tt.wantErr)
				}
				if _, err := f.store.GetUser(ctx, "dave"); !errors.Is(err, domain.ErrEntityNotFound) {
					t.Errorf("a refused creation made the user: %v", err)
				}
				return
			case err != nil:
				t.Fatalf("CreateUser: %v", err)
			case tt.update == nil && (created.MaxShareBytes != tt.wantBytes || created.MaxSharesPerDay != tt.wantPerDay):
				t.Fatalf("CreateUser = %+v", created)
			case tt.update != nil:
				updated, err := f.iam.UpdateUser(ctx, f.root, app.UserInput{
					Name: "dave", Roles: []string{iam.RoleReadWrite}, MaxShareBytes: tt.update.bytes, MaxSharesPerDay: tt.update.perDay,
					IfMatch: created.Version(),
				})
				if tt.wantErr != nil {
					if !errors.Is(err, tt.wantErr) {
						t.Fatalf("UpdateUser = %+v, %v, want %v", updated, err, tt.wantErr)
					}
				} else if err != nil || updated.MaxShareBytes != tt.wantBytes || updated.MaxSharesPerDay != tt.wantPerDay {
					t.Fatalf("UpdateUser = %+v, %v", updated, err)
				}
			}
			stored, err := f.store.GetUser(ctx, "dave")
			if err != nil || stored.MaxShareBytes != tt.wantBytes || stored.MaxSharesPerDay != tt.wantPerDay {
				t.Fatalf("dave is stored as %+v, %v; want %d, %d", stored, err, tt.wantBytes, tt.wantPerDay)
			}
			if tt.wantErr != nil {
				if len(stored.Roles) != 1 || stored.Roles[0] != iam.RoleReadOnly {
					t.Errorf("a refused change changed dave: %+v", stored)
				}
				return
			}
			trail := f.trail(t)
			last := trail[len(trail)-1]
			if last.Action != string(iam.ActionPutUser) || last.Details["max_share_bytes"] != tt.detail[0] || last.Details["max_shares_per_day"] != tt.detail[1] {
				t.Errorf("the record of the change is %+v, want %q", last.Details, tt.detail)
			}
		})
	}
}

// TestShareLimitsArePerUser: a sender's own limits take the place of the
// global ones, above or below them - the largest file in RequestCode and
// Send, the files of a day where the share is made - and the availability
// tells each caller their own; a sender without them is held to the global
// settings.
func TestShareLimitsArePerUser(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	report := app.ShareCodeInput{Bucket: "photos", Key: "2026/report.pdf"}
	const reportSize = int64(len("the report of the year"))
	// limit gives a user of the fixture sharing limits of their own.
	limit := func(t *testing.T, f *shareFixture, name string, bytes int64, perDay int) {
		t.Helper()
		u, err := f.users.GetUser(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		u.MaxShareBytes, u.MaxSharesPerDay = bytes, perDay
		if err := f.users.PutUser(ctx, u, false, audit.Record{}); err != nil {
			t.Fatal(err)
		}
	}
	global := func(t *testing.T, f *shareFixture, bytes int64, perDay int) {
		t.Helper()
		settings := share.DefaultSettings()
		settings.MaxObjectBytes, settings.MaxSharesPerDay = bytes, perDay
		if _, err := f.settings.Put(ctx, porttest.Root(), settings); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, f *shareFixture)
		user  string
		want  error
	}{
		{"a file over the global largest, under her own", func(t *testing.T, f *shareFixture) {
			global(t, f, 5, 20)
			limit(t, f, "alice", reportSize, 0)
		}, "alice", nil},
		{"a file under the global largest, over her own", func(t *testing.T, f *shareFixture) {
			limit(t, f, "alice", reportSize-1, 0)
		}, "alice", domain.ErrEntityTooLarge},
		{"a file over the global largest, no limit of her own", func(t *testing.T, f *shareFixture) {
			global(t, f, 5, 20)
			limit(t, f, "alice", 0, 3)
		}, "alice", domain.ErrEntityTooLarge},
		{"carol's own does not hold for alice", func(t *testing.T, f *shareFixture) {
			global(t, f, 5, 20)
			limit(t, f, "carol", reportSize, 0)
		}, "alice", domain.ErrEntityTooLarge},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newShareFixture(ctx, t)
			f.shares.Users = f.users
			c.setup(t, f)
			_, err := f.svc.RequestCode(ctx, f.principal(t, c.user), c.user+"-token", report)
			if c.want == nil && err != nil || c.want != nil && !errors.Is(err, c.want) {
				t.Fatalf("RequestCode = %v, want %v", err, c.want)
			}
		})
	}

	t.Run("a sender of the name made before is held to the global largest", func(t *testing.T) {
		t.Parallel()
		f := newShareFixture(ctx, t)
		f.shares.Users = f.users
		global(t, f, 5, 20)
		limit(t, f, "alice", reportSize, 0)
		stale := f.principal(t, "alice")
		stale.UserCreatedAt = stale.UserCreatedAt.Add(-time.Hour)
		if _, err := f.svc.RequestCode(ctx, stale, "alice-token", report); !errors.Is(err, domain.ErrEntityTooLarge) {
			t.Errorf("a code for another alice = %v, want the global largest file", err)
		}
	})

	t.Run("send judges the largest file by her own", func(t *testing.T) {
		t.Parallel()
		f := newShareFixture(ctx, t)
		f.shares.Users = f.users
		issued, code := f.requestCode(ctx, t, "alice")
		limit(t, f, "alice", reportSize-1, 0)
		_, err := f.svc.Send(ctx, f.principal(t, "alice"), "alice-token",
			app.SendInput{RequestID: issued.RequestID, Destination: "bob@example.org", Password: alicePassword, Code: code})
		if !errors.Is(err, domain.ErrEntityTooLarge) {
			t.Errorf("a send over her own largest file = %v", err)
		}
	})

	t.Run("the files of a day are each sender's own", func(t *testing.T) {
		t.Parallel()
		f := newShareFixture(ctx, t)
		f.shares.Users = f.users
		global(t, f, share.DefaultMaxObjectBytes, 1)
		limit(t, f, "alice", 0, 2)
		made := map[string]int{}
		for range 3 {
			for _, user := range []string{"alice", "carol"} {
				issued, code := f.requestCode(ctx, t, user)
				password := map[string]string{"alice": alicePassword, "carol": carolPassword}[user]
				_, err := f.svc.Send(ctx, f.principal(t, user), user+"-token",
					app.SendInput{RequestID: issued.RequestID, Destination: "bob@example.org", Password: password, Code: code})
				switch {
				case err == nil:
					made[user]++
				case !errors.Is(err, domain.ErrTooManyAttempts):
					t.Fatalf("a send of %s = %v", user, err)
				}
				f.svc.Wait()
			}
			f.clock.Advance(share.CodeWindow)
		}
		if made["alice"] != 2 || made["carol"] != 1 {
			t.Errorf("in a day alice sent %d (her own 2) and carol %d (the global 1)", made["alice"], made["carol"])
		}
	})

	t.Run("the availability is the caller's own", func(t *testing.T) {
		t.Parallel()
		f := newShareFixture(ctx, t)
		global(t, f, 1<<30, 7)
		limit(t, f, "alice", 4<<30, 0)
		limit(t, f, "carol", 0, 2)
		for user, want := range map[string][2]int64{"alice": {4 << 30, 7}, "carol": {1 << 30, 2}, "dave": {1 << 30, 7}} {
			got, err := f.svc.Availability(ctx, f.principal(t, user))
			if err != nil || got.Settings.MaxObjectBytes != want[0] || int64(got.Settings.MaxSharesPerDay) != want[1] {
				t.Errorf("Availability of %s = %+v, %v; want %d bytes, %d a day", user, got.Settings, err, want[0], want[1])
			}
		}
		// A session of a user made before the one of the name now: the
		// global settings, not the new user's.
		stale := f.principal(t, "alice")
		stale.UserCreatedAt = stale.UserCreatedAt.Add(-time.Hour)
		if got, err := f.svc.Availability(ctx, stale); err != nil || got.Settings.MaxObjectBytes != 1<<30 {
			t.Errorf("Availability of another alice = %+v, %v", got.Settings, err)
		}
	})
}

// sweeperWithSettings is a share sweeper of the fixture that stores the
// defaults of sharing in the fixture's table, logging to logs.
func sweeperWithSettings(f *shareFixture, logs *bytes.Buffer) *app.ShareSweeper {
	return app.NewShareSweeper(app.ShareSweeperConfig{
		Shares: f.shares, Settings: f.shares, Objects: f.objects, Auditor: f.auditor, Active: func() bool { return f.leader },
		Clock: f.clock, Logger: slog.New(slog.NewJSONHandler(logs, nil)),
	})
}

// TestTheSweeperStoresTheDefaultsOnce (PLAN AY.3): once the cluster is at
// metadata level 17 the leader's sweeper stores the defaults of sharing -
// 120 days - once, audited as system, when none are stored; never below 17,
// never on a node that does not lead, never over settings an administrator
// stored; and the settings read as before until then.
func TestTheSweeperStoresTheDefaultsOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		setup  func(t *testing.T, f *shareFixture)
		sweeps int
		want   share.Settings
		kept   int // records of the defaults in the trail
	}{
		{"at level 17, none stored", func(*testing.T, *shareFixture) {}, 3, share.DefaultSettings(), 1},
		{"below level 17", func(_ *testing.T, f *shareFixture) { f.shares.Level = ports.Level16 }, 2, share.Schema16Settings(), 0},
		{"not the leader", func(_ *testing.T, f *shareFixture) { f.leader = false }, 2, share.Schema16Settings(), 0},
		{"an administrator's stored", func(t *testing.T, f *shareFixture) {
			mine := share.Schema16Settings()
			mine.MaxSharesPerDay = 4
			if _, err := f.settings.Put(ctx, porttest.Root(), mine); err != nil {
				t.Fatal(err)
			}
		}, 2, func() share.Settings { s := share.Schema16Settings(); s.MaxSharesPerDay = 4; return s }(), 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newShareFixture(ctx, t)
			c.setup(t, f)
			var logs bytes.Buffer
			sweeper := sweeperWithSettings(f, &logs)
			for range c.sweeps {
				sweeper.Sweep(ctx)
			}
			level := f.shares.Level
			f.shares.Level = 0
			got, err := f.shares.GetSharingSettings(ctx)
			f.shares.Level = level
			if err != nil || got != c.want {
				t.Errorf("the settings after %d sweeps = %+v, %v; want %+v", c.sweeps, got, err, c.want)
			}
			kept := 0
			for _, r := range auditOf(ctx, t, f.shares) {
				if r.Action == string(iam.ActionPutSharingSettings) && r.Actor == "system" {
					kept++
					if r.Details["record_retention_days"] != "120" || r.Resource != "arn:cactusfs:admin:::sharing-settings" {
						t.Errorf("the record of the defaults is %+v", r)
					}
				}
			}
			if kept != c.kept {
				t.Errorf("%d records of the defaults, want %d", kept, c.kept)
			}
			if c.kept == 1 && !strings.Contains(logs.String(), "the defaults of sharing are stored") {
				t.Errorf("the sweeper said %s", logs.String())
			}
		})
	}

	// The settings read as at level 16 until the sweeper stores the
	// defaults; a failure to store them is logged and tried again by the
	// next sweep.
	f := newShareFixture(ctx, t)
	if got, err := f.shares.GetSharingSettings(ctx); err != nil || got != share.Schema16Settings() {
		t.Fatalf("the settings before any sweep = %+v, %v", got, err)
	}
	var logs bytes.Buffer
	sweeper := sweeperWithSettings(f, &logs)
	f.shares.FailWrites = errors.New("disk full")
	sweeper.Sweep(ctx)
	if !strings.Contains(logs.String(), "the defaults of sharing could not be stored") {
		t.Errorf("a failed store is not logged: %s", logs.String())
	}
	f.shares.FailWrites = nil
	sweeper.Sweep(ctx)
	if got, err := f.shares.GetSharingSettings(ctx); err != nil || got != share.DefaultSettings() {
		t.Errorf("after the next sweep = %+v, %v", got, err)
	}
}

// auditOf returns the trail of a table of shares.
func auditOf(ctx context.Context, t *testing.T, log ports.AuditLog) []audit.Record {
	t.Helper()
	records, err := log.ListAudit(ctx, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	return records
}
