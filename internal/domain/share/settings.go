package share

import (
	"fmt"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/iam"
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
	// that can be sent: 2 GiB by default, at most 64 GiB. The maximum is a
	// user's too (iam.MaxShareObjectBytes, ADR-0053).
	DefaultMaxObjectBytes = 2 << 30
	MaxMaxObjectBytes     = iam.MaxShareObjectBytes
	// DefaultMaxSharesPerDay and MaxMaxSharesPerDay bound how many shares
	// a user may make in a day. The maximum is a user's too
	// (iam.MaxSharesPerDay, ADR-0053).
	DefaultMaxSharesPerDay = 20
	MaxMaxSharesPerDay     = iam.MaxSharesPerDay
	// DefaultRecordRetention, MinRecordRetention and MaxRecordRetention
	// bound how long the record of an ended share is kept: 120 days by
	// default (Albie, 2026-12-21, open question 109), 1 to 3650. The audit
	// trail keeps every step for ever.
	DefaultRecordRetention = 120 * 24 * time.Hour
	MinRecordRetention     = 24 * time.Hour
	MaxRecordRetention     = 3650 * 24 * time.Hour
	// Schema16RecordRetention is the retention of Schema16Settings: 90
	// days. It is FROZEN: the replicated state reads it while no settings
	// are stored, when a purge is applied, so every release must read the
	// same (PLAN AY.3).
	Schema16RecordRetention = 90 * 24 * time.Hour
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

// DefaultSettings returns the defaults of sharing by email: on, 60
// minutes, 2 GiB, 20 a day, 120 days. A deployment whose settings no
// administrator stored is given them once every member is at metadata
// level 17, by the leader's share sweeper (PLAN AY.3); until then it reads
// Schema16Settings.
func DefaultSettings() Settings {
	s := Schema16Settings()
	s.RecordRetention = DefaultRecordRetention
	return s
}

// Schema16Settings returns the settings the replicated state reads while
// none are stored: on, 60 minutes, 2 GiB, 20 a day, 90 days, as the
// release of entry schema 16 (0.15.0) read them. They are FROZEN: a purge
// is judged by them where it is applied, on every member and on every
// replay of the log, so a change of them would part the replicas (PLAN
// AY.3). New defaults are stored instead (DefaultSettings).
func Schema16Settings() Settings {
	return Settings{
		Enabled:         true,
		LinkTTL:         DefaultLinkTTL,
		MaxObjectBytes:  DefaultMaxObjectBytes,
		MaxSharesPerDay: DefaultMaxSharesPerDay,
		RecordRetention: Schema16RecordRetention,
	}
}

// ForUser returns the settings as they hold for a user whose own limits are
// bytes and perDay (iam.User.MaxShareBytes and MaxSharesPerDay, ADR-0053):
// each that is not 0 takes the place of the global one, whether above or
// below it; each that is 0 leaves the global one. Nothing else changes. It
// is the one resolver of a user's effective limits, used by the use cases
// and where a share is applied.
func (s Settings) ForUser(bytes int64, perDay int) Settings {
	if bytes != 0 {
		s.MaxObjectBytes = bytes
	}
	if perDay != 0 {
		s.MaxSharesPerDay = perDay
	}
	return s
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
