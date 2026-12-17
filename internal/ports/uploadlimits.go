package ports

import (
	"context"
	"time"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/object"
)

// Level13 is the first metadata level at which the deployment has a default
// upload limit and a user may have one of their own (ADR-0046). Below it
// setting the default, or giving a user a limit, is refused with
// domain.ErrUnavailable and nothing is changed; the limit an upload is held
// to is read all the same, and is the built-in default.
const Level13 = 13

// UploadLimit is what bounds the size of one object a user uploads, as one
// consistent read of the state has it (ADR-0046).
type UploadLimit struct {
	// UserBytes is the user's own limit in bytes; 0 when the user has
	// none, or when no user was asked.
	UserBytes int64
	// UserCreatedAt is when the user was created: it tells the user apart
	// from one of the same name that was deleted before. Zero when no user
	// was asked.
	UserCreatedAt time.Time
	// Settings are the deployment's settings of uploads, or
	// object.DefaultUploadSettings while none were set.
	Settings object.UploadSettings
}

// Bytes returns the effective limit: the user's own when it is set, the
// deployment's default otherwise.
func (l UploadLimit) Bytes() int64 {
	return object.EffectiveUploadLimit(l.UserBytes, l.Settings.DefaultMaxBytes)
}

// UploadSettingsStore is the replicated store of the deployment's settings
// of uploads, and the reader of the limit an upload is held to (ADR-0046).
// A change is committed through Raft before the call returns and carries its
// audit record in the same entry; a record without an actor is not
// appended. Reads are strongly consistent.
type UploadSettingsStore interface {
	// GetUploadSettings returns the settings, or
	// object.DefaultUploadSettings while none were set. Below Level13 it
	// wraps domain.ErrUnavailable.
	GetUploadSettings(ctx context.Context) (object.UploadSettings, error)
	// PutUploadSettings replaces the settings. The error wraps
	// domain.ErrInvalidArgument for settings that cannot be kept
	// (object.UploadSettings.Validate) and, below Level13,
	// domain.ErrUnavailable - nothing is changed then.
	PutUploadSettings(ctx context.Context, settings object.UploadSettings, record audit.Record) error
	// UploadLimitOf returns the limit of the user named and the settings,
	// in one consistent read. An empty user reads the settings alone: what
	// root, a service and a node are held to. It never fails for the
	// level: below Level13 no limit can have been set, and the built-in
	// default holds. The error wraps domain.ErrEntityNotFound for a user
	// who is not there.
	UploadLimitOf(ctx context.Context, user string) (UploadLimit, error)
}
