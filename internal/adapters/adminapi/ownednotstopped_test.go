package adminapi

import (
	"errors"
	"fmt"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
)

// TestOnlyOwnedNotStopped: a revocation is answered as made only when the
// one thing that failed is stopping what the user owns; keys that could not
// be listed beside it are a failure (ADR-0044).
func TestOnlyOwnedNotStopped(t *testing.T) {
	t.Parallel()
	stop := fmt.Errorf("iam.RevokeUser: not stopped: %w: %w", domain.ErrOwnedNotStopped, domain.ErrUnavailable)
	keys := fmt.Errorf("iam.RevokeUser: the keys could not be listed: %w", domain.ErrUnavailable)
	for name, tt := range map[string]struct {
		err  error
		want bool
	}{
		"nothing":                  {nil, false},
		"the stop alone":           {stop, true},
		"the stop joined to none":  {errors.Join(nil, stop), true},
		"the stop wrapped again":   {fmt.Errorf("outer: %w", stop), true},
		"the stop beside the keys": {errors.Join(keys, stop), false},
		"the keys alone":           {keys, false},
		"the sentinel alone":       {domain.ErrOwnedNotStopped, true},
		"an unavailability alone":  {domain.ErrUnavailable, false},
		"two causes, no stop":      {fmt.Errorf("%w: %w", domain.ErrUnavailable, domain.ErrConflict), false},
		"the stop joined twice":    {errors.Join(stop, stop), true},
	} {
		if got := onlyOwnedNotStopped(tt.err); got != tt.want {
			t.Errorf("%s: onlyOwnedNotStopped(%v) = %v, want %v", name, tt.err, got, tt.want)
		}
	}
}
