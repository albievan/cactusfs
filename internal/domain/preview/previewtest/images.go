package previewtest

import (
	"bytes"
	"encoding/binary"
	"math"
)

// u32 is n as 32 bits, held within them: the sizes and offsets of a test's
// files are small.
func u32(n int) uint32 {
	return uint32(max(0, min(n, math.MaxUint32)))
}

// u16 is n as 16 bits, held within them.
func u16(n int) uint16 {
	return uint16(max(0, min(n, math.MaxUint16)))
}

// The headers of the kinds of the amendment of 2026-12-24 to ADR-0028 and of
// ADR-0055 - BMP, ICO, AVIF, HEIC and TIFF - made by code: what their first
// bytes say of them, true or not.

// BMPHeader is the file header and a Windows information header (40 bytes)
// of a bitmap of the size given, 24 bits a pixel, and no pixels; topDown
// writes the height negative, as a bitmap whose rows run from the top down.
func BMPHeader(width, height uint32, topDown bool) []byte {
	if topDown {
		height = ^height + 1
	}
	b := []byte("BM")
	b = binary.LittleEndian.AppendUint32(b, 54)
	b = append(b, 0, 0, 0, 0)
	b = binary.LittleEndian.AppendUint32(b, 54)
	b = binary.LittleEndian.AppendUint32(b, 40)
	b = binary.LittleEndian.AppendUint32(b, width)
	b = binary.LittleEndian.AppendUint32(b, height)
	b = binary.LittleEndian.AppendUint16(b, 1)
	b = binary.LittleEndian.AppendUint16(b, 24)
	return append(b, make([]byte, 24)...)
}

// ICOImage is an image of an icon: what its directory entry says of its
// size (0 meaning 256), and its bytes.
type ICOImage struct {
	Width, Height byte
	Data          []byte
}

// ICO is an icon of the images given, each at the offset its entry names,
// one after the other past the directory.
func ICO(images ...ICOImage) []byte {
	b := []byte{0, 0, 1, 0}
	b = binary.LittleEndian.AppendUint16(b, u16(len(images)))
	offset := 6 + 16*len(images)
	for _, image := range images {
		b = append(b, image.Width, image.Height, 0, 0)
		b = binary.LittleEndian.AppendUint16(b, 1)
		b = binary.LittleEndian.AppendUint16(b, 32)
		b = binary.LittleEndian.AppendUint32(b, u32(len(image.Data)))
		b = binary.LittleEndian.AppendUint32(b, u32(offset))
		offset += len(image.Data)
	}
	for _, image := range images {
		b = append(b, image.Data...)
	}
	return b
}

// ICOBitmap is the information header of a bitmap of an icon: its height
// counts its mask as well, twice the image's.
func ICOBitmap(width, height uint32) []byte {
	b := binary.LittleEndian.AppendUint32(nil, 40)
	b = binary.LittleEndian.AppendUint32(b, width)
	b = binary.LittleEndian.AppendUint32(b, 2*height)
	b = binary.LittleEndian.AppendUint16(b, 1)
	b = binary.LittleEndian.AppendUint16(b, 32)
	return append(b, make([]byte, 24)...)
}

// isoBox is a box of an ISO base media file of the type and contents given.
func isoBox(kind string, parts ...[]byte) []byte {
	body := bytes.Join(parts, nil)
	b := binary.BigEndian.AppendUint32(nil, u32(8+len(body)))
	b = append(b, kind...)
	return append(b, body...)
}

// fullIsoBox is a full box: version 0 and no flags before its contents.
func fullIsoBox(kind string, parts ...[]byte) []byte {
	return isoBox(kind, append([][]byte{{0, 0, 0, 0}}, parts...)...)
}

// ISOImage is the beginning of an ISO base media file of the brands given -
// the first the major brand - whose items are of the types given, each
// with an image spatial extent of one of the sizes given: what an AVIF
// ("avif", "av01") or an HEIC ("heic", "hvc1") begins with, and no image
// data.
func ISOImage(brands []string, itemType string, sizes ...[2]uint32) []byte {
	ftyp := []byte(brands[0])
	ftyp = append(ftyp, 0, 0, 0, 0)
	for _, brand := range brands {
		ftyp = append(ftyp, brand...)
	}
	var infe, ispe [][]byte
	for i := range max(1, len(sizes)) {
		entry := []byte{2, 0, 0, 0}
		entry = binary.BigEndian.AppendUint16(entry, u16(i+1))
		entry = append(entry, 0, 0)
		entry = append(entry, itemType...)
		infe = append(infe, isoBox("infe", entry, []byte{0}))
	}
	for _, size := range sizes {
		ispe = append(ispe, fullIsoBox("ispe", binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, size[0]), size[1])))
	}
	count := binary.BigEndian.AppendUint16(nil, u16(len(infe)))
	meta := fullIsoBox("meta",
		fullIsoBox("hdlr", make([]byte, 4), []byte("pict"), make([]byte, 13)),
		fullIsoBox("pitm", []byte{0, 1}),
		fullIsoBox("iinf", append([][]byte{count}, infe...)...),
		isoBox("iprp", isoBox("ipco", ispe...)),
	)
	return append(isoBox("ftyp", ftyp), meta...)
}

// AVIFHeader is the beginning of an AVIF of the size given.
func AVIFHeader(width, height uint32) []byte {
	return ISOImage([]string{"avif", "mif1", "miaf"}, "av01", [2]uint32{width, height})
}

// HEICHeader is the beginning of an HEIC of the size given.
func HEICHeader(width, height uint32) []byte {
	return ISOImage([]string{"heic", "mif1"}, "hvc1", [2]uint32{width, height})
}

// TIFFEntry is an entry of the image file directory TIFF writes: a tag,
// its type (3 SHORT, 4 LONG, or any other), its count, and its value - or,
// for values that do not fit in four bytes, their offset.
type TIFFEntry struct {
	Tag, Type    uint16
	Count, Value uint32
}

// TIFF is the header of a TIFF, its first image file directory at byte 8
// holding the entries given, and then next as the offset of the next
// directory; after it, extra bytes (values an entry points at).
func TIFF(bigEndian bool, next uint32, extra []byte, entries ...TIFFEntry) []byte {
	var order binary.AppendByteOrder = binary.LittleEndian
	b := []byte("II*\x00")
	if bigEndian {
		order = binary.BigEndian
		b = []byte("MM\x00*")
	}
	b = order.AppendUint32(b, 8)
	b = order.AppendUint16(b, u16(len(entries)))
	for _, e := range entries {
		b = order.AppendUint16(b, e.Tag)
		b = order.AppendUint16(b, e.Type)
		b = order.AppendUint32(b, e.Count)
		if e.Type == 3 && e.Count == 1 {
			b = order.AppendUint16(b, u16(int(e.Value)))
			b = append(b, 0, 0)
			continue
		}
		b = order.AppendUint32(b, e.Value)
	}
	b = order.AppendUint32(b, next)
	return append(b, extra...)
}

// TIFFHeader is the header of a TIFF of width × height pixels of the
// compression given - one 8-bit sample a pixel, in one strip, as a TIFF
// that says no more is - its first directory pointing at next.
func TIFFHeader(bigEndian bool, width, height uint32, compression uint16, next uint32) []byte {
	return TIFF(bigEndian, next, nil,
		TIFFEntry{Tag: 256, Type: 4, Count: 1, Value: width},
		TIFFEntry{Tag: 257, Type: 4, Count: 1, Value: height},
		TIFFEntry{Tag: 259, Type: 3, Count: 1, Value: uint32(compression)},
	)
}
