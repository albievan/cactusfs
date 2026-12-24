package porttest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/preview"
	"github.com/albievan/cactusfs/internal/ports"
)

// ImageConverter is a ports.ImageConverter for tests. Its places are not
// limited; it counts those reserved and not given back. A conversion
// answers ConvertedPNG of the image - or the error Fail was given: an error
// that wraps domain.ErrTooManyRequests is the answer of Reserve instead. It
// records the limits of the last conversion.
type ImageConverter struct {
	mu       sync.Mutex
	err      error
	reserved int
	held     int
	calls    int
	limits   ports.ConvertLimits
}

// Fail makes everything from now on fail with err; nil converts again.
func (c *ImageConverter) Fail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.err = err
}

// Calls is how many conversions were asked for, and the limits of the last.
func (c *ImageConverter) Calls() (int, ports.ConvertLimits) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls, c.limits
}

// Places is how many places were reserved, and how many are held still.
func (c *ImageConverter) Places() (reserved, held int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reserved, c.held
}

// Reserve implements ports.ImageConverter.
func (c *ImageConverter) Reserve(ctx context.Context) (ports.ImageConversion, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if errors.Is(c.err, domain.ErrTooManyRequests) {
		return nil, c.err
	}
	c.reserved++
	c.held++
	return &imageConversion{c: c}, nil
}

// imageConversion is a place of an ImageConverter.
type imageConversion struct {
	c    *ImageConverter
	once sync.Once
}

// Release implements ports.ImageConversion.
func (v *imageConversion) Release() {
	v.once.Do(func() {
		v.c.mu.Lock()
		defer v.c.mu.Unlock()
		v.c.held--
	})
}

// ToPNG implements ports.ImageConversion.
func (v *imageConversion) ToPNG(_ context.Context, kind preview.Kind, image []byte, limits ports.ConvertLimits) (ports.Converted, error) {
	v.c.mu.Lock()
	v.c.calls++
	v.c.limits = limits
	err := v.c.err
	v.c.mu.Unlock()
	if err != nil {
		return ports.Converted{}, err
	}
	if !kind.Converted() {
		return ports.Converted{}, fmt.Errorf("porttest.ToPNG: %w: %q is not converted", domain.ErrNotPreviewable, kind)
	}
	if int64(len(image)) > limits.MaxBytes {
		return ports.Converted{}, fmt.Errorf("porttest.ToPNG: %w", domain.ErrPreviewTooLarge)
	}
	png := ConvertedPNG(image)
	return ports.Converted{Body: bytes.NewReader(png), Length: int64(len(png))}, nil
}

// ConvertedPNG is what ImageConverter answers for an image: the signature
// of a PNG and the SHA-256 of the image, so that a test can tell which image
// it was made of.
func ConvertedPNG(image []byte) []byte {
	sum := sha256.Sum256(image)
	return append([]byte("\x89PNG\r\n\x1a\n"), sum[:]...)
}
