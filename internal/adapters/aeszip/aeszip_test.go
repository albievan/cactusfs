package aeszip

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/ports"
)

// oneTime is a one-time password of the shape share.NewOTP writes.
const oneTime = "7K2QD-M9X4P-HB6RT-1VZ8C"

var modified = time.Date(2026, 12, 19, 15, 4, 6, 0, time.UTC)

// sealBytes seals body under password and returns the archive.
func sealBytes(t testing.TB, entry ports.ArchiveEntry, password string, body []byte) ([]byte, ports.SealedInfo) {
	t.Helper()
	var out bytes.Buffer
	info, err := New(nil).Seal(context.Background(), &out, entry, password, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	return out.Bytes(), info
}

// TestDeriveKeysKnownAnswer checks the key derivation against published
// vectors of PBKDF2 with HMAC-SHA1 (RFC 6070 and RFC 3962), at the counts
// they are published for, and that AE-2's split takes the AES key first,
// the HMAC key next and the verifier last.
func TestDeriveKeysKnownAnswer(t *testing.T) {
	t.Parallel()
	for _, v := range []struct {
		name, oneTime, salt string
		iterations          int
		want                string
	}{
		{"RFC 6070, 1 iteration", "password", "salt", 1, "0c60c80f961f0e71f3a9b524af6012062fe037a6"},
		{"RFC 6070, 2 iterations", "password", "salt", 2, "ea6c014dc72d6f8ccd1ed92ace1d41f0d8de8957"},
		{"RFC 6070, 4096 iterations", "password", "salt", 4096, "4b007901b765489abead49d926f721d065a429c1"},
		{
			"RFC 6070, long password and salt", "passwordPASSWORDpassword", "saltSALTsaltSALTsaltSALTsaltSALTsalt", 4096,
			"3d2eec4fe41c849b80c8d83662c0e44a8b291a964cf2f07038",
		},
		{
			"RFC 3962, 1 iteration, 256 bits", "password", "ATHENA.MIT.EDUraeburn", 1,
			"cdedb5281bb2f801565a1122b25635150ad1f7a04bb9f3a333ecc0e2e1f70837",
		},
		{
			"RFC 3962, 2 iterations, 256 bits", "password", "ATHENA.MIT.EDUraeburn", 2,
			"01dbee7f4a9e243e988b62c73cda935da05378b93244ec8f48a99e61ad799d86",
		},
		{
			"RFC 3962, 1200 iterations, 256 bits", "password", "ATHENA.MIT.EDUraeburn", 1200,
			"5c08eb61fdf71e4e4ec3cf6ba1f5512ba7e52ddbc5e5142f708a31e2e62b1e13",
		},
	} {
		derived, err := deriveKeysAt(v.oneTime, []byte(v.salt), v.iterations)
		if err != nil {
			t.Fatal(err)
		}
		if got := hex.EncodeToString(derived.all[:len(v.want)/2]); got != v.want {
			t.Errorf("%s: derived %s, want %s", v.name, got, v.want)
		}
		if !bytes.Equal(derived.encryption, derived.all[:32]) || !bytes.Equal(derived.mac, derived.all[32:64]) ||
			!bytes.Equal(derived.verifier, derived.all[64:66]) || len(derived.all) != 66 {
			t.Errorf("%s: the keys are not split 32, 32, 2", v.name)
		}
	}
	// AE-2 fixes the count at 1000.
	fixed, err := deriveKeys("password", []byte("salt"))
	if err != nil {
		t.Fatal(err)
	}
	at, err := deriveKeysAt("password", []byte("salt"), 1000)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(fixed.all, at.all) {
		t.Error("deriveKeys does not use 1000 iterations")
	}
}

// TestCounterKnownAnswer checks the keystream: AES-256 (the FIPS-197
// vector), a first counter block of 1 in little-endian order, and the
// carry from each byte to the next one up - the opposite of the standard
// library's big-endian CTR.
func TestCounterKnownAnswer(t *testing.T) {
	t.Parallel()
	key, _ := hex.DecodeString("000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f")
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := hex.DecodeString("00112233445566778899aabbccddeeff")
	var out [16]byte
	block.Encrypt(out[:], plain)
	if got := hex.EncodeToString(out[:]); got != "8ea2b7ca516745bfeafc49904b496089" {
		t.Fatalf("AES-256 of the FIPS-197 vector = %s", got)
	}

	const blocks = 65537
	stream := make([]byte, blocks*16)
	newLECTR(block).XORKeyStream(stream, stream)
	keystreamBlock := func(counter ...byte) []byte {
		var in, out [16]byte
		copy(in[:], counter)
		block.Encrypt(out[:], in[:])
		return out[:]
	}
	for _, c := range []struct {
		index   int
		counter []byte
	}{
		{0, []byte{1}},
		{1, []byte{2}},
		{254, []byte{0xff}},
		{255, []byte{0x00, 0x01}},
		{256, []byte{0x01, 0x01}},
		{65535, []byte{0x00, 0x00, 0x01}},
		{65536, []byte{0x01, 0x00, 0x01}},
	} {
		if got := stream[c.index*16 : c.index*16+16]; !bytes.Equal(got, keystreamBlock(c.counter...)) {
			t.Errorf("keystream block %d is not AES of the counter % x", c.index, c.counter)
		}
	}

	// Any split of the input gives the same keystream.
	split := make([]byte, len(stream))
	ctr := newLECTR(block)
	for i, size := 0, 1; i < len(split); i, size = i+size, size%37+1 {
		end := min(i+size, len(split))
		ctr.XORKeyStream(split[i:end], split[i:end])
	}
	if !bytes.Equal(split, stream) {
		t.Error("the keystream depends on how the input is split")
	}
}

// TestSealGolden pins the bytes of one archive sealed with a fixed salt: a
// change of the format shows here first. The expected digest was made by
// this sealer and checked by the reader of reader_test.go; real 7-Zip opens
// the same archive in the integration test.
func TestSealGolden(t *testing.T) {
	t.Parallel()
	salt, _ := hex.DecodeString("000102030405060708090a0b0c0d0e0f")
	var out bytes.Buffer
	info, err := seal(context.Background(), &out, ports.ArchiveEntry{Name: "report.txt", Modified: modified}, oneTime, salt,
		strings.NewReader("CactusFS seals this file.\n"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size != 26 || info.ArchiveSize != int64(out.Len()) {
		t.Errorf("info = %+v for %d bytes written", info, out.Len())
	}
	got, err := openAE2(out.Bytes(), oneTime)
	if err != nil {
		t.Fatal(err)
	}
	if string(got.body) != "CactusFS seals this file.\n" || got.name != "report.txt" {
		t.Errorf("read back %q as %q", got.body, got.name)
	}
	// 2026-12-19 15:04:06 UTC as MS-DOS writes it.
	if got.modifiedDate != (2026-1980)<<9|12<<5|19 || got.modifiedTime != 15<<11|4<<5|3 {
		t.Errorf("modified %#x %#x", got.modifiedDate, got.modifiedTime)
	}
	sum := sha256.Sum256(out.Bytes())
	if digest := hex.EncodeToString(sum[:]); digest != goldenDigest {
		t.Errorf("the archive's SHA-256 is %s, want %s:\n%s", digest, goldenDigest, hex.Dump(out.Bytes()))
	}
}

// goldenDigest is the SHA-256 of TestSealGolden's archive.
const goldenDigest = "d72d36f13f805dc725a272d52e3f30504bae07d52aae4968906518c3cbd78889"

// TestSealOpensWithAnotherReader seals bodies of several shapes and reads
// them back with the reader written from the specification; a wrong
// password and a changed byte are refused.
func TestSealOpensWithAnotherReader(t *testing.T) {
	t.Parallel()
	random := noise(300_000)
	for name, body := range map[string][]byte{
		"empty":                {},
		"one byte":             {'x'},
		"one block of AES":     bytes.Repeat([]byte{'a'}, 16),
		"text":                 []byte(strings.Repeat("Secure object storage. ", 5000)),
		"incompressible bytes": random,
		"more than a block":    bytes.Repeat([]byte("0123456789abcdef"), (blockBytes/16)*3+5),
	} {
		archive, info := sealBytes(t, ports.ArchiveEntry{Name: "file.bin", Modified: modified}, oneTime, body)
		if info.Size != int64(len(body)) || info.ArchiveSize != int64(len(archive)) {
			t.Errorf("%s: info %+v, body %d, archive %d", name, info, len(body), len(archive))
		}
		got, err := openAE2(archive, oneTime)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if !bytes.Equal(got.body, body) || got.zip64 {
			t.Errorf("%s: the body read back differs (zip64 %v)", name, got.zip64)
		}
		if bytes.Contains(archive, body) && len(body) > 32 {
			t.Errorf("%s: the body is in the archive in the clear", name)
		}
		if _, err := openAE2(archive, "7K2QD-M9X4P-HB6RT-1VZ8D"); !errors.Is(err, errWrongPassword) && !errors.Is(err, errBadTag) {
			t.Errorf("%s: a wrong password: %v", name, err)
		}
	}

	archive, _ := sealBytes(t, ports.ArchiveEntry{Name: "file.bin"}, oneTime, []byte(strings.Repeat("tamper ", 200)))
	for _, at := range []int{0, 17, 20, 40} {
		changed := bytes.Clone(archive)
		offset := dataOffset("file.bin")
		changed[offset+at] ^= 0x01
		if _, err := openAE2(changed, oneTime); err == nil {
			t.Errorf("a byte changed at %d of the data was not noticed", at)
		}
	}
}

// dataOffset is where the data of an archive's one entry, named name,
// begins: after the local header's 30 bytes, the name and the 11-byte AES
// extra field.
func dataOffset(name string) int {
	return 30 + len(name) + 11
}

// TestEachSealHasItsOwnSalt: two archives of one body under one password
// differ from the salt on.
func TestEachSealHasItsOwnSalt(t *testing.T) {
	t.Parallel()
	a, _ := sealBytes(t, ports.ArchiveEntry{Name: "same.txt"}, oneTime, []byte("same"))
	b, _ := sealBytes(t, ports.ArchiveEntry{Name: "same.txt"}, oneTime, []byte("same"))
	offset := dataOffset("same.txt")
	if bytes.Equal(a[offset:offset+16], b[offset:offset+16]) {
		t.Error("two seals used the same salt")
	}
}

// TestSealRefuses: a name that is not one portable segment and a password
// outside the bounds are refused before anything is written.
func TestSealRefuses(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		entry    ports.ArchiveEntry
		password string
	}{
		"a path":                  {ports.ArchiveEntry{Name: "a/b.txt"}, oneTime},
		"a parent":                {ports.ArchiveEntry{Name: ".."}, oneTime},
		"a Windows device":        {ports.ArchiveEntry{Name: "CON.txt"}, oneTime},
		"a backslash":             {ports.ArchiveEntry{Name: `a\b.txt`}, oneTime},
		"no name":                 {ports.ArchiveEntry{}, oneTime},
		"a short password":        {ports.ArchiveEntry{Name: "a.txt"}, "short"},
		"a long password":         {ports.ArchiveEntry{Name: "a.txt"}, strings.Repeat("x", MaxPasswordBytes+1)},
		"a password with newline": {ports.ArchiveEntry{Name: "a.txt"}, "abcdefgh\n"},
		"a password not ASCII":    {ports.ArchiveEntry{Name: "a.txt"}, "pässwörd-long"},
	} {
		var out bytes.Buffer
		_, err := New(nil).Seal(context.Background(), &out, c.entry, c.password, strings.NewReader("x"))
		if !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("%s: Seal = %v, want invalid", name, err)
		}
		if out.Len() != 0 {
			t.Errorf("%s: %d bytes written before the refusal", name, out.Len())
		}
	}
}

// TestSealStopsWhenAsked: a cancelled context, a body that fails, a
// destination that fails and a random source that fails end the seal with
// an error.
func TestSealStopsWhenAsked(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := New(nil).Seal(ctx, io.Discard, ports.ArchiveEntry{Name: "a.txt"}, oneTime, strings.NewReader("x")); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	broken := errors.New("broken")
	if _, err := New(nil).Seal(context.Background(), io.Discard, ports.ArchiveEntry{Name: "a.txt"}, oneTime, io.MultiReader(strings.NewReader("x"), failingReader{broken})); !errors.Is(err, broken) {
		t.Errorf("a failing body: %v", err)
	}
	if _, err := New(nil).Seal(context.Background(), failingWriter{broken}, ports.ArchiveEntry{Name: "a.txt"}, oneTime, strings.NewReader("x")); !errors.Is(err, broken) {
		t.Errorf("a failing destination: %v", err)
	}
	if _, err := New(failingReader{broken}).Seal(context.Background(), io.Discard, ports.ArchiveEntry{Name: "a.txt"}, oneTime, strings.NewReader("x")); !errors.Is(err, broken) {
		t.Errorf("a failing random source: %v", err)
	}
	// A destination that fails once the data is being written.
	late := &lateWriter{after: 200, err: broken}
	body := noise(300_000)
	if _, err := New(nil).Seal(context.Background(), late, ports.ArchiveEntry{Name: "a.txt"}, oneTime, bytes.NewReader(body)); !errors.Is(err, broken) {
		t.Errorf("a destination that fails late: %v", err)
	}
}

// noise returns n bytes that do not compress, the same at every run: the
// output of SplitMix64 (gosec refuses math/rand).
func noise(n int) []byte {
	out := make([]byte, 0, n+8)
	state := uint64(0x9e3779b97f4a7c15)
	for len(out) < n {
		state += 0x9e3779b97f4a7c15
		z := state
		z = (z ^ z>>30) * 0xbf58476d1ce4e5b9
		z = (z ^ z>>27) * 0x94d049bb133111eb
		out = binary.LittleEndian.AppendUint64(out, z^z>>31)
	}
	return out[:n]
}

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

type failingWriter struct{ err error }

func (f failingWriter) Write([]byte) (int, error) { return 0, f.err }

type lateWriter struct {
	after int
	err   error
}

func (l *lateWriter) Write(p []byte) (int, error) {
	if l.after <= 0 {
		return 0, l.err
	}
	l.after -= len(p)
	return len(p), nil
}

// TestDOSTime: the archive's time is held to the years MS-DOS can write.
func TestDOSTime(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		at         time.Time
		date, time uint16
	}{
		{time.Time{}, 0<<9 | 1<<5 | 1, 0},
		{time.Date(1979, 12, 31, 23, 59, 59, 0, time.UTC), 0<<9 | 1<<5 | 1, 0},
		{time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC), 127<<9 | 12<<5 | 31, 23<<11 | 59<<5 | 29},
		{time.Date(2026, 12, 19, 17, 4, 7, 0, time.FixedZone("SAST", 2*3600)), 46<<9 | 12<<5 | 19, 15<<11 | 4<<5 | 3},
	} {
		date, clock := dosTime(c.at)
		if date != c.date || clock != c.time {
			t.Errorf("dosTime(%v) = %#x %#x, want %#x %#x", c.at, date, clock, c.date, c.time)
		}
	}
	if field16(-1) != 0 || field16(1<<16) != 0 || field32(1<<32) != 0xffffffff || counted64(1<<63) != 1<<63-1 {
		t.Error("a field out of range is not held")
	}
}
