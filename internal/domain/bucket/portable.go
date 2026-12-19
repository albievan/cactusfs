package bucket

import (
	"fmt"
	"strings"

	"github.com/albievan/cactusfs/internal/domain"
)

// Portable names (PLAN Goal AS, ADR-0049 and ADR-0050): a file name that
// every file system CactusFS runs on, or exports to, takes as it is - Linux,
// macOS (case-insensitive), Windows and the NFS and SMB shares between them.
// The name a target template gives a copy is one, and the exporter makes a
// key a path only when each of its segments is one.

// Bounds of a portable name.
const (
	// MaxPortableNameBytes is the longest portable name: what NTFS, APFS
	// and ext4 all take.
	MaxPortableNameBytes = 255
	// MaxPortablePathBytes is the longest portable path: S3's longest key.
	MaxPortablePathBytes = 1024
)

// portableByte reports whether c can be in a portable name: an ASCII
// letter, a digit, '.', '_' or '-'.
func portableByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
}

// windowsReserved returns the base names Windows reserves for devices, in
// lower case: CON, PRN, AUX, NUL, COM0 to COM9 and LPT0 to LPT9 (COM0 and
// LPT0 the stricter reading). A name is refused when its base - what comes
// before its first dot - is one of them, in any case.
func windowsReserved() []string {
	return []string{
		"con", "prn", "aux", "nul",
		"com0", "com1", "com2", "com3", "com4", "com5", "com6", "com7", "com8", "com9",
		"lpt0", "lpt1", "lpt2", "lpt3", "lpt4", "lpt5", "lpt6", "lpt7", "lpt8", "lpt9",
	}
}

// isWindowsReserved reports whether base is a name Windows reserves, in any
// case.
func isWindowsReserved(base string) bool {
	if len(base) != 3 && len(base) != 4 {
		return false
	}
	for _, name := range windowsReserved() {
		if strings.EqualFold(base, name) {
			return true
		}
	}
	return false
}

func notPortable(reason string) error {
	return fmt.Errorf("%w: not a portable name: %s", domain.ErrInvalidArgument, reason)
}

// ValidatePortableName reports whether name is portable: 1 to
// MaxPortableNameBytes bytes of ASCII letters, digits, '.', '_' and '-'; not
// beginning with a dot (so neither "." nor ".."), not ending with a dot;
// and with no base - what comes before its first dot - that Windows
// reserves (CON, PRN, AUX, NUL, COM0-9, LPT0-9, in any case). The error
// wraps domain.ErrInvalidArgument and does not repeat the name.
func ValidatePortableName(name string) error {
	switch {
	case len(name) == 0 || len(name) > MaxPortableNameBytes:
		return notPortable(fmt.Sprintf("a name has 1 to %d bytes", MaxPortableNameBytes))
	case name[0] == '.':
		return notPortable("it begins with a dot")
	case name[len(name)-1] == '.':
		return notPortable("it ends with a dot")
	}
	for i := 0; i < len(name); i++ {
		if !portableByte(name[i]) {
			return notPortable("only ASCII letters, digits, '.', '_' and '-' are portable")
		}
	}
	base, _, _ := strings.Cut(name, ".")
	if isWindowsReserved(base) {
		return notPortable("Windows reserves its base name")
	}
	return nil
}

// ValidatePortablePath reports whether path is portable: 1 to maxDepth
// segments joined by '/', each a portable name (ValidatePortableName), at
// most MaxPortablePathBytes in all - so no leading or trailing slash, no
// empty segment, no "." and no "..". A maxDepth below 1 is taken as 1. The
// error wraps domain.ErrInvalidArgument and does not repeat the path.
func ValidatePortablePath(path string, maxDepth int) error {
	maxDepth = max(maxDepth, 1)
	if len(path) > MaxPortablePathBytes {
		return notPortable(fmt.Sprintf("a path has at most %d bytes", MaxPortablePathBytes))
	}
	depth := 0
	for rest := path; ; {
		segment, after, nested := cut(rest)
		if err := ValidatePortableName(segment); err != nil {
			return err
		}
		depth++
		if depth > maxDepth {
			return notPortable(fmt.Sprintf("a path has at most %d segments", maxDepth))
		}
		if !nested {
			return nil
		}
		rest = after
	}
}
