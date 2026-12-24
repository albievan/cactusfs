package backup_test

import (
	"errors"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain/backup"
)

func mustZone(t testing.TB, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("LoadLocation(%q): %v", name, err)
	}
	return loc
}

func TestParseSchedule(t *testing.T) {
	t.Parallel()
	tests := []struct {
		expr, zone string
		ok         bool
	}{
		{"* * * * *", "", true},
		{"0 2 * * *", "UTC", true},
		{"*/15 * * * *", "Europe/London", true},
		{"0 0 1,15 * *", "", true},
		{"0 9-17/2 * * MON-FRI", "America/New_York", true},
		{"30 4 * jan,Jul sun", "", true},
		{"0 0 * * 7", "", true},
		{"5/10 * * * *", "", true},
		{"0 0 29 2 *", "", true},
		{"  0   2  *  *  *  ", "", true},
		{"", "", false},
		{"* * * *", "", false},
		{"* * * * * *", "", false},
		{"60 * * * *", "", false},
		{"* 24 * * *", "", false},
		{"* * 0 * *", "", false},
		{"* * 32 * *", "", false},
		{"* * * 13 *", "", false},
		{"* * * * 8", "", false},
		{"5-1 * * * *", "", false},
		{"*/0 * * * *", "", false},
		{"*/61 * * * *", "", false},
		{"1-* * * * *", "", false},
		{"a * * * *", "", false},
		{"01 * * * *", "", false},
		{"+1 * * * *", "", false},
		{"1,,2 * * * *", "", false},
		{"0 0 30 2 *", "", false},
		{"0 0 31 4,6,9,11 *", "", false},
		{"0 0 * * *", "Local", false},
		{"0 0 * * *", "Mars/Olympus", false},
		{"0 0 * * *", "../../etc/passwd", false},
		{string(make([]byte, 300)), "", false},
	}
	for _, tt := range tests {
		t.Run(tt.expr+"@"+tt.zone, func(t *testing.T) {
			t.Parallel()
			s, err := backup.ParseSchedule(tt.expr, tt.zone, time.LoadLocation)
			if (err == nil) != tt.ok {
				t.Fatalf("ParseSchedule(%q, %q) = %v", tt.expr, tt.zone, err)
			}
			if err != nil && !errors.Is(err, backup.ErrInvalid) {
				t.Errorf("error %v is not ErrInvalid", err)
			}
			if err == nil && s.Zone() == "" {
				t.Error("no zone")
			}
		})
	}
}

func TestScheduleNext(t *testing.T) {
	t.Parallel()
	utc := time.UTC
	tests := []struct {
		name, expr, zone string
		after            time.Time
		want             []time.Time
	}{
		{
			"every day at 02:00", "0 2 * * *", "",
			time.Date(2026, 12, 24, 1, 59, 59, 0, utc),
			[]time.Time{time.Date(2026, 12, 24, 2, 0, 0, 0, utc), time.Date(2026, 12, 25, 2, 0, 0, 0, utc)},
		},
		{
			"strictly after", "0 2 * * *", "",
			time.Date(2026, 12, 24, 2, 0, 0, 0, utc),
			[]time.Time{time.Date(2026, 12, 25, 2, 0, 0, 0, utc)},
		},
		{
			"steps", "*/20 * * * *", "",
			time.Date(2026, 1, 1, 0, 0, 0, 0, utc),
			[]time.Time{
				time.Date(2026, 1, 1, 0, 20, 0, 0, utc), time.Date(2026, 1, 1, 0, 40, 0, 0, utc),
				time.Date(2026, 1, 1, 1, 0, 0, 0, utc),
			},
		},
		{
			"weekdays by name", "0 9 * * MON-FRI", "",
			time.Date(2026, 12, 25, 10, 0, 0, 0, utc), // a Friday
			[]time.Time{time.Date(2026, 12, 28, 9, 0, 0, 0, utc), time.Date(2026, 12, 29, 9, 0, 0, 0, utc)},
		},
		{
			"day of month or day of week", "0 0 1 * SUN", "",
			time.Date(2026, 12, 26, 12, 0, 0, 0, utc), // Saturday
			[]time.Time{
				time.Date(2026, 12, 27, 0, 0, 0, 0, utc), time.Date(2027, 1, 1, 0, 0, 0, 0, utc),
				time.Date(2027, 1, 3, 0, 0, 0, 0, utc),
			},
		},
		{
			"29 February", "0 0 29 2 *", "",
			time.Date(2025, 3, 1, 0, 0, 0, 0, utc),
			[]time.Time{time.Date(2028, 2, 29, 0, 0, 0, 0, utc), time.Date(2032, 2, 29, 0, 0, 0, 0, utc)},
		},
		{
			"Sunday as 7", "0 0 * * 7", "",
			time.Date(2026, 12, 24, 0, 0, 0, 0, utc),
			[]time.Time{time.Date(2026, 12, 27, 0, 0, 0, 0, utc)},
		},
		{
			"a zone", "0 2 * * *", "Asia/Tokyo",
			time.Date(2026, 12, 24, 0, 0, 0, 0, utc),
			[]time.Time{time.Date(2026, 12, 24, 17, 0, 0, 0, utc)},
		},
		{
			// London goes from 01:00 GMT to 02:00 BST on 29 March 2026: 01:30
			// does not exist and runs when the clock jumps, 01:00 UTC.
			"spring forward skips 01:30", "30 1 * * *", "Europe/London",
			time.Date(2026, 3, 28, 12, 0, 0, 0, utc),
			[]time.Time{time.Date(2026, 3, 29, 1, 0, 0, 0, utc), time.Date(2026, 3, 30, 0, 30, 0, 0, utc)},
		},
		{
			// Two slots in the skipped hour run once, at the jump.
			"spring forward, two slots in the gap", "0,30 1 * * *", "Europe/London",
			time.Date(2026, 3, 29, 0, 0, 0, 0, utc),
			[]time.Time{time.Date(2026, 3, 29, 1, 0, 0, 0, utc), time.Date(2026, 3, 30, 0, 0, 0, 0, utc)},
		},
		{
			// London goes back from 02:00 BST to 01:00 GMT on 25 October 2026:
			// 01:30 is shown twice and runs once, the first time (00:30 UTC).
			"fall back runs once", "30 1 * * *", "Europe/London",
			time.Date(2026, 10, 24, 12, 0, 0, 0, utc),
			[]time.Time{time.Date(2026, 10, 25, 0, 30, 0, 0, utc), time.Date(2026, 10, 26, 1, 30, 0, 0, utc)},
		},
		{
			"fall back, after the first 01:30", "30 1 * * *", "Europe/London",
			time.Date(2026, 10, 25, 1, 15, 0, 0, utc), // 01:15 GMT, the second time round
			[]time.Time{time.Date(2026, 10, 26, 1, 30, 0, 0, utc)},
		},
		{
			// Lord Howe moves by 30 minutes.
			"half-hour shift", "15 2 * * *", "Australia/Lord_Howe",
			time.Date(2026, 10, 3, 0, 0, 0, 0, utc),
			[]time.Time{time.Date(2026, 10, 3, 15, 30, 0, 0, utc)}, // 02:15 is skipped: the jump at 02:00

		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, err := backup.ParseSchedule(tt.expr, tt.zone, time.LoadLocation)
			if err != nil {
				t.Fatal(err)
			}
			got := s.Upcoming(tt.after, len(tt.want))
			if len(got) != len(tt.want) {
				t.Fatalf("Upcoming = %v", got)
			}
			for i := range got {
				if !got[i].Equal(tt.want[i]) {
					t.Errorf("slot %d = %v, want %v", i, got[i].UTC(), tt.want[i])
				}
			}
		})
	}
}

func TestParseCronAndZoneNames(t *testing.T) {
	t.Parallel()
	s, err := backup.ParseCron("0 2 * * *")
	if err != nil || s.Zone() != "UTC" || s.Location() != time.UTC {
		t.Fatalf("ParseCron = %v, %v", s, err)
	}
	if _, err := backup.ParseCron("0 0 30 2 *"); !errors.Is(err, backup.ErrInvalid) {
		t.Errorf("ParseCron of 30 February = %v", err)
	}
	if _, err := backup.ParseCron(string(make([]byte, 300))); err == nil {
		t.Error("a long expression parsed")
	}
	for zone, ok := range map[string]bool{
		"UTC": true, "Europe/London": true, "America/Argentina/Buenos_Aires": true, "Etc/GMT+5": true, "Etc/GMT-14": true,
		"Nowhere/Land": true, "": false, "Local": false, "/UTC": false, "Europe//London": false, "../x": false,
		"Europe/./London": false, "Euro pe": false, "Europe\\London": false, string(make([]byte, 65)): false,
	} {
		if backup.ValidZoneName(zone) != ok {
			t.Errorf("ValidZoneName(%q) != %v", zone, ok)
		}
	}
}

func TestMinGap(t *testing.T) {
	t.Parallel()
	tests := []struct {
		expr string
		want time.Duration
	}{
		{"* * * * *", time.Minute},
		{"* 3 * * *", time.Minute},
		{"58,59 * * * *", time.Minute},
		{"*/4 * * * *", 4 * time.Minute},
		{"*/5 * * * *", 5 * time.Minute},
		{"59 * * * *", time.Hour},
		{"0,59 0,23 * * *", time.Minute},
		{"0 2 * * *", 24 * time.Hour},
		{"0 0,12 * * *", 12 * time.Hour},
		{"0 1,23 * * *", 2 * time.Hour},
	}
	for _, tt := range tests {
		s, err := backup.ParseCron(tt.expr)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.MinGap(); got != tt.want {
			t.Errorf("MinGap(%q) = %v, want %v", tt.expr, got, tt.want)
		}
	}
	var zero backup.Schedule
	if zero.MinGap() != 0 {
		t.Error("a zero schedule has a gap")
	}
}

// TestMinGapIsTheShortestGap walks the slots of UTC schedules for eight
// days, covering every pattern of days of the month and of the week, and
// checks that no two come closer than MinGap.
func TestMinGapIsTheShortestGap(t *testing.T) {
	t.Parallel()
	for _, expr := range []string{
		"*/5 * * * *", "59 * * * *", "0,30 9-17 * * MON-FRI", "55 23 * * *", "0 0 1 * *", "3-9/3 0,23 * * 0,6", "5 4 15 * WED",
	} {
		s, err := backup.ParseCron(expr)
		if err != nil {
			t.Fatal(err)
		}
		after := time.Date(2026, 2, 26, 0, 0, 0, 0, time.UTC)
		end := after.Add(8 * 24 * time.Hour)
		prev := s.Next(after)
		for prev.Before(end) {
			next := s.Next(prev)
			if next.Sub(prev) < s.MinGap() {
				t.Fatalf("%q: %v then %v, closer than %v", expr, prev, next, s.MinGap())
			}
			prev = next
		}
	}
}

func TestScheduleAccessors(t *testing.T) {
	t.Parallel()
	s, err := backup.ParseSchedule("0  */6 * * *", "Europe/Paris", time.LoadLocation)
	if err != nil {
		t.Fatal(err)
	}
	if s.String() != "0 */6 * * *" || s.Zone() != "Europe/Paris" || s.Location().String() != "Europe/Paris" {
		t.Errorf("String %q, Zone %q, Location %v", s, s.Zone(), s.Location())
	}
	if s.MinGap() != 6*time.Hour {
		t.Errorf("MinGap = %v", s.MinGap())
	}
	paris := mustZone(t, "Europe/Paris")
	if !s.Matches(time.Date(2026, 6, 1, 12, 0, 30, 0, paris)) || s.Matches(time.Date(2026, 6, 1, 12, 1, 0, 0, paris)) {
		t.Error("Matches")
	}
	var zero backup.Schedule
	if !zero.Next(time.Now()).IsZero() || zero.Location() != time.UTC || len(zero.Upcoming(time.Now(), 3)) != 0 {
		t.Error("a zero schedule has slots")
	}
}

// FuzzParseSchedule checks that any text either is refused or gives a
// schedule whose slots are strictly increasing, each a match, with nothing
// matching skipped between two slots of a UTC schedule.
func FuzzParseSchedule(f *testing.F) {
	for _, seed := range []string{
		"* * * * *", "0 2 * * *", "*/7 3-5 1,15 */2 MON-FRI", "0 0 29 2 *", "59 23 31 12 7", "5/10 * * jan sun",
	} {
		f.Add(seed, "UTC")
		f.Add(seed, "Europe/London")
	}
	f.Add("30 1 * * *", "America/Santiago")
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	f.Fuzz(func(t *testing.T, expr, zone string) {
		s, err := backup.ParseSchedule(expr, zone, time.LoadLocation)
		if err != nil {
			if !errors.Is(err, backup.ErrInvalid) {
				t.Fatalf("error %v is not ErrInvalid", err)
			}
			return
		}
		again, err := backup.ParseSchedule(s.String(), s.Zone(), time.LoadLocation)
		if err != nil || again.String() != s.String() {
			t.Fatalf("the normal form %q does not parse again: %v", s, err)
		}
		after := start
		for range 8 {
			next := s.Next(after)
			if next.IsZero() {
				t.Fatalf("%q in %s: no slot after %v", s, s.Zone(), after)
			}
			if !next.After(after) {
				t.Fatalf("%q: slot %v not after %v", s, next, after)
			}
			// A slot is a match, or the moment the clock jumps past one.
			if !s.Matches(next) && !jumps(next, s.Location()) {
				t.Fatalf("%q: slot %v is no match", s, next)
			}
			if s.Zone() == "UTC" && next.Sub(after) <= 48*time.Hour {
				for m := after.Truncate(time.Minute).Add(time.Minute); m.Before(next); m = m.Add(time.Minute) {
					if s.Matches(m) {
						t.Fatalf("%q: %v matches and was skipped", s, m)
					}
				}
			}
			after = next
		}
	})
}

// jumps reports whether the zone's offset changes in the minute before t.
func jumps(t time.Time, loc *time.Location) bool {
	_, before := t.Add(-time.Minute).In(loc).Zone()
	_, now := t.In(loc).Zone()
	return before != now
}
