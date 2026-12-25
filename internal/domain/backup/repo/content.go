package repo

import (
	"bytes"
	"crypto/hkdf"
	"crypto/sha256"
	"fmt"
	"io"

	"github.com/albievan/cactusfs/internal/domain/object"
)

// contentEntropy returns what Seal reads for the salt and the nonce prefix
// of a content-addressed object - a chunk, a page, a chunk list or a
// configuration document - in place of random bytes: HKDF-SHA256 of the
// class's key with the object's ID as the salt (PLAN BQ.14, ADR-0058 item 4,
// "Deterministic sealing").
//
// The ID of such an object is an HMAC of its plaintext, so equal plaintexts
// seal to equal bytes and the Ref of an object a destination already holds
// is the Ref a backup computes, without reading it back; different
// plaintexts have different IDs, so different salts and different object
// keys, and a key still seals one plaintext only - a nonce never repeats
// under a key with another plaintext. What the destination learns is which
// objects are equal, which their names tell it already. The format is
// unchanged: a reader takes the salt from the header, wherever it came from.
//
// A manifest is not content-addressed (its ID is its run's, and a resumed
// run may seal another plaintext under it): it is sealed with random bytes,
// and asking for its entropy is refused.
func (k Keys) contentEntropy(class Class, id ID) (io.Reader, error) {
	if err := k.usable(); err != nil {
		return nil, err
	}
	switch class {
	case ClassChunk, ClassPage, ClassList, ClassConfig:
	default:
		return nil, invalid(fmt.Sprintf("a %s is not content-addressed", class))
	}
	b, err := hkdf.Key(sha256.New, k.classKey(class), id[:], label+" content salt", saltSize+object.NoncePrefixSize)
	if err != nil {
		return nil, fmt.Errorf("repo.contentEntropy: %w", err)
	}
	return bytes.NewReader(b), nil
}

// ContentID returns the ID of a content-addressed object of a class: an
// HMAC of its plaintext under the repository's dedup key for a chunk, under
// its index key for a page, a chunk list or a configuration document.
func (k Keys) ContentID(class Class, plaintext []byte) (ID, error) {
	if err := k.usable(); err != nil {
		return ID{}, err
	}
	switch class {
	case ClassChunk:
		return k.ChunkID(plaintext), nil
	case ClassPage:
		return k.PageID(plaintext), nil
	case ClassList:
		return k.ListID(plaintext), nil
	case ClassConfig:
		return k.ConfigID(plaintext), nil
	}
	return ID{}, invalid(fmt.Sprintf("a %s is not content-addressed", class))
}

// SealContent seals a content-addressed object: its ID is computed here
// from its plaintext (ContentID), never taken from the caller, and its salt
// and nonce prefix are contentEntropy of that ID. It returns the sealed
// bytes and the Ref, whose ID is the object's.
func (k Keys) SealContent(class Class, plaintext []byte) ([]byte, Ref, error) {
	id, err := k.ContentID(class, plaintext)
	if err != nil {
		return nil, Ref{}, err
	}
	entropy, err := k.contentEntropy(class, id)
	if err != nil {
		return nil, Ref{}, err
	}
	sealed, err := k.Seal(class, id, plaintext, entropy)
	if err != nil {
		return nil, Ref{}, err
	}
	return sealed, RefOf(id, len(plaintext), sealed), nil
}

// PageRefOf returns how a manifest names a page sealed by SealContent as
// ref.
func PageRefOf(p Page, ref Ref) PageRef {
	return PageRef{Ref: ref, Entries: sat32i(p.Entries), First: p.First}
}
