// Package aeszip writes the package a file is sent by email in (PLAN AT.6,
// ADR-0051 item 3): a ZIP archive of one entry, compressed with Deflate at
// its strongest level and encrypted under a password as WinZip AE-2 with
// AES-256 specifies. It is written from the public specifications alone -
// PKWARE's APPNOTE for the archive and WinZip's "AES Encryption Information"
// for AE-2 - over the standard library: archive/zip writes the archive
// (Writer.CreateRaw), compress/flate compresses, and crypto/aes,
// crypto/hmac, crypto/sha1 and crypto/pbkdf2 are the primitives. The one
// construction of ours is AE-2's little-endian counter mode (ctr.go).
//
// An archive is written as a stream: the body is read in blocks of 64 KiB,
// compressed, encrypted and written on, so neither the file nor the archive
// is ever whole in memory, and nothing is written to a local disk.
package aeszip

import (
	"archive/zip"
	"compress/flate"
	"context"
	"crypto/aes"
	"crypto/rand"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/ports"
)

// The fields of the archive's entry that say it is AE-2.
const (
	// methodAES is the compression method of an entry encrypted by WinZip
	// AES; the real method is in the extra field.
	methodAES = 99
	// extraAES is the header ID of the AES extra field.
	extraAES = 0x9901
	// vendorAE2 is the vendor version AE-2: the CRC is not stored (it is
	// 0), the HMAC authenticates the data instead.
	vendorAE2 = 2
	// strengthAES256 is the AES strength of a 256-bit key.
	strengthAES256 = 3
	// versionAES is the version needed to extract an AES entry, 5.1.
	versionAES = 51

	// flagEncrypted, flagDataDescriptor and flagUTF8 are the general
	// purpose bits: encrypted; the sizes follow the data, as it is
	// streamed; the name is UTF-8.
	flagEncrypted      = 0x1
	flagDataDescriptor = 0x8
	flagUTF8           = 0x800
)

// blockBytes is how much of the body is read at a time.
const blockBytes = 64 << 10

// Bounds of a password: printable ASCII, so that every tool that opens
// AE-2 turns it into the same bytes, whatever its character set.
const (
	// MinPasswordBytes is the shortest password an archive is sealed with.
	MinPasswordBytes = 8
	// MaxPasswordBytes is the longest.
	MaxPasswordBytes = 128
)

// Sealer seals files into AE-2 archives. The entry's name must be a
// portable name (bucket.ValidatePortableName), one segment, so that no tool
// can write it outside the directory it extracts to; its time is recorded
// to two seconds, in UTC, the zero time as 1980-01-01.
type Sealer struct {
	random io.Reader
}

var _ ports.ArchiveSealer = (*Sealer)(nil)

// New returns a Sealer whose salts are read from random; nil is
// crypto/rand.Reader. Only a test gives another.
func New(random io.Reader) *Sealer {
	if random == nil {
		random = rand.Reader
	}
	return &Sealer{random: random}
}

// Seal writes to w an archive of one entry: body, compressed with Deflate
// at level 9 and encrypted with AES-256 under password, as WinZip AE-2
// specifies. It reads body to its end, in blocks, checking ctx between
// them. The password is 8 to 128 bytes of printable ASCII and is not kept.
// What was written to w on an error is not an archive.
func (s *Sealer) Seal(ctx context.Context, w io.Writer, entry ports.ArchiveEntry, password string, body io.Reader) (ports.SealedInfo, error) {
	if err := validate(entry, password); err != nil {
		return ports.SealedInfo{}, fmt.Errorf("aeszip.Seal: %w", err)
	}
	salt := make([]byte, saltBytes)
	if _, err := io.ReadFull(s.random, salt); err != nil {
		return ports.SealedInfo{}, fmt.Errorf("aeszip.Seal: read a salt: %w", err)
	}
	info, err := seal(ctx, w, entry, password, salt, body)
	if err != nil {
		return ports.SealedInfo{}, fmt.Errorf("aeszip.Seal: %w", err)
	}
	return info, nil
}

// validate checks an entry's name and a password before anything is
// written.
func validate(entry ports.ArchiveEntry, password string) error {
	if err := bucket.ValidatePortableName(entry.Name); err != nil {
		return fmt.Errorf("the name of the archive's entry: %w", err)
	}
	if len(password) < MinPasswordBytes || len(password) > MaxPasswordBytes {
		return fmt.Errorf("%w: a password of an archive is %d to %d bytes", domain.ErrInvalidArgument, MinPasswordBytes, MaxPasswordBytes)
	}
	for i := 0; i < len(password); i++ {
		if c := password[i]; c < 0x20 || c > 0x7e {
			return fmt.Errorf("%w: a password of an archive is printable ASCII", domain.ErrInvalidArgument)
		}
	}
	return nil
}

// seal writes the archive with the salt given.
func seal(ctx context.Context, w io.Writer, entry ports.ArchiveEntry, password string, salt []byte, body io.Reader) (ports.SealedInfo, error) {
	derived, err := deriveKeys(password, salt)
	if err != nil {
		return ports.SealedInfo{}, err
	}
	defer derived.wipe()
	block, err := aes.NewCipher(derived.encryption)
	if err != nil {
		return ports.SealedInfo{}, fmt.Errorf("aeszip: %w", err)
	}

	counted := &countWriter{w: w}
	archive := zip.NewWriter(counted)
	header := newHeader(entry)
	raw, err := archive.CreateRaw(header)
	if err != nil {
		return ports.SealedInfo{}, fmt.Errorf("aeszip: begin the entry: %w", err)
	}
	if _, err := raw.Write(salt); err != nil {
		return ports.SealedInfo{}, fmt.Errorf("aeszip: write: %w", err)
	}
	if _, err := raw.Write(derived.verifier); err != nil {
		return ports.SealedInfo{}, fmt.Errorf("aeszip: write: %w", err)
	}
	encrypted := &encryptWriter{w: raw, stream: newLECTR(block), mac: newMAC(derived.mac)}
	compressor, err := flate.NewWriter(encrypted, flate.BestCompression)
	if err != nil {
		return ports.SealedInfo{}, fmt.Errorf("aeszip: %w", err)
	}
	size, err := copyBlocks(ctx, compressor, body)
	if err != nil {
		return ports.SealedInfo{}, err
	}
	if err := compressor.Close(); err != nil {
		return ports.SealedInfo{}, fmt.Errorf("aeszip: compress: %w", err)
	}
	if _, err := raw.Write(encrypted.mac.Sum(nil)[:tagBytes]); err != nil {
		return ports.SealedInfo{}, fmt.Errorf("aeszip: write: %w", err)
	}

	setSizes(header, saltBytes+verifierBytes+tagBytes+encrypted.n, size)
	if err := archive.Close(); err != nil {
		return ports.SealedInfo{}, fmt.Errorf("aeszip: end the archive: %w", err)
	}
	return ports.SealedInfo{Size: counted64(size), ArchiveSize: counted64(counted.n)}, nil
}

// setSizes puts the entry's sizes, known only once its data is written,
// in its header. archive/zip writes the data descriptor and the central
// directory from that header when the entry is closed (Go's
// archive/zip/writer.go, fileWriter.writeDataDescriptor and Writer.Close):
// in 64 bits, with a zip64 extra field, when a size needs it.
func setSizes(header *zip.FileHeader, compressed, size uint64) {
	header.CompressedSize64, header.UncompressedSize64 = compressed, size
	header.CompressedSize, header.UncompressedSize = field32(compressed), field32(size)
}

// newHeader returns the header of an AE-2 entry: method 99, the AES extra
// field naming Deflate as the real method, CRC 0 (AE-2), the sizes in a
// data descriptor after the data.
func newHeader(entry ports.ArchiveEntry) *zip.FileHeader {
	extra := []byte{
		byte(extraAES & 0xff), byte(extraAES >> 8), // header ID
		7, 0, // data size
		vendorAE2, 0, // vendor version
		'A', 'E', // vendor ID
		strengthAES256,
		byte(zip.Deflate & 0xff), byte(zip.Deflate >> 8), // the real compression method
	}
	header := &zip.FileHeader{
		Name:           entry.Name,
		CreatorVersion: versionAES,
		ReaderVersion:  versionAES,
		Flags:          flagEncrypted | flagDataDescriptor | flagUTF8,
		Method:         methodAES,
		Extra:          extra,
	}
	header.ModifiedDate, header.ModifiedTime = dosTime(entry.Modified)
	header.SetMode(0o644)
	return header
}

// dosTime is t as MS-DOS writes a date and a time, in UTC: years 1980 to
// 2107, seconds to two. A time outside those years is held to them.
func dosTime(t time.Time) (date, clock uint16) {
	t = t.UTC()
	switch {
	case t.Year() < 1980:
		t = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)
	case t.Year() > 2107:
		t = time.Date(2107, 12, 31, 23, 59, 58, 0, time.UTC)
	}
	return field16((t.Year()-1980)<<9 | int(t.Month())<<5 | t.Day()), field16(t.Hour()<<11 | t.Minute()<<5 | t.Second()/2)
}

// field16 is v as 16 bits; v is one of dosTime's fields, which are 0 to
// 0xffff by construction.
func field16(v int) uint16 {
	if v < 0 || v > math.MaxUint16 {
		return 0
	}
	return uint16(v)
}

// field32 is v as a size field of 32 bits: v, or 0xffffffff when v does
// not fit and a zip64 field holds it.
func field32(v uint64) uint32 {
	if v > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(v)
}

// counted64 is a count of bytes as an int64: no stream holds 2^63 bytes.
func counted64(n uint64) int64 {
	if n > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(n)
}

// copyBlocks copies body to w in blocks of blockBytes, checking ctx before
// each, and returns how many bytes it copied.
func copyBlocks(ctx context.Context, w io.Writer, body io.Reader) (uint64, error) {
	buf := make([]byte, blockBytes)
	var total uint64
	for {
		if err := ctx.Err(); err != nil {
			return total, fmt.Errorf("aeszip: %w", err)
		}
		n, err := body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return total, fmt.Errorf("aeszip: compress: %w", werr)
			}
			total = grow(total, n)
		}
		if errors.Is(err, io.EOF) {
			return total, nil
		}
		if err != nil {
			return total, fmt.Errorf("aeszip: read the file: %w", err)
		}
	}
}

// encryptWriter encrypts what it is given with the AE-2 keystream,
// authenticates the ciphertext and writes it on, without changing the
// caller's bytes.
type encryptWriter struct {
	w      io.Writer
	stream *leCTR
	mac    hash.Hash
	buf    [blockBytes]byte
	// n is the number of bytes of ciphertext written.
	n uint64
}

// Write implements io.Writer.
func (e *encryptWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		chunk := e.buf[:min(len(p), len(e.buf))]
		e.stream.XORKeyStream(chunk, p[:len(chunk)])
		// A hash.Hash's Write never fails.
		_, _ = e.mac.Write(chunk)
		n, err := e.w.Write(chunk)
		written += n
		e.n = grow(e.n, n)
		if err != nil {
			return written, err
		}
		p = p[len(chunk):]
	}
	return written, nil
}

// countWriter counts the bytes written through it.
type countWriter struct {
	w io.Writer
	n uint64
}

// Write implements io.Writer.
func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n = grow(c.n, n)
	return n, err
}

// grow adds n bytes, a count a Read or a Write returned, to total.
func grow(total uint64, n int) uint64 {
	if n <= 0 {
		return total
	}
	return total + uint64(n)
}
