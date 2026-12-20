package share

import (
	"fmt"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
)

// Bounds of the settings (ADR-0051 item 10). The link's life is the one
// Albie asked for: 60 minutes by default, at most 24 hours.
const (
	// DefaultLinkTTL, MinLinkTTL and MaxLinkTTL bound how long a link
	// works after the emails are sent.
	DefaultLinkTTL = 60 * time.Minute
	MinLinkTTL     = 5 * time.Minute
	MaxLinkTTL     = 24 * time.Hour
	// DefaultMaxObjectBytes and MaxMaxObjectBytes bound the largest object
	// that can be sent: 2 GiB by default, at most 64 GiB.
	DefaultMaxObjectBytes = 2 << 30
	MaxMaxObjectBytes     = 64 << 30
	// DefaultMaxSharesPerDay and MaxMaxSharesPerDay bound how many shares
	// a user may make in a day.
	DefaultMaxSharesPerDay = 20
	MaxMaxSharesPerDay     = 1000
	// DefaultRecordRetention, MinRecordRetention and MaxRecordRetention
	// bound how long the record of an ended share is kept: 90 days by
	// default, 1 to 3650. The audit trail keeps every step for ever.
	DefaultRecordRetention = 90 * 24 * time.Hour
	MinRecordRetention     = 24 * time.Hour
	MaxRecordRetention     = 3650 * 24 * time.Hour
)

// Settings are the deployment's settings of sharing by email, under
// Settings › Sharing.
type Settings struct {
	// Enabled turns the Email button and every endpoint of sending on.
	Enabled bool
	// LinkTTL is how long a link works after the emails are sent.
	LinkTTL time.Duration
	// MaxObjectBytes is the largest object version that can be sent.
	MaxObjectBytes int64
	// MaxSharesPerDay is how many shares a user may make in 24 hours.
	MaxSharesPerDay int
	// RecordRetention is how long the record of an ended share is kept.
	RecordRetention time.Duration
}

// DefaultSettings returns the settings a deployment has until an
// administrator changes them: on, 60 minutes, 2 GiB, 20 a day, 90 days.
func DefaultSettings() Settings {
	return Settings{
		Enabled:         true,
		LinkTTL:         DefaultLinkTTL,
		MaxObjectBytes:  DefaultMaxObjectBytes,
		MaxSharesPerDay: DefaultMaxSharesPerDay,
		RecordRetention: DefaultRecordRetention,
	}
}

// Validate reports whether the settings are within their bounds. The
// link's life and the retention are whole minutes and whole days, as the
// console sets them.
func (s Settings) Validate() error {
	switch {
	case s.LinkTTL < MinLinkTTL || s.LinkTTL > MaxLinkTTL || s.LinkTTL%time.Minute != 0:
		return fmt.Errorf("%w: a link works %d to %d whole minutes", domain.ErrInvalidArgument,
			int(MinLinkTTL/time.Minute), int(MaxLinkTTL/time.Minute))
	case s.MaxObjectBytes < 1 || s.MaxObjectBytes > MaxMaxObjectBytes:
		return fmt.Errorf("%w: the largest object sent is 1 byte to %d GiB", domain.ErrInvalidArgument, MaxMaxObjectBytes>>30)
	case s.MaxSharesPerDay < 1 || s.MaxSharesPerDay > MaxMaxSharesPerDay:
		return fmt.Errorf("%w: a user may send 1 to %d files a day", domain.ErrInvalidArgument, MaxMaxSharesPerDay)
	case s.RecordRetention < MinRecordRetention || s.RecordRetention > MaxRecordRetention || s.RecordRetention%(24*time.Hour) != 0:
		return fmt.Errorf("%w: the record of a share is kept 1 to %d whole days", domain.ErrInvalidArgument,
			int(MaxRecordRetention/(24*time.Hour)))
	}
	return nil
}
