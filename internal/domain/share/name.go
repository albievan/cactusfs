package share

import (
	"strings"

	"github.com/albievan/cactusfs/internal/domain/bucket"
)

// Names of the package (ADR-0051 item 3). An object key never becomes a
// path: the package's one entry is named by the key's last segment made
// portable, so that no tool that extracts it can write outside the
// directory it extracts to, whatever the key holds.

// Bounds of the names.
const (
	// MaxEntryNameBytes is the longest entry name: what leaves room for
	// ".zip" in a portable file name of the package.
	MaxEntryNameBytes = bucket.MaxPortableNameBytes - len(archiveSuffix)
	// maxKeptExtension is the longest extension kept when a name is cut.
	maxKeptExtension = 16
	// fallbackName is the entry's name when nothing portable is left.
	fallbackName = "file"
	// archiveSuffix ends the package's file name.
	archiveSuffix = ".zip"
)

// ArchiveEntryName returns the name of the package's entry for key: its
// last segment, kept as it is when it is portable
// (bucket.ValidatePortableName) and at most MaxEntryNameBytes long;
// otherwise each run of characters that are not portable becomes one '_',
// leading and trailing dots and underscores go, a name Windows reserves is
// given the prefix "file-", and a name too long is cut, keeping a short
// extension. When nothing portable is left it is "file". The result is
// always portable.
func ArchiveEntryName(key string) string {
	segment := key[strings.LastIndexByte(key, '/')+1:]
	if len(segment) <= MaxEntryNameBytes && bucket.ValidatePortableName(segment) == nil {
		return segment
	}
	// Byte by byte: every byte of a character beyond ASCII is 0x80 or more,
	// so such a character is a run of bytes that are not portable, and
	// becomes one '_' as any other run does.
	var b strings.Builder
	for i := 0; i < len(segment); i++ {
		if c := segment[i]; portable(c) {
			b.WriteByte(c)
			continue
		}
		if !strings.HasSuffix(b.String(), "_") {
			b.WriteByte('_')
		}
	}
	name := cut(strings.Trim(b.String(), "._"))
	if name == "" {
		return fallbackName
	}
	if bucket.ValidatePortableName(name) == nil {
		return name
	}
	if prefixed := cut("file-" + name); bucket.ValidatePortableName(prefixed) == nil {
		return prefixed
	}
	return fallbackName
}

// ArchiveFileName returns the file name of the package of key: its entry's
// name and ".zip".
func ArchiveFileName(key string) string {
	return ArchiveEntryName(key) + archiveSuffix
}

// portable reports whether c may be in a portable name.
func portable(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
}

// cut shortens a portable name to MaxEntryNameBytes, keeping its extension
// when it has one of at most maxKeptExtension bytes, and takes off what a
// cut leaves at its end that a portable name may not end with.
func cut(name string) string {
	if len(name) <= MaxEntryNameBytes {
		return name
	}
	ext := ""
	if dot := strings.LastIndexByte(name, '.'); dot > 0 && len(name)-dot <= maxKeptExtension+1 {
		ext = name[dot:]
	}
	stem := strings.TrimRight(name[:MaxEntryNameBytes-len(ext)], "._")
	if stem == "" {
		return ""
	}
	return stem + ext
}
