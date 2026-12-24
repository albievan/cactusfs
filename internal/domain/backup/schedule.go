package backup

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// The bounds of schedules.
const (
	// MaxScheduleBytes bounds the text of a schedule.
	MaxScheduleBytes = 256
	// MaxZoneBytes bounds the name of a time zone.
	MaxZoneBytes = 64
	// DefaultZone is the zone of a schedule that names none.
	DefaultZone = "UTC"
	// searchYears bounds how far Next looks: every valid schedule matches
	// within it (29 February comes at least every 8 years).
	searchYears = 9
)

// Schedule is when a plan starts a backup: a cron expression of five fields
// (minute, hour, day of the month, month, day of the week) read in an IANA
// time zone.
//
// A field is "*", a number, a range "a-b", a step "*/n", "a-b/n" or "a/n"
// (from a to the field's end), or a comma-separated list of those. Months
// may be written JAN to DEC and days SUN to SAT, in any case; a day of the
// week is 0 to 7, 0 and 7 both Sunday. As in classic cron, when both the day
// of the month and the day of the week are restricted, a day matching either
// matches; when one is "*", the other alone decides.
//
// Times are those of the zone's wall clock. A time the clock skips when it
// is put forward runs at the moment the clock jumps; a time the clock shows
// twice when it is put back runs once, the first time. So Next is strictly
// increasing and no slot is lost or run twice (ADR-0058 item 10).
type Schedule struct {
	minute, hour, dom, month, dow uint64
	domAny, dowAny                bool
	loc                           *time.Location
	expr, zone                    string
}

// ParseCron reads a cron expression's five fields alone, read in UTC. It
// touches no time zone database, so every member of the cluster reads it
// alike: it is what the rules applied in Raft use (Plan.Validate). The
// error wraps ErrInvalid.
func ParseCron(expr string) (Schedule, error) {
	if len(expr) > MaxScheduleBytes {
		return Schedule{}, invalid("a schedule is at most 256 characters")
	}
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return Schedule{}, invalid("a schedule has five fields: minute hour day-of-month month day-of-week")
	}
	s := Schedule{loc: time.UTC, expr: strings.Join(fields, " "), zone: DefaultZone}
	specs := []struct {
		set      *uint64
		any      *bool
		min, max int
		names    []string
		what     string
	}{
		{&s.minute, nil, 0, 59, nil, "minute"},
		{&s.hour, nil, 0, 23, nil, "hour"},
		{&s.dom, &s.domAny, 1, 31, nil, "day of the month"},
		{&s.month, nil, 1, 12, monthNames(), "month"},
		{&s.dow, &s.dowAny, 0, 7, dayNames(), "day of the week"},
	}
	for i, spec := range specs {
		set, star, err := parseField(fields[i], spec.min, spec.max, spec.names)
		if err != nil {
			return Schedule{}, invalid(fmt.Sprintf("the %s: %s", spec.what, err))
		}
		*spec.set = set
		if spec.any != nil {
			*spec.any = star
		}
	}
	if s.dow&(1<<7) != 0 {
		s.dow = s.dow&^(1<<7) | 1
	}
	// A schedule that never matches (30 February) is refused. UTC has no
	// rules of its own, so the answer is every host's.
	if s.Next(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)).IsZero() {
		return Schedule{}, invalid("the schedule never matches a day")
	}
	return s, nil
}

// ValidZoneName reports whether s has the form of an IANA zone name: 1 to
// 64 bytes of letters, digits and "/_+-", segments that are neither empty
// nor "." or "..", and not "Local". It reads no zone database: whether the
// zone exists is asked where a plan is proposed (Plan.CheckZone).
func ValidZoneName(s string) bool {
	if s == "" || len(s) > MaxZoneBytes || s == "Local" {
		return false
	}
	for segment := range strings.SplitSeq(s, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
		for i := range len(segment) {
			c := segment[i]
			if !lowerAlnum(c) && !upper(c) && c != '_' && c != '+' && c != '-' {
				return false
			}
		}
	}
	return true
}

// ZoneLookup finds an IANA time zone by name, as time.LoadLocation does.
// The domain reads no zone database itself: the caller passes the lookup,
// whose rules are those of the host's zone database unless the binary
// embeds time/tzdata (cmd will, PLAN BQ.21).
type ZoneLookup func(name string) (*time.Location, error)

// ParseSchedule reads a cron expression in a zone; an empty zone is UTC.
// It finds the zone with lookup; UTC needs none, and a nil lookup finds no
// other zone. So it is called where a plan is proposed and where its next
// runs are shown or a slot is proposed - never in what Raft applies, which
// keeps the zone as an opaque name and the slots as the times the leader
// proposed. The error wraps ErrInvalid.
func ParseSchedule(expr, zone string, lookup ZoneLookup) (Schedule, error) {
	if zone == "" {
		zone = DefaultZone
	}
	if !ValidZoneName(zone) {
		return Schedule{}, invalid("the zone is an IANA time zone such as Europe/London")
	}
	loc, err := findZone(zone, lookup)
	if err != nil {
		return Schedule{}, err
	}
	s, err := ParseCron(expr)
	if err != nil {
		return Schedule{}, err
	}
	s.loc, s.zone = loc, zone
	return s, nil
}

// String returns the expression in its normal spacing.
func (s Schedule) String() string { return s.expr }

// findZone finds the zone named with lookup; UTC needs no lookup.
func findZone(zone string, lookup ZoneLookup) (*time.Location, error) {
	if zone == "UTC" {
		return time.UTC, nil
	}
	if lookup == nil {
		return nil, invalid("the zone is an IANA time zone such as Europe/London")
	}
	loc, err := lookup(zone)
	if err != nil || loc == nil {
		return nil, invalid("the zone is an IANA time zone such as Europe/London")
	}
	return loc, nil
}

// Zone returns the name of the schedule's zone.
func (s Schedule) Zone() string { return s.zone }

// Location returns the schedule's zone.
func (s Schedule) Location() *time.Location {
	if s.loc == nil {
		return time.UTC
	}
	return s.loc
}

// Next returns the first slot of the schedule strictly after the instant
// given, or the zero time when there is none within nine years (only a zero
// Schedule, or one near the year 9999).
func (s Schedule) Next(after time.Time) time.Time {
	if s.minute == 0 {
		return time.Time{}
	}
	loc := s.Location()
	start := wall(after, loc)
	c := start.Truncate(time.Minute).Add(time.Minute)
	limit := start.Year() + searchYears
	for c.Year() <= limit {
		switch {
		case s.month&(1<<uint(c.Month())) == 0:
			c = time.Date(c.Year(), c.Month()+1, 1, 0, 0, 0, 0, time.UTC)
		case !s.dayMatches(c):
			c = time.Date(c.Year(), c.Month(), c.Day()+1, 0, 0, 0, 0, time.UTC)
		case s.hour&(1<<uint(c.Hour())) == 0:
			c = time.Date(c.Year(), c.Month(), c.Day(), c.Hour()+1, 0, 0, 0, time.UTC)
		case s.minute&(1<<uint(c.Minute())) == 0:
			c = c.Add(time.Minute)
		default:
			if at := resolve(c, loc); at.After(after) {
				return at
			}
			c = c.Add(time.Minute)
		}
	}
	return time.Time{}
}

// Upcoming returns the next n slots after the instant given.
func (s Schedule) Upcoming(after time.Time, n int) []time.Time {
	var out []time.Time
	for range max(n, 0) {
		next := s.Next(after)
		if next.IsZero() {
			break
		}
		out = append(out, next)
		after = next
	}
	return out
}

// Matches reports whether the wall time of an instant, to the minute, is a
// slot of the schedule.
func (s Schedule) Matches(at time.Time) bool {
	c := wall(at, s.Location())
	return s.minute&(1<<uint(c.Minute())) != 0 && s.hour&(1<<uint(c.Hour())) != 0 &&
		s.month&(1<<uint(c.Month())) != 0 && s.dayMatches(c)
}

func (s Schedule) dayMatches(c time.Time) bool {
	dom := s.dom&(1<<uint(c.Day())) != 0
	dow := s.dow&(1<<uint(c.Weekday())) != 0
	switch {
	case s.domAny && s.dowAny:
		return true
	case s.domAny:
		return dow
	case s.dowAny:
		return dom
	}
	return dom || dow
}

// wall returns the wall-clock time of an instant in a zone, as a time in UTC.
func wall(t time.Time, loc *time.Location) time.Time {
	l := t.In(loc)
	return time.Date(l.Year(), l.Month(), l.Day(), l.Hour(), l.Minute(), l.Second(), l.Nanosecond(), time.UTC)
}

// resolve returns the instant at which a zone's clock first shows the wall
// time c - or, when the clock skips c, the instant it jumps past it.
func resolve(c time.Time, loc *time.Location) time.Time {
	var candidates []time.Time
	seen := map[int]bool{}
	for _, probe := range []time.Duration{-26 * time.Hour, 0, 26 * time.Hour} {
		_, offset := c.Add(probe).In(loc).Zone()
		if seen[offset] {
			continue
		}
		seen[offset] = true
		candidates = append(candidates, c.Add(-time.Duration(offset)*time.Second))
	}
	var first time.Time
	for _, at := range candidates {
		if wall(at, loc).Equal(c) && (first.IsZero() || at.Before(first)) {
			first = at
		}
	}
	if !first.IsZero() {
		return first
	}
	// The clock skips c: find the first instant whose wall time is past it,
	// between the candidates, to the second.
	lo, hi := candidates[0], candidates[0]
	for _, at := range candidates[1:] {
		if at.Before(lo) {
			lo = at
		}
		if at.After(hi) {
			hi = at
		}
	}
	for hi.Sub(lo) > time.Second {
		mid := lo.Add(hi.Sub(lo) / 2).Truncate(time.Second)
		if !mid.After(lo) {
			break
		}
		if wall(mid, loc).Before(c) {
			lo = mid
		} else {
			hi = mid
		}
	}
	return hi
}

// parseField reads one field into a set of bits and says whether it was "*".
func parseField(field string, lo, hi int, names []string) (uint64, bool, error) {
	if field == "*" {
		return span(lo, hi, 1), true, nil
	}
	var set uint64
	for part := range strings.SplitSeq(field, ",") {
		bitsOf, err := parsePart(part, lo, hi, names)
		if err != nil {
			return 0, false, err
		}
		set |= bitsOf
	}
	return set, false, nil
}

func parsePart(part string, lo, hi int, names []string) (uint64, error) {
	rangeText, stepText, stepped := strings.Cut(part, "/")
	step := 1
	if stepped {
		n, err := strconv.Atoi(stepText)
		if err != nil || n < 1 || n > hi-lo+1 || strconv.Itoa(n) != stepText {
			return 0, fmt.Errorf("a step is a number from 1 to %d", hi-lo+1)
		}
		step = n
	}
	var from, to int
	switch {
	case rangeText == "*":
		from, to = lo, hi
	case strings.Contains(rangeText, "-"):
		a, b, _ := strings.Cut(rangeText, "-")
		var err error
		if from, err = value(a, lo, hi, names); err != nil {
			return 0, err
		}
		if to, err = value(b, lo, hi, names); err != nil {
			return 0, err
		}
		if from > to {
			return 0, fmt.Errorf("a range runs from low to high")
		}
	default:
		var err error
		if from, err = value(rangeText, lo, hi, names); err != nil {
			return 0, err
		}
		to = from
		if stepped {
			to = hi
		}
	}
	return span(from, to, step), nil
}

// value reads a number or a name within its bounds.
func value(text string, lo, hi int, names []string) (int, error) {
	for i, name := range names {
		if strings.EqualFold(text, name) {
			return i + lo, nil
		}
	}
	n, err := strconv.Atoi(text)
	if err != nil || n < lo || n > hi || strconv.Itoa(n) != text {
		return 0, fmt.Errorf("a value is a number from %d to %d", lo, hi)
	}
	return n, nil
}

func span(from, to, step int) uint64 {
	var set uint64
	for v := from; v <= to; v += step {
		set |= 1 << uint(v)
	}
	return set
}

func monthNames() []string {
	return []string{"JAN", "FEB", "MAR", "APR", "MAY", "JUN", "JUL", "AUG", "SEP", "OCT", "NOV", "DEC"}
}

func dayNames() []string {
	return []string{"SUN", "MON", "TUE", "WED", "THU", "FRI", "SAT"}
}

// MinGap returns the shortest time between two slots of the schedule on
// the zone's wall clock: between the minutes of a day it matches, and from
// its last minute of a day to its first of the next, as if every day
// matched (the stricter reading). Days that do not match only lengthen a
// gap. On the day a zone's clock is put forward, slots on either side of
// the jump may come closer by the shift (ADR-0058 item 10).
func (s Schedule) MinGap() time.Duration {
	first, prev := -1, -1
	gap := 24 * 60
	for h := range 24 {
		if s.hour&(1<<uint(h)) == 0 {
			continue
		}
		for m := range 60 {
			if s.minute&(1<<uint(m)) == 0 {
				continue
			}
			at := h*60 + m
			if first < 0 {
				first = at
			} else {
				gap = min(gap, at-prev)
			}
			prev = at
		}
	}
	if first < 0 {
		return 0
	}
	gap = min(gap, 24*60-prev+first)
	return time.Duration(gap) * time.Minute
}
