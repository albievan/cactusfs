package object

import (
	"fmt"

	"github.com/albievan/cactusfs/internal/domain"
)

// UploadSettings are the deployment's settings of uploads (ADR-0046),
// replicated with the rest of the metadata.
type UploadSettings struct {
	// DefaultMaxBytes is the size of the largest object a user without a
	// limit of their own may upload, in bytes: 1 to MaxMultipartSize. S3's
	// own maxima stay on top of it: a single PUT or a part is never larger
	// than MaxSize.
	DefaultMaxBytes int64
}

// DefaultUploadSettings returns the settings of a deployment that has set
// none: every object S3 allows, so that nothing changes until a default is
// set.
func DefaultUploadSettings() UploadSettings {
	return UploadSettings{DefaultMaxBytes: MaxMultipartSize}
}

// Validate reports whether the settings can be kept: DefaultMaxBytes is 1
// to MaxMultipartSize. The error wraps domain.ErrInvalidArgument.
func (s UploadSettings) Validate() error {
	return ValidateUploadLimit("the default maximum upload size", s.DefaultMaxBytes)
}

// ValidateUploadLimit reports whether limit can bound the size of an
// upload: 1 to MaxMultipartSize bytes. what names the limit in the error,
// which wraps domain.ErrInvalidArgument.
func ValidateUploadLimit(what string, limit int64) error {
	if limit < 1 || limit > MaxMultipartSize {
		return fmt.Errorf("%w: %s is 1 to %d bytes, not %d", domain.ErrInvalidArgument, what, int64(MaxMultipartSize), limit)
	}
	return nil
}

// EffectiveUploadLimit returns the size of the largest object a user may
// upload: their own limit when it is set (greater than 0), above or below
// the default, and the deployment's default otherwise.
func EffectiveUploadLimit(user, def int64) int64 {
	if user > 0 {
		return user
	}
	return def
}

// TooLargeError reports an upload larger than the limit that applies to it
// (ADR-0046). It unwraps to domain.ErrEntityTooLarge. Size is 0 when it is
// not known - a stream cut at the limit.
type TooLargeError struct {
	// Size is the size of the upload, in bytes, when it is known.
	Size int64
	// Limit is the largest size allowed, in bytes.
	Limit int64
}

// Error says what was refused, with the limit in bytes.
func (e *TooLargeError) Error() string {
	if e.Size > 0 {
		return fmt.Sprintf("%v: %d bytes is more than the upload limit of %d bytes", domain.ErrEntityTooLarge, e.Size, e.Limit)
	}
	return fmt.Sprintf("%v: more than the upload limit of %d bytes", domain.ErrEntityTooLarge, e.Limit)
}

// Unwrap returns domain.ErrEntityTooLarge.
func (e *TooLargeError) Unwrap() error { return domain.ErrEntityTooLarge }
