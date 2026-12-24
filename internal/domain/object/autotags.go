package object

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/albievan/cactusfs/internal/domain"
)

// The keys of the automatic tags (ADR-0054): tags the store gives every
// upload through the management API's putObject itself, beside the
// client's own. They are reserved: no client may set, replace or remove a
// tag of one of these keys, in any case. Their values are the contract's
// enum AutomaticTagKey; never change one, only add.
const (
	// TagOriginalFilepath holds the path of the uploaded file as its
	// client gave it (X-CactusFS-Original-Path), made a tag's value by
	// OriginalPathTag.
	TagOriginalFilepath = "original_filepath"
	// TagOriginalClientUploadIP holds the address of the client as the
	// listener decided it, written by ClientIPTag.
	TagOriginalClientUploadIP = "original_clientuploadip"
	// TagFileType holds what the first bytes of the upload are, as the
	// package filetype decides it.
	TagFileType = "filetype"
)

// MaxOriginalPath is the most bytes the path a client gives for
// TagOriginalFilepath may have, decoded.
const MaxOriginalPath = 4096

// pathCut stands in front of the end of a path that was too long for a tag.
const pathCut = ".../"

// AutomaticTagKeys returns the keys of the automatic tags, in the order of
// the contract's enum.
func AutomaticTagKeys() []string {
	return []string{TagOriginalFilepath, TagOriginalClientUploadIP, TagFileType}
}

// IsAutomaticTag reports whether key is the key of an automatic tag,
// whatever its case.
func IsAutomaticTag(key string) bool {
	for _, automatic := range AutomaticTagKeys() {
		if strings.EqualFold(key, automatic) {
			return true
		}
	}
	return false
}

// RefuseAutomaticTags reports whether tags a client gives leave the keys of
// the automatic tags alone: one of them, in any case, is refused. The error
// wraps domain.ErrInvalidTag and names the first such key in key order,
// never a value.
func RefuseAutomaticTags(tags map[string]string) error {
	return RefuseAutomaticChanges(tags, nil)
}

// RefuseAutomaticChanges is RefuseAutomaticTags for tags a client gives in
// place of those a version had: an automatic tag of had that the client
// repeats unchanged - the same key and the same value, as a read of the
// tags answered it - is no change and is let through, so that a client
// that reads the tags, changes its own and sends them all back is not
// refused. An automatic key with another value, or one had does not hold,
// is refused as RefuseAutomaticTags refuses it.
func RefuseAutomaticChanges(given, had map[string]string) error {
	keys := make([]string, 0, len(given))
	for key := range given {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		if !IsAutomaticTag(key) {
			continue
		}
		if value, ok := had[key]; ok && value == given[key] {
			continue
		}
		return fmt.Errorf("%w: the tag %q is set by the store, not by a client", domain.ErrInvalidTag, key)
	}
	return nil
}

// DropUnchangedAutomatic returns given without the automatic tags it
// repeats unchanged from had (see RefuseAutomaticChanges); given itself
// when there are none.
func DropUnchangedAutomatic(given, had map[string]string) map[string]string {
	var out map[string]string
	for key, value := range given {
		if !IsAutomaticTag(key) {
			continue
		}
		if was, ok := had[key]; !ok || was != value {
			continue
		}
		if out == nil {
			out = maps.Clone(given)
		}
		delete(out, key)
	}
	if out == nil {
		return given
	}
	return out
}

// AutomaticTagsOf returns the tags of tags whose keys are those of the
// automatic tags, in any case; nil when there are none.
func AutomaticTagsOf(tags map[string]string) map[string]string {
	var out map[string]string
	for key, value := range tags {
		if IsAutomaticTag(key) {
			if out == nil {
				out = map[string]string{}
			}
			out[key] = value
		}
	}
	return out
}

// CheckTagRoom reports whether own tags of a client fit beside automatic
// tags of the store in the MaxObjectTags of a version. The error wraps
// domain.ErrInvalidTag and says how many of the client's own there may be.
func CheckTagRoom(own, automatic int) error {
	if own+automatic <= MaxObjectTags {
		return nil
	}
	if automatic == 0 {
		return fmt.Errorf("%w: more than %d tags", domain.ErrInvalidTag, MaxObjectTags)
	}
	return fmt.Errorf("%w: %d tags given; at most %d of your own: %d are set by the store",
		domain.ErrInvalidTag, own, max(MaxObjectTags-automatic, 0), automatic)
}

// OriginalPathTag returns the value of TagOriginalFilepath for the path a
// client gave, and false for an empty one, which gives no tag. In this
// order: every backslash becomes a slash, so that a Windows path reads as
// one; every character a tag may not hold - control characters and bytes
// that are no UTF-8 among them - becomes '_'; and a value over 256
// characters keeps its end, the part most worth keeping, as ".../" and its
// last 252 characters. The result always passes ValidateTagValue. The path
// is the client's word, never checked against anything, and never a path
// of the store.
func OriginalPathTag(path string) (string, bool) {
	if path == "" {
		return "", false
	}
	runes := make([]rune, 0, len(path))
	for _, r := range path {
		switch {
		case r == '\\':
			r = '/'
		case r == utf8.RuneError || !tagRune(r):
			r = '_'
		}
		runes = append(runes, r)
	}
	if len(runes) > maxTagValue {
		keep := maxTagValue - utf8.RuneCountInString(pathCut)
		return pathCut + string(runes[len(runes)-keep:]), true
	}
	return string(runes), true
}

// ClientIPTag returns the value of TagOriginalClientUploadIP for the
// address of a client, and false for an address that is not known (not
// valid), which gives no tag. IPv6 is written in its canonical form
// without a zone; an IPv4-mapped IPv6 address as the IPv4 address it is.
// Either form holds only characters a tag may (digits, letters, ':' and
// '.').
func ClientIPTag(addr netip.Addr) (string, bool) {
	if !addr.IsValid() {
		return "", false
	}
	return addr.Unmap().WithZone("").String(), true
}
