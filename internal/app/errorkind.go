package app

import (
	"errors"

	"github.com/albievan/cactusfs/internal/domain"
)

// errorKind says what kind of failure err is, without its text: for an
// audit record or a log line that must not carry what an adapter's error
// may hold (an address, a name, a reply from another system).
func errorKind(err error) string {
	switch {
	case errors.Is(err, domain.ErrUnavailable):
		return "unavailable"
	case errors.Is(err, domain.ErrInvalidArgument):
		return "invalid"
	case errors.Is(err, domain.ErrKeyUnavailable):
		return "key unavailable"
	default:
		return "failed"
	}
}
