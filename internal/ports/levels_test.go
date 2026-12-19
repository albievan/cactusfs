package ports_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/ports"
)

// TestBelowLevelError: a refusal for the metadata level is
// domain.ErrUnavailable, is found through the wrapping of the calls it
// passed, and says the levels in the words the rolling-upgrade tests read.
func TestBelowLevelError(t *testing.T) {
	cases := []struct {
		name       string
		err        *ports.BelowLevelError
		wantDetail string
	}{
		{
			name:       "sub-buckets around the item",
			err:        &ports.BelowLevelError{At: 13, Needs: ports.Level14, What: "sub-buckets around a transformation's item"},
			wantDetail: "the cluster is at metadata level 13, sub-buckets around a transformation's item from 14",
		},
		{
			name:       "upload limits",
			err:        &ports.BelowLevelError{At: 12, Needs: ports.Level13, What: "upload limits are kept"},
			wantDetail: "the cluster is at metadata level 12, upload limits are kept from 13",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.err.Detail(); got != c.wantDetail {
				t.Errorf("Detail() = %q, want %q", got, c.wantDetail)
			}
			if got, want := c.err.Error(), "temporarily unavailable: "+c.wantDetail; got != want {
				t.Errorf("Error() = %q, want %q", got, want)
			}
			wrapped := fmt.Errorf("transform.Put: raftmeta.SetBucketConfig: %w", c.err)
			if !errors.Is(wrapped, domain.ErrUnavailable) {
				t.Errorf("%v is not domain.ErrUnavailable", wrapped)
			}
			var below *ports.BelowLevelError
			if !errors.As(wrapped, &below) || below != c.err {
				t.Errorf("errors.As(%v) = %v", wrapped, below)
			}
		})
	}
}
