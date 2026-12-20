//go:build integration && !windows

package integration_test

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"crypto/aes"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha1"
	"encoding/binary"
	"io"
	"testing"
)

// SHA-1 is in this file alone, because WinZip AE-2 prescribes it for the
// package of a file sent by email (ADR-0051): PBKDF2-HMAC-SHA1 derives the
// keys and HMAC-SHA1 authenticates the data. It is the recipient's side,
// written from WinZip's "AES Encryption Information", for the cluster
// tests to open what they download.

// openShareArchive returns the file of a package as the recipient opens it
// with the one-time password: the one entry of the ZIP, its AES-256 keys
// derived as WinZip AE-2 says (PBKDF2-HMAC-SHA1, 1000 rounds), the
// password's verifier and the HMAC-SHA1 of the data checked, the data
// decrypted with AES in counter mode (a little-endian counter from 1) and
// inflated.
func openShareArchive(t *testing.T, archive []byte, otp string) []byte {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil || len(reader.File) != 1 || reader.File[0].Method != 99 {
		t.Fatalf("the package is not one AE-2 entry: %v", err)
	}
	f := reader.File[0]
	raw, err := f.OpenRaw()
	if err != nil {
		t.Fatalf("the entry's data is not in the package: %v", err)
	}
	data, err := io.ReadAll(raw)
	if err != nil || len(data) < 16+2+10 {
		t.Fatalf("the entry's data is %d bytes: %v", len(data), err)
	}
	salt, verifier, ciphertext, tag := data[:16], data[16:18], data[18:len(data)-10], data[len(data)-10:]
	keys, err := pbkdf2.Key(sha1.New, otp, salt, 1000, 66)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(keys[64:], verifier) {
		t.Fatal("the one-time password does not open the package")
	}
	mac := hmac.New(sha1.New, keys[32:64])
	_, _ = mac.Write(ciphertext)
	if !hmac.Equal(mac.Sum(nil)[:10], tag) {
		t.Fatal("the package's authentication code differs")
	}
	block, err := aes.NewCipher(keys[:32])
	if err != nil {
		t.Fatal(err)
	}
	compressed := make([]byte, len(ciphertext))
	var counter, stream [16]byte
	for i := 0; i < len(ciphertext); i += aes.BlockSize {
		binary.LittleEndian.PutUint64(counter[:8], uint64(i/aes.BlockSize)+1)
		block.Encrypt(stream[:], counter[:])
		for j := i; j < min(i+aes.BlockSize, len(ciphertext)); j++ {
			compressed[j] = ciphertext[j] ^ stream[j-i]
		}
	}
	file, err := io.ReadAll(flate.NewReader(bytes.NewReader(compressed)))
	if err != nil {
		t.Fatalf("inflate the package: %v", err)
	}
	return file
}
