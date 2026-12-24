package preview

import (
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/albievan/cactusfs/internal/domain"
)

// The kinds of the amendment of 2026-12-24 to ADR-0028 - BMP, ICO, AVIF and
// HEIC, drawn by the viewer's browser - and TIFF, converted on the server
// (ADR-0055): their signatures and the sizes their headers say, read from
// the first bytes alone and never trusted past them.

// bmpHeaderSizes are the sizes of the information headers a bitmap may
// have, from the core header of OS/2 to the fifth version of Windows'.
var bmpHeaderSizes = []uint32{12, 40, 52, 56, 64, 108, 124}

// isBMP reports whether head begins a bitmap: "BM", then the size of the
// file and the offset of its pixels, then an information header of a size
// a bitmap has. "BM" alone is too short a signature to tell anything by.
func isBMP(head []byte) bool {
	return len(head) >= 18 && has(head, signatureBMP) && slices.Contains(bmpHeaderSizes, binary.LittleEndian.Uint32(head[14:18]))
}

// bmpBounds reads the width and height of a bitmap's information header: of
// 16 bits in the core header, of 32 bits and signed in the others, a
// negative height meaning that the rows run from the top down.
func bmpBounds(head []byte) (Bounds, bool) {
	if signature(head) != KindBMP {
		return Bounds{}, false
	}
	return dibBounds(head[14:], false)
}

// dibBounds reads the size an information header of a bitmap says; halved
// says that it is a bitmap of an icon, whose height counts its mask as well.
func dibBounds(dib []byte, halved bool) (Bounds, bool) {
	if len(dib) < 4 {
		return Bounds{}, false
	}
	size := binary.LittleEndian.Uint32(dib[0:4])
	if size == 12 {
		if len(dib) < 8 || halved {
			return Bounds{}, false
		}
		return Bounds{Width: uint32(binary.LittleEndian.Uint16(dib[4:6])), Height: uint32(binary.LittleEndian.Uint16(dib[6:8]))}, true
	}
	if !slices.Contains(bmpHeaderSizes, size) || len(dib) < 12 {
		return Bounds{}, false
	}
	// Signed, of 32 bits: a negative width is no width, a negative height
	// one whose rows run from the top down.
	width, height := binary.LittleEndian.Uint32(dib[4:8]), binary.LittleEndian.Uint32(dib[8:12])
	if width&0x8000_0000 != 0 {
		return Bounds{}, false
	}
	if height&0x8000_0000 != 0 {
		height = ^height + 1
	}
	if halved {
		height /= 2
	}
	return Bounds{Width: width, Height: height}, width > 0 && height > 0
}

// isICO reports whether head begins an icon: its signature, at least one
// image in its directory, and a first entry whose reserved byte is 0 and
// whose colour planes are 0 or 1. "\x00\x00\x01\x00" alone is also the
// size of a box of 256 bytes, which begins many an MP4.
func isICO(head []byte) bool {
	if len(head) < icoHeaderSize+icoEntrySize || !has(head, signatureICO) || binary.LittleEndian.Uint16(head[4:6]) == 0 {
		return false
	}
	entry := head[icoHeaderSize:]
	return entry[3] == 0 && binary.LittleEndian.Uint16(entry[4:6]) <= 1
}

// The sizes of an icon's parts.
const (
	icoHeaderSize = 6
	icoEntrySize  = 16
)

// icoBounds judges every image of an icon: its directory, whose sizes are
// at most 256 (0 meaning 256), and each image by its own header - a PNG's,
// or the information header of a bitmap - which may claim another size
// than the directory does. The whole directory, and the header of every
// image, must be within head. It returns the largest image.
func icoBounds(head []byte) (Bounds, error) {
	if signature(head) != KindICO {
		return withinBounds(Bounds{}, false, len(head), MaxImagePixels)
	}
	count := int(binary.LittleEndian.Uint16(head[4:6]))
	if icoHeaderSize+count*icoEntrySize > len(head) {
		return withinBounds(Bounds{}, false, len(head), MaxImagePixels)
	}
	var largest Bounds
	for i := range count {
		entry := head[icoHeaderSize+i*icoEntrySize:]
		offset := uint64(binary.LittleEndian.Uint32(entry[12:16]))
		if offset >= uint64(len(head)) {
			return withinBounds(Bounds{}, false, len(head), MaxImagePixels)
		}
		image := head[offset:]
		var (
			b  Bounds
			ok bool
		)
		if has(image, signaturePNG) {
			b, ok = pngBounds(image)
		} else {
			b, ok = dibBounds(image, true)
		}
		judged, err := withinBounds(b, ok, len(head), MaxImagePixels)
		if err != nil {
			return judged, fmt.Errorf("image %d of the icon: %w", i+1, err)
		}
		if uint64(b.Width)*uint64(b.Height) > uint64(largest.Width)*uint64(largest.Height) {
			largest = b
		}
	}
	return largest, nil
}

// box is a box of an ISO base media file: its type and what it holds.
type box struct {
	kind string
	data []byte
}

// boxes reads the boxes that b holds, one after the other, as far as they
// are within b; a box whose size says it reaches past b is cut to b. whole
// is false when a size is malformed - smaller than its own header.
func boxes(b []byte) (found []box, whole bool) {
	for len(b) >= 8 {
		size := uint64(binary.BigEndian.Uint32(b[0:4]))
		kind := string(b[4:8])
		header := uint64(8)
		switch size {
		case 0:
			size = uint64(len(b))
		case 1:
			if len(b) < 16 {
				return found, false
			}
			size, header = binary.BigEndian.Uint64(b[8:16]), 16
		}
		if size < header {
			return found, false
		}
		end := min(size, uint64(len(b)))
		found = append(found, box{kind: kind, data: b[header:end]})
		b = b[end:]
	}
	return found, true
}

// child returns what the first box of a kind among those b holds holds.
func child(b []byte, kind string) ([]byte, bool) {
	found, _ := boxes(b)
	for _, one := range found {
		if one.kind == kind {
			return one.data, true
		}
	}
	return nil, false
}

// fullBox returns what a full box holds past its version and flags.
func fullBox(b []byte) ([]byte, bool) {
	if len(b) < 4 {
		return nil, false
	}
	return b[4:], true
}

// The brands of an ISO base media file that make it an AVIF or an HEIC, and
// those of a still image of any coding, which its items then say.
var (
	avifBrands  = []string{"avif", "avis"}
	heicBrands  = []string{"heic", "heix", "heim", "heis", "hevc", "hevx"}
	stillBrands = []string{"mif1", "msf1"}
)

// isoBMFFKind names the kind of an ISO base media file by the brands of its
// first box, "ftyp" - AVIF before HEIC, where both are named - and, for a
// file whose brands name only a still image, by the types of its items: an
// AV1 item makes it an AVIF, an HEVC one an HEIC. Anything else is "".
func isoBMFFKind(head []byte) Kind {
	if len(head) < 16 || string(head[4:8]) != "ftyp" {
		return ""
	}
	found, _ := boxes(head)
	if len(found) == 0 || found[0].kind != "ftyp" || len(found[0].data) < 8 {
		return ""
	}
	ftyp := found[0].data
	brands := []string{string(ftyp[0:4])}
	for at := 8; at+4 <= len(ftyp); at += 4 {
		brands = append(brands, string(ftyp[at:at+4]))
	}
	named := func(of []string) bool {
		return slices.ContainsFunc(brands, func(brand string) bool { return slices.Contains(of, brand) })
	}
	switch {
	case named(avifBrands):
		return KindAVIF
	case named(heicBrands):
		return KindHEIC
	case !named(stillBrands):
		return ""
	}
	types := itemTypes(head)
	switch {
	case slices.Contains(types, "av01"):
		return KindAVIF
	case slices.Contains(types, "hvc1"):
		return KindHEIC
	}
	return ""
}

// itemTypes reads the types of the items of an ISO base media file: those
// its "meta" box lists in "iinf", of item information entries of version 2
// or 3, which carry a type.
func itemTypes(head []byte) []string {
	meta, ok := child(head, "meta")
	if !ok {
		return nil
	}
	if meta, ok = fullBox(meta); !ok {
		return nil
	}
	iinf, ok := child(meta, "iinf")
	if !ok {
		return nil
	}
	// The version, the flags, and the number of entries: of 16 bits in
	// version 0, of 32 in the others.
	skip := 6
	if len(iinf) > 0 && iinf[0] != 0 {
		skip = 8
	}
	if len(iinf) < skip {
		return nil
	}
	found, _ := boxes(iinf[skip:])
	var types []string
	for _, one := range found {
		if one.kind != "infe" || len(one.data) < 4 {
			continue
		}
		var at int
		switch one.data[0] {
		case 2:
			at = 4 + 2 + 2 // version and flags, item ID, protection index
		case 3:
			at = 4 + 4 + 2
		default:
			continue
		}
		if at+4 <= len(one.data) {
			types = append(types, string(one.data[at:at+4]))
		}
	}
	return types
}

// isoBMFFBounds reads the sizes the image spatial extents ("ispe") of an
// AVIF or an HEIC say, among the properties of its items ("meta", "iprp",
// "ipco"), and returns the largest width and height among them: the
// primary item's - the canvas of a grid - and every tile's and thumbnail's
// besides, so that no image of the file a browser may decode is larger
// than what is judged.
func isoBMFFBounds(kind Kind, head []byte) (Bounds, bool) {
	if signature(head) != kind {
		return Bounds{}, false
	}
	meta, ok := child(head, "meta")
	if !ok {
		return Bounds{}, false
	}
	if meta, ok = fullBox(meta); !ok {
		return Bounds{}, false
	}
	iprp, ok := child(meta, "iprp")
	if !ok {
		return Bounds{}, false
	}
	ipco, ok := child(iprp, "ipco")
	if !ok {
		return Bounds{}, false
	}
	properties, whole := boxes(ipco)
	if !whole {
		return Bounds{}, false
	}
	var largest Bounds
	seen := false
	for _, property := range properties {
		if property.kind != "ispe" {
			continue
		}
		extent, ok := fullBox(property.data)
		if !ok || len(extent) < 8 {
			return Bounds{}, false
		}
		b := Bounds{Width: binary.BigEndian.Uint32(extent[0:4]), Height: binary.BigEndian.Uint32(extent[4:8])}
		if b.Width == 0 || b.Height == 0 {
			return Bounds{}, false
		}
		seen = true
		largest.Width = max(largest.Width, b.Width)
		largest.Height = max(largest.Height, b.Height)
	}
	return largest, seen
}

// The tags and types of a TIFF's image file directory that tiffBounds reads.
const (
	tiffTagWidth           = 256
	tiffTagHeight          = 257
	tiffTagBitsPerSample   = 258
	tiffTagCompression     = 259
	tiffTagSamplesPerPixel = 277
	tiffTagRowsPerStrip    = 278
	tiffTagTileWidth       = 322
	tiffTagTileLength      = 323
	tiffTypeShort          = 3
	tiffTypeLong           = 4
	tiffEntrySize          = 12
)

// The bounds of the blocks - strips or tiles - of a TIFF converted
// (ADR-0055): each is read through a decompressor of its own, so that tiles
// of a few pixels would hold the conversion for seconds.
const (
	// MinTIFFTileSide is the smallest side of a tile converted.
	MinTIFFTileSide = 64
	// MaxTIFFBlocks is the most strips or tiles a TIFF converted has: as
	// many as the tallest image has rows.
	MaxTIFFBlocks = MaxImageSide
)

// MaxConversionMemory is the most memory a conversion of a TIFF may hold
// at once besides its input (ADR-0055 "As built"), as TIFFMemory reckons
// it. With one conversion on a node, it and the input of at most
// MaxConvertedSize are what a node gives conversions. It bounds the live
// heap a conversion holds; what the process takes from the system may be
// up to about twice it under the Go runtime's default GOGC of 100, before
// the collector returns the garbage.
const MaxConversionMemory = 256 << 20

// TIFFCompressions are the compressions of a TIFF a preview converts: none,
// CCITT Group 3 and Group 4 fax, LZW, Deflate (in both its codes) and
// PackBits - those the decoder reads. JPEG (6, 7) and every other is
// refused before a decode is tried (ADR-0055).
func TIFFCompressions() []uint32 {
	return []uint32{1, 3, 4, 5, 8, 32946, 32773}
}

// TIFFBounds judges a whole TIFF before it is converted (ADR-0055): the
// first image file directory, wherever in the file it lies - its size,
// compression, samples and blocks - and the memory its conversion would
// take (TIFFMemory) against MaxConversionMemory. It refuses what ImageBounds
// refuses of a TIFF, and does not stop at BoundsHeadSize bytes: a TIFF often
// keeps its directory after its pixels.
func TIFFBounds(data []byte) (Bounds, error) {
	return tiffBounds(data)
}

// TIFFMemory is the most memory, in bytes, a conversion of a TIFF of the
// size, samples and blocks given holds at once, garbage aside (ADR-0055 "As
// built"):
//
//   - the decoded image, at its bytes a pixel: 1, 2 for 16-bit samples, 4
//     with two or more samples and 8 for those of 16 bits - samples being
//     the more of SamplesPerPixel and the values of BitsPerSample, since
//     the decoder builds a colour image from the latter alone;
//   - the buffer one block - a strip or a tile - is decompressed into,
//     which the decoder bounds at 8 bytes a pixel of the block whatever the
//     samples say (a block of 1-bit pixels may inflate to it), and which
//     grows by doubling: 32 bytes a pixel of the block;
//   - the PNG, written once to count it and then into a buffer of that
//     length: at most the image's bytes, a byte a row and a sixty-fourth;
//   - 4 MiB for the decompressors and the encoder.
func TIFFMemory(b Bounds, bitsPerSample, samplesPerPixel, blockWidth, blockHeight uint32) uint64 {
	pixel := uint64(1)
	if samplesPerPixel >= 2 {
		pixel = 4
	}
	if bitsPerSample > 8 {
		pixel *= 2
	}
	image := uint64(b.Width) * uint64(b.Height) * pixel
	block := uint64(blockWidth) * uint64(blockHeight) * 32
	return image + block + image + uint64(b.Height) + image/64 + 4<<20
}

// tiffBounds reads the first image file directory of a TIFF - the image a
// preview converts - and judges it against MaxConvertedPixels and
// MaxConversionMemory: its pixels are held by the gateway. The directory
// must be whole within head; no directory after it is followed, so that a
// loop of directories is never walked. A size that is not there, a tag read
// that says more or less than one value (BitsPerSample aside), a
// compression that is not converted, tiles smaller than MinTIFFTileSide or
// more than MaxTIFFBlocks blocks wrap domain.ErrNotPreviewable.
func tiffBounds(head []byte) (Bounds, error) {
	notRead := func() (Bounds, error) { return withinBounds(Bounds{}, false, len(head), MaxConvertedPixels) }
	if signature(head) != KindTIFF || len(head) < 8 {
		return notRead()
	}
	var order binary.ByteOrder = binary.LittleEndian
	if head[0] == 'M' {
		order = binary.BigEndian
	}
	ifd := uint64(order.Uint32(head[4:8]))
	if ifd < 8 || ifd+2 > uint64(len(head)) {
		return notRead()
	}
	count := uint64(order.Uint16(head[ifd : ifd+2]))
	if ifd+2+count*tiffEntrySize > uint64(len(head)) {
		return notRead()
	}
	refused := func(why string) (Bounds, error) {
		return Bounds{}, fmt.Errorf("%w: the TIFF %s, which a preview does not convert", domain.ErrNotPreviewable, why)
	}
	var (
		b                                   Bounds
		compression, samples, bits          uint32 = 1, 1, 1
		bitsValues                          uint32 = 1
		rowsPerStrip, tileWidth, tileHeight uint32
		tiled                               bool
	)
	for i := range count {
		entry := head[ifd+2+i*tiffEntrySize:]
		tag, kind, n := order.Uint16(entry[0:2]), order.Uint16(entry[2:4]), order.Uint32(entry[4:8])
		switch tag {
		case tiffTagWidth, tiffTagHeight, tiffTagCompression, tiffTagSamplesPerPixel, tiffTagRowsPerStrip,
			tiffTagTileWidth, tiffTagTileLength:
		case tiffTagBitsPerSample:
			most, values, ok := tiffShorts(head, entry, order, kind, n)
			if !ok {
				return refused("says its bits per sample in a way that cannot be read")
			}
			bits, bitsValues = most, values
			continue
		default:
			continue
		}
		var value uint32
		switch {
		case n != 1:
			return refused(fmt.Sprintf("says %d values of tag %d, not one", n, tag))
		case kind == tiffTypeShort:
			value = uint32(order.Uint16(entry[8:10]))
		case kind == tiffTypeLong:
			value = order.Uint32(entry[8:12])
		default:
			return refused(fmt.Sprintf("says tag %d as type %d", tag, kind))
		}
		switch tag {
		case tiffTagWidth:
			b.Width = value
		case tiffTagHeight:
			b.Height = value
		case tiffTagCompression:
			compression = value
		case tiffTagSamplesPerPixel:
			samples = value
		case tiffTagRowsPerStrip:
			rowsPerStrip = value
		case tiffTagTileWidth:
			tileWidth, tiled = value, true
		case tiffTagTileLength:
			tileHeight, tiled = value, true
		}
	}
	if !slices.Contains(TIFFCompressions(), compression) {
		return refused(fmt.Sprintf("is of compression %d", compression))
	}
	b, err := withinBounds(b, true, len(head), MaxConvertedPixels)
	if err != nil {
		return b, err
	}
	// The blocks: tiles, or strips of RowsPerStrip rows - the whole image
	// when it says none, or more rows than there are.
	blockWidth, blockHeight := b.Width, min(rowsPerStrip, b.Height)
	if rowsPerStrip == 0 {
		blockHeight = b.Height
	}
	if tiled {
		if tileWidth < MinTIFFTileSide || tileHeight < MinTIFFTileSide || tileWidth > MaxImageSide || tileHeight > MaxImageSide {
			return refused(fmt.Sprintf("has tiles of %d × %d", tileWidth, tileHeight))
		}
		blockWidth, blockHeight = tileWidth, tileHeight
	}
	blocks := (uint64(b.Width) + uint64(blockWidth) - 1) / uint64(blockWidth) * ((uint64(b.Height) + uint64(blockHeight) - 1) / uint64(blockHeight))
	if blocks > MaxTIFFBlocks {
		return refused(fmt.Sprintf("has %d blocks", blocks))
	}
	if samples == 0 || samples > 4 || bits == 0 || bits > 16 {
		return refused(fmt.Sprintf("has %d samples of %d bits", samples, bits))
	}
	// The decoder makes a colour image of as many samples as BitsPerSample
	// has values, whatever SamplesPerPixel says: the memory is reckoned
	// from the more of the two.
	samples = max(samples, bitsValues)
	if memory := TIFFMemory(b, bits, samples, blockWidth, blockHeight); memory > MaxConversionMemory {
		return b, fmt.Errorf("%w: converting the TIFF of %d × %d pixels would take some %d MiB; a conversion takes at most %d",
			domain.ErrPreviewTooLarge, b.Width, b.Height, memory>>20, MaxConversionMemory>>20)
	}
	return b, nil
}

// tiffShorts reads the largest of the n SHORT values of an entry, and how
// many there are: within it for two at most, else at the offset it holds,
// which must lie within head.
func tiffShorts(head, entry []byte, order binary.ByteOrder, kind uint16, n uint32) (most, values uint32, ok bool) {
	if kind != tiffTypeShort || n == 0 || n > 4 {
		return 0, 0, false
	}
	shorts := entry[8:12]
	if n > 2 {
		at := uint64(order.Uint32(entry[8:12]))
		if at+uint64(n)*2 > uint64(len(head)) {
			return 0, 0, false
		}
		shorts = head[at : at+uint64(n)*2]
	}
	for i := range uint64(n) {
		most = max(most, uint32(order.Uint16(shorts[2*i:])))
	}
	return most, n, true
}
