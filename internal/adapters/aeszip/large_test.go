package aeszip

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"runtime"
	"testing"

	"github.com/albievan/cactusfs/internal/ports"
)

// TestSealStreamsLargeBodies seals 192 MiB of zeroes - three times the
// bound the heap is held to - and reads it back: the body is streamed,
// never whole in memory. A body of more than 4 GiB, which needs zip64, is
// sealed and opened by 7-Zip in the integration test; Deflate at level 9
// takes minutes over it with the race detector on.
func TestSealStreamsLargeBodies(t *testing.T) {
	t.Parallel()
	const size = 192 << 20
	const heapBound = 64 << 20
	out := &sampledBuffer{}
	info, err := New(nil).Seal(context.Background(), out, ports.ArchiveEntry{Name: "zeroes.bin", Modified: modified}, oneTime,
		io.LimitReader(zeroes{}, size))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size != size || info.ArchiveSize != int64(out.Len()) {
		t.Fatalf("info %+v, archive %d bytes", info, out.Len())
	}
	if out.peak > heapBound {
		t.Errorf("the heap reached %d MiB while sealing, more than %d MiB", out.peak>>20, heapBound>>20)
	}
	read := &zeroCounter{}
	got, err := openAE2To(out.Bytes(), oneTime, read)
	if err != nil {
		t.Fatal(err)
	}
	if got.size != size || got.zip64 {
		t.Errorf("the directory says %d bytes, zip64 %v", got.size, got.zip64)
	}
	if read.n != size || read.other {
		t.Errorf("read back %d bytes, a byte not zero: %v", read.n, read.other)
	}
}

// TestSizesOver4GiBAreZip64: the sizes setSizes puts in the header after
// the data reach the data descriptor in 64 bits and the central directory
// in a zip64 extra field, as archive/zip writes them for an entry of more
// than 4 GiB. The data written is a stand-in; the sizes are those of a
// 5 GiB file.
func TestSizesOver4GiBAreZip64(t *testing.T) {
	t.Parallel()
	const size, compressed = 5 << 30, 5<<30 + 28
	var out bytes.Buffer
	archive := zip.NewWriter(&out)
	header := newHeader(ports.ArchiveEntry{Name: "big.bin", Modified: modified})
	raw, err := archive.CreateRaw(header)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Write([]byte("stand-in")); err != nil {
		t.Fatal(err)
	}
	setSizes(header, compressed, size)
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	data := out.Bytes()
	descriptor := data[30+len("big.bin")+11+len("stand-in"):]
	if binary.LittleEndian.Uint32(descriptor) != 0x08074b50 || binary.LittleEndian.Uint32(descriptor[4:]) != 0 ||
		binary.LittleEndian.Uint64(descriptor[8:]) != compressed || binary.LittleEndian.Uint64(descriptor[16:]) != size {
		t.Errorf("the data descriptor is not the 64-bit one of the sizes: % x", descriptor[:24])
	}
	central := descriptor[24:]
	if binary.LittleEndian.Uint32(central) != 0x02014b50 {
		t.Fatalf("no central directory after the 64-bit descriptor: % x", central[:4])
	}
	if binary.LittleEndian.Uint32(central[20:]) != 0xffffffff || binary.LittleEndian.Uint32(central[24:]) != 0xffffffff {
		t.Error("the central directory's 32-bit sizes are not 0xffffffff")
	}
	if v := binary.LittleEndian.Uint16(central[6:]); v != versionAES {
		t.Errorf("the central directory needs version %d, want %d", v, versionAES)
	}
	nameLen, extraLen := int(binary.LittleEndian.Uint16(central[28:])), int(binary.LittleEndian.Uint16(central[30:]))
	extra := central[46+nameLen : 46+nameLen+extraLen]
	zip64, ok := findExtra(extra, 0x0001)
	if !ok || len(zip64) != 16 || binary.LittleEndian.Uint64(zip64) != size || binary.LittleEndian.Uint64(zip64[8:]) != compressed {
		t.Errorf("the zip64 extra field is % x", zip64)
	}
	if _, ok := findExtra(extra, 0x9901); !ok {
		t.Error("the AES extra field is lost")
	}
}

// zeroes reads as an endless run of zero bytes.
type zeroes struct{}

func (zeroes) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// sampledBuffer is a bytes.Buffer that samples the heap every 64 writes.
type sampledBuffer struct {
	bytes.Buffer
	writes int
	peak   uint64
}

func (s *sampledBuffer) Write(p []byte) (int, error) {
	if s.writes%64 == 0 {
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		s.peak = max(s.peak, stats.HeapInuse)
	}
	s.writes++
	return s.Buffer.Write(p)
}

// zeroCounter counts the bytes written to it and notes one that is not 0.
type zeroCounter struct {
	n     int64
	other bool
	zero  [64 << 10]byte
}

func (z *zeroCounter) Write(p []byte) (int, error) {
	z.n += int64(len(p))
	for rest := p; len(rest) > 0 && !z.other; {
		n := min(len(rest), len(z.zero))
		z.other = !bytes.Equal(rest[:n], z.zero[:n])
		rest = rest[n:]
	}
	return len(p), nil
}
