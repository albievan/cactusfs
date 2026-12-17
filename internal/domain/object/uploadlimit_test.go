package object_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/quick"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/object"
)

// TestUploadSettings (ADR-0046): the built-in default is every object S3
// allows, and a default is 1 byte to 5 TiB.
func TestUploadSettings(t *testing.T) {
	t.Parallel()
	if got := object.DefaultUploadSettings(); got.DefaultMaxBytes != object.MaxMultipartSize || got.Validate() != nil {
		t.Fatalf("DefaultUploadSettings() = %+v (%v), want 5 TiB and valid", got, got.Validate())
	}
	tests := []struct {
		name  string
		bytes int64
		valid bool
	}{
		{"one byte", 1, true},
		{"5 GiB", object.MaxSize, true},
		{"5 TiB", object.MaxMultipartSize, true},
		{"zero", 0, false},
		{"negative", -1, false},
		{"one byte over 5 TiB", object.MaxMultipartSize + 1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := object.UploadSettings{DefaultMaxBytes: tt.bytes}.Validate()
			if tt.valid != (err == nil) {
				t.Fatalf("Validate(%d) = %v, want valid %v", tt.bytes, err, tt.valid)
			}
			if err != nil && !errors.Is(err, domain.ErrInvalidArgument) {
				t.Fatalf("Validate(%d) = %v, want ErrInvalidArgument", tt.bytes, err)
			}
		})
	}
}

// TestEffectiveUploadLimit: a user's own limit wins, above or below the
// default; without one the default holds.
func TestEffectiveUploadLimit(t *testing.T) {
	t.Parallel()
	const def = 8 << 20
	tests := []struct {
		name string
		user int64
		want int64
	}{
		{"no limit of their own", 0, def},
		{"below the default", 1 << 20, 1 << 20},
		{"above the default", 32 << 20, 32 << 20},
		{"one byte", 1, 1},
		{"5 TiB", object.MaxMultipartSize, object.MaxMultipartSize},
	}
	for _, tt := range tests {
		if got := object.EffectiveUploadLimit(tt.user, def); got != tt.want {
			t.Errorf("%s: EffectiveUploadLimit(%d, %d) = %d, want %d", tt.name, tt.user, def, got, tt.want)
		}
	}
}

// TestEffectiveUploadLimitProperty: for any valid user limit (or none) and
// any valid default, the effective limit is within 1..5 TiB and is the
// user's own when set.
func TestEffectiveUploadLimitProperty(t *testing.T) {
	t.Parallel()
	inRange := func(n uint64) int64 { return int64(n%object.MaxMultipartSize) + 1 }
	property := func(user uint64, set bool, def uint64) bool {
		var u int64
		if set {
			u = inRange(user)
		}
		d := inRange(def)
		got := object.EffectiveUploadLimit(u, d)
		if got < 1 || got > object.MaxMultipartSize {
			return false
		}
		if set {
			return got == u
		}
		return got == d
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 5000}); err != nil {
		t.Fatal(err)
	}
}

// TestTooLargeError: the error is an ErrEntityTooLarge, found with
// errors.As through wrapping, and names the limit in bytes.
func TestTooLargeError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  *object.TooLargeError
		want []string
	}{
		{"size known", &object.TooLargeError{Size: 9 << 20, Limit: 8 << 20}, []string{"9437184 bytes", "8388608 bytes"}},
		{"size unknown", &object.TooLargeError{Limit: 8 << 20}, []string{"more than the upload limit of 8388608 bytes"}},
	}
	for _, tt := range tests {
		wrapped := fmt.Errorf("object.Put: %w", tt.err)
		if !errors.Is(wrapped, domain.ErrEntityTooLarge) {
			t.Errorf("%s: %v is not ErrEntityTooLarge", tt.name, wrapped)
		}
		var got *object.TooLargeError
		if !errors.As(wrapped, &got) || *got != *tt.err {
			t.Errorf("%s: errors.As found %+v, want %+v", tt.name, got, tt.err)
		}
		for _, s := range tt.want {
			if !strings.Contains(tt.err.Error(), s) {
				t.Errorf("%s: %q does not say %q", tt.name, tt.err.Error(), s)
			}
		}
	}
}
