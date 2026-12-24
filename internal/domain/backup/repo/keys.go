// Package repo is the format of a backup repository, version 1 (PLAN BQ.4,
// ADR-0058 item 4): what is written at a destination, byte for byte, and how
// it is checked when it is read back. Nothing here does I/O; the adapters
// of a destination store the bytes under the names Layout gives.
//
// A repository holds the backups of one purpose - data or configuration -
// under one random master key. From it HKDF-SHA256 derives a key for each
// use (Keys). The master key is kept only in key slots (Slot): one sealed
// under a data key of the deployment's KMS, one under a recovery key shown
// once to the operator. Every object is sealed with the segmented
// AES-256-GCM of object.Stream under a key of its own; its associated data
// binds the format, the repository, the object's ID and its class, so that
// no object can be moved, renamed or truncated unnoticed. Chunks of object
// data are named by an HMAC of their plaintext under a key of the
// repository, so the destination learns nothing of the data but its sizes
// and which chunks are equal.
package repo

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"strings"
)

// The parameters of format version 1. Changing any of them is a new format,
// with an ADR.
const (
	// FormatVersion is the version of the format this package writes.
	FormatVersion = 1
	// MasterKeySize is the size of a repository's master key, and
	// RecoveryKeySize that of a recovery key.
	MasterKeySize   = 32
	RecoveryKeySize = 32
	// RepoIDSize is the size of a repository's ID.
	RepoIDSize = 16
	// keySize is the size of every derived key.
	keySize = 32
	// label begins every info string of HKDF and every associated data.
	label = "cactusfs-backup-v1"
	// recoveryPrefix begins a recovery key's text.
	recoveryPrefix = "CFSRK1-"
	// recoveryCheckSize is the size of the checksum in a recovery key's
	// text, which catches a mistyped key before it is tried.
	recoveryCheckSize = 4
)

// ID is the 32-byte name of an object of the repository: a chunk's, a
// page's, a chunk list's or a configuration document's HMAC, or a
// manifest's SHA-256.
type ID [32]byte

// String returns the ID in lowercase hex: how it is named at a destination.
func (id ID) String() string { return hex.EncodeToString(id[:]) }

// IsZero reports whether the ID is all zeros: no ID.
func (id ID) IsZero() bool { return id == ID{} }

// ParseID reads an ID from its hex form.
func ParseID(s string) (ID, error) {
	var id ID
	if len(s) != 2*len(id) || strings.ToLower(s) != s {
		return ID{}, invalid("an ID is 64 lowercase hex digits")
	}
	if _, err := hex.Decode(id[:], []byte(s)); err != nil {
		return ID{}, invalid("an ID is 64 lowercase hex digits")
	}
	return id, nil
}

// Keys are the keys a repository's master key derives, one per use. They
// print as "[redacted]". Only DeriveKeys makes usable Keys: the zero value
// seals, opens, encodes and verifies nothing, and names every plaintext
// with the zero ID, which no stored object has.
type Keys struct {
	derived bool
	repoID  [RepoIDSize]byte
	// The keys of each class of sealed object.
	chunk, page, list, config, manifest [keySize]byte
	// mac authenticates manifests and the repository's header.
	mac [keySize]byte
	// dedup names chunks; index names pages, chunk lists and configuration
	// documents and chooses the boundaries of pages.
	dedup, index [keySize]byte
}

// DeriveKeys derives a repository's keys from its master key: HKDF-SHA256
// with the repository's ID as the salt and the use in the info.
func DeriveKeys(master []byte, repoID string) (Keys, error) {
	if len(master) != MasterKeySize {
		return Keys{}, invalid("a master key is 32 bytes")
	}
	id, err := parseRepoID(repoID)
	if err != nil {
		return Keys{}, err
	}
	k := Keys{derived: true, repoID: id}
	for _, d := range []struct {
		dst *[keySize]byte
		use string
	}{
		{&k.chunk, "chunk"},
		{&k.page, "page"},
		{&k.list, "list"},
		{&k.config, "config"},
		{&k.manifest, "manifest"},
		{&k.mac, "mac"},
		{&k.dedup, "dedup"},
		{&k.index, "index"},
	} {
		key, err := hkdf.Key(sha256.New, master, id[:], label+" "+d.use, keySize)
		if err != nil {
			return Keys{}, fmt.Errorf("repo.DeriveKeys: %w", err)
		}
		copy(d.dst[:], key)
	}
	return k, nil
}

// RepoID returns the ID of the repository the keys are of, in hex.
func (k Keys) RepoID() string { return hex.EncodeToString(k.repoID[:]) }

// String hides the keys.
func (Keys) String() string { return "[redacted]" }

// GoString hides the keys from %#v.
func (Keys) GoString() string { return "[redacted]" }

// LogValue hides the keys from log/slog.
func (Keys) LogValue() slog.Value { return slog.StringValue("[redacted]") }

// Format hides the keys from every verb of fmt.
func (Keys) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "[redacted]") }

// usable refuses Keys that DeriveKeys did not make.
func (k Keys) usable() error {
	if !k.derived {
		return invalid("keys not derived from a master key")
	}
	return nil
}

// sameID compares two IDs in constant time: most are HMACs, and a reader
// learns nothing from how long a comparison took.
func sameID(a, b ID) bool {
	return hmac.Equal(a[:], b[:])
}

// mac returns HMAC-SHA256 of the parts under a key, each part preceded by
// its length so that no two lists of parts give one input.
func mac(key []byte, parts ...[]byte) ID {
	h := hmac.New(sha256.New, key)
	for _, p := range parts {
		_, _ = h.Write(appendUvarint(nil, uint64(len(p))))
		_, _ = h.Write(p)
	}
	var out ID
	copy(out[:], h.Sum(nil))
	return out
}

// ChunkID names a chunk: HMAC-SHA256 of its plaintext under the dedup key.
// Equal plaintexts have equal IDs within a repository, and no ID says
// anything of a plaintext to one without the key.
func (k Keys) ChunkID(plaintext []byte) ID {
	if !k.derived {
		return ID{}
	}
	h := hmac.New(sha256.New, k.dedup[:])
	_, _ = h.Write(plaintext)
	var out ID
	copy(out[:], h.Sum(nil))
	return out
}

// NewMasterKey returns a new random master key.
func NewMasterKey(entropy io.Reader) ([]byte, error) {
	return random(entropy, MasterKeySize, "repo.NewMasterKey")
}

// NewRepoID returns a new random repository ID, in hex.
func NewRepoID(entropy io.Reader) (string, error) {
	b, err := random(entropy, RepoIDSize, "repo.NewRepoID")
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// NewRecoveryKey returns a new random recovery key. It is shown once, as
// FormatRecoveryKey writes it, and never stored.
func NewRecoveryKey(entropy io.Reader) ([]byte, error) {
	return random(entropy, RecoveryKeySize, "repo.NewRecoveryKey")
}

func recoveryEncoding() *base32.Encoding {
	return base32.StdEncoding.WithPadding(base32.NoPadding)
}

// FormatRecoveryKey writes a recovery key as text to be kept: "CFSRK1-",
// then the key and 4 bytes of its SHA-256 in base32, in groups of six.
func FormatRecoveryKey(key []byte) (string, error) {
	if len(key) != RecoveryKeySize {
		return "", invalid("a recovery key is 32 bytes")
	}
	sum := sha256.Sum256(key)
	text := recoveryEncoding().EncodeToString(append(append([]byte(nil), key...), sum[:recoveryCheckSize]...))
	var groups []string
	for len(text) > 6 {
		groups = append(groups, text[:6])
		text = text[6:]
	}
	groups = append(groups, text)
	return recoveryPrefix + strings.Join(groups, "-"), nil
}

// ParseRecoveryKey reads a recovery key's text, in any case, with or
// without its hyphens and spaces. A key whose checksum does not match was
// mistyped. The error never repeats the text.
func ParseRecoveryKey(text string) ([]byte, error) {
	s := strings.ToUpper(strings.TrimSpace(text))
	if !strings.HasPrefix(s, recoveryPrefix) {
		return nil, invalid("a recovery key begins with " + recoveryPrefix)
	}
	s = strings.NewReplacer("-", "", " ", "").Replace(s[len(recoveryPrefix):])
	b, err := recoveryEncoding().DecodeString(s)
	if err != nil || len(b) != RecoveryKeySize+recoveryCheckSize {
		return nil, invalid("the recovery key is not complete")
	}
	key, check := b[:RecoveryKeySize], b[RecoveryKeySize:]
	sum := sha256.Sum256(key)
	if !hmac.Equal(sum[:recoveryCheckSize], check) {
		return nil, invalid("the recovery key is mistyped")
	}
	return key, nil
}

func random(entropy io.Reader, n int, op string) ([]byte, error) {
	b := make([]byte, n)
	if _, err := io.ReadFull(entropy, b); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	return b, nil
}

func parseRepoID(s string) ([RepoIDSize]byte, error) {
	var id [RepoIDSize]byte
	if len(s) != 2*RepoIDSize || strings.ToLower(s) != s {
		return id, invalid("a repository ID is 32 lowercase hex digits")
	}
	if _, err := hex.Decode(id[:], []byte(s)); err != nil {
		return id, invalid("a repository ID is 32 lowercase hex digits")
	}
	return id, nil
}
