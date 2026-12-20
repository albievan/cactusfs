package aeszip

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"crypto/aes"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// This file is a reader of AE-2 archives written for the tests from
// WinZip's "AES Encryption Information" and PKWARE's APPNOTE alone. It
// shares no code with the sealer: it finds the entry through archive/zip's
// reader, parses the local header, the extra field and the data descriptor
// itself, derives the keys, checks the verifier and the authentication code,
// and decrypts with a counter it builds block by block. A sealer that
// misread the specification in the same way as this reader would pass it;
// real 7-Zip, in the integration test, is the reader that shares nothing
// with either.

// Errors of the reader.
var (
	errWrongPassword = errors.New("ae2 reader: the password verification value differs")
	errBadTag        = errors.New("ae2 reader: the authentication code differs")
	errFormat        = errors.New("ae2 reader: not an AE-2 archive of one entry")
)

// opened is what the reader found.
type opened struct {
	name         string
	body         []byte
	size         uint64
	compressed   uint64
	modifiedDate uint16
	modifiedTime uint16
	zip64        bool
}

// openAE2 reads the one entry of archive under password.
func openAE2(archive []byte, password string) (opened, error) {
	var body bytes.Buffer
	got, err := openAE2To(archive, password, &body)
	got.body = body.Bytes()
	return got, err
}

// openAE2To reads the one entry of archive under password and writes the
// file to w.
func openAE2To(archive []byte, password string, w io.Writer) (opened, error) {
	r, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return opened{}, fmt.Errorf("%w: %w", errFormat, err)
	}
	if len(r.File) != 1 {
		return opened{}, fmt.Errorf("%w: %d entries", errFormat, len(r.File))
	}
	f := r.File[0]
	if f.Method != 99 || f.Flags&0x1 == 0 || f.CRC32 != 0 || f.Flags&0x8 == 0 {
		return opened{}, fmt.Errorf("%w: method %d, flags %#x, CRC %#x", errFormat, f.Method, f.Flags, f.CRC32)
	}
	if err := checkAESExtra(f.Extra); err != nil {
		return opened{}, err
	}
	offset, err := f.DataOffset()
	if err != nil {
		return opened{}, fmt.Errorf("%w: %w", errFormat, err)
	}
	if err := checkLocalHeader(archive, f, offset); err != nil {
		return opened{}, err
	}
	if offset < 0 {
		return opened{}, fmt.Errorf("%w: the data begins before the archive", errFormat)
	}
	end := uint64(offset) + f.CompressedSize64
	if end > uint64(len(archive)) || f.CompressedSize64 < 16+2+10 {
		return opened{}, fmt.Errorf("%w: the data runs past the archive", errFormat)
	}
	if err := checkDescriptor(archive[end:], f); err != nil {
		return opened{}, err
	}
	data := archive[offset:end]
	salt, verifier := data[:16], data[16:18]
	ciphertext, tag := data[18:len(data)-10], data[len(data)-10:]

	derived, err := pbkdf2.Key(sha1.New, password, salt, 1000, 66)
	if err != nil {
		return opened{}, err
	}
	if !bytes.Equal(derived[64:66], verifier) {
		return opened{}, errWrongPassword
	}
	mac := hmac.New(sha1.New, derived[32:64])
	mac.Write(ciphertext)
	if !hmac.Equal(mac.Sum(nil)[:10], tag) {
		return opened{}, errBadTag
	}
	block, err := aes.NewCipher(derived[:32])
	if err != nil {
		return opened{}, err
	}
	compressed := make([]byte, len(ciphertext))
	var counter, keystream [16]byte
	for i := 0; i < len(ciphertext); i += 16 {
		binary.LittleEndian.PutUint64(counter[:8], uint64(i/16)+1)
		block.Encrypt(keystream[:], counter[:])
		for j := i; j < min(i+16, len(ciphertext)); j++ {
			compressed[j] = ciphertext[j] ^ keystream[j-i]
		}
	}
	n, err := io.Copy(w, flate.NewReader(bytes.NewReader(compressed)))
	if err != nil {
		return opened{}, fmt.Errorf("ae2 reader: inflate: %w", err)
	}
	if n < 0 || uint64(n) != f.UncompressedSize64 {
		return opened{}, fmt.Errorf("%w: %d bytes, the directory says %d", errFormat, n, f.UncompressedSize64)
	}
	return opened{
		name: f.Name, size: f.UncompressedSize64, compressed: f.CompressedSize64,
		modifiedDate: f.ModifiedDate, modifiedTime: f.ModifiedTime, zip64: hasExtra(f.Extra, 0x0001),
	}, nil
}

// checkAESExtra checks the AES extra field: 0x9901, 7 bytes, vendor
// version 2, vendor "AE", strength 3 (AES-256), real method 8 (Deflate).
func checkAESExtra(extra []byte) error {
	field, ok := findExtra(extra, 0x9901)
	if !ok {
		return fmt.Errorf("%w: no AES extra field", errFormat)
	}
	want := []byte{2, 0, 'A', 'E', 3, 8, 0}
	if !bytes.Equal(field, want) {
		return fmt.Errorf("%w: the AES extra field is % x, want % x", errFormat, field, want)
	}
	return nil
}

// checkLocalHeader parses the local file header the central directory
// points to: its signature, version, flags, method, CRC 0, sizes 0 (they
// follow in the descriptor), the name, and the AES extra field again.
func checkLocalHeader(archive []byte, f *zip.File, dataOffset int64) error {
	nameLen := len(f.Name)
	for start := 0; start+30 <= len(archive); start++ {
		h := archive[start:]
		if binary.LittleEndian.Uint32(h) != 0x04034b50 {
			continue
		}
		extraLen := int(binary.LittleEndian.Uint16(h[28:]))
		if int64(start+30+nameLen+extraLen) != dataOffset {
			continue
		}
		if v := binary.LittleEndian.Uint16(h[4:]); v != 51 {
			return fmt.Errorf("%w: the local header needs version %d, want 51", errFormat, v)
		}
		if binary.LittleEndian.Uint16(h[6:]) != f.Flags || binary.LittleEndian.Uint16(h[8:]) != 99 {
			return fmt.Errorf("%w: the local header's flags or method differ", errFormat)
		}
		if binary.LittleEndian.Uint32(h[14:]) != 0 || binary.LittleEndian.Uint32(h[18:]) != 0 || binary.LittleEndian.Uint32(h[22:]) != 0 {
			return fmt.Errorf("%w: a streamed entry has CRC and sizes 0 in its local header", errFormat)
		}
		if string(h[30:30+nameLen]) != f.Name {
			return fmt.Errorf("%w: the local header names another file", errFormat)
		}
		return checkAESExtra(h[30+nameLen : 30+nameLen+extraLen])
	}
	return fmt.Errorf("%w: no local header", errFormat)
}

// checkDescriptor checks the data descriptor after the data: its
// signature, CRC 0, and the sizes - in 64 bits when either exceeds 32.
func checkDescriptor(after []byte, f *zip.File) error {
	if len(after) < 16 || binary.LittleEndian.Uint32(after) != 0x08074b50 || binary.LittleEndian.Uint32(after[4:]) != 0 {
		return fmt.Errorf("%w: no data descriptor with CRC 0", errFormat)
	}
	if f.CompressedSize64 > 0xffffffff || f.UncompressedSize64 > 0xffffffff {
		if len(after) < 24 || binary.LittleEndian.Uint64(after[8:]) != f.CompressedSize64 || binary.LittleEndian.Uint64(after[16:]) != f.UncompressedSize64 {
			return fmt.Errorf("%w: the 64-bit descriptor's sizes differ", errFormat)
		}
		return nil
	}
	if uint64(binary.LittleEndian.Uint32(after[8:])) != f.CompressedSize64 || uint64(binary.LittleEndian.Uint32(after[12:])) != f.UncompressedSize64 {
		return fmt.Errorf("%w: the descriptor's sizes differ", errFormat)
	}
	return nil
}

// findExtra returns the data of the extra field id.
func findExtra(extra []byte, id uint16) ([]byte, bool) {
	for len(extra) >= 4 {
		fieldID, size := binary.LittleEndian.Uint16(extra), int(binary.LittleEndian.Uint16(extra[2:]))
		if len(extra) < 4+size {
			return nil, false
		}
		if fieldID == id {
			return extra[4 : 4+size], true
		}
		extra = extra[4+size:]
	}
	return nil, false
}

func hasExtra(extra []byte, id uint16) bool {
	_, ok := findExtra(extra, id)
	return ok
}
