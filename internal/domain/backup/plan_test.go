package backup_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain/backup"
)

func plan(name string) backup.Plan {
	return backup.Plan{
		Name: name, DataDestination: "data", ConfigDestination: "config", Schedule: "0 2 * * *", Enabled: true,
		Retention: backup.Retention{KeepLast: 7, KeepDaily: 14}, Concurrency: 4,
	}.Normalized()
}

func TestPlanValidate(t *testing.T) {
	t.Parallel()
	with := func(change func(*backup.Plan)) backup.Plan {
		p := plan("nightly")
		change(&p)
		return p
	}
	many := make([]string, backup.MaxPlanBuckets+1)
	for i := range many {
		many[i] = fmt.Sprintf("b%03d", i)
	}
	tests := []struct {
		name string
		p    backup.Plan
		ok   bool
	}{
		{"both", plan("nightly"), true},
		{"data only", with(func(p *backup.Plan) { p.ConfigDestination = "" }), true},
		{"configuration only", with(func(p *backup.Plan) { p.DataDestination = "" }), true},
		{"by hand only", with(func(p *backup.Plan) { p.Schedule, p.Enabled = "", false }), true},
		{"some buckets", with(func(p *backup.Plan) { p.Buckets = []string{"photos", "docs"} }), true},
		{"a zone", with(func(p *backup.Plan) { p.Zone = "Africa/Johannesburg" }), true},
		{"verified", with(func(p *backup.Plan) { p.Verify = backup.VerifyFull }), true},
		{"limited", with(func(p *backup.Plan) { p.RateMiB, p.Concurrency = 100, 16 }), true},
		{"every 5 minutes", with(func(p *backup.Plan) { p.Schedule = "*/5 * * * *" }), true},
		{"a bad name", with(func(p *backup.Plan) { p.Name = "Nightly" }), false},
		{"no destination", with(func(p *backup.Plan) { p.DataDestination, p.ConfigDestination = "", "" }), false},
		{"one destination for both", with(func(p *backup.Plan) { p.ConfigDestination = "data" }), false},
		{"a bad data destination", with(func(p *backup.Plan) { p.DataDestination = "D" }), false},
		{"a bad config destination", with(func(p *backup.Plan) { p.ConfigDestination = "C" }), false},
		{"buckets without data", with(func(p *backup.Plan) { p.DataDestination, p.Buckets = "", []string{"x12"} }), false},
		{"too many buckets", with(func(p *backup.Plan) { p.Buckets = many }), false},
		{"a bad bucket", with(func(p *backup.Plan) { p.Buckets = []string{"A"} }), false},
		{"a bucket twice", with(func(p *backup.Plan) { p.Buckets = []string{"abc", "abc"} }), false},
		{"a negative rate", with(func(p *backup.Plan) { p.RateMiB = -1 }), false},
		{"a huge rate", with(func(p *backup.Plan) { p.RateMiB = backup.MaxRateMiB + 1 }), false},
		{"no concurrency", with(func(p *backup.Plan) { p.Concurrency = 0 }), false},
		{"too much concurrency", with(func(p *backup.Plan) { p.Concurrency = 17 }), false},
		{"a bad verify", with(func(p *backup.Plan) { p.Verify = "deep" }), false},
		{"enabled without a schedule", with(func(p *backup.Plan) { p.Schedule = "" }), false},
		{"a bad schedule", with(func(p *backup.Plan) { p.Schedule = "every night" }), false},
		{"every minute", with(func(p *backup.Plan) { p.Schedule = "* * * * *" }), false},
		{"every minute of one hour", with(func(p *backup.Plan) { p.Schedule = "* 3 * * *" }), false},
		{"two minutes apart", with(func(p *backup.Plan) { p.Schedule = "58,59 * * * *" }), false},
		{"every 4 minutes", with(func(p *backup.Plan) { p.Schedule = "*/4 * * * *" }), false},
		{"1 minute across midnight", with(func(p *backup.Plan) { p.Schedule = "0,59 0,23 * * *" }), false},
		{"an hour apart across the hour", with(func(p *backup.Plan) { p.Schedule = "59 * * * *" }), true},
		{"a zone unknown here is only a name to Validate", with(func(p *backup.Plan) { p.Zone = "Nowhere/Land" }), true},
		{"a zone that is not a name", with(func(p *backup.Plan) { p.Zone = "../etc/passwd" }), false},
		{"Local", with(func(p *backup.Plan) { p.Zone = "Local" }), false},
		{"a bad zone without a schedule", with(func(p *backup.Plan) { p.Schedule, p.Enabled, p.Zone = "", false, "X Y" }), false},
		{"a bad retention", with(func(p *backup.Plan) { p.Retention.KeepLast = -1 }), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.p.Validate()
			if (err == nil) != tt.ok {
				t.Fatalf("Validate = %v", err)
			}
			if err != nil && !errors.Is(err, backup.ErrInvalid) {
				t.Errorf("%v is not ErrInvalid", err)
			}
		})
	}
}

func TestPlanHelpers(t *testing.T) {
	t.Parallel()
	p := backup.Plan{Name: "p", DataDestination: "d"}.Normalized()
	if p.Zone != "UTC" || p.Concurrency != backup.DefaultConcurrency || p.Buckets != nil {
		t.Errorf("Normalized = %+v", p)
	}
	if !p.Includes("any") || !p.BacksUpData() || p.BacksUpConfig() {
		t.Error("a plan of every bucket")
	}
	p.Buckets = []string{"one"}
	if !p.Includes("one") || p.Includes("two") {
		t.Error("Includes")
	}
	// The buckets in order, as a manifest names them; the caller's list
	// as it was.
	given := []string{"photos", "locked", "archive"}
	if got := (backup.Plan{Name: "p", DataDestination: "d", Buckets: given}).Normalized().Buckets; !slices.Equal(got, []string{"archive", "locked", "photos"}) ||
		!slices.Equal(given, []string{"photos", "locked", "archive"}) {
		t.Errorf("Normalized buckets = %v, the given %v", got, given)
	}
	config := backup.Plan{Name: "c", ConfigDestination: "c"}
	if config.Includes("one") {
		t.Error("a plan of configuration includes a bucket")
	}
	if _, ok, err := config.ParsedSchedule(time.LoadLocation); ok || err != nil {
		t.Errorf("ParsedSchedule of none = %v, %v", ok, err)
	}
	p.Schedule, p.Zone = "0 3 * * *", "Europe/Berlin"
	s, ok, err := p.ParsedSchedule(time.LoadLocation)
	if !ok || err != nil || s.Zone() != "Europe/Berlin" {
		t.Errorf("ParsedSchedule = %v, %v, %v", s, ok, err)
	}
	p.Schedule = "bad"
	if _, _, err := p.ParsedSchedule(time.LoadLocation); err == nil {
		t.Error("a bad schedule parsed")
	}
	for _, m := range []backup.VerifyMode{backup.VerifyNone, backup.VerifyQuick, backup.VerifyFull} {
		if !m.Valid() {
			t.Errorf("%q not valid", m)
		}
	}
}

func TestPlanCheckZone(t *testing.T) {
	t.Parallel()
	for zone, ok := range map[string]bool{"": true, "UTC": true, "Europe/London": true, "Nowhere/Land": false, "Local": false} {
		p := plan("p")
		p.Zone = zone
		if err := p.CheckZone(time.LoadLocation); (err == nil) != ok {
			t.Errorf("CheckZone(%q) = %v", zone, err)
		}
	}
}

func TestAdmitPlan(t *testing.T) {
	t.Parallel()
	destinations := []backup.Destination{
		s3Destination("data", backup.PurposeData),
		s3Destination("config", backup.PurposeConfig),
		dirDestination("dir-data", backup.PurposeData),
	}
	overlapping := s3Destination("nested", backup.PurposeConfig)
	overlapping.Prefix = "data/config"
	destinations = append(destinations, overlapping)
	var full []backup.Plan
	for i := range backup.MaxPlans {
		full = append(full, plan(fmt.Sprintf("p%d", i)))
	}
	with := func(change func(*backup.Plan)) backup.Plan {
		p := plan("nightly")
		change(&p)
		return p
	}
	tests := []struct {
		name   string
		stored []backup.Plan
		p      backup.Plan
		want   error
	}{
		{"both", nil, plan("nightly"), nil},
		{"configuration only", nil, with(func(p *backup.Plan) { p.DataDestination = "" }), nil},
		{"invalid", nil, with(func(p *backup.Plan) { p.Name = "" }), backup.ErrInvalid},
		{"no such data destination", nil, with(func(p *backup.Plan) { p.DataDestination = "gone" }), backup.ErrNotFound},
		{"no such config destination", nil, with(func(p *backup.Plan) { p.ConfigDestination = "gone" }), backup.ErrNotFound},
		{"data into a config destination", nil, with(func(p *backup.Plan) { p.DataDestination, p.ConfigDestination = "config", "" }), backup.ErrInvalid},
		{"config into a data destination", nil, with(func(p *backup.Plan) { p.ConfigDestination = "dir-data" }), backup.ErrInvalid},
		{"config within the data's repository", nil, with(func(p *backup.Plan) { p.ConfigDestination = "nested" }), backup.ErrInvalid},
		{"too many", full, plan("new"), backup.ErrTooMany},
		{"a replacement", full, plan("p3"), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := backup.AdmitPlan(tt.stored, destinations, tt.p)
			if !errors.Is(err, tt.want) || (tt.want == nil) != (err == nil) {
				t.Errorf("AdmitPlan = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestRetentionValidate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		r  backup.Retention
		ok bool
	}{
		{backup.Retention{}, true},
		{backup.Retention{KeepLast: 1, KeepDaily: 7, KeepWeekly: 4, KeepMonthly: 12, MinAge: time.Hour}, true},
		{backup.Retention{KeepLast: -1}, false},
		{backup.Retention{KeepMonthly: backup.MaxKeep + 1}, false},
		{backup.Retention{MinAge: -time.Second}, false},
		{backup.Retention{MinAge: backup.MaxMinAge + 1}, false},
	}
	for _, tt := range tests {
		if err := tt.r.Validate(); (err == nil) != tt.ok {
			t.Errorf("Validate(%+v) = %v", tt.r, err)
		}
	}
}

// TestPlanCheckZoneLookup checks that the zone is found with the lookup the
// caller passes: UTC needs none, a nil lookup finds no other zone, and a
// failing lookup or one that finds nothing refuses the zone.
func TestPlanCheckZoneLookup(t *testing.T) {
	t.Parallel()
	failing := func(string) (*time.Location, error) { return nil, errors.New("no zone database") }
	empty := func(string) (*time.Location, error) { return nil, nil }
	fixed := func(name string) (*time.Location, error) { return time.FixedZone(name, 3600), nil }
	tests := []struct {
		name   string
		zone   string
		lookup backup.ZoneLookup
		ok     bool
	}{
		{"UTC without a lookup", "UTC", nil, true},
		{"empty zone without a lookup", "", nil, true},
		{"a zone without a lookup", "Europe/London", nil, false},
		{"a failing lookup", "Europe/London", failing, false},
		{"a lookup that finds nothing", "Europe/London", empty, false},
		{"a lookup that finds the zone", "Europe/London", fixed, true},
		{"a bad name never reaches the lookup", "../etc", fixed, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := plan("p")
			p.Zone = tt.zone
			err := p.CheckZone(tt.lookup)
			if (err == nil) != tt.ok {
				t.Fatalf("CheckZone(%q) = %v", tt.zone, err)
			}
			if err != nil && !errors.Is(err, backup.ErrInvalid) {
				t.Errorf("error %v is not ErrInvalid", err)
			}
		})
	}
}
