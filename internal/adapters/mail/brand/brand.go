// Package brand holds the mark the emails of CactusFS carry (PLAN AT.4,
// ADR-0051 item 8): docs/brand/favicon.svg - the trace mark on its dark
// ground - rendered to a PNG of 96 x 96 pixels by `make brand-png`, never
// redrawn. The copy here is the one embedded in the binary; the composition
// root hands it to the domain's messages, which attach it inline by its
// Content-ID, so that no message names a remote image.
package brand

import (
	_ "embed"
	"slices"
)

//go:embed mark.png
var markPNG []byte

// MarkPNG returns the PNG of the mark. The slice is the caller's.
func MarkPNG() []byte {
	return slices.Clone(markPNG)
}
