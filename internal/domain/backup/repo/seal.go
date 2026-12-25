package repo

import (
	"bytes"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"

	"github.com/albievan/cactusfs/internal/domain/object"
)

// Class is what a sealed object is. It is written in the object's header
// and bound into its associated data, so that an object of one class is
// never opened as another.
type Class byte

// The classes of sealed object.
const (
	// ClassChunk is up to ChunkSize bytes of an object version's data.
	ClassChunk Class = 1
	// ClassPage is a page of a data backup's catalogue.
	ClassPage Class = 2
	// ClassList is a list of the chunks of a version too large to name
	// them in its catalogue entry.
	ClassList Class = 3
	// ClassConfig is a configuration document of a configuration backup.
	ClassConfig Class = 4
	// ClassManifest is a backup's manifest.
	ClassManifest Class = 5
	// ClassProbe names what a test of a destination writes, reads back and
	// deletes: random bytes, never sealed and never a chunk, which a
	// sweep removes when a lock kept it (review of PLAN BQ.13). Seal
	// refuses it.
	ClassProbe Class = 6
)

// String names the class as Layout does.
func (c Class) String() string {
	switch c {
	case ClassChunk:
		return "chunk"
	case ClassPage:
		return "page"
	case ClassList:
		return "list"
	case ClassConfig:
		return "config"
	case ClassManifest:
		return "manifest"
	case ClassProbe:
		return "probe"
	}
	return fmt.Sprintf("class(%d)", byte(c))
}

// The bounds of sealed objects.
const (
	// ChunkSize is the size of every chunk of a version's data but its
	// last.
	ChunkSize = 8 << 20
	// MaxPageBytes bounds the plaintext of a page, of a chunk list and of a
	// configuration document.
	MaxPageBytes = 4 << 20
	// MaxManifestBytes bounds the plaintext of a manifest.
	MaxManifestBytes = 64 << 20
	// SegmentSize is the plaintext size of each segment of the stream.
	SegmentSize = object.DefaultSegmentSize
	// saltSize is the size of the random salt of each sealed object.
	saltSize = 32
	// HeaderSize is the size of a sealed object's header.
	HeaderSize = 4 + 1 + 1 + saltSize + object.NoncePrefixSize + 4 + 8
)

// magic begins every sealed object.
const magic = "CFSB"

// bound returns the most plaintext an object of a class may hold, or 0
// for no class.
func (c Class) bound() int {
	switch c {
	case ClassChunk:
		return ChunkSize
	case ClassPage, ClassList, ClassConfig:
		return MaxPageBytes
	case ClassManifest:
		return MaxManifestBytes
	}
	return 0
}

func (k Keys) classKey(c Class) []byte {
	switch c {
	case ClassChunk:
		return k.chunk[:]
	case ClassPage:
		return k.page[:]
	case ClassList:
		return k.list[:]
	case ClassConfig:
		return k.config[:]
	}
	return k.manifest[:]
}

// Seal encrypts an object of a class under the repository's keys. The
// layout is
//
//	"CFSB" | format (1) | class | salt (32) | nonce prefix (4) |
//	segment size (4, big endian) | plaintext size (8, big endian) |
//	the stream of object.Stream
//
// The object's key is HKDF-SHA256 of its class's key with the random salt,
// so a key seals one object only and a nonce never repeats under it. The
// associated data is the format's label, the repository's ID, the object's
// ID and the whole header: an object moved to another name, another
// repository or another class, or with its sizes changed, fails to open.
func (k Keys) Seal(class Class, id ID, plaintext []byte, entropy io.Reader) ([]byte, error) {
	if err := k.usable(); err != nil {
		return nil, err
	}
	if class.bound() == 0 {
		return nil, invalid("no such class")
	}
	if len(plaintext) > class.bound() {
		return nil, invalid(fmt.Sprintf("a %s holds at most %d bytes", class, class.bound()))
	}
	header := make([]byte, 0, HeaderSize)
	header = append(header, magic...)
	header = append(header, FormatVersion, byte(class))
	random := make([]byte, saltSize+object.NoncePrefixSize)
	if _, err := io.ReadFull(entropy, random); err != nil {
		return nil, fmt.Errorf("repo.Seal: %w", err)
	}
	header = append(header, random...)
	header = binary.BigEndian.AppendUint32(header, SegmentSize)
	header = binary.BigEndian.AppendUint64(header, uint64(len(plaintext)))
	stream, err := k.stream(header, id)
	if err != nil {
		return nil, err
	}
	out := bytes.NewBuffer(make([]byte, 0, HeaderSize+int(stream.CiphertextSize(int64(len(plaintext))))))
	out.Write(header)
	if _, err := io.Copy(out, stream.Encrypt(bytes.NewReader(plaintext))); err != nil {
		return nil, fmt.Errorf("repo.Seal: %w", err)
	}
	return out.Bytes(), nil
}

// Open decrypts a sealed object of a class named by an ID. Anything that
// does not open - another class, ID or repository, a changed byte, a
// reordered or missing segment, bytes after the end - is ErrCorrupt, and
// none of its plaintext is returned.
func (k Keys) Open(class Class, id ID, sealed []byte) ([]byte, error) {
	if err := k.usable(); err != nil {
		return nil, err
	}
	if class.bound() == 0 {
		return nil, invalid("no such class")
	}
	if len(sealed) < HeaderSize {
		return nil, corrupt("a sealed object shorter than its header")
	}
	header := sealed[:HeaderSize]
	switch {
	case string(header[:len(magic)]) != magic:
		return nil, corrupt("not a sealed object")
	case header[4] != FormatVersion:
		return nil, fmt.Errorf("%w: sealed object of format %d", ErrFormat, header[4])
	case Class(header[5]) != class:
		return nil, corrupt("a sealed object of another class")
	}
	at := 6 + saltSize + object.NoncePrefixSize
	segment := binary.BigEndian.Uint32(header[at:])
	size := binary.BigEndian.Uint64(header[at+4:])
	if segment != SegmentSize {
		return nil, corrupt("a segment size format 1 does not write")
	}
	if size > toUint64(int64(class.bound())) {
		return nil, corrupt("a sealed object larger than its class allows")
	}
	stream, err := k.stream(header, id)
	if err != nil {
		return nil, err
	}
	plainSize := toInt64(size)
	body := sealed[HeaderSize:]
	if int64(len(body)) != stream.CiphertextSize(plainSize) {
		return nil, corrupt("a sealed object of the wrong length")
	}
	section := stream.Locate(object.Range{Offset: 0, Length: plainSize}, plainSize)
	plaintext, err := io.ReadAll(stream.Decrypt(bytes.NewReader(body), section, plainSize))
	if err != nil || int64(len(plaintext)) != plainSize {
		return nil, corrupt("a sealed object failed authentication")
	}
	return plaintext, nil
}

// stream returns the stream of one sealed object from its header.
func (k Keys) stream(header []byte, id ID) (*object.Stream, error) {
	class := Class(header[5])
	salt := header[6 : 6+saltSize]
	prefix := header[6+saltSize : 6+saltSize+object.NoncePrefixSize]
	key, err := hkdf.Key(sha256.New, k.classKey(class), salt, label+" object", object.KeySize)
	if err != nil {
		return nil, fmt.Errorf("repo: %w", err)
	}
	aad := make([]byte, 0, len(label)+RepoIDSize+len(id)+len(header))
	aad = append(aad, label...)
	aad = append(aad, k.repoID[:]...)
	aad = append(aad, id[:]...)
	aad = append(aad, header...)
	stream, err := object.NewStream(key, prefix, aad, SegmentSize)
	if err != nil {
		return nil, fmt.Errorf("repo: %w", err)
	}
	return stream, nil
}

// Ref names a sealed object and pins it: its ID, its plaintext size, and
// the size and SHA-256 of its sealed bytes, which a quick verification
// checks without a key.
type Ref struct {
	ID         ID
	Size       uint32
	SealedSize uint32
	SealedHash ID
}

// refSize is the size of an encoded Ref.
const refSize = 32 + 4 + 4 + 32

// RefOf returns the Ref of sealed bytes.
func RefOf(id ID, plainSize int, sealed []byte) Ref {
	return Ref{
		ID: id, Size: sat32i(plainSize), SealedSize: sat32i(len(sealed)),
		SealedHash: sha256.Sum256(sealed),
	}
}

// Check reports whether sealed bytes are those a Ref names, by size and
// SHA-256: what a quick verification of a downloaded object checks.
func (r Ref) Check(sealed []byte) error {
	if uint64(len(sealed)) != uint64(r.SealedSize) || !sameID(sha256.Sum256(sealed), r.SealedHash) {
		return corrupt("a sealed object is not the one named")
	}
	return nil
}

func appendRef(b []byte, r Ref) []byte {
	b = append(b, r.ID[:]...)
	b = binary.BigEndian.AppendUint32(b, r.Size)
	b = binary.BigEndian.AppendUint32(b, r.SealedSize)
	return append(b, r.SealedHash[:]...)
}

func (r *reader) ref() Ref {
	return Ref{ID: r.id(), Size: r.uint32(), SealedSize: r.uint32(), SealedHash: r.id()}
}

// sealChunk seals a chunk of a version's data and returns it with its Ref:
// its ID is ChunkID of the plaintext.
func (k Keys) sealChunk(plaintext []byte, entropy io.Reader) ([]byte, Ref, error) {
	id := k.ChunkID(plaintext)
	sealed, err := k.Seal(ClassChunk, id, plaintext, entropy)
	if err != nil {
		return nil, Ref{}, err
	}
	return sealed, RefOf(id, len(plaintext), sealed), nil
}

// OpenChunk checks and opens a chunk a Ref names: its sealed size and hash,
// its authentication, its plaintext size, and that its plaintext has the
// ID - a full verification.
func (k Keys) OpenChunk(ref Ref, sealed []byte) ([]byte, error) {
	if err := ref.Check(sealed); err != nil {
		return nil, err
	}
	plaintext, err := k.Open(ClassChunk, ref.ID, sealed)
	if err != nil {
		return nil, err
	}
	if uint64(len(plaintext)) != uint64(ref.Size) || !sameID(k.ChunkID(plaintext), ref.ID) {
		return nil, corrupt("a chunk whose plaintext is not its ID's")
	}
	return plaintext, nil
}
