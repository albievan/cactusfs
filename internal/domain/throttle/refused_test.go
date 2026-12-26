package throttle_test

import (
	"errors"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/throttle"
)

// TestRefusedError (PLAN BR.4): a refusal of the throttle is
// domain.ErrThrottled, and also domain.ErrShuttingDown when the node stops;
// it says the kind of limit and never a key, and its Retry-After is whole
// seconds, at least one.
func TestRefusedError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		err       *throttle.RefusedError
		stopping  bool
		retry     int64
		wantWords string
	}{
		{
			"a user's limit", &throttle.RefusedError{Scope: throttle.ScopeUser, Reason: throttle.ReasonQueueOff, RetryAfter: 1500 * time.Millisecond}, false, 2,
			"throttled by a limit of scope user (queue_off)",
		},
		{
			"the node's queue", &throttle.RefusedError{Scope: throttle.ScopeNode, Reason: throttle.ReasonFull, RetryAfter: time.Millisecond}, false, 1,
			"throttled by a limit of scope node (full)",
		},
		{"the node stops", &throttle.RefusedError{Scope: throttle.ScopeNode, RetryAfter: time.Second, Stopping: true}, true, 1, "throttled: the node stops"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var err error = tc.err
			if !errors.Is(err, domain.ErrThrottled) || errors.Is(err, domain.ErrShuttingDown) != tc.stopping {
				t.Errorf("%v: throttled %v, shutting down %v", err, errors.Is(err, domain.ErrThrottled), errors.Is(err, domain.ErrShuttingDown))
			}
			if got := tc.err.RetryAfterSeconds(); got != tc.retry {
				t.Errorf("Retry-After %d, want %d", got, tc.retry)
			}
			if err.Error() != tc.wantWords {
				t.Errorf("Error() = %q, want %q", err.Error(), tc.wantWords)
			}
		})
	}
}
