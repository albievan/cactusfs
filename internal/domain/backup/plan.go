package backup

import (
	"fmt"
	"slices"
	"time"
)

// VerifyMode is how a backup is checked after it is sealed.
type VerifyMode string

// The modes of verification.
const (
	// VerifyNone checks nothing after the seal.
	VerifyNone VerifyMode = ""
	// VerifyQuick checks the manifest chain, and that every chunk and page
	// the backup names is present with its size.
	VerifyQuick VerifyMode = "quick"
	// VerifyFull downloads, hashes and decrypts everything the backup
	// names, and computes every chunk ID again.
	VerifyFull VerifyMode = "full"
)

// Valid reports whether m is a mode of verification.
func (m VerifyMode) Valid() bool {
	return m == VerifyNone || m == VerifyQuick || m == VerifyFull
}

// The bounds and defaults of plans.
const (
	// MaxPlans is how many plans a deployment may define.
	MaxPlans = 16
	// MaxPlanBuckets is how many buckets a plan may name; none is all.
	MaxPlanBuckets = 1000
	// DefaultConcurrency and MaxConcurrency are the uploads a run keeps in
	// flight.
	DefaultConcurrency = 4
	MaxConcurrency     = 16
	// MaxRateMiB bounds the rate a plan may set, in MiB/s; 0 is no limit.
	MaxRateMiB = 10240
	// MinScheduleGap is the shortest time a schedule may leave between two
	// backups.
	MinScheduleGap = 5 * time.Minute
)

// Plan is what a deployment backs up, where to, when and for how long.
//
// A plan has two destinations (Albie, 2026-12-24, ADR-0058 item 2): the data
// destination takes the objects, their versions and the configuration of
// their buckets; the configuration destination - a separate repository
// with keys of its own - takes the deployment's configuration at the same
// cut. A plan without a data destination backs up configuration only.
type Plan struct {
	// Name names it in the API.
	Name string
	// DataDestination names the destination of purpose data, or is empty
	// for a plan of configuration only.
	DataDestination string
	// ConfigDestination names the destination of purpose config, or is
	// empty for a plan of data only.
	ConfigDestination string
	// Buckets are the buckets backed up; none is every bucket, now and to
	// come. Only a plan with a data destination names any.
	Buckets []string
	// Schedule is a cron expression and Zone its IANA zone; an empty
	// Schedule starts backups only when asked.
	Schedule string
	Zone     string
	// Enabled says that the schedule starts backups.
	Enabled bool
	// Retention says which backups are kept.
	Retention Retention
	// RateMiB limits the bytes read for the backup, in MiB/s; 0 is no
	// limit. Concurrency is the uploads in flight, 1 to 16.
	RateMiB     int
	Concurrency int
	// Verify is how each backup is checked after its seal.
	Verify VerifyMode
	// LastSlot is the newest scheduled slot a run was started for: set
	// by the entry that starts it, kept when the plan is put, so that a
	// slot whose run was forgotten is not started again.
	LastSlot time.Time
	// CreatedAt and UpdatedAt are the leader's times of the entries.
	CreatedAt, UpdatedAt time.Time
}

// CheckSlot refuses (ErrSlotTaken) a scheduled run of the plan for a slot
// no newer than the last one started.
func (p Plan) CheckSlot(r Run) error {
	if r.Trigger == TriggerSchedule && r.Plan == p.Name && !p.LastSlot.IsZero() && !r.Slot.After(p.LastSlot) {
		return ErrSlotTaken
	}
	return nil
}

// PlanResource is the admin resource of a plan, as policies name it.
func PlanResource(name string) string {
	return "backup-plan/" + name
}

// Normalized returns the plan with its defaults: the zone UTC and four
// uploads in flight; its buckets in order (a copy), as a manifest names
// them.
func (p Plan) Normalized() Plan {
	if p.Zone == "" {
		p.Zone = DefaultZone
	}
	if p.Concurrency == 0 {
		p.Concurrency = DefaultConcurrency
	}
	if len(p.Buckets) == 0 {
		p.Buckets = nil
	} else {
		p.Buckets = slices.Sorted(slices.Values(p.Buckets))
	}
	return p
}

// BacksUpData reports whether the plan backs up objects.
func (p Plan) BacksUpData() bool { return p.DataDestination != "" }

// BacksUpConfig reports whether the plan backs up configuration.
func (p Plan) BacksUpConfig() bool { return p.ConfigDestination != "" }

// Includes reports whether a plan backs up the objects of a bucket.
func (p Plan) Includes(bucket string) bool {
	return p.BacksUpData() && (len(p.Buckets) == 0 || slices.Contains(p.Buckets, bucket))
}

// ParsedSchedule returns the plan's schedule in its zone, or false when it
// starts backups only when asked. It finds the zone with lookup
// (ParseSchedule): it is for the proposer and for showing the next runs,
// never for what Raft applies.
func (p Plan) ParsedSchedule(lookup ZoneLookup) (Schedule, bool, error) {
	if p.Schedule == "" {
		return Schedule{}, false, nil
	}
	s, err := ParseSchedule(p.Schedule, p.Zone, lookup)
	if err != nil {
		return Schedule{}, false, err
	}
	return s, true, nil
}

// CheckZone checks that lookup, the caller's zone database (normally
// time.LoadLocation), finds the plan's zone. It is asked where a plan is proposed, before its entry; the
// rules applied in Raft (Validate, AdmitPlan) check the zone's name only,
// so that members whose zone databases differ never decide apart.
func (p Plan) CheckZone(lookup ZoneLookup) error {
	_, err := ParseSchedule("0 0 * * *", p.Zone, lookup)
	return err
}

// Validate checks a plan against its own rules (not against the
// destinations it names: AdmitPlan does). It reads no clock and no zone
// database, so it may be applied in Raft. The error wraps ErrInvalid.
func (p Plan) Validate() error {
	switch {
	case !ValidName(p.Name):
		return invalid("a plan's name is 1 to 63 lowercase letters, digits and hyphens")
	case !p.BacksUpData() && !p.BacksUpConfig():
		return invalid("a plan names a data destination, a configuration destination or both")
	case p.BacksUpData() && !ValidName(p.DataDestination):
		return invalid("the data destination is not a destination's name")
	case p.BacksUpConfig() && !ValidName(p.ConfigDestination):
		return invalid("the configuration destination is not a destination's name")
	case p.DataDestination == p.ConfigDestination:
		return invalid("configuration goes to a destination of its own, not the data's")
	case !p.BacksUpData() && len(p.Buckets) > 0:
		return invalid("a plan of configuration only names no bucket")
	case len(p.Buckets) > MaxPlanBuckets:
		return invalid(fmt.Sprintf("a plan names at most %d buckets", MaxPlanBuckets))
	case p.RateMiB < 0 || p.RateMiB > MaxRateMiB:
		return invalid(fmt.Sprintf("a rate is 0 (no limit) to %d MiB/s", MaxRateMiB))
	case p.Concurrency < 1 || p.Concurrency > MaxConcurrency:
		return invalid(fmt.Sprintf("concurrency is 1 to %d", MaxConcurrency))
	case !p.Verify.Valid():
		return invalid("verify is quick, full or empty")
	case p.Enabled && p.Schedule == "":
		return invalid("a plan without a schedule is started only when asked: it is not enabled")
	}
	seen := make(map[string]bool, len(p.Buckets))
	for _, b := range p.Buckets {
		if !ValidBucketName(b) {
			return invalid("a bucket of the plan is not a valid bucket name")
		}
		if seen[b] {
			return invalid("a bucket is named twice")
		}
		seen[b] = true
	}
	if p.Zone != "" && !ValidZoneName(p.Zone) {
		return invalid("the zone is an IANA time zone such as Europe/London")
	}
	if p.Schedule != "" {
		s, err := ParseCron(p.Schedule)
		if err != nil {
			return err
		}
		if s.MinGap() < MinScheduleGap {
			return invalid("a schedule leaves at least 5 minutes between two backups")
		}
	}
	return p.Retention.Validate()
}

// AdmitPlan checks that a plan may be stored: valid, within the bound, and
// naming destinations that exist, of the right purposes, that write into
// different repositories. A plan of a name already stored replaces it.
func AdmitPlan(stored []Plan, destinations []Destination, p Plan) error {
	if err := p.Validate(); err != nil {
		return err
	}
	find := func(name string) (Destination, bool) {
		for _, d := range destinations {
			if d.Name == name {
				return d, true
			}
		}
		return Destination{}, false
	}
	var data, config Destination
	if p.BacksUpData() {
		d, ok := find(p.DataDestination)
		switch {
		case !ok:
			return fmt.Errorf("%w: the data destination", ErrNotFound)
		case d.Purpose != PurposeData:
			return invalid("the data destination does not hold data")
		}
		data = d
	}
	if p.BacksUpConfig() {
		d, ok := find(p.ConfigDestination)
		switch {
		case !ok:
			return fmt.Errorf("%w: the configuration destination", ErrNotFound)
		case d.Purpose != PurposeConfig:
			return invalid("the configuration destination does not hold configuration")
		}
		config = d
	}
	if p.BacksUpData() && p.BacksUpConfig() && SameRepository(data, config) {
		return invalid("configuration goes to another place than the data")
	}
	count := 0
	for _, other := range stored {
		if other.Name != p.Name {
			count++
		}
	}
	if count >= MaxPlans {
		return ErrTooMany
	}
	return nil
}
