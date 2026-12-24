// Package filetype decides the value of the automatic tag filetype
// (ADR-0054): what an upload is, from its first bytes, the type it is
// stored with and the extension of its key. A signature in the bytes wins;
// the type and the extension only refine bytes of the kind they name - an
// OLE2 file or a zip into a Word, Excel or PowerPoint file, UTF-8 text into
// JSON, XML, HTML or CSV, Ogg into audio or video - and can never turn
// bytes of one kind into another. The answer is the store's judgement of
// the first bytes, not a proof of what the whole file is.
//
// It decides only, and reads nothing but what it is given: at most HeadSize
// bytes of it.
package filetype

import (
	"bytes"
	"encoding/binary"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/albievan/cactusfs/internal/domain/preview"
)

// Type is the value of the tag filetype. Its values are the contract's enum
// FileType: never change one, only add.
type Type string

// The types there are, in the order of the table of ADR-0054.
const (
	// Empty is a body of no bytes.
	Empty Type = "empty"
	// Image is a picture: PNG, JPEG, GIF, WebP, BMP, TIFF, ICO, AVIF,
	// HEIC, JPEG XL, or SVG text.
	Image Type = "image"
	// PDF is a PDF document.
	PDF Type = "pdf"
	// Doc is a word-processing document: Word, OpenDocument text, RTF.
	Doc Type = "doc"
	// Excel is a spreadsheet: Excel, OpenDocument spreadsheet.
	Excel Type = "excel"
	// PowerPoint is a presentation: PowerPoint, OpenDocument presentation.
	PowerPoint Type = "powerpoint"
	// Text is UTF-8 text of no kind below.
	Text Type = "text"
	// CSV is comma-separated values.
	CSV Type = "csv"
	// JSON is JSON text.
	JSON Type = "json"
	// XML is XML text.
	XML Type = "xml"
	// HTML is HTML text.
	HTML Type = "html"
	// Archive is a zip, gzip, bzip2, xz, zstd, 7z, RAR or tar file.
	Archive Type = "archive"
	// Audio is sound: MP3, AAC, FLAC, WAV, M4A, Ogg.
	Audio Type = "audio"
	// Video is moving pictures: MP4, QuickTime, 3GP, AVI, Matroska, WebM,
	// FLV, Ogg video.
	Video Type = "video"
	// Binary is anything else.
	Binary Type = "binary"
)

// HeadSize is how many of an upload's first bytes Of looks at; it may be
// given fewer when the upload is smaller.
const HeadSize = preview.HeadSize

// pdfWithin is how far into a file "%PDF-" may begin.
const pdfWithin = 1024

// Types returns every type, in the order of the list above.
func Types() []Type {
	return []Type{Empty, Image, PDF, Doc, Excel, PowerPoint, Text, CSV, JSON, XML, HTML, Archive, Audio, Video, Binary}
}

// Valid reports whether t is one of Types.
func (t Type) Valid() bool {
	return slices.Contains(Types(), t)
}

// Of decides the type of an upload of size bytes (-1 when it is not known)
// stored with the type storedType under key, whose first bytes are head (at
// most HeadSize of them are looked at). It always answers one of Types.
func Of(storedType, key string, size int64, head []byte) Type {
	if len(head) > HeadSize {
		head = head[:HeadSize]
	}
	if size == 0 {
		return Empty
	}
	if len(head) == 0 {
		return Binary
	}
	h := hint{mediaType: preview.MediaType(storedType), ext: extension(key)}
	if t, ok := bySignature(head, h); ok {
		return t
	}
	// A head that is the whole upload must end where a character ends;
	// one cut at HeadSize may end within one.
	cut := size < 0 || int64(len(head)) < size
	if text(head, cut) {
		return h.text(head)
	}
	return Binary
}

// hint is what the client said of an upload: the type it is stored with,
// as preview.MediaType reads it, and the extension of its key, in lower
// case with its dot.
type hint struct {
	mediaType string
	ext       string
}

// extension returns the extension of the last segment of a key, in lower
// case with its dot; "" for none.
func extension(key string) string {
	return strings.ToLower(path.Ext(key[strings.LastIndexByte(key, '/')+1:]))
}

// named reports whether the hint's extension is one of exts.
func (h hint) named(exts ...string) bool {
	return slices.Contains(exts, h.ext)
}

// office refines an OLE2 file or a zip into the office kind its type
// names, or else its extension.
func (h hint) office() (Type, bool) {
	mt := h.mediaType
	switch {
	case mt == "application/msword" || strings.HasPrefix(mt, "application/vnd.ms-word") ||
		strings.Contains(mt, "wordprocessingml") || strings.HasPrefix(mt, odf+"text"):
		return Doc, true
	case strings.HasPrefix(mt, "application/vnd.ms-excel") || strings.Contains(mt, "spreadsheetml") ||
		strings.HasPrefix(mt, odf+"spreadsheet"):
		return Excel, true
	case strings.HasPrefix(mt, "application/vnd.ms-powerpoint") || strings.Contains(mt, "presentationml") ||
		strings.HasPrefix(mt, odf+"presentation"):
		return PowerPoint, true
	case h.named(".doc", ".docx", ".docm", ".dot", ".dotx", ".odt"):
		return Doc, true
	case h.named(".xls", ".xlsx", ".xlsm", ".xlt", ".xltx", ".ods"):
		return Excel, true
	case h.named(".ppt", ".pptx", ".pptm", ".pps", ".ppsx", ".odp"):
		return PowerPoint, true
	}
	return "", false
}

// text refines UTF-8 text: a signature of its own first (HTML, then SVG,
// which is XML that an SVG type or name makes an image, then XML), then
// the type, then the extension.
func (h hint) text(head []byte) Type {
	start := bytes.TrimLeft(bytes.TrimPrefix(head, []byte(bom)), " \t\r\n")
	lower := bytes.ToLower(start[:min(len(start), 32)])
	mt := h.mediaType
	switch {
	case bytes.HasPrefix(lower, []byte("<!doctype html")) || bytes.HasPrefix(lower, []byte("<html")):
		return HTML
	case bytes.HasPrefix(start, []byte("<")) && (mt == "image/svg+xml" || h.ext == ".svg"):
		// SVG is an image here, though no preview shows it.
		return Image
	case bytes.HasPrefix(start, []byte("<?xml")):
		return XML
	case mt == "application/json" || strings.HasSuffix(mt, "+json"):
		return JSON
	case mt != "image/svg+xml" && (strings.HasSuffix(mt, "/xml") || strings.HasSuffix(mt, "+xml")):
		return XML
	case mt == "text/html":
		return HTML
	case mt == "text/csv":
		return CSV
	case h.ext == ".json":
		return JSON
	case h.ext == ".xml":
		return XML
	case h.named(".html", ".htm"):
		return HTML
	case h.ext == ".csv":
		return CSV
	}
	return Text
}

// The signatures of the kinds below, beside those of preview.
const (
	bom          = "\xEF\xBB\xBF"
	odf          = "application/vnd.oasis.opendocument."
	sigOLE2      = "\xD0\xCF\x11\xE0\xA1\xB1\x1A\xE1"
	sigZip       = "PK\x03\x04"
	sigZipEmpty  = "PK\x05\x06"
	sigZipSpan   = "PK\x07\x08"
	sigRTF       = "{\\rtf"
	sigTIFFLE    = "II*\x00"
	sigTIFFBE    = "MM\x00*"
	sigICO       = "\x00\x00\x01\x00"
	sigJXL       = "\xFF\x0A"
	sigJXLBox    = "\x00\x00\x00\x0CJXL \x0D\x0A\x87\x0A"
	sigGzip      = "\x1F\x8B"
	sigXZ        = "\xFD7zXZ\x00"
	sigZstd      = "\x28\xB5\x2F\xFD"
	sig7z        = "7z\xBC\xAF\x27\x1C"
	sigRAR       = "Rar!\x1A\x07"
	sigID3       = "ID3"
	sigFLAC      = "fLaC"
	sigOgg       = "OggS"
	oggVersionAt = 4
	sigPDF       = "%PDF-"
	sigRIFF      = "RIFF"
	sigEBML      = "\x1A\x45\xDF\xA3"
	sigFLV       = "FLV\x01"
	tarMagic     = "ustar"
	tarMagicAt   = 257
	bzipBlock    = "\x31\x41\x59\x26\x53\x59"
	bzipEnd      = "\x17\x72\x45\x38\x50\x90"
	ftypAt       = 4
	ftypBrandEnd = 12
)

// Brands of an ISO base media file (its ftyp box).
func imageBrands() []string { return []string{"avif", "avis", "heic", "heix", "mif1"} }
func audioBrands() []string { return []string{"M4A ", "M4B "} }
func videoBrands() []string { return []string{"isom", "iso2", "mp41", "mp42", "qt  "} }

// has reports whether b begins with prefix.
func has(b []byte, prefix string) bool {
	return bytes.HasPrefix(b, []byte(prefix))
}

// bySignature decides the type the bytes carry a signature of, in the
// order of the table of ADR-0054, refining the kinds a hint may refine.
func bySignature(head []byte, h hint) (Type, bool) {
	switch {
	case preview.Signature(head).Image(), bmp(head), has(head, sigTIFFLE), has(head, sigTIFFBE), ico(head),
		brandIn(head, imageBrands()), has(head, sigJXL), has(head, sigJXLBox):
		return Image, true
	case pdf(head, h):
		return PDF, true
	case has(head, sigRTF):
		return Doc, true
	case has(head, sigOLE2):
		if t, ok := h.office(); ok {
			return t, true
		}
		return Binary, true
	case has(head, sigZip), has(head, sigZipEmpty), has(head, sigZipSpan):
		if t, ok := openDocument(head); ok {
			return t, true
		}
		if t, ok := h.office(); ok {
			return t, true
		}
		return Archive, true
	case has(head, sigGzip), bzip2(head), has(head, sigXZ), has(head, sigZstd), has(head, sig7z), has(head, sigRAR),
		len(head) >= tarMagicAt+len(tarMagic) && string(head[tarMagicAt:tarMagicAt+len(tarMagic)]) == tarMagic:
		return Archive, true
	case id3(head), mpegAudio(head), has(head, sigFLAC), riff(head, "WAVE"), brandIn(head, audioBrands()):
		return Audio, true
	case brandIn(head, videoBrands()), brand3GP(head), riff(head, "AVI "), has(head, sigEBML), has(head, sigFLV):
		return Video, true
	case ogg(head):
		if strings.HasPrefix(h.mediaType, "video/") || (h.ext == ".ogv" && !strings.HasPrefix(h.mediaType, "audio/")) {
			return Video, true
		}
		return Audio, true
	}
	return "", false
}

// pdf reports whether head is a PDF file: "%PDF-" at its start, after
// whitespace if any; or further in, within pdfWithin bytes, when the stored
// type or the extension says PDF, or what comes before it is no text - a
// text that quotes "%PDF-" is text.
func pdf(head []byte, h hint) bool {
	within := head[:min(len(head), pdfWithin)]
	if has(bytes.TrimLeft(within, " \t\r\n\f"), sigPDF) {
		return true
	}
	at := bytes.Index(within, []byte(sigPDF))
	if at < 0 {
		return false
	}
	return h.mediaType == "application/pdf" || h.ext == ".pdf" || !utf8.Valid(head[:at])
}

// id3 reports whether head begins with an ID3v2 header: "ID3", a major
// version of 2 to 4, a revision other than 0xFF, flags, and a size of four
// bytes each below 0x80. "ID3" alone begins text too.
func id3(head []byte) bool {
	if !has(head, sigID3) || len(head) < 10 || head[3] < 2 || head[3] > 4 || head[4] == 0xFF {
		return false
	}
	for _, b := range head[6:10] {
		if b >= 0x80 {
			return false
		}
	}
	return true
}

// ogg reports whether head begins with an Ogg page: "OggS" and the stream
// structure version 0.
func ogg(head []byte) bool {
	return has(head, sigOgg) && len(head) > oggVersionAt && head[oggVersionAt] == 0
}

// bmp reports whether head is a BMP file: "BM", and an information header
// after it of one of the sizes there are. Two letters alone begin too much
// text.
func bmp(head []byte) bool {
	if !has(head, "BM") || len(head) < 18 {
		return false
	}
	switch binary.LittleEndian.Uint32(head[14:18]) {
	case 12, 16, 40, 52, 56, 64, 108, 124:
		return true
	}
	return false
}

// ico reports whether head is an icon: its signature and at least one
// image. An ISO base media file whose first box is 256 bytes begins with
// the same four bytes, and is not one.
func ico(head []byte) bool {
	if _, iso := brand(head); iso {
		return false
	}
	return has(head, sigICO) && len(head) >= 6 && binary.LittleEndian.Uint16(head[4:6]) > 0
}

// bzip2 reports whether head is a bzip2 stream: "BZh", a block size, and
// the magic of a block or of the end.
func bzip2(head []byte) bool {
	if !has(head, "BZh") || len(head) < 10 || head[3] < '1' || head[3] > '9' {
		return false
	}
	return string(head[4:10]) == bzipBlock || string(head[4:10]) == bzipEnd
}

// mpegAudio reports whether head begins with the header of an MPEG audio
// frame (MP3 among them) or of an AAC frame in ADTS: a sync word and
// fields of values that are not reserved.
func mpegAudio(head []byte) bool {
	if len(head) < 4 || head[0] != 0xFF || head[1]&0xE0 != 0xE0 {
		return false
	}
	if head[1]&0xF6 == 0xF0 {
		// ADTS: layer 0, and a sampling frequency that is not reserved.
		return (head[2]>>2)&0x0F < 13
	}
	version, layer := (head[1]>>3)&0x03, (head[1]>>1)&0x03
	bitrate, sampling := head[2]>>4, (head[2]>>2)&0x03
	return version != 1 && layer != 0 && bitrate != 0x0F && sampling != 3
}

// riff reports whether head is a RIFF file of the form given.
func riff(head []byte, form string) bool {
	return has(head, sigRIFF) && len(head) >= 12 && string(head[8:12]) == form
}

// brand returns the major brand of an ISO base media file, and false for
// bytes that are none.
func brand(head []byte) (string, bool) {
	if len(head) < ftypBrandEnd || string(head[ftypAt:ftypAt+4]) != "ftyp" {
		return "", false
	}
	return string(head[ftypAt+4 : ftypBrandEnd]), true
}

// brandIn reports whether head is an ISO base media file of one of brands.
func brandIn(head []byte, brands []string) bool {
	b, ok := brand(head)
	return ok && slices.Contains(brands, b)
}

// brand3GP reports whether head is a 3GPP or 3GPP2 file.
func brand3GP(head []byte) bool {
	b, ok := brand(head)
	return ok && strings.HasPrefix(b, "3g")
}

// openDocument reads an OpenDocument file from the first entry of its zip,
// which the format requires to be "mimetype", stored, holding the type of
// the document.
func openDocument(head []byte) (Type, bool) {
	const header = 30
	if !has(head, sigZip) || len(head) < header {
		return "", false
	}
	method := binary.LittleEndian.Uint16(head[8:10])
	stored := binary.LittleEndian.Uint32(head[18:22])
	nameLen := int(binary.LittleEndian.Uint16(head[26:28]))
	extraLen := int(binary.LittleEndian.Uint16(head[28:30]))
	if method != 0 || header+nameLen > len(head) || string(head[header:header+nameLen]) != "mimetype" {
		return "", false
	}
	start := header + nameLen + extraLen
	if start > len(head) || int64(stored) > int64(len(head)-start) {
		return "", false
	}
	mimetype := string(head[start : start+int(stored)])
	switch {
	case strings.HasPrefix(mimetype, odf+"text"):
		return Doc, true
	case strings.HasPrefix(mimetype, odf+"spreadsheet"):
		return Excel, true
	case strings.HasPrefix(mimetype, odf+"presentation"):
		return PowerPoint, true
	}
	return "", false
}

// text reports whether head is UTF-8 text: a byte-order mark allowed, no
// NUL, and - when cut is set, for a head that is not the whole upload - its
// last character allowed to be cut off where the head ends.
func text(head []byte, cut bool) bool {
	if bytes.IndexByte(head, 0) >= 0 {
		return false
	}
	if utf8.Valid(head) {
		return true
	}
	if !cut {
		return false
	}
	// Where the last character begins, at most three bytes from the end.
	for back := 1; back <= utf8.UTFMax-1 && back <= len(head); back++ {
		start := len(head) - back
		if utf8.RuneStart(head[start]) {
			return !utf8.FullRune(head[start:]) && utf8.Valid(head[:start])
		}
	}
	return false
}
