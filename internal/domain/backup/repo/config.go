package repo

import (
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/albievan/cactusfs/internal/domain/backup"
)

// MaxConfigNameBytes bounds the name of a configuration document.
const MaxConfigNameBytes = 1024

// ConfigDocument is one document of a configuration backup (Albie,
// 2026-12-24, ADR-0058 item 2): a bucket's configuration, a user, a group,
// a role, a policy, an API key's record, a target without its secrets, a
// cluster setting, or the audit trail's head. Its Body is what the app
// encodes, of schema version Schema; it never holds an API key's secret, a
// target's secret, the mail password, a signing key or root credentials.
// A user's password hash is in it, sealed under the configuration
// repository's keys (question 149b).
type ConfigDocument struct {
	// Section is the part of the configuration it belongs to.
	Section backup.ConfigSection
	// Name names it within its section, such as "user/alice" or
	// "bucket/photos/transformations".
	Name string
	// Schema is the version of the Body's encoding.
	Schema uint32
	// Body is the document.
	Body []byte
}

// Validate checks a document against the format's bounds.
func (d ConfigDocument) Validate() error {
	switch {
	case !d.Section.Valid():
		return invalid("a document's section is buckets, iam, targets or settings")
	case d.Name == "" || len(d.Name) > MaxConfigNameBytes || !printableName(d.Name):
		return invalid("a document's name is 1 to 1024 printable characters")
	case d.Schema == 0:
		return invalid("a document's schema is 1 or more")
	case len(d.Body)+len(d.Name)+32 > MaxPageBytes:
		return invalid("a document is at most 4 MiB")
	}
	return nil
}

func printableName(s string) bool {
	for i := range len(s) {
		if c := s[i]; c < ' ' || c > '~' {
			return false
		}
	}
	return !strings.Contains(s, "\\")
}

// EncodeConfig returns the plaintext of a document: format (1) | section |
// name | schema | body.
func EncodeConfig(d ConfigDocument) ([]byte, error) {
	if err := d.Validate(); err != nil {
		return nil, err
	}
	b := []byte{FormatVersion}
	b = appendString(b, string(d.Section))
	b = appendString(b, d.Name)
	b = appendUvarint(b, uint64(d.Schema))
	return appendBytes(b, d.Body), nil
}

// DecodeConfig reads a document from its plaintext.
func DecodeConfig(plaintext []byte) (ConfigDocument, error) {
	r := &reader{b: plaintext}
	if v := r.byte(); r.err == nil && v != FormatVersion {
		return ConfigDocument{}, fmt.Errorf("%w: document of format %d", ErrFormat, v)
	}
	d := ConfigDocument{
		Section: backup.ConfigSection(r.string(16)),
		Name:    r.string(MaxConfigNameBytes),
		Schema:  sat32(r.uvarint(math.MaxUint32)),
		Body:    r.bytes(MaxPageBytes),
	}
	if err := r.end(); err != nil {
		return ConfigDocument{}, err
	}
	if len(d.Body) == 0 {
		d.Body = nil
	}
	if err := d.Validate(); err != nil {
		return ConfigDocument{}, corrupt("a document out of bounds")
	}
	return d, nil
}

// ConfigID names a document: an HMAC of its plaintext under the index key.
// A document unchanged since the last backup has the same ID and is not
// uploaded again.
func (k Keys) ConfigID(plaintext []byte) ID {
	if !k.derived {
		return ID{}
	}
	return mac(k.index[:], []byte("config"), plaintext)
}

// ConfigRef is a document as a manifest names it.
type ConfigRef struct {
	Ref
	Section backup.ConfigSection
	Name    string
}

// sealConfig encodes and seals a document, and returns its sealed bytes and
// how a manifest names it.
func (k Keys) sealConfig(d ConfigDocument, entropy io.Reader) ([]byte, ConfigRef, error) {
	plaintext, err := EncodeConfig(d)
	if err != nil {
		return nil, ConfigRef{}, err
	}
	id := k.ConfigID(plaintext)
	sealed, err := k.Seal(ClassConfig, id, plaintext, entropy)
	if err != nil {
		return nil, ConfigRef{}, err
	}
	return sealed, ConfigRef{Ref: RefOf(id, len(plaintext), sealed), Section: d.Section, Name: d.Name}, nil
}

// OpenConfig checks and opens a document a manifest names: sealed hash,
// authentication, ID, and that it is the document named.
func (k Keys) OpenConfig(ref ConfigRef, sealed []byte) (ConfigDocument, error) {
	if err := ref.Check(sealed); err != nil {
		return ConfigDocument{}, err
	}
	plaintext, err := k.Open(ClassConfig, ref.ID, sealed)
	if err != nil {
		return ConfigDocument{}, err
	}
	if !sameID(k.ConfigID(plaintext), ref.ID) {
		return ConfigDocument{}, corrupt("a document whose plaintext is not its ID's")
	}
	d, err := DecodeConfig(plaintext)
	if err != nil {
		return ConfigDocument{}, err
	}
	if d.Section != ref.Section || d.Name != ref.Name {
		return ConfigDocument{}, corrupt("a document that is not the one named")
	}
	return d, nil
}
