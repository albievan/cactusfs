package backup_test

import (
	"fmt"
	"slices"
	"testing"
	"testing/quick"
	"time"

	"github.com/albievan/cactusfs/internal/domain/backup"
)

var now = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

// daily returns a successful backup a day for n days, the newest first, at
// 02:00 UTC.
func daily(n int) []backup.Candidate {
	var out []backup.Candidate
	for i := range n {
		out = append(out, backup.Candidate{
			ID: fmt.Sprintf("b%03d", i), Cut: time.Date(2026, 12, 24-i, 2, 0, 0, 0, time.UTC), Succeeded: true,
		})
	}
	return out
}

func TestRetentionSelect(t *testing.T) {
	t.Parallel()
	ids := func(from, to int) []string {
		var out []string
		for i := from; i < to; i++ {
			out = append(out, fmt.Sprintf("b%03d", i))
		}
		return out
	}
	twice := append(daily(3), backup.Candidate{ID: "x", Cut: time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC), Succeeded: true})
	failedNewest := append([]backup.Candidate{{ID: "f", Cut: now, Succeeded: false}}, daily(3)...)
	inUse := daily(5)
	inUse[4].InUse = true
	tests := []struct {
		name string
		r    backup.Retention
		in   []backup.Candidate
		want []string
	}{
		{"keep all", backup.Retention{}, daily(10), nil},
		{"keep last 3", backup.Retention{KeepLast: 3}, daily(10), ids(3, 10)},
		{"keep last 0 still keeps the newest", backup.Retention{KeepWeekly: 0, KeepMonthly: 1}, daily(3), ids(1, 3)},
		{"daily keeps the newest of a day", backup.Retention{KeepDaily: 1}, twice, []string{"b001", "b002", "x"}},
		// 24 December 2026 is a Thursday: b000-b003 are ISO week 52, b004-b010
		// week 51, b011-b014 week 50.
		{"weekly", backup.Retention{KeepWeekly: 2}, daily(15), append(ids(1, 4), ids(5, 15)...)},
		{"monthly", backup.Retention{KeepMonthly: 2}, daily(40), append(ids(1, 24), ids(25, 40)...)},
		{"min age", backup.Retention{KeepLast: 1, MinAge: 50 * time.Hour}, daily(5), ids(2, 5)},
		{"in use", backup.Retention{KeepLast: 1}, inUse, ids(1, 4)},
		{"a failed run is not pruned and not the newest", backup.Retention{KeepLast: 1}, failedNewest, ids(1, 3)},
		{"nothing", backup.Retention{KeepLast: 1}, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := tt.r.Select(tt.in, time.UTC, now)
			if !slices.Equal(got, tt.want) {
				t.Errorf("Select = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRetentionCheckPrune(t *testing.T) {
	t.Parallel()
	in := daily(5)
	in[3].InUse = true
	in = append(in, backup.Candidate{ID: "failed", Cut: now, Succeeded: false})
	r := backup.Retention{KeepLast: 1, MinAge: 40 * time.Hour}
	tests := []struct {
		name string
		r    backup.Retention
		ids  []string
		ok   bool
	}{
		{"nothing", r, nil, true},
		{"old ones", r, []string{"b002", "b004"}, true},
		{"the newest", r, []string{"b000"}, false},
		{"one in use", r, []string{"b003"}, false},
		{"one too young", r, []string{"b001"}, false},
		{"a failed run", r, []string{"failed"}, false},
		{"an unknown ID", r, []string{"zzz"}, false},
		{"a retention that keeps all", backup.Retention{}, []string{"b004"}, false},
	}
	for _, tt := range tests {
		if err := tt.r.CheckPrune(in, tt.ids, now); (err == nil) != tt.ok {
			t.Errorf("%s: CheckPrune = %v", tt.name, err)
		}
	}
}

func TestRetentionSelectInAZone(t *testing.T) {
	t.Parallel()
	// 23:30 UTC on the 23rd is the 24th in Johannesburg, 21:00 still the 23rd:
	// one day in UTC, two there.
	in := []backup.Candidate{
		{ID: "late", Cut: time.Date(2026, 12, 23, 23, 30, 0, 0, time.UTC), Succeeded: true},
		{ID: "early", Cut: time.Date(2026, 12, 23, 21, 0, 0, 0, time.UTC), Succeeded: true},
		{ID: "older", Cut: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC), Succeeded: true},
	}
	r := backup.Retention{KeepDaily: 3}
	if got := r.Select(in, time.UTC, now); !slices.Equal(got, []string{"early"}) {
		t.Errorf("UTC: %v", got)
	}
	if got := r.Select(in, mustZone(t, "Africa/Johannesburg"), now); len(got) != 0 {
		t.Errorf("Johannesburg: %v", got)
	}
	if got := r.Select(in, nil, now); !slices.Equal(got, []string{"early"}) {
		t.Errorf("no zone: %v", got)
	}
}

// candidates makes backups from numbers testing/quick draws.
func candidates(cuts []uint16, flags []uint8) []backup.Candidate {
	var out []backup.Candidate
	for i, c := range cuts {
		var f uint8
		if i < len(flags) {
			f = flags[i]
		}
		out = append(out, backup.Candidate{
			ID:        fmt.Sprintf("c%04d", i),
			Cut:       now.Add(-time.Duration(c) * 37 * time.Minute),
			Succeeded: f&1 == 0,
			InUse:     f&6 == 6,
		})
	}
	return out
}

func TestRetentionProperties(t *testing.T) {
	t.Parallel()
	property := func(cuts []uint16, flags []uint8, last, day, week, month uint8, minAge uint16) bool {
		r := backup.Retention{
			KeepLast: int(last % 5), KeepDaily: int(day % 8), KeepWeekly: int(week % 5), KeepMonthly: int(month % 4),
			MinAge: time.Duration(minAge%200) * time.Hour,
		}
		in := candidates(cuts, flags)
		pruned := r.Select(in, time.UTC, now)
		set := map[string]bool{}
		for _, id := range pruned {
			set[id] = true
		}
		var newest *backup.Candidate
		for i := range in {
			c := &in[i]
			if !c.Succeeded && set[c.ID] {
				return false // only successes are pruned
			}
			if c.InUse && set[c.ID] {
				return false // never one in use
			}
			if c.Succeeded && now.Sub(c.Cut) < r.MinAge && set[c.ID] {
				return false // never one younger than MinAge
			}
			if c.Succeeded && (newest == nil || c.Cut.After(newest.Cut) || (c.Cut.Equal(newest.Cut) && c.ID > newest.ID)) {
				newest = c
			}
		}
		if newest != nil && set[newest.ID] {
			return false // never the newest success
		}
		if r.KeepsAll() && len(pruned) > 0 {
			return false
		}
		// What the proposer selects, apply accepts.
		if r.CheckPrune(in, pruned, now) != nil {
			return false
		}
		// Pruning what was selected selects nothing more.
		var rest []backup.Candidate
		for _, c := range in {
			if !set[c.ID] {
				rest = append(rest, c)
			}
		}
		if again := r.Select(rest, time.UTC, now); len(again) != 0 {
			return false
		}
		// Keeping more never prunes more (a retention that keeps all is the
		// exception: one count makes it prune).
		if r.KeepsAll() {
			return slices.IsSorted(pruned)
		}
		more := r
		more.KeepLast++
		for _, id := range more.Select(in, time.UTC, now) {
			if !set[id] {
				return false
			}
		}
		return slices.IsSorted(pruned)
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 2000}); err != nil {
		t.Error(err)
	}
}
