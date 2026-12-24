package backup

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// The bounds of retention.
const (
	// MaxKeep bounds each count of a retention.
	MaxKeep = 10000
	// MaxMinAge bounds the age below which no backup is pruned: ten years.
	MaxMinAge = 10 * 366 * 24 * time.Hour
)

// Retention says which successful backups of a plan are kept: the newest
// KeepLast, the newest of each of the last KeepDaily days, KeepWeekly ISO
// weeks and KeepMonthly months that have one, and every one younger than
// MinAge. Days, weeks and months are those of the plan's zone. A retention
// whose counts are all zero keeps everything.
type Retention struct {
	KeepLast, KeepDaily, KeepWeekly, KeepMonthly int
	MinAge                                       time.Duration
}

// Validate checks a retention's bounds. The error wraps ErrInvalid.
func (r Retention) Validate() error {
	for _, n := range []int{r.KeepLast, r.KeepDaily, r.KeepWeekly, r.KeepMonthly} {
		if n < 0 || n > MaxKeep {
			return invalid(fmt.Sprintf("a count of a retention is 0 to %d", MaxKeep))
		}
	}
	if r.MinAge < 0 || r.MinAge > MaxMinAge {
		return invalid("the minimum age is 0 to ten years")
	}
	return nil
}

// KeepsAll reports whether the retention never prunes.
func (r Retention) KeepsAll() bool {
	return r.KeepLast == 0 && r.KeepDaily == 0 && r.KeepWeekly == 0 && r.KeepMonthly == 0
}

// Candidate is a backup as retention weighs it.
type Candidate struct {
	// ID names the backup (its run).
	ID string
	// Cut is the leader's time of its cut.
	Cut time.Time
	// Succeeded says that it was sealed. Others are never pruned by
	// retention: they have no manifest.
	Succeeded bool
	// InUse says that a restore or a verification reads it now.
	InUse bool
}

// Select returns the IDs, sorted, of the successful backups a retention
// prunes at a time. It never prunes the newest successful backup, one in
// use, one younger than MinAge, or anything at all when every count is
// zero. Days, weeks and months are those of zone, whose rules come from
// the host's zone database: Select is the proposer's (the prune service on
// the leader), which sends the IDs it chose; what Raft applies checks them
// with CheckPrune, which reads no zone.
func (r Retention) Select(candidates []Candidate, zone *time.Location, at time.Time) []string {
	if r.KeepsAll() {
		return nil
	}
	if zone == nil {
		zone = time.UTC
	}
	var ok []Candidate
	for _, c := range candidates {
		if c.Succeeded {
			ok = append(ok, c)
		}
	}
	// Newest first; by ID when two cuts are at one time.
	slices.SortFunc(ok, func(a, b Candidate) int {
		if c := b.Cut.Compare(a.Cut); c != 0 {
			return c
		}
		return strings.Compare(b.ID, a.ID)
	})
	keep := make(map[string]bool, len(ok))
	for i, c := range ok {
		if i < r.KeepLast || i == 0 || c.InUse || at.Sub(c.Cut) < r.MinAge {
			keep[c.ID] = true
		}
	}
	periods := []struct {
		n   int
		key func(time.Time) string
	}{
		{r.KeepDaily, func(t time.Time) string { return t.Format("2006-01-02") }},
		{r.KeepWeekly, func(t time.Time) string { y, w := t.ISOWeek(); return fmt.Sprintf("%d-W%02d", y, w) }},
		{r.KeepMonthly, func(t time.Time) string { return t.Format("2006-01") }},
	}
	for _, period := range periods {
		seen := map[string]bool{}
		for _, c := range ok {
			if len(seen) >= period.n {
				break
			}
			k := period.key(c.Cut.In(zone))
			if !seen[k] {
				seen[k] = true
				keep[c.ID] = true
			}
		}
	}
	var prune []string
	for _, c := range ok {
		if !keep[c.ID] {
			prune = append(prune, c.ID)
		}
	}
	slices.Sort(prune)
	return prune
}

// CheckPrune checks, where a prune is applied, the IDs a proposer chose by
// Select: each a successful backup among the candidates, none the newest
// successful backup, one in use or one younger than MinAge, and none at all
// when the retention keeps everything. It reads no zone database, so every
// member decides alike; which day, week or month a backup falls in is the
// proposer's decision. The error wraps ErrInvalid.
func (r Retention) CheckPrune(candidates []Candidate, ids []string, at time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	if r.KeepsAll() {
		return invalid("the retention keeps every backup")
	}
	byID := make(map[string]Candidate, len(candidates))
	var newest *Candidate
	for i := range candidates {
		c := &candidates[i]
		byID[c.ID] = *c
		if c.Succeeded && (newest == nil || c.Cut.After(newest.Cut) || (c.Cut.Equal(newest.Cut) && c.ID > newest.ID)) {
			newest = c
		}
	}
	for _, id := range ids {
		c, ok := byID[id]
		switch {
		case !ok || !c.Succeeded:
			return invalid("only a successful backup is pruned")
		case newest != nil && id == newest.ID:
			return invalid("the newest successful backup is never pruned")
		case c.InUse:
			return invalid("a backup in use is not pruned")
		case at.Sub(c.Cut) < r.MinAge:
			return invalid("a backup younger than the minimum age is not pruned")
		}
	}
	return nil
}
